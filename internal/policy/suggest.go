package policy

import (
	"fmt"
	"sort"
	"strings"

	"github.com/karimzakzouk/sentinel/pkg/core"
	"go.yaml.in/yaml/v3"
)

// Suggestion is an advisory policy recommendation derived from live discovered topology.
// Suggestions are NEVER auto-applied; users must explicitly review and adopt them.
type Suggestion struct {
	ID              string `json:"id" yaml:"id"`
	Category        string `json:"category" yaml:"category"` // "protected_scope" | "stateful_guard" | "blast_radius" | "rollback_rule"
	Scope           string `json:"scope" yaml:"scope"`
	EntityID        string `json:"entity_id,omitempty" yaml:"entity_id,omitempty"`
	Reason          string `json:"reason" yaml:"reason"`
	RecommendedRule Rule   `json:"recommended_rule" yaml:"recommended_rule"`
	AutoApplied     bool   `json:"auto_applied" yaml:"auto_applied"`
}

// SuggestFromEntities inspects observed entities from the dependency graph and returns
// deterministic, ready-to-review CEL policy suggestions for explicit user approval.
func SuggestFromEntities(entities []core.Entity, current PolicySet) []Suggestion {
	existingNames := make(map[string]bool, len(current.Rules))
	for _, r := range current.Rules {
		existingNames[r.Name] = true
	}

	scopes := map[string][]core.Entity{}
	for _, e := range entities {
		if e.Scope == "" {
			continue
		}
		scopes[e.Scope] = append(scopes[e.Scope], e)
	}

	scopeNames := make([]string, 0, len(scopes))
	for sc := range scopes {
		scopeNames = append(scopeNames, sc)
	}
	sort.Strings(scopeNames)

	var out []Suggestion
	add := func(s Suggestion) {
		if existingNames[s.RecommendedRule.Name] {
			return
		}
		s.AutoApplied = false
		out = append(out, s)
	}

	for _, sc := range scopeNames {
		ents := scopes[sc]
		if looksLikeSystemScope(sc, ents) {
			ruleName := "protect-system-scope-" + sanitizeRuleName(sc)
			add(Suggestion{
				ID:       "suggest:" + ruleName,
				Category: "protected_scope",
				Scope:    sc,
				Reason:   fmt.Sprintf("Scope %q appears to host cluster infrastructure/control-plane components; require explicit deny/observe protection.", sc),
				RecommendedRule: Rule{
					Name:   ruleName,
					When:   fmt.Sprintf("entity.scope == %q", sc),
					Effect: DecisionDeny,
					Reason: fmt.Sprintf("protected infrastructure scope %s", sc),
				},
			})
			continue
		}

		hasStateful := false
		maxReplicas := 0
		hasStatelessWorkload := false
		for _, e := range ents {
			switch strings.ToLower(e.Kind) {
			case "statefulset":
				hasStateful = true
			case "deployment", "daemonset", "rollout":
				hasStatelessWorkload = true
			}
			if r := intAttr(e.Attributes, "replicas"); r > maxReplicas {
				maxReplicas = r
			}
		}

		if hasStateful {
			ruleName := "approve-stateful-" + sanitizeRuleName(sc)
			add(Suggestion{
				ID:       "suggest:" + ruleName,
				Category: "stateful_guard",
				Scope:    sc,
				Reason:   fmt.Sprintf("Scope %q runs StatefulSet workloads; require human approval before mutating stateful replicas.", sc),
				RecommendedRule: Rule{
					Name:   ruleName,
					When:   fmt.Sprintf("entity.scope == %q && entity.kind == \"statefulset\"", sc),
					Effect: DecisionRequireApproval,
					Reason: "stateful workload mutation requires human approval",
				},
			})
		}

		if maxReplicas >= 5 {
			ruleName := "blast-radius-cap-" + sanitizeRuleName(sc)
			add(Suggestion{
				ID:       "suggest:" + ruleName,
				Category: "blast_radius",
				Scope:    sc,
				Reason:   fmt.Sprintf("Scope %q has workloads up to %d replicas; cap unattended blast radius at %d replicas.", sc, maxReplicas, maxReplicas),
				RecommendedRule: Rule{
					Name:   ruleName,
					When:   fmt.Sprintf("entity.scope == %q && preview.blast_radius > %d", sc, maxReplicas),
					Effect: DecisionRequireApproval,
					Reason: fmt.Sprintf("blast radius exceeds observed cap of %d replicas", maxReplicas),
				},
			})
		}

		if hasStatelessWorkload {
			ruleName := "approve-rollback-" + sanitizeRuleName(sc)
			capVal := maxReplicas
			if capVal < 2 {
				capVal = 2
			}
			add(Suggestion{
				ID:       "suggest:" + ruleName,
				Category: "rollback_rule",
				Scope:    sc,
				Reason:   fmt.Sprintf("Scope %q runs stateless workloads (max %d replicas); start with require_approval for rollbacks and promote to allow once validated.", sc, capVal),
				RecommendedRule: Rule{
					Name:   ruleName,
					When:   fmt.Sprintf("entity.scope == %q && action.reversible && preview.blast_radius <= %d", sc, capVal),
					Effect: DecisionRequireApproval,
					Reason: fmt.Sprintf("reversible mitigation in %s awaiting operator promotion", sc),
				},
			})
		}
	}

	return out
}

// FormatSuggestionsYAML renders suggested rules as a PolicySet YAML snippet for operator review.
func FormatSuggestionsYAML(suggestions []Suggestion) (string, error) {
	ps := PolicySet{
		DefaultMode: ModeObserve,
		Rules:       make([]Rule, 0, len(suggestions)),
	}
	for _, s := range suggestions {
		ps.Rules = append(ps.Rules, s.RecommendedRule)
	}
	b, err := yaml.Marshal(ps)
	if err != nil {
		return "", err
	}
	return "# Advisory policy suggestions discovered from live topology.\n# Review carefully before applying.\n" + string(b), nil
}

func looksLikeSystemScope(scope string, ents []core.Entity) bool {
	lower := strings.ToLower(scope)
	for _, sys := range []string{"kube-", "argocd", "flux-system", "cert-manager", "istio-system", "calico-", "tigera-", "sentinel", "ingress-nginx", "monitoring"} {
		if strings.HasPrefix(lower, sys) || lower == sys {
			return true
		}
	}
	for _, e := range ents {
		if e.Labels["control-plane"] != "" || e.Labels["app.kubernetes.io/part-of"] == "kubernetes" {
			return true
		}
	}
	return false
}

func sanitizeRuleName(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' {
			b.WriteRune(r)
		} else {
			b.WriteRune('-')
		}
	}
	return strings.Trim(b.String(), "-")
}

func intAttr(attrs map[string]any, key string) int {
	if attrs == nil {
		return 0
	}
	switch v := attrs[key].(type) {
	case int:
		return v
	case int32:
		return int(v)
	case int64:
		return int(v)
	case float64:
		return int(v)
	default:
		return 0
	}
}
