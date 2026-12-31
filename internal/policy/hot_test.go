package policy_test

import (
	"context"
	"testing"

	"github.com/karimzakzouk/sentinel/internal/policy"
	"github.com/karimzakzouk/sentinel/pkg/core"
)

func TestHotEngine_ScopedCRAndBaseDenyProtection(t *testing.T) {
	hot, err := policy.NewHotEngine(policy.Preset("conservative", policy.ModeObserve))
	if err != nil {
		t.Fatal(err)
	}

	eval := func(scope string, tier core.RiskTier) policy.Verdict {
		v, err := hot.Evaluate(context.Background(), policy.EvalInput{
			Action:   core.ActionSpec{ID: "k8s.deployment.rollback", RiskTier: tier},
			Entity:   core.Entity{ID: core.EntityID("k8s://" + scope + "/deployment/app"), Scope: scope},
			Preview:  core.ActionPreview{Allowed: true},
			Severity: core.SeverityCritical,
		})
		if err != nil {
			t.Fatal(err)
		}
		return v
	}

	// Initially observe everywhere except protected db (denied).
	if v := eval("bb-auto", core.RiskReversibleLow); v.Decision != policy.DecisionObserve {
		t.Fatalf("expected observe initially, got %+v", v)
	}
	if v := eval("db", core.RiskReversibleLow); v.Decision != policy.DecisionDeny {
		t.Fatalf("expected deny on db, got %+v", v)
	}

	// Apply SentinelPolicy CR setting defaultMode=auto in bb-auto.
	if err := hot.SetNamespacePolicy("bb-auto", &policy.PolicySet{DefaultMode: policy.ModeAuto}); err != nil {
		t.Fatal(err)
	}
	if v := eval("bb-auto", core.RiskReversibleLow); v.Decision != policy.DecisionAllow {
		t.Fatalf("expected allow in bb-auto after CR, got %+v", v)
	}
	// Other namespace remains observe!
	if v := eval("bb-observe", core.RiskReversibleLow); v.Decision != policy.DecisionObserve {
		t.Fatalf("expected bb-observe to remain observe, got %+v", v)
	}
	// Destructive action in bb-auto is STILL denied by base deny rule!
	if v := eval("bb-auto", core.RiskDestructive); v.Decision != policy.DecisionDeny {
		t.Fatalf("expected destructive action in bb-auto to remain denied, got %+v", v)
	}
	// Even a CR in protected "db" namespace cannot override base deny!
	if err := hot.SetNamespacePolicy("db", &policy.PolicySet{DefaultMode: policy.ModeAuto}); err != nil {
		t.Fatal(err)
	}
	if v := eval("db", core.RiskReversibleLow); v.Decision != policy.DecisionDeny {
		t.Fatalf("expected protected db namespace to remain denied even with CR, got %+v", v)
	}

	// Deleting CR restores observe mode.
	if err := hot.SetNamespacePolicy("bb-auto", nil); err != nil {
		t.Fatal(err)
	}
	if v := eval("bb-auto", core.RiskReversibleLow); v.Decision != policy.DecisionObserve {
		t.Fatalf("expected observe after CR deleted, got %+v", v)
	}
}
