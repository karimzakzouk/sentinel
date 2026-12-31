package actor_test

import (
	"context"
	"strings"
	"testing"

	"github.com/karimzakzouk/sentinel/internal/actor"
	"github.com/karimzakzouk/sentinel/internal/ledger"
	"github.com/karimzakzouk/sentinel/internal/policy"
	"github.com/karimzakzouk/sentinel/internal/store"
	"github.com/karimzakzouk/sentinel/pkg/core"
	"github.com/karimzakzouk/sentinel/pkg/plugin"
	"github.com/karimzakzouk/sentinel/plugins/gitops"
	k8splugin "github.com/karimzakzouk/sentinel/plugins/kubernetes"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

type recordingPatcher struct {
	calls []string
}

func (r *recordingPatcher) PatchObject(_ context.Context, apiVersion, kind, ns, name, patchType string, patchJSON []byte) error {
	r.calls = append(r.calls, apiVersion+"/"+kind+"/"+ns+"/"+name+":"+string(patchJSON))
	return nil
}

func TestPolicyCELAndActorGitOpsPauseRollbackIdempotencyUndo(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	led := ledger.New(st)

	// 1. Observe mode MUST block writes.
	obsEngine, err := policy.NewCELEngine(policy.Preset("autonomous", policy.ModeObserve))
	if err != nil {
		t.Fatal(err)
	}
	v, err := obsEngine.Evaluate(ctx, policy.EvalInput{
		Action:   core.ActionSpec{ID: k8splugin.ActionDeploymentRollback, RiskTier: core.RiskReversibleLow},
		Entity:   core.Entity{ID: "k8s://prod/deployment/checkout", Scope: "prod"},
		Preview:  core.ActionPreview{Allowed: true, BlastRadius: 2},
		FastPath: true,
	})
	if err != nil || v.Decision != policy.DecisionObserve {
		t.Fatalf("expected observe verdict, got %+v err=%v", v, err)
	}

	// 2. Protected namespace "db" MUST be denied even with humanApproved=true.
	autoEngine, err := policy.NewCELEngine(policy.Preset("balanced", policy.ModeAuto))
	if err != nil {
		t.Fatal(err)
	}
	vDB, err := autoEngine.Evaluate(ctx, policy.EvalInput{
		Action:        core.ActionSpec{ID: k8splugin.ActionDeploymentRollback, RiskTier: core.RiskReversibleLow},
		Entity:        core.Entity{ID: "k8s://db/deployment/postgres", Scope: "db"},
		Preview:       core.ActionPreview{Allowed: true, BlastRadius: 1},
		FastPath:      true,
		HumanApproved: true,
	})
	if err != nil || vDB.Decision != policy.DecisionDeny {
		t.Fatalf("expected deny on protected db scope, got %+v err=%v", vDB, err)
	}

	// 3. Full Actor flow on an Argo CD-managed deployment: Pause Argo -> Rollback -> Idempotent Replay -> Undo + Resume Argo.
	replicas := int32(2)
	client := fake.NewSimpleClientset(
		&appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{
				Name:        "checkout",
				Namespace:   "prod",
				Labels:      map[string]string{"argocd.argoproj.io/instance": "checkout-prod"},
				Annotations: map[string]string{"deployment.kubernetes.io/revision": "2", "argocd.argoproj.io/tracking-id": "checkout-prod"},
			},
			Spec: appsv1.DeploymentSpec{
				Replicas: &replicas,
				Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "app", Image: "acme/checkout:v2"}}}},
			},
		},
		&appsv1.ReplicaSet{
			ObjectMeta: metav1.ObjectMeta{
				Name: "checkout-rs1", Namespace: "prod",
				Annotations:     map[string]string{"deployment.kubernetes.io/revision": "1"},
				OwnerReferences: []metav1.OwnerReference{{Kind: "Deployment", Name: "checkout"}},
			},
			Spec: appsv1.ReplicaSetSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "app", Image: "acme/checkout:v1"}}}}},
		},
		&appsv1.ReplicaSet{
			ObjectMeta: metav1.ObjectMeta{
				Name: "checkout-rs2", Namespace: "prod",
				Annotations:     map[string]string{"deployment.kubernetes.io/revision": "2"},
				OwnerReferences: []metav1.OwnerReference{{Kind: "Deployment", Name: "checkout"}},
			},
			Spec: appsv1.ReplicaSetSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "app", Image: "acme/checkout:v2"}}}}},
		},
	)

	reg := plugin.NewRegistry()
	if err := reg.Register(k8splugin.New(client, "prod")); err != nil {
		t.Fatal(err)
	}
	adapters, err := gitops.LoadBuiltinAdapters()
	if err != nil || len(adapters) < 3 {
		t.Fatalf("load builtin adapters: %v len=%d", err, len(adapters))
	}
	patcher := &recordingPatcher{}
	act := actor.New(reg, autoEngine, st, led, gitops.NewEngine(adapters, patcher))

	entity := core.Entity{
		ID:          k8splugin.EntityID("prod", "deployment", "checkout"),
		Kind:        "deployment",
		Name:        "checkout",
		Scope:       "prod",
		Labels:      map[string]string{"argocd.argoproj.io/instance": "checkout-prod"},
		Annotations: map[string]string{"argocd.argoproj.io/tracking-id": "checkout-prod"},
	}
	req := core.ActionRequest{
		IdempotencyKey: "inc-42:rollback",
		IncidentID:     "inc-42",
		ActionID:       k8splugin.ActionDeploymentRollback,
		TargetEntity:   entity.ID,
		Reason:         "new revision CrashLoopBackOff",
	}

	out, err := act.Execute(ctx, req, entity, core.SeverityCritical, 0.95, true, false)
	if err != nil || out.Verdict.Decision != policy.DecisionAllow || out.Result == nil || !out.Result.Succeeded {
		t.Fatalf("execute failed: %+v err=%v", out, err)
	}
	if len(patcher.calls) != 1 || !strings.Contains(patcher.calls[0], "argoproj.io/v1alpha1/Application/argocd/checkout-prod") {
		t.Fatalf("expected Argo CD pause patch, got %+v", patcher.calls)
	}

	// Idempotent replay MUST NOT re-execute or re-patch.
	replay, err := act.Execute(ctx, req, entity, core.SeverityCritical, 0.95, true, false)
	if err != nil || !replay.Replayed || len(patcher.calls) != 1 {
		t.Fatalf("expected idempotent replay, got %+v calls=%d err=%v", replay, len(patcher.calls), err)
	}

	// Undo MUST restore v2 AND resume Argo CD sync.
	if _, err := act.Undo(ctx, req, out); err != nil {
		t.Fatalf("undo failed: %v", err)
	}
	if len(patcher.calls) != 2 || !strings.Contains(patcher.calls[1], "selfHeal") {
		t.Fatalf("expected Argo CD resume patch, got %+v", patcher.calls)
	}

	// Ledger chain must be intact.
	if n, err := led.VerifyChain(ctx); err != nil || n < 3 {
		t.Fatalf("ledger verify: n=%d err=%v", n, err)
	}
}
