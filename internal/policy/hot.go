package policy

import (
	"context"
	"fmt"
	"sort"
	"sync"
)

// HotEngine is a thread-safe PolicyEngine wrapper that supports live hot-reloading
// of namespace-scoped SentinelPolicy CRs on top of the base static PolicySet.
type HotEngine struct {
	mu     sync.RWMutex
	base   PolicySet
	scoped map[string]PolicySet // namespace -> PolicySet from SentinelPolicy CR
	active *CELEngine
}

// NewHotEngine compiles base and returns a hot-reloadable policy engine.
func NewHotEngine(base PolicySet) (*HotEngine, error) {
	eng, err := NewCELEngine(base)
	if err != nil {
		return nil, err
	}
	return &HotEngine{
		base:   base,
		scoped: make(map[string]PolicySet),
		active: eng,
	}, nil
}

// Evaluate delegates to the currently compiled CELEngine.
func (h *HotEngine) Evaluate(ctx context.Context, in EvalInput) (Verdict, error) {
	h.mu.RLock()
	eng := h.active
	h.mu.RUnlock()
	return eng.Evaluate(ctx, in)
}

// SetNamespacePolicy replaces or deletes (when ps is nil) the policy for a namespace and recompiles.
func (h *HotEngine) SetNamespacePolicy(namespace string, ps *PolicySet) error {
	h.mu.Lock()
	defer h.mu.Unlock()

	next := make(map[string]PolicySet, len(h.scoped)+1)
	for k, v := range h.scoped {
		next[k] = v
	}
	if ps == nil {
		delete(next, namespace)
	} else {
		next[namespace] = *ps
	}

	merged := mergePolicySets(h.base, next)
	eng, err := NewCELEngine(merged)
	if err != nil {
		return fmt.Errorf("compile merged policy for namespace %q: %w", namespace, err)
	}
	h.scoped = next
	h.active = eng
	return nil
}

// mergePolicySets preserves base deny rules at highest priority, then applies
// namespace-scoped SentinelPolicy CR rules (each constrained to entity.scope == ns),
// then remaining base rules, then global defaultMode.
func mergePolicySets(base PolicySet, scoped map[string]PolicySet) PolicySet {
	var denyRules, otherBaseRules []Rule
	for _, r := range base.Rules {
		if r.Effect == DecisionDeny {
			denyRules = append(denyRules, r)
		} else {
			otherBaseRules = append(otherBaseRules, r)
		}
	}

	namespaces := make([]string, 0, len(scoped))
	for ns := range scoped {
		namespaces = append(namespaces, ns)
	}
	sort.Strings(namespaces)

	var crRules []Rule
	for _, ns := range namespaces {
		ps := scoped[ns]
		for _, r := range ps.Rules {
			crRules = append(crRules, Rule{
				Name:   fmt.Sprintf("cr/%s/%s", ns, r.Name),
				When:   fmt.Sprintf("entity.scope == %q && (%s)", ns, r.When),
				Effect: r.Effect,
				Reason: r.Reason,
			})
		}
		switch ps.DefaultMode {
		case ModeAuto:
			crRules = append(crRules, Rule{
				Name:   fmt.Sprintf("cr/%s/default-auto", ns),
				When:   fmt.Sprintf(`entity.scope == %q && action.risk_tier in ["reversible_low", "reversible_med"]`, ns),
				Effect: DecisionAllow,
				Reason: fmt.Sprintf("SentinelPolicy CR in namespace %q sets defaultMode=auto", ns),
			})
		case ModeApprove:
			crRules = append(crRules, Rule{
				Name:   fmt.Sprintf("cr/%s/default-approve", ns),
				When:   fmt.Sprintf("entity.scope == %q", ns),
				Effect: DecisionRequireApproval,
				Reason: fmt.Sprintf("SentinelPolicy CR in namespace %q sets defaultMode=approve", ns),
			})
		case ModeObserve:
			crRules = append(crRules, Rule{
				Name:   fmt.Sprintf("cr/%s/default-observe", ns),
				When:   fmt.Sprintf("entity.scope == %q", ns),
				Effect: DecisionObserve,
				Reason: fmt.Sprintf("SentinelPolicy CR in namespace %q sets defaultMode=observe", ns),
			})
		}
	}

	combined := make([]Rule, 0, len(denyRules)+len(crRules)+len(otherBaseRules))
	combined = append(combined, denyRules...)
	combined = append(combined, crRules...)
	combined = append(combined, otherBaseRules...)

	return PolicySet{
		DefaultMode: base.DefaultMode,
		Rules:       combined,
	}
}
