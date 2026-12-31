package policy

import (
	"context"
	"fmt"
	"os"
	"strings"

	"cel.dev/cel-go/cel"
	"github.com/karimzakzouk/sentinel/pkg/core"
	"go.yaml.in/yaml/v3"
)

type Mode string

const (
	ModeObserve Mode = "observe"
	ModeApprove Mode = "approve"
	ModeAuto    Mode = "auto"
)

type Decision string

const (
	DecisionDeny            Decision = "deny"
	DecisionObserve         Decision = "observe"
	DecisionRequireApproval Decision = "require_approval"
	DecisionAllow           Decision = "allow"
)

// Rule is a single declarative CEL policy rule.
type Rule struct {
	Name   string   `yaml:"name" json:"name"`
	When   string   `yaml:"when" json:"when"`     // CEL boolean expression
	Effect Decision `yaml:"effect" json:"effect"` // "deny" | "require_approval" | "allow" | "observe"
	Reason string   `yaml:"reason" json:"reason"`
}

// PolicySet is the hot-reloadable operational policy document (SentinelPolicy CRD / YAML).
type PolicySet struct {
	DefaultMode Mode   `yaml:"default_mode" json:"default_mode"`
	Rules       []Rule `yaml:"rules" json:"rules"`
}

// EvalInput contains the exact typed variables exposed to CEL expressions.
type EvalInput struct {
	Action          core.ActionSpec
	Request         core.ActionRequest
	Entity          core.Entity
	Preview         core.ActionPreview
	Severity        core.SignalSeverity
	Confidence      float64
	FastPath        bool
	ActionsLastHour int
	HumanApproved   bool
}

type Verdict struct {
	Decision Decision `json:"decision"`
	Rule     string   `json:"rule"`
	Reason   string   `json:"reason"`
}

// Engine is the swappable PolicyEngine interface (CEL default, optional OPA/webhook).
type Engine interface {
	Evaluate(ctx context.Context, in EvalInput) (Verdict, error)
}

type compiledRule struct {
	rule Rule
	prg  cel.Program
}

// CELEngine evaluates SentinelPolicy rules deterministically using google/cel-go.
type CELEngine struct {
	defaultMode Mode
	rules       []compiledRule
}

// Preset returns a documented starter PolicySet (no magic numbers hidden in Go control flow).
func Preset(name string, defaultMode Mode) PolicySet {
	if defaultMode == "" {
		defaultMode = ModeObserve
	}
	baseDeny := []Rule{
		{
			Name:   "deny-destructive",
			When:   `action.risk_tier == "destructive"`,
			Effect: DecisionDeny,
			Reason: "destructive actions are denied by default",
		},
		{
			Name:   "deny-protected-namespaces",
			When:   `entity.scope in ["kube-system", "kube-public", "db", "databases"]`,
			Effect: DecisionDeny,
			Reason: "protected scope cannot be mutated automatically",
		},
	}
	switch name {
	case "autonomous":
		return PolicySet{
			DefaultMode: defaultMode,
			Rules: append(baseDeny,
				Rule{
					Name:   "rate-limit-hourly",
					When:   `stats.actions_last_hour >= 5`,
					Effect: DecisionRequireApproval,
					Reason: "hourly action budget reached",
				},
				Rule{
					Name:   "auto-reversible-low",
					When:   `action.risk_tier == "reversible_low" && preview.blast_radius <= 10 && (incident.fast_path || incident.confidence >= 0.85)`,
					Effect: DecisionAllow,
					Reason: "high-confidence reversible action within blast radius",
				},
			),
		}
	case "balanced":
		return PolicySet{
			DefaultMode: defaultMode,
			Rules: append(baseDeny,
				Rule{
					Name:   "rate-limit-hourly",
					When:   `stats.actions_last_hour >= 3`,
					Effect: DecisionRequireApproval,
					Reason: "hourly action budget reached",
				},
				Rule{
					Name:   "auto-fastpath-rollback",
					When:   `action.risk_tier == "reversible_low" && preview.blast_radius <= 5 && incident.fast_path`,
					Effect: DecisionAllow,
					Reason: "fast-path reversible rollback within blast radius",
				},
				Rule{
					Name:   "approve-other-reversible",
					When:   `action.risk_tier in ["reversible_low", "reversible_med"]`,
					Effect: DecisionRequireApproval,
					Reason: "requires human approval under balanced preset",
				},
			),
		}
	default: // "conservative"
		return PolicySet{
			DefaultMode: defaultMode,
			Rules: append(baseDeny,
				Rule{
					Name:   "approve-all-writes",
					When:   `action.risk_tier != "read"`,
					Effect: DecisionRequireApproval,
					Reason: "conservative preset requires human approval for writes",
				},
			),
		}
	}
}

func LoadPolicyFile(path string) (PolicySet, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return PolicySet{}, err
	}
	var ps PolicySet
	if err := yaml.Unmarshal(b, &ps); err != nil {
		return PolicySet{}, err
	}
	return ps, nil
}

func NewCELEngine(ps PolicySet) (*CELEngine, error) {
	env, err := cel.NewEnv(
		cel.Variable("action", cel.MapType(cel.StringType, cel.DynType)),
		cel.Variable("entity", cel.MapType(cel.StringType, cel.DynType)),
		cel.Variable("preview", cel.MapType(cel.StringType, cel.DynType)),
		cel.Variable("incident", cel.MapType(cel.StringType, cel.DynType)),
		cel.Variable("stats", cel.MapType(cel.StringType, cel.DynType)),
	)
	if err != nil {
		return nil, fmt.Errorf("create cel env: %w", err)
	}
	var compiled []compiledRule
	for _, r := range ps.Rules {
		ast, iss := env.Compile(r.When)
		if iss.Err() != nil {
			return nil, fmt.Errorf("compile policy rule %q (%s): %w", r.Name, r.When, iss.Err())
		}
		prg, err := env.Program(ast)
		if err != nil {
			return nil, fmt.Errorf("program policy rule %q: %w", r.Name, err)
		}
		compiled = append(compiled, compiledRule{rule: r, prg: prg})
	}
	mode := ps.DefaultMode
	if mode == "" {
		mode = ModeObserve
	}
	return &CELEngine{defaultMode: mode, rules: compiled}, nil
}

func (e *CELEngine) Evaluate(_ context.Context, in EvalInput) (Verdict, error) {
	if !in.Preview.Allowed {
		return Verdict{Decision: DecisionDeny, Rule: "preview-disallowed", Reason: in.Preview.Summary}, nil
	}
	vars := map[string]any{
		"action": map[string]any{
			"id":            in.Action.ID,
			"plugin":        in.Action.Plugin,
			"risk_tier":     string(in.Action.RiskTier),
			"supports_undo": in.Action.SupportsUndo,
		},
		"entity": map[string]any{
			"id":       string(in.Entity.ID),
			"kind":     in.Entity.Kind,
			"name":     in.Entity.Name,
			"scope":    in.Entity.Scope,
			"provider": in.Entity.Provider,
		},
		"preview": map[string]any{
			"allowed":      in.Preview.Allowed,
			"blast_radius": int64(in.Preview.BlastRadius),
		},
		"incident": map[string]any{
			"severity":   string(in.Severity),
			"confidence": in.Confidence,
			"fast_path":  in.FastPath,
		},
		"stats": map[string]any{
			"actions_last_hour": int64(in.ActionsLastHour),
		},
	}

	for _, cr := range e.rules {
		out, _, err := cr.prg.Eval(vars)
		if err != nil {
			return Verdict{Decision: DecisionDeny, Rule: cr.rule.Name, Reason: fmt.Sprintf("cel eval error: %v", err)}, err
		}
		matched, ok := out.Value().(bool)
		if !ok || !matched {
			continue
		}
		// Deny is always final, even with human approval or observe defaultMode.
		if cr.rule.Effect == DecisionDeny {
			return Verdict{Decision: DecisionDeny, Rule: cr.rule.Name, Reason: cr.rule.Reason}, nil
		}
		isCROverride := strings.HasPrefix(cr.rule.Name, "cr/")
		if e.defaultMode == ModeObserve && !isCROverride {
			return Verdict{Decision: DecisionObserve, Rule: "default-mode-observe", Reason: "policy is in observe (watch-only) mode"}, nil
		}
		if cr.rule.Effect == DecisionRequireApproval && in.HumanApproved {
			return Verdict{Decision: DecisionAllow, Rule: cr.rule.Name, Reason: "approved by human"}, nil
		}
		if cr.rule.Effect == DecisionAllow && e.defaultMode == ModeApprove && !isCROverride && !in.HumanApproved {
			return Verdict{Decision: DecisionRequireApproval, Rule: "default-mode-approve", Reason: "policy default_mode requires human approval"}, nil
		}
		return Verdict{Decision: cr.rule.Effect, Rule: cr.rule.Name, Reason: cr.rule.Reason}, nil
	}

	if e.defaultMode == ModeObserve {
		return Verdict{Decision: DecisionObserve, Rule: "default-mode-observe", Reason: "policy is in observe (watch-only) mode"}, nil
	}
	if e.defaultMode == ModeAuto {
		return Verdict{Decision: DecisionAllow, Rule: "default-mode-auto", Reason: "allowed by default auto mode"}, nil
	}
	if in.HumanApproved {
		return Verdict{Decision: DecisionAllow, Rule: "human-approved", Reason: "approved by human"}, nil
	}
	return Verdict{Decision: DecisionRequireApproval, Rule: "default-fallback", Reason: "requires human approval"}, nil
}
