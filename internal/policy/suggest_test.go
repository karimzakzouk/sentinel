package policy_test

import (
	"strings"
	"testing"

	"github.com/karimzakzouk/sentinel/internal/policy"
	"github.com/karimzakzouk/sentinel/pkg/core"
)

func TestSuggestFromEntities_GeneratesValidNonAutoAppliedCELRules(t *testing.T) {
	entities := []core.Entity{
		{ID: "k8s://kube-system/deployment/coredns", Kind: "deployment", Name: "coredns", Scope: "kube-system", Attributes: map[string]any{"replicas": 2}},
		{ID: "k8s://payments/statefulset/ledger-db", Kind: "statefulset", Name: "ledger-db", Scope: "payments", Attributes: map[string]any{"replicas": 3}},
		{ID: "k8s://payments/deployment/checkout", Kind: "deployment", Name: "checkout", Scope: "payments", Attributes: map[string]any{"replicas": 8}},
	}

	suggestions := policy.SuggestFromEntities(entities, policy.PolicySet{DefaultMode: policy.ModeObserve})
	if len(suggestions) < 4 {
		t.Fatalf("expected >=4 suggestions (protected scope, stateful guard, blast radius cap, rollback rule), got %d: %+v", len(suggestions), suggestions)
	}

	var rules []policy.Rule
	for _, s := range suggestions {
		if s.AutoApplied {
			t.Fatalf("policy suggestions must NEVER be auto-applied: %+v", s)
		}
		rules = append(rules, s.RecommendedRule)
	}

	// Prove every suggested CEL rule compiles cleanly with the real CEL policy engine!
	if _, err := policy.NewCELEngine(policy.PolicySet{DefaultMode: policy.ModeObserve, Rules: rules}); err != nil {
		t.Fatalf("suggested CEL rules failed to compile: %v", err)
	}

	yml, err := policy.FormatSuggestionsYAML(suggestions)
	if err != nil || !strings.Contains(yml, "protect-system-scope-kube-system") {
		t.Fatalf("unexpected YAML output: err=%v yml=%s", err, yml)
	}
}
