package policy_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/karimzakzouk/sentinel/internal/policy"
	"github.com/karimzakzouk/sentinel/pkg/core"
)

func TestPolicyPresetsAndCustomCEL(t *testing.T) {
	ctx := context.Background()
	tests := []struct {
		name   string
		preset string
		mode   policy.Mode
		in     policy.EvalInput
		want   policy.Decision
	}{
		{
			name: "observe blocks everything", preset: "autonomous", mode: policy.ModeObserve,
			in:   policy.EvalInput{Action: core.ActionSpec{RiskTier: core.RiskReversibleLow}, Entity: core.Entity{Scope: "prod"}, Preview: core.ActionPreview{Allowed: true, BlastRadius: 1}, FastPath: true},
			want: policy.DecisionObserve,
		},
		{
			name: "destructive denied even with human approval", preset: "autonomous", mode: policy.ModeAuto,
			in:   policy.EvalInput{Action: core.ActionSpec{RiskTier: core.RiskDestructive}, Entity: core.Entity{Scope: "prod"}, Preview: core.ActionPreview{Allowed: true, BlastRadius: 1}, HumanApproved: true},
			want: policy.DecisionDeny,
		},
		{
			name: "balanced rate limit forces approval", preset: "balanced", mode: policy.ModeAuto,
			in:   policy.EvalInput{Action: core.ActionSpec{RiskTier: core.RiskReversibleLow}, Entity: core.Entity{Scope: "prod"}, Preview: core.ActionPreview{Allowed: true, BlastRadius: 2}, FastPath: true, ActionsLastHour: 3},
			want: policy.DecisionRequireApproval,
		},
		{
			name: "autonomous allows high-confidence non-fastpath", preset: "autonomous", mode: policy.ModeAuto,
			in:   policy.EvalInput{Action: core.ActionSpec{RiskTier: core.RiskReversibleLow}, Entity: core.Entity{Scope: "prod"}, Preview: core.ActionPreview{Allowed: true, BlastRadius: 5}, Confidence: 0.9},
			want: policy.DecisionAllow,
		},
		{
			name: "disallowed preview always denied", preset: "autonomous", mode: policy.ModeAuto,
			in:   policy.EvalInput{Action: core.ActionSpec{RiskTier: core.RiskReversibleLow}, Entity: core.Entity{Scope: "prod"}, Preview: core.ActionPreview{Allowed: false, Summary: "no prev RS"}},
			want: policy.DecisionDeny,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			eng, err := policy.NewCELEngine(policy.Preset(tc.preset, tc.mode))
			if err != nil {
				t.Fatal(err)
			}
			v, err := eng.Evaluate(ctx, tc.in)
			if err != nil {
				t.Fatalf("eval error: %v", err)
			}
			if v.Decision != tc.want {
				t.Fatalf("got %s (rule=%s) want %s", v.Decision, v.Rule, tc.want)
			}
		})
	}
}

func TestLoadPolicyFileAndInvalidCEL(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "policy.yaml")
	if err := os.WriteFile(p, []byte("default_mode: auto\nrules:\n  - name: bad\n    when: 'entity.scope =='\n    effect: deny\n"), 0600); err != nil {
		t.Fatal(err)
	}
	ps, err := policy.LoadPolicyFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := policy.NewCELEngine(ps); err == nil {
		t.Fatal("expected CEL compile error for malformed expression")
	}
}

func FuzzCELEvaluate(f *testing.F) {
	f.Add("prod", "reversible_low", 2, 0.9)
	f.Add("db", "destructive", 100, 0.1)
	eng, err := policy.NewCELEngine(policy.Preset("balanced", policy.ModeAuto))
	if err != nil {
		f.Fatal(err)
	}
	f.Fuzz(func(_ *testing.T, scope, tier string, blast int, conf float64) {
		_, _ = eng.Evaluate(context.Background(), policy.EvalInput{
			Action:     core.ActionSpec{RiskTier: core.RiskTier(tier)},
			Entity:     core.Entity{Scope: scope},
			Preview:    core.ActionPreview{Allowed: true, BlastRadius: blast},
			Confidence: conf,
		})
	})
}
