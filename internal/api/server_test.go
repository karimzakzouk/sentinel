package api_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/karimzakzouk/sentinel/internal/actor"
	"github.com/karimzakzouk/sentinel/internal/api"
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

func TestFullClosedLoopApproveAndLedgerVerifyAPI(t *testing.T) {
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
			ObjectMeta: metav1.ObjectMeta{Name: "checkout", Namespace: "prod", Annotations: map[string]string{"deployment.kubernetes.io/revision": "2"}},
			Spec: appsv1.DeploymentSpec{
				Replicas: &replicas,
				Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "app", Image: "acme/checkout:v2"}}}},
			},
		},
		&appsv1.ReplicaSet{
			ObjectMeta: metav1.ObjectMeta{Name: "checkout-rs1", Namespace: "prod", Annotations: map[string]string{"deployment.kubernetes.io/revision": "1"}, OwnerReferences: []metav1.OwnerReference{{Kind: "Deployment", Name: "checkout"}}},
			Spec:       appsv1.ReplicaSetSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "app", Image: "acme/checkout:v1"}}}}},
		},
		&appsv1.ReplicaSet{
			ObjectMeta: metav1.ObjectMeta{Name: "checkout-rs2", Namespace: "prod", Annotations: map[string]string{"deployment.kubernetes.io/revision": "2"}, OwnerReferences: []metav1.OwnerReference{{Kind: "Deployment", Name: "checkout"}}},
			Spec:       appsv1.ReplicaSetSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "app", Image: "acme/checkout:v2"}}}}},
		},
	)
	_ = reg.Register(k8splugin.New(client, "prod"))

	eid := k8splugin.EntityID("prod", "deployment", "checkout")
	_ = g.UpsertEntity(ctx, core.Entity{ID: eid, Kind: "deployment", Name: "checkout", Scope: "prod"})
	_ = g.RecordChange(ctx, core.Change{ID: "chg-r2", EntityID: eid, Kind: "rollout", Summary: "v1 -> v2", OccurredAt: time.Now().UTC().Add(-time.Minute)})

	pol, err := policy.NewCELEngine(policy.Preset("conservative", policy.ModeApprove))
	if err != nil {
		t.Fatal(err)
	}
	eng := engine.New(st, led, g, detect.New(config.Default().Detection, st, g), investigate.New(nil, g, reg, led, 4), actor.New(reg, pol, st, led, nil), verify.New(config.Default().Verification, st, led), notify.NoopNotifier{})

	inc, err := eng.HandleSignal(ctx, core.Signal{
		ID: "sig-1", EntityID: eid, Kind: core.SignalHardFailure, Name: "CrashLoopBackOff", Severity: core.SeverityCritical, ObservedAt: time.Now().UTC(),
	}, "", true)
	if err != nil || inc == nil || inc.State != core.IncidentAwaitingApprove {
		t.Fatalf("expected awaiting_approval incident, got %+v err=%v", inc, err)
	}

	srv := api.New(st, led, g, reg, eng)

	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/incidents/"+inc.ID+"/approve", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("approve HTTP %d: %s", rec.Code, rec.Body.String())
	}
	dep, _ := client.AppsV1().Deployments("prod").Get(ctx, "checkout", metav1.GetOptions{})
	if dep.Spec.Template.Spec.Containers[0].Image != "acme/checkout:v1" {
		t.Fatalf("expected rollback to v1 after approval, got %s", dep.Spec.Template.Spec.Containers[0].Image)
	}

	lrec := httptest.NewRecorder()
	srv.ServeHTTP(lrec, httptest.NewRequest(http.MethodGet, "/api/v1/ledger/verify", nil))
	var lv map[string]any
	_ = json.Unmarshal(lrec.Body.Bytes(), &lv)
	if lrec.Code != http.StatusOK || lv["valid"] != true {
		t.Fatalf("ledger verify API failed: %d %s", lrec.Code, lrec.Body.String())
	}
}
