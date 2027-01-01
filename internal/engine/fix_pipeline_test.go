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
	_ = os.WriteFile(filepath.Join(repoDir, "app.go"), []byte("package demo\nfunc Len(s *string) int { return len(*s) }\n"), 0644)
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

	ep2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		n := ep2Calls.Add(1)
		if n == 1 {
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte("ep2 short rate limit"))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if n == 2 {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []map[string]any{{"message": map[string]any{
					"role": "assistant",
					"tool_calls": []map[string]any{
						{"id": "1", "type": "function", "function": map[string]any{
							"name":      "edit_file",
							"arguments": `{"path":"app.go","old_string":"return len(*s)","new_string":"if s == nil { return 0 }; return len(*s)"}`,
						}},
						{"id": "2", "type": "function", "function": map[string]any{
							"name":      "edit_file",
							"arguments": `{"path":"repro_test.go","old_string":"","new_string":"package demo\nimport \"testing\"\nfunc TestNil(t *testing.T){ if Len(nil) != 0 { t.Fatal() } }\n"}`,
						}},
					},
				}}},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{"message": map[string]any{
				"role": "assistant",
				"tool_calls": []map[string]any{
					{"id": "3", "type": "function", "function": map[string]any{
						"name":      "submit_fix",
						"arguments": `{"summary":"guard nil string pointer","repro_test_path":"repro_test.go"}`,
					}},
				},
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
		ID:       "inc-exhaust",
		EntityID: "k8s://prod/deployment/demo",
		Scope:    "prod",
		State:    core.IncidentResolved,
		Severity: core.SeverityCritical,
		Title:    "nil pointer dereference",
		OpenedAt: time.Now().UTC(),
		UpdatedAt: time.Now().UTC(),
	}
	if err := st.SaveIncident(ctx, inc); err != nil {
		t.Fatal(err)
	}

	res := resolver.New(map[string]config.RepoRef{
		"prod/demo": {RepoURL: "file://" + repoDir, BaseBranch: "main"},
	})
	fp := engine.NewFixPipeline(res, fixagent.New(client, led, 6), judge.New(sandbox.NewLocal(), led), nil, config.ForgeConfig{}, st, led, not, budget).
		WithEndpointReporter(client).
		WithMaxDeferredRetries(1)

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

	// 1. Verify rate-limit notification was sent on exhaustion.
	evs := not.Events()
	foundNotif := false
	for _, ev := range evs {
		if strings.Contains(ev.Summary, "fix skipped: all LLM endpoints rate-limited, next retry at") {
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

	// 3. Verify incident recorded FixStatus + FixNextRetryAt during exhaustion.
	gotInc, err := st.GetIncident(ctx, inc.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(gotInc.FixStatus, "fix skipped: all LLM endpoints rate-limited, next retry at") || gotInc.FixNextRetryAt == nil {
		t.Fatalf("expected incident FixStatus & FixNextRetryAt set, got status=%q next=%v", gotInc.FixStatus, gotInc.FixNextRetryAt)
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
	_ = os.WriteFile(filepath.Join(repoDir, "app.go"), []byte("package demo\nfunc Len(s *string) int { return len(*s) }\n"), 0644)
	runGit("add", ".")
	runGit("commit", "-m", "buggy")
	sha := runGit("rev-parse", "HEAD")

	var serverCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		serverCalls.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	st, err := store.Open(ctx, config.StorageConfig{Driver: "sqlite", DSN: filepath.Join(t.TempDir(), "b.db")})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	led := ledger.New(st)
	not := &recordingNotifier{}
	// Exhaust the budget BEFORE attempt 1 so Check() returns ErrBudgetExceeded immediately.
	budget := llm.NewBudgetTracker(10, 1.0)
	budget.Record(llm.Usage{PromptTokens: 20})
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

	if serverCalls.Load() != 0 {
		t.Fatalf("expected 0 HTTP calls when budget already exceeded, got %d", serverCalls.Load())
	}
	gotInc, err := st.GetIncident(ctx, inc.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(gotInc.FixStatus, "fix skipped: incident LLM budget exceeded") {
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
