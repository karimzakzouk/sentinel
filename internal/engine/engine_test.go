package engine_test

import (
	"context"
	"testing"
	"time"

	"github.com/karimzakzouk/sentinel/internal/actor"
	"github.com/karimzakzouk/sentinel/internal/config"
	"github.com/karimzakzouk/sentinel/internal/detect"
	"github.com/karimzakzouk/sentinel/internal/engine"
	"github.com/karimzakzouk/sentinel/internal/graph"
	"github.com/karimzakzouk/sentinel/internal/investigate"
	"github.com/karimzakzouk/sentinel/internal/ledger"
	"github.com/karimzakzouk/sentinel/internal/notify"
	"github.com/karimzakzouk/sentinel/internal/policy"
	"github.com/karimzakzouk/sentinel/internal/store"
	"github.com/karimzakzouk/sentinel/internal/verify"
	"github.com/karimzakzouk/sentinel/pkg/core"
	"github.com/karimzakzouk/sentinel/pkg/plugin"
	k8splugin "github.com/karimzakzouk/sentinel/plugins/kubernetes"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

func TestEngineObserveModeNeverMutatesCluster(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	led := ledger.New(st)
	g := graph.New(st)
	reg := plugin.NewRegistry()

	replicas := int32(2)
	client := fake.NewSimpleClientset(
		&appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{Name: "app", Namespace: "prod", Annotations: map[string]string{"deployment.kubernetes.io/revision": "2"}},
			Spec:       appsv1.DeploymentSpec{Replicas: &replicas, Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "app", Image: "acme/app:v2"}}}}},
		},
		&appsv1.ReplicaSet{
			ObjectMeta: metav1.ObjectMeta{Name: "app-rs1", Namespace: "prod", Annotations: map[string]string{"deployment.kubernetes.io/revision": "1"}, OwnerReferences: []metav1.OwnerReference{{Kind: "Deployment", Name: "app"}}},
			Spec:       appsv1.ReplicaSetSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "app", Image: "acme/app:v1"}}}}},
		},
		&appsv1.ReplicaSet{
			ObjectMeta: metav1.ObjectMeta{Name: "app-rs2", Namespace: "prod", Annotations: map[string]string{"deployment.kubernetes.io/revision": "2"}, OwnerReferences: []metav1.OwnerReference{{Kind: "Deployment", Name: "app"}}},
			Spec:       appsv1.ReplicaSetSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "app", Image: "acme/app:v2"}}}}},
		},
	)
	_ = reg.Register(k8splugin.New(client, "prod"))

	eid := k8splugin.EntityID("prod", "deployment", "app")
	_ = g.UpsertEntity(ctx, core.Entity{ID: eid, Kind: "deployment", Name: "app", Scope: "prod"})
	_ = g.RecordChange(ctx, core.Change{ID: "c1", EntityID: eid, Kind: "rollout", Summary: "v1->v2", OccurredAt: time.Now().UTC().Add(-time.Minute)})

	pol, _ := policy.NewCELEngine(policy.Preset("autonomous", policy.ModeObserve))
	eng := engine.New(st, led, g, detect.New(config.Default().Detection, st, g), investigate.New(nil, g, reg, led, 4), actor.New(reg, pol, st, led, nil), verify.New(config.Default().Verification, st, led), notify.NoopNotifier{})

	inc, err := eng.HandleSignal(ctx, core.Signal{
		ID: "s1", EntityID: eid, Kind: core.SignalHardFailure, Name: "CrashLoopBackOff", Severity: core.SeverityCritical, ObservedAt: time.Now().UTC(),
	}, "", true)
	if err != nil || inc == nil || inc.State != core.IncidentOpen || len(inc.ActionResults) != 0 {
		t.Fatalf("observe mode should keep incident open with 0 actions: %+v err=%v", inc, err)
	}
	dep, _ := client.AppsV1().Deployments("prod").Get(ctx, "app", metav1.GetOptions{})
	if dep.Spec.Template.Spec.Containers[0].Image != "acme/app:v2" {
		t.Fatalf("observe mode mutated deployment to %s!", dep.Spec.Template.Spec.Containers[0].Image)
	}
}
