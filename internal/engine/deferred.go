package engine

import (
	"context"
	"errors"
	"fmt"
	"log"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/karimzakzouk/sentinel/internal/config"
	"github.com/karimzakzouk/sentinel/internal/llm"
	"github.com/karimzakzouk/sentinel/internal/notify"
	"github.com/karimzakzouk/sentinel/internal/resolver"
	"github.com/karimzakzouk/sentinel/internal/store"
	"github.com/karimzakzouk/sentinel/pkg/core"
)

type deferredRuntime struct {
	mu      sync.Mutex
	cfg     config.DeferredRetryConfig
	nowFn   func() time.Time
	lookup  func(core.EntityID) (core.Entity, bool)
	active  map[string]*fixExecution
	wake    chan struct{}
	cancel  context.CancelFunc
	loopCtx context.Context
	done    chan struct{}
	workers sync.WaitGroup
	stopped bool
}

type fixExecution struct {
	job      store.DeferredFix
	resumed  bool
	deferred bool
	terminal bool
	detail   string
	budget   *llm.BudgetTracker
	cancel   context.CancelCauseFunc
	saveMu   sync.Mutex
}

type deferredStop struct {
	kind   string
	status string
}

func (s *deferredStop) Error() string { return s.status }

func newDeferredRuntime() *deferredRuntime {
	return &deferredRuntime{
		cfg:    config.DeferredRetryConfig{}.WithDefaults(),
		nowFn:  time.Now,
		active: make(map[string]*fixExecution),
		wake:   make(chan struct{}, 1),
	}
}

// WithDeferredRetry configures durable retries for rate-limited fixes. Call before starting the pipeline.
func (fp *FixPipeline) WithDeferredRetry(c config.DeferredRetryConfig) *FixPipeline {
	fp.ds.cfg = c.WithDefaults()
	return fp
}

// WithDeferredClock overrides the clock used to schedule deferred fixes.
func (fp *FixPipeline) WithDeferredClock(now func() time.Time) *FixPipeline {
	fp.ds.nowFn = now
	return fp
}

// WithEntityLookup attaches the current workload state used to detect newer deployments.
func (fp *FixPipeline) WithEntityLookup(f func(core.EntityID) (core.Entity, bool)) *FixPipeline {
	fp.ds.lookup = f
	return fp
}

func (fp *FixPipeline) now() time.Time { return fp.ds.nowFn().UTC() }

func (fp *FixPipeline) wakeDeferred() {
	select {
	case fp.ds.wake <- struct{}{}:
	default:
	}
}

func waitingStatus(t time.Time) string {
	return "waiting for LLM quota until " + t.UTC().Format(time.RFC3339)
}

func imageString(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case []string:
		return strings.Join(x, ",")
	case []any:
		parts := make([]string, len(x))
		for i, p := range x {
			parts[i] = fmt.Sprint(p)
		}
		return strings.Join(parts, ",")
	default:
		return fmt.Sprint(x)
	}
}

func deploymentOf(e core.Entity) store.Deployment {
	d := store.Deployment{Images: imageString(e.Attributes["images"])}
	for _, k := range []string{"org.opencontainers.image.revision", "slsa.dev/provenance-commit", "cosign.sigstore.dev/commit", "sentinel.io/gitops-revision"} {
		if v := e.Annotations[k]; v != "" {
			d.Revision = v
			break
		}
	}
	return d
}

func fixEntityIDs(d store.DeferredFix) []core.EntityID {
	var ids []core.EntityID
	for _, id := range []core.EntityID{d.Entity.ID, d.Incident.EntityID} {
		if id != "" && !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	return ids
}

func (fp *FixPipeline) captureBaseline(d *store.DeferredFix) {
	if fp.ds.lookup == nil {
		return
	}
	if d.Baselines == nil {
		d.Baselines = make(map[core.EntityID]store.Deployment)
	}
	for _, id := range fixEntityIDs(*d) {
		if _, ok := d.Baselines[id]; ok {
			continue
		}
		if e, ok := fp.ds.lookup(id); ok {
			d.Baselines[id] = deploymentOf(e)
		}
	}
}

// previousImages finds the images that preceded the buggy deployment, so Sentinel's own
// rollback (including one observed late) is not mistaken for a newer deployment.
func (fp *FixPipeline) previousImages(ctx context.Context, d store.DeferredFix) string {
	if inv := d.Incident.Investigation; inv != nil && inv.TriggerChange != nil {
		if prev := imageString(inv.TriggerChange.Before["images"]); prev != "" {
			return prev
		}
	}
	buggy := imageString(d.Entity.Attributes["images"])
	since := d.StartedAt.Add(-24 * time.Hour)
	for _, id := range fixEntityIDs(d) {
		changes, err := fp.store.ListChanges(ctx, id, since, 10000)
		if err != nil {
			continue
		}
		for _, c := range changes {
			before, after := imageString(c.Before["images"]), imageString(c.After["images"])
			if before == "" || before == after {
				continue
			}
			if (buggy != "" && after == buggy) || (d.BuggyImage != "" && slices.Contains(strings.Split(after, ","), d.BuggyImage)) {
				return before
			}
		}
	}
	return ""
}

func (fp *FixPipeline) expiry(d store.DeferredFix) time.Time {
	return d.FirstDeferredAt.Add(fp.ds.cfg.MaxAge)
}

// deferredStopReason reports whether a deferred fix must stop. A transient store error is
// returned separately so the scheduler leaves the durable job untouched until the next poll.
func (fp *FixPipeline) deferredStopReason(ctx context.Context, d store.DeferredFix) (*deferredStop, error) {
	cancel := func(reason string) (*deferredStop, error) {
		return &deferredStop{kind: "fix_deferred_canceled", status: "fix canceled: " + reason}, nil
	}
	latest, err := fp.store.GetIncident(ctx, d.IncidentID)
	if errors.Is(err, store.ErrNotFound) {
		return cancel("incident no longer exists")
	}
	if err != nil {
		return nil, err
	}
	if latest.FixNotRequired {
		return cancel("incident resolved without needing a code fix")
	}
	switch strings.ToLower(string(latest.State)) {
	case "closed", "canceled", "cancelled":
		return cancel("incident is " + string(latest.State))
	}
	if latest.PRURL != "" {
		return cancel("a fix pull request already exists: " + latest.PRURL)
	}

	isRollback := func(before, after string) bool {
		if after == "" || before == after {
			return false
		}
		if d.PreviousImages != "" {
			return after == d.PreviousImages
		}
		return false
	}

	for _, id := range fixEntityIDs(d) {
		changes, err := fp.store.ListChanges(ctx, id, d.StartedAt, 10000)
		if err != nil {
			return nil, err
		}
		for _, c := range changes {
			if c.OccurredAt.Before(d.StartedAt) || !slices.Contains(fp.ds.cfg.SupersedingChangeKinds, c.Kind) {
				continue
			}
			before, after := imageString(c.Before["images"]), imageString(c.After["images"])
			if isRollback(before, after) {
				continue
			}
			if c.Before != nil && reflect.DeepEqual(c.Before, c.After) && c.Revision == "" {
				continue
			}
			detail := c.Summary
			if detail == "" {
				detail = c.Kind
			}
			return cancel(fmt.Sprintf("a newer deploy superseded commit %s (%s)", d.CommitSHA, detail))
		}

		if fp.ds.lookup != nil {
			curEnt, ok := fp.ds.lookup(id)
			if !ok {
				continue
			}
			cur := deploymentOf(curEnt)
			base, known := d.Baselines[id]
			if !known {
				base = deploymentOf(d.Entity)
			}
			if cur.Images != "" && base.Images != "" && cur.Images != base.Images {
				if isRollback(base.Images, cur.Images) {
					continue
				}
				return cancel(fmt.Sprintf("a newer deploy superseded commit %s (images %s -> %s)", d.CommitSHA, base.Images, cur.Images))
			}
			if cur.Revision != "" && base.Revision != "" && cur.Revision != base.Revision {
				return cancel(fmt.Sprintf("a newer deploy superseded commit %s (revision %s -> %s)", d.CommitSHA, base.Revision, cur.Revision))
			}
		}
	}

	if !d.FirstDeferredAt.IsZero() {
		expires := fp.expiry(d)
		if !fp.now().Before(expires) {
			return &deferredStop{
				kind: "fix_deferred_expired",
				status: fmt.Sprintf("fix abandoned: LLM quota did not return within max deferral age %s (expired at %s, %d retries)",
					fp.ds.cfg.MaxAge, expires.UTC().Format(time.RFC3339), d.Retries),
			}, nil
		}
	}
	return nil, nil
}

func (fp *FixPipeline) setFixState(ctx context.Context, id, status string, next *time.Time, expires *time.Time) {
	if fp.store == nil {
		return
	}
	latest, err := fp.store.GetIncident(ctx, id)
	if err != nil {
		return
	}
	latest.FixStatus = status
	latest.FixNextRetryAt = next
	latest.FixDeferralExpiresAt = expires
	latest.UpdatedAt = time.Now().UTC()
	if err := fp.store.SaveIncident(ctx, latest); err != nil {
		log.Printf("fix-pipeline[%s]: save fix state: %v", id, err)
	}
}

func (fp *FixPipeline) recordStop(ctx context.Context, d store.DeferredFix, stop *deferredStop) {
	ctx = context.WithoutCancel(ctx)
	ds, ok := fp.store.(store.DeferredFixStore)
	if ok {
		if err := ds.DeleteDeferredFix(ctx, d.IncidentID); err != nil {
			log.Printf("fix-pipeline[%s]: delete deferred fix: %v", d.IncidentID, err)
		}
	}
	fp.setFixState(ctx, d.IncidentID, stop.status, nil, nil)
	if fp.ledger != nil {
		_, _ = fp.ledger.Record(ctx, d.IncidentID, "fix_pipeline", stop.kind, map[string]any{
			"status": stop.status, "commit": d.CommitSHA, "retries": d.Retries,
		})
	}
	log.Printf("fix-pipeline[%s]: %s", d.IncidentID, stop.status)
}

func (x *fixExecution) captureBudget() {
	if x.budget != nil {
		x.job.UsedTokens, x.job.UsedUSD = x.budget.Totals()
	}
}

// persistRunningBudget keeps the per-incident spend durable even if the process crashes mid-retry.
func (fp *FixPipeline) persistRunningBudget(ctx context.Context, x *fixExecution) {
	x.saveMu.Lock()
	defer x.saveMu.Unlock()
	x.captureBudget()
	if x.resumed {
		if ds, ok := fp.store.(store.DeferredFixStore); ok {
			if err := ds.SaveDeferredFix(context.WithoutCancel(ctx), x.job); err != nil {
				log.Printf("fix-pipeline[%s]: persist deferred budget: %v", x.job.IncidentID, err)
			}
		}
	}
}

func (fp *FixPipeline) deferFix(ctx context.Context, x *fixExecution, exhausted *llm.AllEndpointsExhaustedError) {
	saveCtx := context.WithoutCancel(ctx)
	now := fp.now()
	d := &x.job
	if d.FirstDeferredAt.IsZero() {
		d.FirstDeferredAt = now
	}
	fp.captureBaseline(d)
	x.captureBudget()

	if stop, err := fp.deferredStopReason(saveCtx, *d); err == nil && stop != nil {
		fp.recordStop(saveCtx, *d, stop)
		x.terminal = true
		return
	}

	next := exhausted.NextRetryAt.UTC()
	if !next.After(now) {
		next = now.Add(fp.ds.cfg.FallbackDelay)
	}
	d.NextRetryAt = next
	d.ExpiresAt = fp.expiry(*d)
	first := !d.Notified
	d.Notified = true

	ds, ok := fp.store.(store.DeferredFixStore)
	var err error
	if !ok {
		err = errors.New("store does not support persisted deferred fixes")
	} else {
		err = ds.SaveDeferredFix(saveCtx, *d)
	}
	if err != nil {
		fp.recordStop(saveCtx, *d, &deferredStop{
			kind:   "fix_deferred_failed",
			status: fmt.Sprintf("fix failed: could not persist deferred retry: %v", err),
		})
		x.terminal = true
		return
	}
	x.deferred = true
	status := waitingStatus(next)
	expires := d.ExpiresAt
	fp.setFixState(saveCtx, d.IncidentID, status, &next, &expires)
	if fp.ledger != nil {
		_, _ = fp.ledger.Record(saveCtx, d.IncidentID, "fix_pipeline", "fix_skipped_rate_limited", map[string]any{
			"status": status, "next_retry_at": next, "expires_at": expires,
			"reasons": exhausted.Reasons, "deferred_pass": d.Retries,
		})
	}
	if first && fp.notifier != nil {
		inc := d.Incident
		if err := fp.notifier.Notify(saveCtx, notify.Event{
			Title:      "Waiting for LLM quota",
			Severity:   inc.Severity,
			IncidentID: inc.ID,
			EntityID:   inc.EntityID,
			State:      inc.State,
			Summary:    status,
		}); err != nil {
			log.Printf("fix-pipeline[%s]: notify deferred fix: %v", d.IncidentID, err)
		}
	}
	log.Printf("fix-pipeline[%s]: %s", d.IncidentID, status)
}

func deferredSource(d store.DeferredFix) resolver.ResolvedSource {
	return resolver.ResolvedSource{RepoURL: d.RepoURL, Commit: d.CommitSHA, BaseBranch: d.BaseBranch}
}

// checkDeferredBeforePublishing prevents an obsolete deferred fix from pushing a branch or opening a PR.
func (fp *FixPipeline) checkDeferredBeforePublishing(ctx context.Context, x *fixExecution) bool {
	if !x.resumed {
		if fp.store != nil {
			if inc, err := fp.store.GetIncident(context.WithoutCancel(ctx), x.job.IncidentID); err == nil && inc.FixNotRequired {
				fp.recordStop(ctx, x.job, &deferredStop{kind: "fix_deferred_canceled", status: "fix canceled: incident resolved without needing a code fix"})
				x.terminal = true
				return false
			}
		}
		return true
	}
	stop, err := fp.deferredStopReason(context.WithoutCancel(ctx), x.job)
	if err != nil {
		x.detail = fmt.Sprintf("could not verify incident relevance: %v", err)
		return false
	}
	if stop != nil {
		fp.recordStop(ctx, x.job, stop)
		x.terminal = true
		return false
	}
	return true
}

func (fp *FixPipeline) finishResumed(parent, attempt context.Context, x *fixExecution) {
	if x.deferred || x.terminal {
		return
	}
	ctx := context.WithoutCancel(parent)
	ds, ok := fp.store.(store.DeferredFixStore)
	if !ok {
		return
	}
	inc, getErr := fp.store.GetIncident(ctx, x.job.IncidentID)
	if getErr == nil && inc.PRURL != "" {
		_ = ds.DeleteDeferredFix(ctx, x.job.IncidentID)
		fp.setFixState(ctx, inc.ID, inc.FixStatus, nil, nil)
		return
	}

	if stop, err := fp.deferredStopReason(ctx, x.job); err == nil && stop != nil {
		fp.recordStop(ctx, x.job, stop)
		return
	}
	var cause *deferredStop
	if errors.As(context.Cause(attempt), &cause) {
		fp.recordStop(ctx, x.job, cause)
		return
	}

	if parent.Err() != nil {
		// Shutdown: retain the durable job so the next process resumes it.
		fp.persistRunningBudget(ctx, x)
		return
	}

	if err := ds.DeleteDeferredFix(ctx, x.job.IncidentID); err != nil {
		log.Printf("fix-pipeline[%s]: delete deferred fix: %v", x.job.IncidentID, err)
	}
	status := "fix failed: deferred retry ended without opening a pull request"
	if fp.forge == nil && x.detail == "approved without forge" {
		status = "fix approved: no forge configured to open a pull request"
	} else if x.detail != "" {
		status = "fix failed: " + x.detail
	}
	if getErr == nil && strings.HasPrefix(inc.FixStatus, "fix skipped: LLM budget exceeded") {
		status = inc.FixStatus
	} else if errors.Is(attempt.Err(), context.DeadlineExceeded) {
		status = fmt.Sprintf("fix failed: deferred retry timed out after %s", fp.ds.cfg.RetryTimeout)
	}
	fp.setFixState(ctx, x.job.IncidentID, status, nil, nil)
	if fp.ledger != nil {
		_, _ = fp.ledger.Record(ctx, x.job.IncidentID, "fix_pipeline", "fix_deferred_finished", map[string]any{"status": status, "retries": x.job.Retries})
	}
}

// ProcessDeferredFixes cancels irrelevant or expired jobs and synchronously executes every due retry.
func (fp *FixPipeline) ProcessDeferredFixes(ctx context.Context) {
	fp.processDeferred(ctx, false)
}

func (fp *FixPipeline) processDeferred(ctx context.Context, async bool) {
	if fp == nil || fp.store == nil {
		return
	}
	ds, ok := fp.store.(store.DeferredFixStore)
	if !ok {
		return
	}
	fp.ds.mu.Lock()
	jobs, err := ds.ListDeferredFixes(ctx)
	if err != nil {
		fp.ds.mu.Unlock()
		if ctx.Err() == nil {
			log.Printf("fix-pipeline: list deferred fixes: %v", err)
		}
		return
	}
	slices.SortFunc(jobs, func(a, b store.DeferredFix) int { return a.NextRetryAt.Compare(b.NextRetryAt) })
	type task struct {
		ctx     context.Context
		x       *fixExecution
		cleanup func()
	}
	var tasks []task
	for _, d := range jobs {
		if active, running := fp.ds.active[d.IncidentID]; running {
			if active.resumed && active.cancel != nil {
				if stop, err := fp.deferredStopReason(ctx, d); err == nil && stop != nil {
					active.cancel(stop)
				}
			}
			continue
		}
		stop, err := fp.deferredStopReason(ctx, d)
		if err != nil {
			if ctx.Err() == nil {
				log.Printf("fix-pipeline[%s]: check deferred fix: %v", d.IncidentID, err)
			}
			continue
		}
		if stop != nil {
			fp.recordStop(ctx, d, stop)
			continue
		}
		now := fp.now()
		if now.Before(d.NextRetryAt) || ctx.Err() != nil {
			continue
		}
		d.Retries++
		if err := ds.SaveDeferredFix(ctx, d); err != nil {
			log.Printf("fix-pipeline[%s]: persist retry: %v", d.IncidentID, err)
			continue
		}
		base, cancelCause := context.WithCancelCause(ctx)
		timeout := min(fp.ds.cfg.RetryTimeout, fp.expiry(d).Sub(now))
		attempt, cancelTimeout := context.WithTimeout(base, timeout)
		x := &fixExecution{job: d, resumed: true, cancel: cancelCause}
		fp.ds.active[d.IncidentID] = x
		expires := fp.expiry(d)
		fp.setFixState(ctx, d.IncidentID, "retrying fix after waiting for LLM quota", nil, &expires)
		tasks = append(tasks, task{ctx: attempt, x: x, cleanup: func() {
			cancelTimeout()
			cancelCause(nil)
		}})
	}
	fp.ds.mu.Unlock()

	run := func(t task) {
		defer t.cleanup()
		defer func() {
			fp.ds.mu.Lock()
			delete(fp.ds.active, t.x.job.IncidentID)
			fp.ds.mu.Unlock()
			fp.wakeDeferred()
		}()
		fp.execute(t.ctx, t.x, deferredSource(t.x.job))
		fp.finishResumed(ctx, t.ctx, t.x)
	}
	if !async {
		for _, t := range tasks {
			run(t)
		}
		return
	}
	fp.ds.mu.Lock()
	stopped := fp.ds.stopped
	fp.ds.mu.Unlock()
	for _, t := range tasks {
		if stopped || ctx.Err() != nil {
			// The job is already durable; leave it for the next process.
			t.cleanup()
			fp.ds.mu.Lock()
			delete(fp.ds.active, t.x.job.IncidentID)
			fp.ds.mu.Unlock()
			continue
		}
		fp.ds.workers.Add(1)
		go func() {
			defer fp.ds.workers.Done()
			run(t)
		}()
	}
}

// RefreshDeferredFix immediately applies cancellation checks to pending work without waiting.
func (fp *FixPipeline) cancelIrrelevant(ctx context.Context, id string) {
	ds, ok := fp.store.(store.DeferredFixStore)
	if !ok {
		return
	}
	fp.ds.mu.Lock()
	defer fp.ds.mu.Unlock()
	if active, running := fp.ds.active[id]; running {
		if active.cancel != nil {
			active.cancel(&deferredStop{kind: "fix_deferred_canceled", status: "fix canceled: incident resolved without needing a code fix"})
		}
		return
	}
	jobs, err := ds.ListDeferredFixes(ctx)
	if err != nil {
		return
	}
	for _, d := range jobs {
		if d.IncidentID != id {
			continue
		}
		if stop, err := fp.deferredStopReason(ctx, d); err == nil && stop != nil {
			fp.recordStop(ctx, d, stop)
		}
	}
}

// StartDeferredRetries starts the background scheduler and resumes jobs persisted before a restart.
func (fp *FixPipeline) StartDeferredRetries(ctx context.Context) {
	if fp == nil {
		return
	}
	fp.ds.mu.Lock()
	defer fp.ds.mu.Unlock()
	if fp.ds.cancel != nil {
		return
	}
	loopCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	fp.ds.cancel = cancel
	fp.ds.loopCtx = loopCtx
	fp.ds.done = make(chan struct{})
	fp.ds.stopped = false
	go func() {
		defer close(fp.ds.done)
		for {
			fp.processDeferred(loopCtx, true)
			timer := time.NewTimer(fp.nextDeferredWake(loopCtx))
			select {
			case <-loopCtx.Done():
				timer.Stop()
				return
			case <-fp.ds.wake:
				timer.Stop()
			case <-timer.C:
			}
		}
	}()
}

func (fp *FixPipeline) nextDeferredWake(ctx context.Context) time.Duration {
	wait := fp.ds.cfg.PollInterval
	ds, ok := fp.store.(store.DeferredFixStore)
	if !ok {
		return wait
	}
	fp.ds.mu.Lock()
	defer fp.ds.mu.Unlock()
	jobs, err := ds.ListDeferredFixes(ctx)
	if err != nil {
		return wait
	}
	now := fp.now()
	for _, d := range jobs {
		if _, active := fp.ds.active[d.IncidentID]; active {
			continue
		}
		for _, t := range []time.Time{d.NextRetryAt, fp.expiry(d)} {
			until := t.Sub(now)
			if until <= 0 {
				// A due job that could not run (e.g. a store error) is retried on the next poll.
				continue
			}
			if until < wait {
				wait = until
			}
		}
	}
	return wait
}

// StopDeferredRetries stops scheduling and interrupts running retries; interrupted jobs remain persisted.
func (fp *FixPipeline) StopDeferredRetries() {
	if fp == nil || fp.ds == nil {
		return
	}
	fp.ds.mu.Lock()
	if fp.ds.cancel == nil {
		fp.ds.mu.Unlock()
		return
	}
	done := fp.ds.done
	fp.ds.stopped = true
	fp.ds.cancel()
	fp.ds.mu.Unlock()
	<-done
	fp.ds.workers.Wait()
	fp.ds.mu.Lock()
	fp.ds.cancel = nil
	fp.ds.mu.Unlock()
}

// ResolveIncidentWithoutCodeFix closes an incident whose code fix is unnecessary and cancels its pending fix.
func ResolveIncidentWithoutCodeFix(ctx context.Context, st store.Store, id string) (core.Incident, error) {
	inc, err := st.GetIncident(ctx, id)
	if err != nil {
		return core.Incident{}, err
	}
	if inc.PRURL != "" {
		return inc, fmt.Errorf("incident %s already has a fix pull request: %s", id, inc.PRURL)
	}
	inc.FixNotRequired = true
	inc.State = core.IncidentResolved
	inc.UpdatedAt = time.Now().UTC()
	if err := st.SaveIncident(ctx, inc); err != nil {
		return core.Incident{}, err
	}
	return inc, nil
}

// ResolveWithoutCodeFix marks an incident resolved without a code fix and immediately cancels pending or running fixes.
func (e *Engine) ResolveWithoutCodeFix(ctx context.Context, id string) (core.Incident, error) {
	inc, err := ResolveIncidentWithoutCodeFix(ctx, e.store, id)
	if err != nil {
		return inc, err
	}
	if e.fixPipeline != nil {
		e.fixPipeline.cancelIrrelevant(ctx, id)
	}
	if e.ledger != nil {
		_, _ = e.ledger.Record(ctx, id, "operator", "incident_resolved_without_code_fix", map[string]any{"fix_not_required": true})
	}
	return e.store.GetIncident(ctx, id)
}
