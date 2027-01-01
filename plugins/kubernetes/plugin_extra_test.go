package kubernetes_test

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/karimzakzouk/sentinel/internal/graph"
	"github.com/karimzakzouk/sentinel/internal/policy"
	"github.com/karimzakzouk/sentinel/pkg/core"
	k8splugin "github.com/karimzakzouk/sentinel/plugins/kubernetes"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"
)

func TestKubernetesPlugin_ActionsScaleRestartCheckAndInformers(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	replicas := int32(2)
	dep := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name: "web", Namespace: "prod",
			Annotations: map[string]string{"deployment.kubernetes.io/revision": "1"},
		},
		Spec: appsv1.DeploymentSpec{
			Replicas: &replicas,
			Template: corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{
						Name:  "web",
						Image: "web:v1",
						EnvFrom: []corev1.EnvFromSource{{
							ConfigMapRef: &corev1.ConfigMapEnvSource{LocalObjectReference: corev1.LocalObjectReference{Name: "web-cfg"}},
						}},
						Resources: corev1.ResourceRequirements{
							Limits: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("128Mi")},
						},
					}},
				},
			},
		},
		Status: appsv1.DeploymentStatus{ReadyReplicas: 2},
	}
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "web-cfg", Namespace: "prod"}, Data: map[string]string{"MODE": "ok"}}
	svc := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "prod"}, Spec: corev1.ServiceSpec{ClusterIP: "10.0.0.5"}}
	ev := &corev1.Event{
		ObjectMeta:     metav1.ObjectMeta{Name: "ev1", Namespace: "prod"},
		Type:           corev1.EventTypeWarning,
		Reason:         "BackOff",
		Message:        "Back-off restarting failed container",
		Count:          3,
		InvolvedObject: corev1.ObjectReference{Kind: "Pod", Namespace: "prod", Name: "web-abc"},
	}

	kc := fake.NewSimpleClientset(dep, cm, svc, ev)
	kp := k8splugin.New(kc, "prod")
	if kp.Info().Name != "kubernetes" {
		t.Fatalf("unexpected info: %+v", kp.Info())
	}
	if err := kp.Health(ctx); err != nil {
		t.Fatalf("Health failed: %v", err)
	}
	if len(kp.Actions()) != 6 || len(kp.CheckKinds()) != 1 {
		t.Fatalf("unexpected actions/checks count")
	}

	g := graph.New(nil)
	var chgMu sync.Mutex
	var changes []core.Change
	g.OnChange(func(_ context.Context, c core.Change) { chgMu.Lock(); changes = append(changes, c); chgMu.Unlock() })

	if err := kp.Start(ctx, g); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = kp.Close() }()

	depID := k8splugin.EntityID("prod", "deployment", "web")
	cmID := k8splugin.EntityID("prod", "configmap", "web-cfg")
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if _, ok := g.GetEntity(depID); ok {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	foundCM := false
	for _, n := range g.Neighbors(depID, 1) {
		if n.ID == cmID {
			foundCM = true
		}
	}
	if !foundCM {
		t.Fatalf("expected uses_config relation from %s to %s", depID, cmID)
	}

	cm2 := cm.DeepCopy()
	cm2.Data["MODE"] = "broken"
	if _, err := kc.CoreV1().ConfigMaps("prod").Update(ctx, cm2, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	dep2 := dep.DeepCopy()
	dep2.Spec.Template.Spec.Containers[0].Resources.Limits[corev1.ResourceMemory] = resource.MustParse("16Mi")
	if _, err := kc.AppsV1().Deployments("prod").Update(ctx, dep2, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}

	scaleReq := core.ActionRequest{
		ActionID: k8splugin.ActionDeploymentScale, TargetEntity: depID,
		Params: map[string]any{"replicas": 4},
	}
	prev, err := kp.Preview(ctx, scaleReq)
	if err != nil || !prev.Allowed {
		t.Fatalf("Scale Preview failed: %+v err=%v", prev, err)
	}
	execRes, err := kp.Execute(ctx, scaleReq)
	if err != nil || !execRes.Succeeded {
		t.Fatalf("Scale Execute failed: %+v err=%v", execRes, err)
	}
	chk, err := kp.Verify(ctx, scaleReq, execRes)
	if err != nil || chk.CheckID != "k8s.readiness" {
		t.Fatalf("Verify failed: %+v err=%v", chk, err)
	}
	undoRes, err := kp.Undo(ctx, scaleReq, execRes)
	if err != nil || !undoRes.Succeeded {
		t.Fatalf("Scale Undo failed: %+v err=%v", undoRes, err)
	}

	rstReq := core.ActionRequest{ActionID: k8splugin.ActionDeploymentRestart, TargetEntity: depID}
	if prev, err := kp.Preview(ctx, rstReq); err != nil || !prev.Allowed {
		t.Fatalf("Restart Preview failed: %+v err=%v", prev, err)
	}
	if res, err := kp.Execute(ctx, rstReq); err != nil || !res.Succeeded {
		t.Fatalf("Restart Execute failed: %+v err=%v", res, err)
	}

	rc, err := kp.RunCheck(ctx, core.Entity{ID: depID}, nil)
	if err != nil || !rc.Passed {
		t.Fatalf("RunCheck failed: %+v err=%v", rc, err)
	}

	time.Sleep(150 * time.Millisecond)
	chgMu.Lock()
	var sawCM, sawRes bool
	for _, c := range changes {
		if c.Kind == "config_hash" {
			sawCM = true
		}
		if c.Kind == "resource_change" {
			sawRes = true
		}
	}
	chgMu.Unlock()
	if !sawCM || !sawRes {
		t.Fatalf("expected config_hash and resource_change")
	}
}

func TestPolicyWatcher_HotReloadsSentinelPolicyCR(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	gvr := schema.GroupVersionResource{Group: "sentinel.io", Version: "v1alpha1", Resource: "sentinelpolicies"}
	scheme := runtime.NewScheme()
	cr := &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "sentinel.io/v1alpha1",
			"kind":       "SentinelPolicy",
			"metadata":   map[string]any{"name": "auto-ns", "namespace": "bb-auto"},
			"spec": map[string]any{
				"defaultMode": "auto",
				"rules": []any{
					map[string]any{
						"name":   "allow-rollback",
						"when":   `action.id == "k8s.deployment.rollback"`,
						"effect": "allow",
						"reason": "allow rollbacks in bb-auto",
					},
				},
			},
		},
	}
	dyn := dynfake.NewSimpleDynamicClientWithCustomListKinds(scheme, map[schema.GroupVersionResource]string{
		gvr: "SentinelPolicyList",
	}, cr)

	hot, err := policy.NewHotEngine(policy.Preset("conservative", policy.ModeObserve))
	if err != nil {
		t.Fatal(err)
	}
	if err := k8splugin.StartPolicyWatcher(ctx, dyn, "", hot); err != nil {
		t.Fatal(err)
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		v, _ := hot.Evaluate(ctx, policy.EvalInput{
			Action:  core.ActionSpec{ID: "k8s.deployment.rollback", RiskTier: core.RiskReversibleLow},
			Entity:  core.Entity{ID: "k8s://bb-auto/deployment/app", Scope: "bb-auto"},
			Preview: core.ActionPreview{Allowed: true},
		})
		if v.Decision == policy.DecisionAllow {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("expected PolicyWatcher to hot-reload SentinelPolicy CR into allow decision")
}
