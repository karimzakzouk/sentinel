package engine_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/karimzakzouk/sentinel/internal/config"
	"github.com/karimzakzouk/sentinel/internal/engine"
	"github.com/karimzakzouk/sentinel/internal/fixagent"
	"github.com/karimzakzouk/sentinel/internal/judge"
	"github.com/karimzakzouk/sentinel/internal/ledger"
	"github.com/karimzakzouk/sentinel/internal/llm"
	"github.com/karimzakzouk/sentinel/internal/notify"
	"github.com/karimzakzouk/sentinel/internal/resolver"
	"github.com/karimzakzouk/sentinel/internal/store"
	"github.com/karimzakzouk/sentinel/pkg/core"
	"github.com/karimzakzouk/sentinel/plugins/sandbox"
)

type recordingNotifier struct {
	mu     sync.Mutex
	events []notify.Event
}

func (r *recordingNotifier) Notify(_ context.Context, ev notify.Event) error {
	r.mu.Lock()
	r.events = append(r.events, ev)
	r.mu.Unlock()
	return nil
}

func (r *recordingNotifier) Events() []notify.Event {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]notify.Event(nil), r.events...)
}

func TestFixPipeline_AllEndpointsExhaustedRecordsStateNotifiesAndRetries(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// Create a local git repo fixture so gitCloneAndCheckout works offline.
	repoDir := t.TempDir()
	runGit := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-c", "gc.auto=0", "-c", "maintenance.auto=false", "-C", repoDir}, args...)...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, string(out))
		}
		return strings.TrimSpace(string(out))
	}
	runGit("init")
	runGit("config", "user.email", "test@example.com")
	runGit("config", "user.name", "Test")
	_ = os.WriteFile(filepath.Join(repoDir, "go.mod"), []byte("module demo\n\ngo 1.24\n"), 0644)
	_ = os.WriteFile(filepath.Join(repoDir, "Makefile"), []byte("test:\n\tgo test -v ./...\n"), 0644)
	_ = os.WriteFile(filepath.Join(repoDir, "app.go"), []byte("package demo\nfunc Len(s *string) int { return len(*s) }\n"), 0644)
	_ = os.WriteFile(filepath.Join(repoDir, "app_test.go"), []byte("package demo\nimport \"testing\"\nfunc TestLenValid(t *testing.T){ s := \"ok\"; if Len(&s) != 2 { t.Fatal() } }\n"), 0644)
	runGit("add", ".")
	runGit("commit", "-m", "buggy")
	sha := runGit("rev-parse", "HEAD")

	// Endpoint 1 always 429; Endpoint 2 returns 429 (Retry-After: 1) on first call, then succeeds on deferred retry!
	var ep2Calls atomic.Int32
	ep1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", "60")
		w.Header().Set("X-Should-Retry", "false")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte("ep1 daily limit"))
	}))
	defer ep1.Close()

	ep2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := ep2Calls.Add(1)
		if n == 1 {
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte("ep2 short rate limit"))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		var reqBody struct {
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&reqBody)
		sys := ""
		if len(reqBody.Messages) > 0 {
			sys = reqBody.Messages[0].Content
		}
		reply := "VERDICT: PASS\nREASON: guards nil pointer"
		switch {
		case strings.Contains(sys, "localizer"):
			reply = "HYPOTHESIS: Len dereferences nil string pointer\nFILE: app.go SYMBOL: Len RATIONALE: missing nil check\n"
		case strings.Contains(sys, "reproduction test"):
			reply = "PATH: repro_test.go\n```go\npackage demo\nimport \"testing\"\nfunc TestNil(t *testing.T){ if Len(nil) != 0 { t.Fatal() } }\n```\n"
		case strings.Contains(sys, "repair engineer"):
			reply = "SUMMARY: guard nil string pointer\nFILE: app.go\n```go\npackage demo\nfunc Len(s *string) int {\n\tif s == nil {\n\t\treturn 0\n\t}\n\treturn len(*s)\n}\n```\n"
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{"message": map[string]any{
				"role":    "assistant",
				"content": reply,
			}}},
		})
	}))
	defer ep2.Close()

	st, err := store.Open(ctx, config.StorageConfig{Driver: "sqlite", DSN: filepath.Join(t.TempDir(), "s.db")})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	led := ledger.New(st)
	not := &recordingNotifier{}
	budget := llm.NewBudgetTracker(50000, 1.0)
	client := llm.NewHTTPClient(config.LLMConfig{
		Endpoints: []config.LLMEndpointConfig{
			{Name: "ep1", Protocol: "openai", BaseURL: ep1.URL, Model: "m1"},
			{Name: "ep2", Protocol: "openai", BaseURL: ep2.URL, Model: "m2"},
		},
	}, budget).WithMaxInCallWait(0)

	inc := core.Incident{
		ID:        "inc-exhaust",
		EntityID:  "k8s://prod/deployment/demo",
		Scope:     "prod",
		State:     core.IncidentResolved,
		Severity:  core.SeverityCritical,
		Title:     "nil pointer dereference",
		OpenedAt:  time.Now().UTC(),
		UpdatedAt: time.Now().UTC(),
	}
	if err := st.SaveIncident(ctx, inc); err != nil {
		t.Fatal(err)
	}

	res := resolver.New(map[string]config.RepoRef{
		"prod/demo": {RepoURL: "file://" + repoDir, BaseBranch: "main"},
	})
	fp := engine.NewFixPipeline(res, fixagent.New(client, led, 6), judge.New(sandbox.NewLocal(), led), nil, config.ForgeConfig{}, st, led, not, budget).
		WithEndpointReporter(client)

	ent := core.Entity{
		ID:    "k8s://prod/deployment/demo",
		Name:  "demo",
		Scope: "prod",
		Annotations: map[string]string{
			"org.opencontainers.image.source":   "file://" + repoDir,
			"org.opencontainers.image.revision": sha,
		},
	}
	fp.Run(ctx, inc, ent, "demo:v2", "panic: runtime error: invalid memory address or nil pointer dereference")

	// The incident records the waiting state before the deferred retry runs.
	waiting, err := st.GetIncident(ctx, inc.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(waiting.FixStatus, "waiting for LLM quota until ") || waiting.FixNextRetryAt == nil {
		t.Fatalf("expected waiting state, got status=%q next=%v", waiting.FixStatus, waiting.FixNextRetryAt)
	}
	select {
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	case <-time.After(time.Until(*waiting.FixNextRetryAt)):
	}
	fp.ProcessDeferredFixes(ctx)

	// 1. Verify rate-limit notification was sent on exhaustion.
	evs := not.Events()
	foundNotif := false
	for _, ev := range evs {
		if strings.HasPrefix(ev.Summary, "waiting for LLM quota until ") {
			foundNotif = true
		}
	}
	if !foundNotif {
		t.Fatalf("expected rate-limited notification, got %+v", evs)
	}

	// 2. Verify ledger recorded BOTH fix_skipped_rate_limited AND subsequent deferred-retry judgment_approved!
	entries, err := st.ListLedger(ctx, inc.ID, 50)
	if err != nil {
		t.Fatal(err)
	}
	var sawSkipped, sawApproved bool
	for _, e := range entries {
		if e.Kind == "fix_skipped_rate_limited" {
			sawSkipped = true
		}
		if e.Kind == "judgment_approved" {
			sawApproved = true
		}
	}
	if !sawSkipped || !sawApproved {
		t.Fatalf("expected ledger to record both fix_skipped_rate_limited (%v) and deferred judgment_approved (%v)", sawSkipped, sawApproved)
	}

	// 3. The completed deferred retry clears the waiting schedule.
	gotInc, err := st.GetIncident(ctx, inc.ID)
	if err != nil {
		t.Fatal(err)
	}
	if gotInc.FixStatus != "fix approved: no forge configured to open a pull request" || gotInc.FixNextRetryAt != nil {
		t.Fatalf("expected completed deferred retry, got status=%q next=%v", gotInc.FixStatus, gotInc.FixNextRetryAt)
	}
}

func TestFixPipeline_BudgetExceededStopsImmediatelyAndRecordsState(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	repoDir := t.TempDir()
	runGit := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-c", "gc.auto=0", "-c", "maintenance.auto=false", "-C", repoDir}, args...)...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, string(out))
		}
		return strings.TrimSpace(string(out))
	}
	runGit("init")
	runGit("config", "user.email", "test@example.com")
	runGit("config", "user.name", "Test")
	_ = os.WriteFile(filepath.Join(repoDir, "go.mod"), []byte("module demo\n\ngo 1.24\n"), 0644)
	_ = os.WriteFile(filepath.Join(repoDir, "Makefile"), []byte("test:\n\tgo test -v ./...\n"), 0644)
	_ = os.WriteFile(filepath.Join(repoDir, "app.go"), []byte("package demo\nfunc Len(s *string) int { return len(*s) }\n"), 0644)
	_ = os.WriteFile(filepath.Join(repoDir, "app_test.go"), []byte("package demo\nimport \"testing\"\nfunc TestLenNonNil(t *testing.T) { s := \"hi\"; if Len(&s) != 2 { t.Fatal() } }\n"), 0644)
	runGit("add", ".")
	runGit("commit", "-m", "buggy")
	sha := runGit("rev-parse", "HEAD")

	var serverCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		serverCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"thinking"}}],"usage":{"prompt_tokens":15,"completion_tokens":5}}`))
	}))
	defer srv.Close()

	st, err := store.Open(ctx, config.StorageConfig{Driver: "sqlite", DSN: filepath.Join(t.TempDir(), "b.db")})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	led := ledger.New(st)
	not := &recordingNotifier{}
	// Per-incident budget of 10 tokens; the fake model reports 20 tokens per response, so the
	// incident exceeds its own budget during attempt 1 and must stop without further attempts.
	budget := llm.NewBudgetTracker(10, 1.0)
	client := llm.NewHTTPClient(config.LLMConfig{
		Endpoints: []config.LLMEndpointConfig{
			{Name: "ep1", Protocol: "openai", BaseURL: srv.URL, Model: "m1"},
		},
	}, budget)

	inc := core.Incident{
		ID: "inc-budget", EntityID: "k8s://prod/deployment/demo", Scope: "prod",
		State: core.IncidentResolved, Severity: core.SeverityCritical, Title: "panic",
		OpenedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(),
	}
	if err := st.SaveIncident(ctx, inc); err != nil {
		t.Fatal(err)
	}

	res := resolver.New(map[string]config.RepoRef{"prod/demo": {RepoURL: "file://" + repoDir, BaseBranch: "main"}})
	fp := engine.NewFixPipeline(res, fixagent.New(client, led, 4), judge.New(sandbox.NewLocal(), led), nil, config.ForgeConfig{}, st, led, not, budget)
	fp.Run(ctx, inc, core.Entity{
		ID: "k8s://prod/deployment/demo", Name: "demo", Scope: "prod",
		Annotations: map[string]string{"org.opencontainers.image.source": "file://" + repoDir, "org.opencontainers.image.revision": sha},
	}, "demo:v2", "panic")

	if serverCalls.Load() == 0 || serverCalls.Load() > 2 {
		t.Fatalf("expected the incident to stop right after exceeding its own budget, got %d HTTP calls", serverCalls.Load())
	}
	gotInc, err := st.GetIncident(ctx, inc.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(gotInc.FixStatus, "fix skipped: LLM budget exceeded") {
		t.Fatalf("expected FixStatus recorded, got %q", gotInc.FixStatus)
	}
	entries, err := st.ListLedger(ctx, inc.ID, 50)
	if err != nil {
		t.Fatal(err)
	}
	var sawSkipped int
	for _, e := range entries {
		if e.Kind == "fix_skipped_budget_exceeded" {
			sawSkipped++
		}
	}
	if sawSkipped != 1 {
		t.Fatalf("expected exactly 1 fix_skipped_budget_exceeded ledger entry (no wasted attempts 2/3), got %d", sawSkipped)
	}
}

// budgetFixture creates a repo + store shared by the per-incident budget tests.
func budgetFixture(t *testing.T, ctx context.Context, dsn string) (string, string, store.Store) {
	t.Helper()
	repoDir := t.TempDir()
	runGit := func(args ...string) string {
		cmd := exec.Command("git", append([]string{"-c", "gc.auto=0", "-c", "maintenance.auto=false", "-C", repoDir}, args...)...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, string(out))
		}
		return strings.TrimSpace(string(out))
	}
	runGit("init")
	runGit("config", "user.email", "test@example.com")
	runGit("config", "user.name", "Test")
	_ = os.WriteFile(filepath.Join(repoDir, "go.mod"), []byte("module demo\n\ngo 1.24\n"), 0644)
	_ = os.WriteFile(filepath.Join(repoDir, "Makefile"), []byte("test:\n\tgo test -v ./...\n"), 0644)
	_ = os.WriteFile(filepath.Join(repoDir, "app.go"), []byte("package demo\nfunc Len(s *string) int { return len(*s) }\n"), 0644)
	_ = os.WriteFile(filepath.Join(repoDir, "app_test.go"), []byte("package demo\nimport \"testing\"\nfunc TestLenNonNil(t *testing.T) { s := \"hi\"; if Len(&s) != 2 { t.Fatal() } }\n"), 0644)
	runGit("add", ".")
	runGit("commit", "-m", "buggy")
	st, err := store.Open(ctx, config.StorageConfig{Driver: "sqlite", DSN: dsn})
	if err != nil {
		t.Fatal(err)
	}
	return repoDir, runGit("rev-parse", "HEAD"), st
}

func runBudgetIncident(fp *engine.FixPipeline, st store.Store, ctx context.Context, t *testing.T, id, repoDir, sha string) core.Incident {
	t.Helper()
	inc := core.Incident{
		ID: id, EntityID: "k8s://prod/deployment/demo", Scope: "prod",
		State: core.IncidentResolved, Severity: core.SeverityCritical, Title: "panic",
		OpenedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(),
	}
	if err := st.SaveIncident(ctx, inc); err != nil {
		t.Fatal(err)
	}
	fp.Run(ctx, inc, core.Entity{
		ID: "k8s://prod/deployment/demo", Name: "demo", Scope: "prod",
		Annotations: map[string]string{"org.opencontainers.image.source": "file://" + repoDir, "org.opencontainers.image.revision": sha},
	}, "demo:v2", "panic")
	got, err := st.GetIncident(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

// usageServer answers every chat with a plain assistant message costing the given prompt tokens.
func usageServer(calls *atomic.Int32, promptTokens int) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{"message": map[string]any{"role": "assistant", "content": "thinking"}}},
			"usage":   map[string]any{"prompt_tokens": promptTokens, "completion_tokens": 0},
		})
	}))
}

func TestFixPipeline_EachIncidentGetsFreshFullBudget(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	repoDir, sha, st := budgetFixture(t, ctx, filepath.Join(t.TempDir(), "fresh.db"))
	defer func() { _ = st.Close() }()

	var calls atomic.Int32
	srv := usageServer(&calls, 30)
	defer srv.Close()

	led := ledger.New(st)
	// Per-incident limit 100 tokens; each response costs 30, and the agent stops at maxSteps=3,
	// so one incident spends ~120 tokens: under its own 200 limit, but two incidents together exceed 200 (a shared tracker would block incident 2).
	limits := llm.NewBudgetTracker(400, 100)
	client := llm.NewHTTPClient(config.LLMConfig{Endpoints: []config.LLMEndpointConfig{{Name: "ep1", Protocol: "openai", BaseURL: srv.URL, Model: "m1"}}}, nil)
	res := resolver.New(map[string]config.RepoRef{"prod/demo": {RepoURL: "file://" + repoDir, BaseBranch: "main"}})
	not := &recordingNotifier{}
	fp := engine.NewFixPipeline(res, fixagent.New(client, led, 3), judge.New(sandbox.NewLocal(), led), nil, config.ForgeConfig{}, st, led, not, limits).WithCandidates(1)

	for _, id := range []string{"inc-a", "inc-b"} {
		before := calls.Load()
		got := runBudgetIncident(fp, st, ctx, t, id, repoDir, sha)
		if calls.Load() == before {
			t.Fatalf("%s: expected LLM calls, got none", id)
		}
		if strings.Contains(got.FixStatus, "budget exceeded") {
			t.Fatalf("%s: incident was blocked by budget (%q); each incident must get a fresh full budget", id, got.FixStatus)
		}
	}
}

func TestFixPipeline_DailyCapBlocksRecordsStatusAndNotifiesAcrossRestart(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	dsn := filepath.Join(t.TempDir(), "daily.db")
	repoDir, sha, st := budgetFixture(t, ctx, dsn)

	var calls atomic.Int32
	srv := usageServer(&calls, 30)
	defer srv.Close()

	spendOf := func(st store.Store) store.LLMSpendStore {
		sp, ok := st.(store.LLMSpendStore)
		if !ok {
			t.Fatal("store does not implement LLMSpendStore")
		}
		return sp
	}
	build := func(st store.Store, not *recordingNotifier) *engine.FixPipeline {
		led := ledger.New(st)
		client := llm.NewHTTPClient(config.LLMConfig{Endpoints: []config.LLMEndpointConfig{{Name: "ep1", Protocol: "openai", BaseURL: srv.URL, Model: "m1"}}}, nil).
			WithDailyCap(llm.NewDailyCap(spendOf(st), 50, 0))
		res := resolver.New(map[string]config.RepoRef{"prod/demo": {RepoURL: "file://" + repoDir, BaseBranch: "main"}})
		return engine.NewFixPipeline(res, fixagent.New(client, led, 3), judge.New(sandbox.NewLocal(), led), nil, config.ForgeConfig{}, st, led, not, llm.NewBudgetTracker(100000, 100)).
			WithDailyCap(llm.NewDailyCap(spendOf(st), 50, 0))
	}

	// Incident 1 spends past the 50-token daily cap (each response = 30 tokens).
	not1 := &recordingNotifier{}
	_ = runBudgetIncident(build(st, not1), st, ctx, t, "inc-day-1", repoDir, sha)
	if calls.Load() == 0 {
		t.Fatal("expected incident 1 to call the LLM")
	}
	spent, _, err := spendOf(st).LLMSpendSince(ctx, time.Now().Add(-time.Hour))
	if err != nil || spent < 50 {
		t.Fatalf("expected persisted daily spend >= 50, got %d err=%v", spent, err)
	}

	// Restart: close and reopen the same SQLite file.
	_ = st.Close()
	st, err = store.Open(ctx, config.StorageConfig{Driver: "sqlite", DSN: dsn})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	after, _, err := spendOf(st).LLMSpendSince(ctx, time.Now().Add(-time.Hour))
	if err != nil || after != spent {
		t.Fatalf("daily spend must survive restart: before=%d after=%d err=%v", spent, after, err)
	}

	before := calls.Load()
	not2 := &recordingNotifier{}
	got := runBudgetIncident(build(st, not2), st, ctx, t, "inc-day-2", repoDir, sha)
	if calls.Load() != before {
		t.Fatalf("expected daily cap to block before any LLM call after restart, got %d new calls", calls.Load()-before)
	}
	if !strings.Contains(got.FixStatus, "global rolling daily cap") {
		t.Fatalf("expected FixStatus to record daily cap, got %q", got.FixStatus)
	}
	found := false
	for _, ev := range not2.Events() {
		if strings.Contains(ev.Summary, "global rolling daily cap") {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected daily-cap notification, got %+v", not2.Events())
	}
}
