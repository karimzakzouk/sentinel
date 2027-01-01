package actor

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/karimzakzouk/sentinel/internal/ledger"
	"github.com/karimzakzouk/sentinel/internal/policy"
	"github.com/karimzakzouk/sentinel/internal/store"
	"github.com/karimzakzouk/sentinel/pkg/core"
	"github.com/karimzakzouk/sentinel/pkg/plugin"
	"github.com/karimzakzouk/sentinel/plugins/gitops"
)

// ExecutionOutcome records the policy verdict and (if executed) the action result.
type ExecutionOutcome struct {
	Verdict    policy.Verdict     `json:"verdict"`
	Preview    core.ActionPreview `json:"preview"`
	Result     *core.ActionResult `json:"result,omitempty"`
	PauseToken *gitops.PauseToken `json:"pause_token,omitempty"`
	Replayed   bool               `json:"replayed"`
}

// Actor executes typed actions from the plugin Registry through the deterministic PolicyEngine,
// with idempotency persistence, declarative GitOps pause/resume, undo, and audit ledger logging.
type Actor struct {
	registry *plugin.Registry
	policy   policy.Engine
	store    store.StateStore
	ledger   *ledger.Ledger
	gitops   *gitops.Engine
}

func New(reg *plugin.Registry, pol policy.Engine, st store.StateStore, led *ledger.Ledger, goEng *gitops.Engine) *Actor {
	return &Actor{registry: reg, policy: pol, store: st, ledger: led, gitops: goEng}
}

// Execute runs Preview -> PolicyGate -> Idempotency check -> GitOps pause -> Action.Execute -> Ledger record.
func (a *Actor) Execute(ctx context.Context, req core.ActionRequest, entity core.Entity, severity core.SignalSeverity, confidence float64, fastPath, humanApproved bool) (ExecutionOutcome, error) {
	if req.IdempotencyKey == "" {
		return ExecutionOutcome{}, fmt.Errorf("idempotency_key is required")
	}

	// Idempotency check: never double-execute an already completed action.
	if a.store != nil {
		if prev, err := a.store.GetActionResult(ctx, req.IdempotencyKey); err == nil {
			return ExecutionOutcome{
				Verdict:  policy.Verdict{Decision: policy.DecisionAllow, Rule: "idempotent-replay", Reason: "returned cached result"},
				Result:   &prev,
				Replayed: true,
			}, nil
		} else if !errors.Is(err, store.ErrNotFound) {
			return ExecutionOutcome{}, err
		}
	}

	ap, spec, ok := a.registry.ActionFor(req.ActionID)
	if !ok {
		return ExecutionOutcome{}, fmt.Errorf("action %q not registered", req.ActionID)
	}

	preview, err := ap.Preview(ctx, req)
	if err != nil {
		return ExecutionOutcome{}, fmt.Errorf("preview %s: %w", req.ActionID, err)
	}

	recentCount := 0
	if a.store != nil {
		recentCount, _ = a.store.CountRecentActions(ctx, entity.Scope, time.Now().UTC().Add(-time.Hour))
	}

	verdict, err := a.policy.Evaluate(ctx, policy.EvalInput{
		Action:          spec,
		Request:         req,
		Entity:          entity,
		Preview:         preview,
		Severity:        severity,
		Confidence:      confidence,
		FastPath:        fastPath,
		ActionsLastHour: recentCount,
		HumanApproved:   humanApproved,
	})
	if err != nil {
		return ExecutionOutcome{Verdict: verdict, Preview: preview}, err
	}

	if a.ledger != nil {
		_, _ = a.ledger.Record(ctx, req.IncidentID, "policy", "verdict", map[string]any{
			"action_id": req.ActionID,
			"entity_id": req.TargetEntity,
			"verdict":   verdict,
			"preview":   preview,
		})
	}

	if verdict.Decision != policy.DecisionAllow {
		return ExecutionOutcome{Verdict: verdict, Preview: preview}, nil
	}

	// Pause GitOps controller via declarative YAML adapter before mutating the workload.
	var pauseTok *gitops.PauseToken
	if a.gitops != nil {
		pauseTok, err = a.gitops.PauseIfManaged(ctx, entity)
		if err != nil {
			return ExecutionOutcome{Verdict: verdict, Preview: preview}, fmt.Errorf("gitops pause: %w", err)
		}
	}

	if req.Params == nil {
		req.Params = map[string]any{}
	}
	req.Params["scope"] = entity.Scope

	res, err := ap.Execute(ctx, req)
	if err != nil {
		if pauseTok != nil {
			if resumeErr := a.gitops.Resume(ctx, pauseTok); resumeErr != nil {
				err = errors.Join(err, fmt.Errorf("gitops resume after failed action: %w", resumeErr))
			}
		}
		return ExecutionOutcome{Verdict: verdict, Preview: preview, Result: &res}, err
	}
	if a.store != nil {
		_ = a.store.SaveActionResult(ctx, req, res)
	}
	if a.ledger != nil {
		_, _ = a.ledger.Record(ctx, req.IncidentID, "actor", "action_executed", map[string]any{
			"request":     req,
			"result":      res,
			"pause_token": pauseTok,
		})
	}
	return ExecutionOutcome{Verdict: verdict, Preview: preview, Result: &res, PauseToken: pauseTok}, nil
}

// Undo reverses a previously executed action and resumes any paused GitOps adapter.
func (a *Actor) Undo(ctx context.Context, req core.ActionRequest, outcome ExecutionOutcome) (core.ActionResult, error) {
	if outcome.Result == nil {
		return core.ActionResult{}, fmt.Errorf("cannot undo: no prior result")
	}
	ap, _, ok := a.registry.ActionFor(req.ActionID)
	if !ok {
		return core.ActionResult{}, fmt.Errorf("action %q not registered", req.ActionID)
	}
	undoRes, err := ap.Undo(ctx, req, *outcome.Result)
	if err != nil {
		return undoRes, err
	}
	if outcome.PauseToken != nil && a.gitops != nil {
		if err := a.gitops.Resume(ctx, outcome.PauseToken); err != nil {
			if a.ledger != nil {
				_, _ = a.ledger.Record(ctx, req.IncidentID, "actor", "gitops_resume_failed", map[string]any{
					"undo":        undoRes,
					"pause_token": outcome.PauseToken,
					"error":       err.Error(),
				})
			}
			return undoRes, fmt.Errorf("workload action undone, but gitops resume failed: %w", err)
		}
	}
	if a.ledger != nil {
		_, _ = a.ledger.Record(ctx, req.IncidentID, "actor", "action_undone", undoRes)
	}
	return undoRes, nil
}
