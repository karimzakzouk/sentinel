package kubernetes_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/karimzakzouk/sentinel/internal/graph"
	"github.com/karimzakzouk/sentinel/internal/logs"
	"github.com/karimzakzouk/sentinel/internal/store"
	"github.com/karimzakzouk/sentinel/pkg/core"
	k8splugin "github.com/karimzakzouk/sentinel/plugins/kubernetes"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

func TestDrainLogMining(t *testing.T) {
	d := logs.NewDrain(4, 0.5)
	r1 := d.Add("2026-12-31T10:00:01Z ERROR checkout failed for user 550e8400-e29b-41d4-a716-446655440000 at 10.0.1.5")
	r2 := d.Add("2026-12-31T10:00:02Z ERROR checkout failed for user 11111111-2222-3333-4444-555555555555 at 10.0.1.9")
	if !r1.IsNew || r2.IsNew || r1.ID != r2.ID || !r1.IsError {
		t.Fatalf("drain failed to cluster similar lines: r1=%+v r2=%+v", r1, r2)
	}
	sig := logs.ExtractErrorSignature("info ok\npanic: runtime error: invalid memory address or nil pointer dereference\ngoroutine 1")
	if !strings.Contains(sig, "nil pointer") {
		t.Fatalf("unexpected error signature: %q", sig)
	}
}

func TestKubernetesPluginInformersSecretsAndRollbackUndo(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	g := graph.New(st)
	sigCh := make(chan core.Signal, 10)
	g.OnSignal(func(_ context.Context, s core.Signal) { sigCh <- s })

	replicas := int32(2)
	dep := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "checkout",
			Namespace:   "prod",
			Annotations: map[string]string{"deployment.kubernetes.io/revision": "2"},
		},
		Spec: appsv1.DeploymentSpec{
			Replicas: &replicas,
			Template: corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "app", Image: "acme/checkout:v2.14"}}},
			},
		},
		Status: appsv1.DeploymentStatus{ReadyReplicas: 2},
	}
	rs1 := &appsv1.ReplicaSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "checkout-rs1",
			Namespace:       "prod",
			Annotations:     map[string]string{"deployment.kubernetes.io/revision": "1"},
			OwnerReferences: []metav1.OwnerReference{{Kind: "Deployment", Name: "checkout"}},
		},
		Spec: appsv1.ReplicaSetSpec{
			Template: corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "app", Image: "acme/checkout:v2.13"}}},
			},
		},
	}
	rs2 := &appsv1.ReplicaSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "checkout-rs2",
			Namespace:       "prod",
			Annotations:     map[string]string{"deployment.kubernetes.io/revision": "2"},
			OwnerReferences: []metav1.OwnerReference{{Kind: "Deployment", Name: "checkout"}},
		},
		Spec: appsv1.ReplicaSetSpec{
			Template: corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "app", Image: "acme/checkout:v2.14"}}},
			},
		},
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "checkout-rs2-abc",
			Namespace:       "prod",
			OwnerReferences: []metav1.OwnerReference{{Kind: "ReplicaSet", Name: "checkout-rs2"}},
		},
		Status: corev1.PodStatus{
			ContainerStatuses: []corev1.ContainerStatus{{
				Name:         "app",
				RestartCount: 5,
				State:        corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff", Message: "back-off"}},
			}},
		},
	}
	sec := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "db-creds", Namespace: "prod"},
		Data:       map[string][]byte{"DB_PASS": []byte("ultra-secret-password")},
	}

	client := fake.NewSimpleClientset(dep, rs1, rs2, pod, sec)
	kp := k8splugin.New(client, "prod")
	if err := kp.Start(ctx, g); err != nil {
		t.Fatalf("start k8s plugin: %v", err)
	}
	defer func() { _ = kp.Close() }()

	// Wait for CrashLoopBackOff signal.
	select {
	case s := <-sigCh:
		if s.Name != "CrashLoopBackOff" {
			t.Fatalf("unexpected signal: %+v", s)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for CrashLoopBackOff signal")
	}

	// Verify Secret entity stores ONLY SHA-256 hash, NEVER raw secret value.
	secEnt, ok := g.GetEntity(k8splugin.EntityID("prod", "secret", "db-creds"))
	if !ok {
		t.Fatal("secret entity not found in graph")
	}
	hashes := secEnt.Attributes["data_hashes"].(map[string]string)
	if !strings.HasPrefix(hashes["DB_PASS"], "sha256:") || strings.Contains(hashes["DB_PASS"], "ultra-secret") {
		t.Fatalf("secret leaked or not hashed: %+v", hashes)
	}

	// Verify Deployment -> ReplicaSet -> Pod ownership traversal in generic EntityGraph.
	neighbors := g.Neighbors(k8splugin.EntityID("prod", "deployment", "checkout"), 2)
	if len(neighbors) < 2 {
		t.Fatalf("expected RS and Pod neighbors, got %d", len(neighbors))
	}

	// Verify Preview -> Execute -> Undo for Deployment Rollback.
	req := core.ActionRequest{
		IdempotencyKey: "rb-1",
		IncidentID:     "inc-1",
		ActionID:       k8splugin.ActionDeploymentRollback,
		TargetEntity:   k8splugin.EntityID("prod", "deployment", "checkout"),
	}
	prev, err := kp.Preview(ctx, req)
	if err != nil || !prev.Allowed || prev.BlastRadius != 2 {
		t.Fatalf("preview failed: %+v err=%v", prev, err)
	}
	res, err := kp.Execute(ctx, req)
	if err != nil || !res.Succeeded {
		t.Fatalf("execute rollback failed: %+v err=%v", res, err)
	}
	updated, _ := client.AppsV1().Deployments("prod").Get(ctx, "checkout", metav1.GetOptions{})
	if updated.Spec.Template.Spec.Containers[0].Image != "acme/checkout:v2.13" {
		t.Fatalf("expected rollback to v2.13, got %s", updated.Spec.Template.Spec.Containers[0].Image)
	}
	if _, err := kp.Undo(ctx, req, res); err != nil {
		t.Fatalf("undo rollback failed: %v", err)
	}
	restored, _ := client.AppsV1().Deployments("prod").Get(ctx, "checkout", metav1.GetOptions{})
	if restored.Spec.Template.Spec.Containers[0].Image != "acme/checkout:v2.14" {
		t.Fatalf("expected undo to restore v2.14, got %s", restored.Spec.Template.Spec.Containers[0].Image)
	}
}
