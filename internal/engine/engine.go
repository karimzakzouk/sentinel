package engine

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/karimzakzouk/sentinel/internal/actor"
	"github.com/karimzakzouk/sentinel/internal/config"
	"github.com/karimzakzouk/sentinel/internal/detect"
	"github.com/karimzakzouk/sentinel/internal/graph"
	"github.com/karimzakzouk/sentinel/internal/investigate"
	"github.com/karimzakzouk/sentinel/internal/ledger"
	"github.com/karimzakzouk/sentinel/internal/llm"
	"github.com/karimzakzouk/sentinel/internal/notify"
	"github.com/karimzakzouk/sentinel/internal/policy"
	"github.com/karimzakzouk/sentinel/internal/store"
	"github.com/karimzakzouk/sentinel/internal/verify"
	"github.com/karimzakzouk/sentinel/pkg/core"
)

// SnapshotCollector gathers live multi-signal telemetry for short-horizon verification.
// Kept generic in engine so core has zero k8s.io imports.
type SnapshotCollector interface {
	CollectSnapshot(ctx context.Context, entityID core.EntityID) verify.Snapshot
}

// LogFetcher retrieves recent redacted logs for an entity prior to mitigation.
type LogFetcher interface {
	FetchLogs(ctx context.Context, entityID core.EntityID) string
}

type LogFetcherFunc func(ctx context.Context, entityID core.EntityID) string

func (f LogFetcherFunc) FetchLogs(ctx context.Context, entityID core.EntityID) string {
	return f(ctx, entityID)
}

type buggyContext struct {
	entity core.Entity
	image  string
	logs   string
}

// SnapshotCollectorFunc adapts a function to SnapshotCollector.
type SnapshotCollectorFunc func(ctx context.Context, entityID core.EntityID) verify.Snapshot

func (f SnapshotCollectorFunc) CollectSnapshot(ctx context.Context, entityID core.EntityID) verify.Snapshot {
	return f(ctx, entityID)
}

type Engine struct {
	store        store.Store
	ledger       *ledger.Ledger
	graph        *graph.Graph
	detector     *detect.Detector
	investigator *investigate.Investigator
	actor        *actor.Actor
	verifier     *verify.Verifier
	notifier     notify.Notifier

	snapshots                   SnapshotCollector
	logFetcher                  LogFetcher
	fixPipeline                 *FixPipeline
	verCfg                      config.VerificationConfig
	triggerFixWithoutMitigation bool
	fixTimeout                  time.Duration

	mu           sync.Mutex
	activeByRoot map[core.EntityID]string    // root entity -> active incident ID
	resolvedAt   map[core.EntityID]time.Time // root entity -> last resolved timestamp
	outcomes     map[string]actor.ExecutionOutcome
	requests     map[string]core.ActionRequest
	buggyCtx     map[string]buggyContext
	cooldown     time.Duration
	stopCh       chan struct{}
	stopOnce     sync.Once
	wg           sync.WaitGroup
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
		verCfg: config.VerificationConfig{
			ShortHorizon:    30 * time.Second,
			PollInterval:    2 * time.Second,
			MinTrafficFloor: 1.0,
			Alpha:           0.05,
		},
		activeByRoot:                make(map[core.EntityID]string),
		resolvedAt:                  make(map[core.EntityID]time.Time),
		outcomes:                    make(map[string]actor.ExecutionOutcome),
		requests:                    make(map[string]core.ActionRequest),
		buggyCtx:                    make(map[string]buggyContext),
		cooldown:                    15 * time.Second,
		triggerFixWithoutMitigation: true,
		fixTimeout:                  10 * time.Minute,
		stopCh:                      make(chan struct{}),
	}
}

func (e *Engine) WithSnapshotCollector(c SnapshotCollector) *Engine {
	e.snapshots = c
	return e
}

func (e *Engine) WithLogFetcher(f LogFetcher) *Engine {
	e.logFetcher = f
	return e
}

func (e *Engine) WithFixPipeline(fp *FixPipeline) *Engine {
	e.fixPipeline = fp
	if fp != nil {
		fp.runTimeout = e.fixTimeout
	}
	if fp != nil && e.graph != nil {
		fp.WithEntityLookup(e.graph.GetEntity)
	}
	return e
}

// StartDeferredFixes starts durable deferred fix scheduling for this engine.
func (e *Engine) StartDeferredFixes(ctx context.Context) {
	if e.fixPipeline != nil {
		e.fixPipeline.StartDeferredRetries(ctx)
	}
}

func (e *Engine) WithVerificationConfig(cfg config.VerificationConfig) *Engine {
	if cfg.ShortHorizon > 0 {
		e.verCfg.ShortHorizon = cfg.ShortHorizon
	}
	if cfg.PollInterval > 0 {
		e.verCfg.PollInterval = cfg.PollInterval
	}
	if cfg.MinTrafficFloor >= 0 {
		e.verCfg.MinTrafficFloor = cfg.MinTrafficFloor
	}
	if cfg.Alpha > 0 {
		e.verCfg.Alpha = cfg.Alpha
	}
	return e
}

func (e *Engine) WithCooldown(d time.Duration) *Engine {
	e.cooldown = d
	return e
}

func (e *Engine) WithTriggerFixWithoutMitigation(v bool) *Engine {
	e.triggerFixWithoutMitigation = v
	return e
}

func (e *Engine) WithFixTimeout(d time.Duration) *Engine {
	if d > 0 {
		e.fixTimeout = d
		if e.fixPipeline != nil {
			e.fixPipeline.runTimeout = d
		}
	}
	return e
}

// Close cancels any in-flight verification goroutines and waits for them to exit.
func (e *Engine) Close() error {
	e.stopOnce.Do(func() { close(e.stopCh) })
	if e.fixPipeline != nil {
		e.fixPipeline.StopDeferredRetries()
	}
	e.wg.Wait()
	return nil
}

func (e *Engine) HandleSignal(ctx context.Context, s core.Signal, logsText string, newPodsOnly bool) (*core.Incident, error) {
	det, err := e.detector.Evaluate(ctx, s)
	if err != nil || det == nil {
		return nil, err
	}

	rootID := det.EntityID
	if e.graph != nil {
		rootID = e.graph.RootOwner(det.EntityID)
	}

	// Deduplicate concurrent signals for the same root workload while an incident is active
	// or within the post-resolution cooldown window.
	e.mu.Lock()
	if existingID, ok := e.activeByRoot[rootID]; ok {
		e.mu.Unlock()
		existing, gErr := e.store.GetIncident(ctx, existingID)
		if gErr == nil {
			existing.Signals = append(existing.Signals, s)
			existing.UpdatedAt = time.Now().UTC()
			_ = e.store.SaveIncident(ctx, existing)
			return &existing, nil
		}
	} else {
		e.mu.Unlock()
		// activeByRoot is in memory only. After a restart, or after an incident was
		// escalated/left open in observe mode, the same ongoing failure must join the
		// incident that is still unresolved instead of opening a duplicate.
		if existing, ok := e.findUnresolvedIncident(ctx, rootID, det.EntityID); ok {
			existing.Signals = append(existing.Signals, s)
			existing.UpdatedAt = time.Now().UTC()
			_ = e.store.SaveIncident(ctx, existing)
			e.mu.Lock()
			e.activeByRoot[rootID] = existing.ID
			e.mu.Unlock()
			return &existing, nil
		}
		e.mu.Lock()
		if t, ok := e.resolvedAt[rootID]; ok && e.cooldown > 0 && time.Since(t) < e.cooldown {
			e.mu.Unlock()
			return nil, nil
		}
		e.mu.Unlock()
	}

	now := time.Now().UTC()
	ent, _ := e.graph.GetEntity(rootID)
	scope := ent.Scope
	if scope == "" {
		if orig, ok := e.graph.GetEntity(det.EntityID); ok {
			scope = orig.Scope
		}
	}
	if scope == "" {
		scope = s.Labels["namespace"]
	}

	inc := core.Incident{
		ID:        "inc-" + uuid.NewString()[:8],
		EntityID:  rootID,
		Scope:     scope,
		State:     core.IncidentInvestigating,
		Severity:  s.Severity,
		Title:     det.Summary,
		Signals:   []core.Signal{s},
		OpenedAt:  now,
		UpdatedAt: now,
	}
	e.mu.Lock()
	e.activeByRoot[rootID] = inc.ID
	e.mu.Unlock()

	if err := e.store.SaveIncident(ctx, inc); err != nil {
		e.clearActive(rootID, inc.ID)
		return nil, err
	}
	_, _ = e.ledger.Record(ctx, inc.ID, "detector", "incident_opened", det)

	if logsText == "" && e.logFetcher != nil {
		logsText = e.logFetcher.FetchLogs(ctx, rootID)
	}
	var buggyImg string
	if imgs, ok := ent.Attributes["images"].([]string); ok && len(imgs) > 0 {
		buggyImg = imgs[0]
	}
	e.mu.Lock()
	e.buggyCtx[inc.ID] = buggyContext{entity: ent, image: buggyImg, logs: logsText}
	e.mu.Unlock()

	invRes, err := e.investigator.Investigate(ctx, inc.ID, *det, logsText, newPodsOnly)
	if err != nil {
		var exhausted *llm.AllEndpointsExhaustedError
		if errors.As(err, &exhausted) && e.fixPipeline != nil && e.triggerFixWithoutMitigation {
			// Quota exhausted during investigation: preserve the incident and hand off to FixPipeline
			// so durable deferred quota retry schedules cleanly instead of silently dropping it.
			invRes = core.InvestigationResult{
				Summary:         det.Summary,
				RootCauseDefect: det.Summary,
				Confidence:      0,
				Evidence:        []string{det.Summary, err.Error()},
				CompletedAt:     time.Now().UTC(),
			}
		} else {
			inc.State = core.IncidentEscalated
			inc.UpdatedAt = time.Now().UTC()
			_ = e.store.SaveIncident(ctx, inc)
			e.clearActive(rootID, inc.ID)
			return &inc, err
		}
	}
	inc.Investigation = &invRes

	startVerify := false
	var verifyTarget core.EntityID

	if invRes.ProposedAction != nil {
		targetEnt, ok := e.graph.GetEntity(invRes.ProposedAction.TargetEntity)
		if !ok {
			targetEnt = core.Entity{ID: invRes.ProposedAction.TargetEntity, Scope: scope}
		}
		out, actErr := e.actor.Execute(ctx, *invRes.ProposedAction, targetEnt, inc.Severity, invRes.Confidence, invRes.FastPath, false)
		inc.PolicyVerdict = &core.PolicyVerdict{
			Decision: string(out.Verdict.Decision),
			Rule:     out.Verdict.Rule,
			Reason:   out.Verdict.Reason,
		}
		if actErr != nil {
			inc.State = core.IncidentEscalated
			e.clearActive(rootID, inc.ID)
		} else {
			switch out.Verdict.Decision {
			case policy.DecisionAllow:
				if out.Result != nil {
					inc.ActionResults = append(inc.ActionResults, *out.Result)
				}
				e.mu.Lock()
				e.outcomes[inc.ID] = out
				e.requests[inc.ID] = *invRes.ProposedAction
				e.mu.Unlock()
				inc.State = core.IncidentVerifyingShort
				_, _ = e.verifier.ScheduleLongWatch(ctx, inc.ID, targetEnt.ID, invRes.ProposedAction.ActionID)
				startVerify = e.snapshots != nil
				verifyTarget = targetEnt.ID
			case policy.DecisionRequireApproval:
				inc.State = core.IncidentAwaitingApprove
			case policy.DecisionObserve:
				inc.State = core.IncidentOpen
				e.clearActive(rootID, inc.ID)
			default:
				inc.State = core.IncidentEscalated
				e.clearActive(rootID, inc.ID)
			}
		}
	} else {
		inc.State = core.IncidentEscalated
		e.clearActive(rootID, inc.ID)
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

	if startVerify {
		e.startVerificationLoop(ctx, inc.ID, rootID, verifyTarget)
	} else if inc.State == core.IncidentVerifyingShort {
		e.clearActive(rootID, inc.ID)
	} else if e.fixPipeline != nil && e.triggerFixWithoutMitigation && inc.Investigation != nil {
		e.mu.Lock()
		e.activeByRoot[rootID] = inc.ID
		bc := e.buggyCtx[inc.ID]
		e.mu.Unlock()
		e.launchFixPipeline(ctx, inc, rootID, bc)
	} else {
		e.mu.Lock()
		e.resolvedAt[rootID] = time.Now().UTC()
		e.mu.Unlock()
	}
	return &inc, nil
}

func (e *Engine) startVerificationLoop(parentCtx context.Context, incidentID string, rootID, targetID core.EntityID) {
	e.wg.Add(1)
	go func() {
		defer e.wg.Done()
		defer e.clearActive(rootID, incidentID)

		horizon := e.verCfg.ShortHorizon
		if horizon <= 0 {
			horizon = 30 * time.Second
		}
		poll := e.verCfg.PollInterval
		if poll <= 0 {
			poll = 2 * time.Second
		}
		verCtx, cancel := context.WithTimeout(context.WithoutCancel(parentCtx), horizon)
		go func() {
			select {
			case <-e.stopCh:
				cancel()
			case <-verCtx.Done():
			}
		}()
		defer cancel()

		// Give Kubernetes a brief beat to start the rollback before first check.
		initialWait := min(poll, 2*time.Second)
		select {
		case <-verCtx.Done():
			return
		case <-time.After(initialWait):
		}

		var lastReport verify.Report
		ticker := time.NewTicker(poll)
		defer ticker.Stop()

		for {
			snap := e.snapshots.CollectSnapshot(verCtx, targetID)
			rep := e.verifier.VerifyShort(verCtx, incidentID, targetID, snap)
			lastReport = rep
			if rep.Passed {
				e.finishVerification(verCtx, incidentID, rootID, rep)
				return
			}
			select {
			case <-verCtx.Done():
				// Horizon elapsed without passing: record failed verification honestly.
				e.finishVerification(verCtx, incidentID, rootID, lastReport)
				return
			case <-ticker.C:
			}
		}
	}()
}

func (e *Engine) finishVerification(parentCtx context.Context, incidentID string, rootID core.EntityID, rep verify.Report) {
	saveCtx, cancel := context.WithTimeout(context.WithoutCancel(parentCtx), 5*time.Second)
	defer cancel()

	inc, err := e.store.GetIncident(saveCtx, incidentID)
	if err != nil {
		return
	}
	inc.Checks = rep.Checks
	inc.Verification = &core.VerificationSummary{
		Passed:       rep.Passed,
		Reason:       rep.Reason,
		MannWhitneyP: rep.MannWhitneyP,
		VerifiedAt:   rep.VerifiedAt,
	}
	if rep.Passed {
		inc.State = core.IncidentResolved
		e.mu.Lock()
		e.resolvedAt[rootID] = time.Now().UTC()
		e.mu.Unlock()
	} else {
		inc.State = core.IncidentEscalated
	}
	inc.UpdatedAt = time.Now().UTC()
	_ = e.store.SaveIncident(saveCtx, inc)
	_ = e.notifier.Notify(saveCtx, notify.Event{
		Title:      inc.Title,
		Severity:   inc.Severity,
		IncidentID: inc.ID,
		EntityID:   inc.EntityID,
		State:      inc.State,
		Summary:    rep.Reason,
	})

	if e.fixPipeline != nil && (rep.Passed || e.triggerFixWithoutMitigation) {
		e.mu.Lock()
		e.activeByRoot[rootID] = inc.ID
		bc := e.buggyCtx[incidentID]
		e.mu.Unlock()
		e.launchFixPipeline(parentCtx, inc, rootID, bc)
	}
}

func (e *Engine) launchFixPipeline(parentCtx context.Context, inc core.Incident, rootID core.EntityID, bc buggyContext) {
	e.wg.Add(1)
	go func(incCopy core.Incident, bCtx buggyContext) {
		defer e.wg.Done()
		defer func() {
			e.mu.Lock()
			e.resolvedAt[rootID] = time.Now().UTC()
			if e.activeByRoot[rootID] == incCopy.ID {
				delete(e.activeByRoot, rootID)
			}
			e.mu.Unlock()
		}()
		// The run timeout starts after a concurrency slot is acquired, so time spent
		// queued behind other fixes does not expire the incident before it starts.
		fpCtx, fpCancel := context.WithCancel(context.WithoutCancel(parentCtx))
		defer fpCancel()
		go func() {
			select {
			case <-e.stopCh:
				fpCancel()
			case <-fpCtx.Done():
			}
		}()
		e.fixPipeline.Run(fpCtx, incCopy, bCtx.entity, bCtx.image, bCtx.logs)
	}(inc, bc)
}

// findUnresolvedIncident returns the most recently updated unresolved incident for the
// same workload. The incident's entity is the workload root as the graph knew it when
// the incident was opened; right after a restart the owner chain may not be rebuilt yet,
// so the same pod can resolve to a different root (e.g. its ReplicaSet). The incident is
// therefore also matched when it already holds a signal from the same entity or from an
// entity under the same root.
func (e *Engine) findUnresolvedIncident(ctx context.Context, rootID, signalEntity core.EntityID) (core.Incident, bool) {
	list, err := e.store.ListIncidents(ctx, 500)
	if err != nil {
		return core.Incident{}, false
	}
	root := func(id core.EntityID) core.EntityID {
		if e.graph == nil {
			return id
		}
		return e.graph.RootOwner(id)
	}
	for _, inc := range list {
		if inc.State == core.IncidentResolved {
			continue
		}
		if inc.EntityID == rootID || root(inc.EntityID) == rootID {
			return inc, true
		}
		for _, prev := range inc.Signals {
			if prev.EntityID == signalEntity || root(prev.EntityID) == rootID {
				return inc, true
			}
		}
	}
	return core.Incident{}, false
}

func (e *Engine) clearActive(rootID core.EntityID, incidentID string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.activeByRoot[rootID] == incidentID {
		delete(e.activeByRoot, rootID)
	}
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
	inc.PolicyVerdict = &core.PolicyVerdict{
		Decision: string(out.Verdict.Decision),
		Rule:     out.Verdict.Rule,
		Reason:   out.Verdict.Reason,
	}
	if out.Verdict.Decision == policy.DecisionAllow && out.Result != nil {
		inc.ActionResults = append(inc.ActionResults, *out.Result)
		e.mu.Lock()
		e.outcomes[inc.ID] = out
		e.requests[inc.ID] = req
		e.mu.Unlock()
		inc.State = core.IncidentVerifyingShort
		_, _ = e.verifier.ScheduleLongWatch(ctx, inc.ID, targetEnt.ID, req.ActionID)
	} else {
		inc.State = core.IncidentEscalated
		e.clearActive(inc.EntityID, inc.ID)
	}
	inc.UpdatedAt = time.Now().UTC()
	_ = e.store.SaveIncident(ctx, inc)
	if inc.State == core.IncidentVerifyingShort && e.snapshots != nil {
		e.startVerificationLoop(ctx, inc.ID, inc.EntityID, targetEnt.ID)
	}
	return inc, nil
}

// UndoIncident reverses the last executed action on an incident and resumes any paused GitOps adapter.
func (e *Engine) UndoIncident(ctx context.Context, incidentID string) (core.Incident, error) {
	inc, err := e.store.GetIncident(ctx, incidentID)
	if err != nil {
		return core.Incident{}, err
	}
	e.mu.Lock()
	out, hasOut := e.outcomes[incidentID]
	req, hasReq := e.requests[incidentID]
	e.mu.Unlock()

	if !hasOut || !hasReq {
		if len(inc.ActionResults) == 0 || inc.Investigation == nil || inc.Investigation.ProposedAction == nil {
			return inc, fmt.Errorf("incident %s has no executed action to undo", incidentID)
		}
		last := inc.ActionResults[len(inc.ActionResults)-1]
		req = *inc.Investigation.ProposedAction
		out = actor.ExecutionOutcome{Result: &last}
	}

	undoRes, err := e.actor.Undo(ctx, req, out)
	if err != nil {
		return inc, err
	}
	inc.ActionResults = append(inc.ActionResults, undoRes)
	inc.State = core.IncidentOpen
	inc.UpdatedAt = time.Now().UTC()
	_ = e.store.SaveIncident(ctx, inc)
	_ = e.notifier.Notify(ctx, notify.Event{
		Title:      inc.Title,
		Severity:   inc.Severity,
		IncidentID: inc.ID,
		EntityID:   inc.EntityID,
		State:      inc.State,
		Summary:    "mitigation undone: " + undoRes.Summary,
	})
	return inc, nil
}
