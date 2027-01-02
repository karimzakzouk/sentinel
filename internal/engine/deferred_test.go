package engine_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/karimzakzouk/sentinel/internal/config"
	"github.com/karimzakzouk/sentinel/internal/engine"
	"github.com/karimzakzouk/sentinel/internal/fixagent"
	"github.com/karimzakzouk/sentinel/internal/graph"
	"github.com/karimzakzouk/sentinel/internal/judge"
	"github.com/karimzakzouk/sentinel/internal/ledger"
	"github.com/karimzakzouk/sentinel/internal/llm"
	"github.com/karimzakzouk/sentinel/internal/resolver"
	"github.com/karimzakzouk/sentinel/internal/store"
	"github.com/karimzakzouk/sentinel/pkg/core"
	"github.com/karimzakzouk/sentinel/plugins/sandbox"
)

type deferredClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *deferredClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}
func (c *deferredClock) Set(t time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = t
}

type deferredProvider struct {
	mu       sync.Mutex
	calls    int
	success  int
	limited  bool
	cooldown time.Duration
	clock    *deferredClock
}

func (p *deferredProvider) Chat(_ context.Context, req llm.ChatRequest) (llm.ChatResponse, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls++
	if p.limited {
		return llm.ChatResponse{}, &llm.AllEndpointsExhaustedError{
			NextRetryAt: p.clock.Now().Add(p.cooldown),
			Reasons:     []string{"daily quota exhausted"},
		}
	}
	p.success++
	sys := ""
	if len(req.Messages) > 0 {
		sys = req.Messages[0].Content
	}
	reply := "VERDICT: PASS\nREASON: guards nil pointer"
	switch {
	case strings.Contains(sys, "localizer"):
		reply = "HYPOTHESIS: Len dereferences nil pointer\nFILE: app.go SYMBOL: Len RATIONALE: missing nil check\n"
	case strings.Contains(sys, "reproduction test"):
		reply = "PATH: repro_test.go\n```go\npackage demo\nimport \"testing\"\nfunc TestNil(t *testing.T){ if Len(nil) != 0 { t.Fatal() } }\n```\n"
	case strings.Contains(sys, "repair engineer"):
		reply = "SUMMARY: guard nil\nFILE: app.go\n```go\npackage demo\nfunc Len(s *string) int {\n\tif s == nil {\n\t\treturn 0\n\t}\n\treturn len(*s)\n}\n```\n"
	}
	return llm.ChatResponse{Message: llm.Message{Role: llm.RoleAssistant, Content: reply}}, nil
}

func (p *deferredProvider) Calls() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.calls
}
func (p *deferredProvider) Recover() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.limited = false
}

type deferredFixture struct {
	t        *testing.T
	ctx      context.Context
	dsn      string
	repo     string
	st       store.Store
	fp       *engine.FixPipeline
	clock    *deferredClock
	not      *recordingNotifier
	provider *deferredProvider
	override llm.Provider
	inc      core.Incident
	ent      core.Entity
	current  core.Entity
	cfg      config.DeferredRetryConfig
}

func newDeferredFixture(t *testing.T) *deferredFixture {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	t.Cleanup(cancel)
	dsn := filepath.Join(t.TempDir(), "deferred.db")
	repo, sha, st := budgetFixture(t, ctx, dsn)
	now := time.Now().UTC().Truncate(time.Second)
	clock := &deferredClock{t: now}
	ent := core.Entity{
		ID: "k8s://prod/deployment/demo", Name: "demo", Scope: "prod",
		Annotations: map[string]string{"org.opencontainers.image.source": "file://" + repo, "org.opencontainers.image.revision": sha},
		Attributes:  map[string]any{"images": []string{"demo:v2"}},
	}
	f := &deferredFixture{
		t: t, ctx: ctx, dsn: dsn, repo: repo, st: st, clock: clock,
		not:      &recordingNotifier{},
		provider: &deferredProvider{limited: true, cooldown: time.Hour, clock: clock},
		ent:      ent,
		current:  core.Entity{ID: ent.ID, Attributes: map[string]any{"images": []string{"demo:v1"}}, Annotations: ent.Annotations},
		inc: core.Incident{
			ID: "inc-deferred", EntityID: ent.ID, Scope: "prod", State: core.IncidentResolved,
			Severity: core.SeverityCritical, Title: "panic", OpenedAt: now.Add(-time.Minute), UpdatedAt: now,
			Investigation: &core.InvestigationResult{TriggerChange: &core.Change{
				EntityID: ent.ID, Kind: "rollout",
				Before: map[string]any{"images": "demo:v1"}, After: map[string]any{"images": "demo:v2"},
			}},
		},
	}
	if err := st.SaveIncident(ctx, f.inc); err != nil {
		t.Fatal(err)
	}
	f.build()
	t.Cleanup(func() {
		f.fp.StopDeferredRetries()
		_ = f.st.Close()
	})
	return f
}

func (f *deferredFixture) build() {
	led := ledger.New(f.st)
	var prov llm.Provider = f.provider
	if f.override != nil {
		prov = f.override
	}
	res := resolver.New(nil)
	f.fp = engine.NewFixPipeline(res, fixagent.New(prov, led, 6), judge.New(sandbox.NewLocal(), led), nil, config.ForgeConfig{}, f.st, led, f.not, llm.NewBudgetTracker(100000, 100)).
		WithDeferredRetry(f.cfg).
		WithDeferredClock(f.clock.Now).
		WithEntityLookup(func(id core.EntityID) (core.Entity, bool) {
			return f.current, id == f.current.ID
		})
}

func (f *deferredFixture) run() {
	f.fp.Run(f.ctx, f.inc, f.ent, "demo:v2", "panic: runtime error: invalid memory address or nil pointer dereference")
}

func (f *deferredFixture) incident() core.Incident {
	f.t.Helper()
	inc, err := f.st.GetIncident(f.ctx, f.inc.ID)
	if err != nil {
		f.t.Fatal(err)
	}
	return inc
}

func (f *deferredFixture) jobs() []store.DeferredFix {
	f.t.Helper()
	jobs, err := f.st.(store.DeferredFixStore).ListDeferredFixes(f.ctx)
	if err != nil {
		f.t.Fatal(err)
	}
	return jobs
}

func (f *deferredFixture) assertFinal(prefix string) {
	f.t.Helper()
	inc := f.incident()
	if !strings.HasPrefix(inc.FixStatus, prefix) {
		f.t.Fatalf("fix status = %q, want prefix %q", inc.FixStatus, prefix)
	}
	if inc.FixNextRetryAt != nil || inc.FixDeferralExpiresAt != nil {
		f.t.Fatalf("final state retained retry schedule: %+v", inc)
	}
	if jobs := f.jobs(); len(jobs) != 0 {
		f.t.Fatalf("expected no pending deferred fixes, got %d", len(jobs))
	}
}

func TestDeferredFix_ScheduledAtEarliestCooldownEnd(t *testing.T) {
	f := newDeferredFixture(t)
	reset := f.clock.Now().Add(2 * time.Hour)
	var calls atomic.Int32
	daily := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.Header().Set("Retry-After", "18000")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer daily.Close()
	earlier := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusTooManyRequests)
		_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{
			"message":  "daily quota exceeded",
			"metadata": map[string]any{"headers": map[string]any{"X-RateLimit-Reset": fmt.Sprint(reset.UnixMilli())}},
		}})
	}))
	defer earlier.Close()
	f.override = llm.NewHTTPClient(config.LLMConfig{Endpoints: []config.LLMEndpointConfig{
		{Name: "daily", Protocol: "openai", BaseURL: daily.URL, Model: "m1"},
		{Name: "earlier", Protocol: "openai", BaseURL: earlier.URL, Model: "m2"},
	}}, nil).WithMaxInCallWait(0)
	f.build()

	f.run()
	jobs := f.jobs()
	if len(jobs) != 1 || !jobs[0].NextRetryAt.Equal(reset) {
		t.Fatalf("expected deferred fix at earliest reset %s, got %+v", reset, jobs)
	}
	inc := f.incident()
	want := "waiting for LLM quota until " + reset.Format(time.RFC3339)
	if inc.FixStatus != want || inc.FixNextRetryAt == nil || !inc.FixNextRetryAt.Equal(reset) {
		t.Fatalf("status=%q next=%v, want %q", inc.FixStatus, inc.FixNextRetryAt, want)
	}
	if inc.FixDeferralExpiresAt == nil || !inc.FixDeferralExpiresAt.Equal(f.clock.Now().Add(24*time.Hour)) {
		t.Fatalf("unexpected default expiry: %v", inc.FixDeferralExpiresAt)
	}
	before := calls.Load()
	f.clock.Set(reset.Add(-time.Second))
	f.fp.ProcessDeferredFixes(f.ctx)
	if calls.Load() != before {
		t.Fatal("deferred fix retried before cooldown ended")
	}
	// At the recorded cooldown end the scheduler starts a retry. Swap in a provider that
	// models quota returning, using the persisted job.
	f.override = nil
	f.provider.Recover()
	f.build()
	f.clock.Set(reset)
	f.fp.ProcessDeferredFixes(f.ctx)
	if f.provider.Calls() == 0 {
		t.Fatal("deferred fix did not retry at cooldown end")
	}
	f.assertFinal("fix approved:")
}

func TestDeferredFix_RetriesBeyondTwoAndNotifiesOnce(t *testing.T) {
	f := newDeferredFixture(t)
	f.run()
	first := f.jobs()[0]
	for i := 1; i <= 5; i++ {
		job := f.jobs()
		if len(job) != 1 {
			t.Fatalf("retry %d: expected pending job", i)
		}
		f.clock.Set(job[0].NextRetryAt)
		f.fp.ProcessDeferredFixes(f.ctx)
	}
	jobs := f.jobs()
	if len(jobs) != 1 || jobs[0].Retries != 5 {
		t.Fatalf("expected fix to keep retrying while quota is unavailable, got %+v", jobs)
	}
	if !jobs[0].FirstDeferredAt.Equal(first.FirstDeferredAt) {
		t.Fatal("repeated deferral reset the maximum age")
	}
	if evs := f.not.Events(); len(evs) != 1 {
		t.Fatalf("expected one waiting notification, got %d: %+v", len(evs), evs)
	}
	f.provider.Recover()
	f.clock.Set(jobs[0].NextRetryAt)
	f.fp.ProcessDeferredFixes(f.ctx)
	f.assertFinal("fix approved:")
	if evs := f.not.Events(); len(evs) != 1 {
		t.Fatalf("unexpected additional notifications: %+v", evs)
	}
}

func TestDeferredFix_SurvivesRestart(t *testing.T) {
	f := newDeferredFixture(t)
	f.fp.StartDeferredRetries(f.ctx)
	f.run()
	jobs := f.jobs()
	if len(jobs) != 1 {
		t.Fatalf("expected persisted job, got %d", len(jobs))
	}
	f.fp.StopDeferredRetries()
	if err := f.st.Close(); err != nil {
		t.Fatal(err)
	}

	st, err := store.Open(f.ctx, config.StorageConfig{Driver: "sqlite", DSN: f.dsn})
	if err != nil {
		t.Fatal(err)
	}
	f.st = st
	f.cfg.PollInterval = 10 * time.Millisecond
	f.build()
	restored := f.jobs()
	if len(restored) != 1 || !restored[0].NextRetryAt.Equal(jobs[0].NextRetryAt) {
		t.Fatalf("deferred job not restored: %+v", restored)
	}

	f.provider.Recover()
	f.clock.Set(jobs[0].NextRetryAt)
	f.fp.StartDeferredRetries(f.ctx)
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		if strings.HasPrefix(f.incident().FixStatus, "fix approved:") && len(f.jobs()) == 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	f.fp.StopDeferredRetries()
	f.assertFinal("fix approved:")
	if f.provider.Calls() < 2 {
		t.Fatal("restarted scheduler did not run the fix")
	}
	if evs := f.not.Events(); len(evs) != 1 {
		t.Fatalf("restart caused duplicate notifications: %+v", evs)
	}
}

func TestDeferredFix_CanceledWhenSuperseded(t *testing.T) {
	for _, mode := range []string{"recorded change", "current deployment"} {
		t.Run(mode, func(t *testing.T) {
			f := newDeferredFixture(t)
			f.run()
			before := f.provider.Calls()

			// A delayed observation of Sentinel's own rollback must not cancel the fix.
			if err := f.st.RecordChange(f.ctx, core.Change{
				ID: "rollback", EntityID: f.ent.ID, Kind: "rollout",
				Before: map[string]any{"images": "demo:v2"}, After: map[string]any{"images": "demo:v1"},
				OccurredAt: f.clock.Now().Add(time.Second),
			}); err != nil {
				t.Fatal(err)
			}
			f.fp.ProcessDeferredFixes(f.ctx)
			if len(f.jobs()) != 1 {
				t.Fatalf("rollback canceled the fix: %s", f.incident().FixStatus)
			}

			if mode == "recorded change" {
				if err := f.st.RecordChange(f.ctx, core.Change{
					ID: "new-deploy", EntityID: f.ent.ID, Kind: "rollout", Summary: "demo:v1 -> demo:v3",
					Before: map[string]any{"images": "demo:v1"}, After: map[string]any{"images": "demo:v3"},
					OccurredAt: f.clock.Now().Add(2 * time.Second),
				}); err != nil {
					t.Fatal(err)
				}
			} else {
				f.current.Attributes = map[string]any{"images": []string{"demo:v3"}}
			}
			// Cancellation happens on the next poll, without waiting for the cooldown to end.
			f.fp.ProcessDeferredFixes(f.ctx)
			f.assertFinal("fix canceled: a newer deploy superseded commit")
			f.clock.Set(f.clock.Now().Add(2 * time.Hour))
			f.fp.ProcessDeferredFixes(f.ctx)
			if f.provider.Calls() != before {
				t.Fatal("superseded fix called the LLM again")
			}
		})
	}
}

func TestDeferredFix_CanceledWhenResolvedWithoutCodeFix(t *testing.T) {
	f := newDeferredFixture(t)
	f.run()
	// The fixture incident is already resolved by rollback and still needs a code fix.
	f.fp.ProcessDeferredFixes(f.ctx)
	if len(f.jobs()) != 1 {
		t.Fatal("normal rollback resolution canceled the code fix")
	}
	eng := engine.New(f.st, ledger.New(f.st), graph.New(f.st), nil, nil, nil, nil, f.not).WithFixPipeline(f.fp)
	defer func() { _ = eng.Close() }()
	inc, err := eng.ResolveWithoutCodeFix(f.ctx, f.inc.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !inc.FixNotRequired {
		t.Fatalf("incident not marked as requiring no code fix: %+v", inc)
	}
	f.assertFinal("fix canceled: incident resolved without needing a code fix")
	before := f.provider.Calls()
	f.clock.Set(f.clock.Now().Add(2 * time.Hour))
	f.fp.ProcessDeferredFixes(f.ctx)
	if f.provider.Calls() != before {
		t.Fatal("canceled fix called the LLM again")
	}
}

func TestDeferredFix_ExpiresAfterMaxAge(t *testing.T) {
	for _, maxAge := range []time.Duration{0, 3 * time.Hour} {
		t.Run(maxAge.String(), func(t *testing.T) {
			f := newDeferredFixture(t)
			f.cfg.MaxAge = maxAge
			f.build()
			f.run()
			want := maxAge
			if want == 0 {
				want = 24 * time.Hour
			}
			start := f.clock.Now()

			f.clock.Set(start.Add(want - time.Second))
			// Keep the next retry just beyond the deadline to verify expiry independently of retries.
			jobs := f.jobs()
			jobs[0].NextRetryAt = start.Add(want + time.Hour)
			if err := f.st.(store.DeferredFixStore).SaveDeferredFix(f.ctx, jobs[0]); err != nil {
				t.Fatal(err)
			}
			f.fp.ProcessDeferredFixes(f.ctx)
			if len(f.jobs()) != 1 {
				t.Fatalf("fix expired before max age: %s", f.incident().FixStatus)
			}
			before := f.provider.Calls()
			f.clock.Set(start.Add(want))
			f.fp.ProcessDeferredFixes(f.ctx)
			f.assertFinal("fix abandoned: LLM quota did not return within max deferral age " + want.String())
			if f.provider.Calls() != before {
				t.Fatal("expired fix called the LLM again")
			}
			entries, err := f.st.ListLedger(f.ctx, f.inc.ID, 50)
			if err != nil {
				t.Fatal(err)
			}
			found := false
			for _, e := range entries {
				if e.Kind == "fix_deferred_expired" {
					found = true
				}
			}
			if !found {
				t.Fatal("expiration was not recorded in the ledger")
			}
		})
	}
}
