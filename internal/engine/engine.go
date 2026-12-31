package engine

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/karimzakzouk/sentinel/internal/actor"
	"github.com/karimzakzouk/sentinel/internal/detect"
	"github.com/karimzakzouk/sentinel/internal/graph"
	"github.com/karimzakzouk/sentinel/internal/investigate"
	"github.com/karimzakzouk/sentinel/internal/ledger"
	"github.com/karimzakzouk/sentinel/internal/notify"
	"github.com/karimzakzouk/sentinel/internal/policy"
	"github.com/karimzakzouk/sentinel/internal/store"
	"github.com/karimzakzouk/sentinel/internal/verify"
	"github.com/karimzakzouk/sentinel/pkg/core"
)

type Engine struct {
	store        store.Store
	ledger       *ledger.Ledger
	graph        *graph.Graph
	detector     *detect.Detector
	investigator *investigate.Investigator
	actor        *actor.Actor
	verifier     *verify.Verifier
	notifier     notify.Notifier
}

func New(st store.Store, led *ledger.Ledger, g *graph.Graph, det *detect.Detector, inv *investigate.Investigator, act *actor.Actor, ver *verify.Verifier, not notify.Notifier) *Engine {
	if not == nil {
		not = notify.NoopNotifier{}
	}
	return &Engine{
		store:        st,
		ledger:       led,
		graph:        g,
		detector:     det,
		investigator: inv,
		actor:        act,
		verifier:     ver,
		notifier:     not,
	}
}

func (e *Engine) HandleSignal(ctx context.Context, s core.Signal, logsText string, newPodsOnly bool) (*core.Incident, error) {
	det, err := e.detector.Evaluate(ctx, s)
	if err != nil || det == nil {
		return nil, err
	}

	now := time.Now().UTC()
	ent, _ := e.graph.GetEntity(det.EntityID)
	scope := ent.Scope
	if scope == "" {
		scope = s.Labels["namespace"]
	}

	inc := core.Incident{
		ID:        "inc-" + uuid.NewString()[:8],
		EntityID:  det.EntityID,
		Scope:     scope,
		State:     core.IncidentInvestigating,
		Severity:  s.Severity,
		Title:     det.Summary,
		Signals:   []core.Signal{s},
		OpenedAt:  now,
		UpdatedAt: now,
	}
	if err := e.store.SaveIncident(ctx, inc); err != nil {
		return nil, err
	}
	_, _ = e.ledger.Record(ctx, inc.ID, "detector", "incident_opened", det)

	invRes, err := e.investigator.Investigate(ctx, inc.ID, *det, logsText, newPodsOnly)
	if err != nil {
		inc.State = core.IncidentEscalated
		inc.UpdatedAt = time.Now().UTC()
		_ = e.store.SaveIncident(ctx, inc)
		return &inc, err
	}
	inc.Investigation = &invRes

	if invRes.ProposedAction != nil {
		targetEnt, ok := e.graph.GetEntity(invRes.ProposedAction.TargetEntity)
		if !ok {
			targetEnt = core.Entity{ID: invRes.ProposedAction.TargetEntity, Scope: scope}
		}
		out, actErr := e.actor.Execute(ctx, *invRes.ProposedAction, targetEnt, inc.Severity, invRes.Confidence, invRes.FastPath, false)
		if actErr != nil {
			inc.State = core.IncidentEscalated
		} else {
			switch out.Verdict.Decision {
			case policy.DecisionAllow:
				if out.Result != nil {
					inc.ActionResults = append(inc.ActionResults, *out.Result)
				}
				inc.State = core.IncidentVerifyingShort
				_, _ = e.verifier.ScheduleLongWatch(ctx, inc.ID, targetEnt.ID, invRes.ProposedAction.ActionID)
			case policy.DecisionRequireApproval:
				inc.State = core.IncidentAwaitingApprove
			case policy.DecisionObserve:
				inc.State = core.IncidentOpen
			default:
				inc.State = core.IncidentEscalated
			}
		}
	} else {
		inc.State = core.IncidentEscalated
	}

	inc.UpdatedAt = time.Now().UTC()
	_ = e.store.SaveIncident(ctx, inc)
	_ = e.notifier.Notify(ctx, notify.Event{
		Title:      inc.Title,
		Severity:   inc.Severity,
		IncidentID: inc.ID,
		EntityID:   inc.EntityID,
		State:      inc.State,
		Summary:    invRes.Summary,
	})
	return &inc, nil
}

func (e *Engine) ApproveIncident(ctx context.Context, incidentID string) (core.Incident, error) {
	inc, err := e.store.GetIncident(ctx, incidentID)
	if err != nil {
		return core.Incident{}, err
	}
	if inc.Investigation == nil || inc.Investigation.ProposedAction == nil {
		return inc, fmt.Errorf("incident %s has no proposed action to approve", incidentID)
	}
	req := *inc.Investigation.ProposedAction
	targetEnt, ok := e.graph.GetEntity(req.TargetEntity)
	if !ok {
		targetEnt = core.Entity{ID: req.TargetEntity, Scope: inc.Scope}
	}
	out, err := e.actor.Execute(ctx, req, targetEnt, inc.Severity, inc.Investigation.Confidence, inc.Investigation.FastPath, true)
	if err != nil {
		return inc, err
	}
	if out.Verdict.Decision == policy.DecisionAllow && out.Result != nil {
		inc.ActionResults = append(inc.ActionResults, *out.Result)
		inc.State = core.IncidentVerifyingShort
		_, _ = e.verifier.ScheduleLongWatch(ctx, inc.ID, targetEnt.ID, req.ActionID)
	} else {
		inc.State = core.IncidentEscalated
	}
	inc.UpdatedAt = time.Now().UTC()
	_ = e.store.SaveIncident(ctx, inc)
	return inc, nil
}
