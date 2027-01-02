//go:build benchfix

package benchfix_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/karimzakzouk/sentinel/internal/config"
	"github.com/karimzakzouk/sentinel/internal/discovery"
	"github.com/karimzakzouk/sentinel/internal/engine"
	"github.com/karimzakzouk/sentinel/internal/fixagent"
	"github.com/karimzakzouk/sentinel/internal/forge"
	"github.com/karimzakzouk/sentinel/internal/judge"
	"github.com/karimzakzouk/sentinel/internal/ledger"
	"github.com/karimzakzouk/sentinel/internal/llm"
	"github.com/karimzakzouk/sentinel/internal/notify"
	"github.com/karimzakzouk/sentinel/internal/resolver"
	"github.com/karimzakzouk/sentinel/internal/store"
	"github.com/karimzakzouk/sentinel/pkg/core"
	"github.com/karimzakzouk/sentinel/plugins/sandbox"
)

type fixtureSpec struct {
	Name         string
	RepoDir      string
	RepoURL      string
	LogFile      string
	RootCause    string
	Entity       string
	IncludeBlame bool // populate TriggerChange (v1 -> v2) to exercise change-tracking deploy diff
}

type runResult struct {
	Fixture       string  `json:"fixture"`
	Run           int     `json:"run"`
	TierA         bool    `json:"tier_a"`
	Tier          string  `json:"tier"`
	Tokens        int     `json:"tokens"`
	EstUSD        float64 `json:"est_usd"`
	DurationSec   float64 `json:"duration_sec"`
	FailureReason string  `json:"failure_reason,omitempty"`
	PRURL         string  `json:"pr_url,omitempty"`
}

type recordingForge struct {
	mu  sync.Mutex
	prs []forge.PullRequestInput
}

func (f *recordingForge) CreatePullRequest(_ context.Context, in forge.PullRequestInput) (forge.PullRequest, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.prs = append(f.prs, in)
	return forge.PullRequest{Number: len(f.prs), URL: fmt.Sprintf("https://example.invalid/%s/%s/pull/%d", in.Owner, in.Repo, len(f.prs))}, nil
}

func TestBenchFix_PolyglotReliability(t *testing.T) {
	baseURL := os.Getenv("BENCH_BASE_URL")
	model := os.Getenv("BENCH_MODEL")
	apiKeyEnv := os.Getenv("BENCH_API_KEY_ENV")
	if baseURL == "" || model == "" || apiKeyEnv == "" || os.Getenv(apiKeyEnv) == "" {
		t.Fatalf("BENCH_BASE_URL, BENCH_MODEL, BENCH_API_KEY_ENV and its env value must be set")
	}
	runs := 10
	if r := os.Getenv("BENCH_RUNS"); r != "" {
		if n, err := strconv.Atoi(r); err == nil && n > 0 {
			runs = n
		}
	}
	promptPrice, _ := strconv.ParseFloat(os.Getenv("BENCH_PROMPT_PRICE"), 64)
	compPrice, _ := strconv.ParseFloat(os.Getenv("BENCH_COMPLETION_PRICE"), 64)
	cachedPrice, _ := strconv.ParseFloat(os.Getenv("BENCH_CACHED_PRICE"), 64)
	openRealPR := os.Getenv("BENCH_OPEN_PR") == "true"

	fixRoot := os.Getenv("BENCH_FIXTURE_ROOT")
	if fixRoot == "" {
		fixRoot = "/workspace/sentinel-v3-fixtures"
	}

	allSpecs := map[string]fixtureSpec{
		"go": {
			Name:      "go",
			RepoDir:   filepath.Join(fixRoot, "sentinel-fixture"),
			RepoURL:   "https://github.com/karimzakzouk/sentinel-fixture",
			LogFile:   "/tmp/go-crash.log",
			RootCause: "nil pointer dereference in checkout.ApplyDiscount when coupon code is unknown",
			Entity:    "k8s://bench/deployment/checkout",
		},
		"py": {
			Name:      "py",
			RepoDir:   filepath.Join(fixRoot, "sentinel-fixture-py"),
			RepoURL:   "https://github.com/karimzakzouk/sentinel-fixture-py",
			LogFile:   "/tmp/py-crash.log",
			RootCause: "unhandled KeyError in shipping.calculate_shipping for unknown shipping zone",
			Entity:    "k8s://bench/deployment/shipping",
		},
		"ts": {
			Name:      "ts",
			RepoDir:   filepath.Join(fixRoot, "sentinel-fixture-ts"),
			RepoURL:   "https://github.com/karimzakzouk/sentinel-fixture-ts",
			LogFile:   "/tmp/ts-crash.log",
			RootCause: "unhandled TypeError in cart.calculateTotal when SKU is missing from catalog",
			Entity:    "k8s://bench/deployment/cart",
		},
		"multifile-go": {
			Name:      "multifile-go",
			RepoDir:   filepath.Join(fixRoot, "sentinel-fixture-multifile-go"),
			RepoURL:   "https://github.com/karimzakzouk/sentinel-fixture-multifile-go",
			LogFile:   filepath.Join("testdata", "multifile-go.log"),
			RootCause: "HTTP 500 on /invoice for lowercase region codes due to missing region normalization",
			Entity:    "k8s://bench/deployment/invoice",
		},
		"logic-py": {
			Name:      "logic-py",
			RepoDir:   filepath.Join(fixRoot, "sentinel-fixture-logic-py"),
			RepoURL:   "https://github.com/karimzakzouk/sentinel-fixture-logic-py",
			LogFile:   filepath.Join("testdata", "logic-py.log"),
			RootCause: "HTTP 500 on /reserve rejecting valid exact-capacity stock reservations",
			Entity:    "k8s://bench/deployment/inventory",
		},
		"regression-ts": {
			Name:         "regression-ts",
			RepoDir:      filepath.Join(fixRoot, "sentinel-fixture-regression-ts"),
			RepoURL:      "https://github.com/karimzakzouk/sentinel-fixture-regression-ts",
			LogFile:      filepath.Join("testdata", "regression-ts.log"),
			RootCause:    "HTTP 504 upstream request timed out for standard tier after v2 config rollout",
			Entity:       "k8s://bench/deployment/gateway",
			IncludeBlame: true,
		},
	}

	for name, spec := range allSpecs {
		spec.IncludeBlame = true
		allSpecs[name] = spec
	}

	selected := []string{"go", "py", "ts"}
	if s := strings.TrimSpace(os.Getenv("BENCH_FIXTURES")); s != "" {
		selected = strings.Split(s, ",")
	}

	var allResults []runResult
	for _, name := range selected {
		spec, ok := allSpecs[strings.TrimSpace(name)]
		if !ok {
			t.Fatalf("unknown fixture %q", name)
		}
		logBytes, err := os.ReadFile(spec.LogFile)
		if err != nil {
			t.Fatalf("read crash log %s: %v", spec.LogFile, err)
		}
		errorLogs := string(logBytes)
		shaOut, err := exec.Command("git", "-C", spec.RepoDir, "rev-parse", "v2").CombinedOutput()
		if err != nil {
			t.Fatalf("rev-parse v2 in %s: %v (%s)", spec.RepoDir, err, shaOut)
		}
		v2SHA := strings.TrimSpace(string(shaOut))

		for i := 1; i <= runs; i++ {
			res := runOneFixture(t, spec, v2SHA, errorLogs, i, baseURL, model, apiKeyEnv, promptPrice, compPrice, cachedPrice, openRealPR)
			allResults = append(allResults, res)
			t.Logf("[%s #%d/%d] tier_a=%v tier=%s tokens=%d est_usd=$%.4f dur=%.1fs pr=%s fail=%s",
				res.Fixture, res.Run, runs, res.TierA, res.Tier, res.Tokens, res.EstUSD, res.DurationSec, res.PRURL, res.FailureReason)
		}
	}

	// Print structured JSON summary for exact reporting
	summaryBytes, _ := json.MarshalIndent(allResults, "", "  ")
	fmt.Printf("\n=== BENCH_RESULTS_JSON ===\n%s\n=== END_BENCH_RESULTS_JSON ===\n", string(summaryBytes))

	// Print per-fixture stats
	byFix := make(map[string][]runResult)
	for _, r := range allResults {
		byFix[r.Fixture] = append(byFix[r.Fixture], r)
	}
	for _, name := range selected {
		rs := byFix[strings.TrimSpace(name)]
		okCount := 0
		var toks []int
		var usdSum float64
		for _, r := range rs {
			if r.TierA {
				okCount++
				toks = append(toks, r.Tokens)
				usdSum += r.EstUSD
			}
		}
		sort.Ints(toks)
		medTok := 0
		if len(toks) > 0 {
			medTok = toks[len(toks)/2]
		}
		avgUSD := 0.0
		if okCount > 0 {
			avgUSD = usdSum / float64(okCount)
		}
		fmt.Printf("SUMMARY fixture=%s model=%s tier_a=%d/%d median_tokens=%d avg_usd=$%.4f total_usd=$%.4f\n",
			name, model, okCount, len(rs), medTok, avgUSD, usdSum)
	}
}

func runOneFixture(t *testing.T, spec fixtureSpec, v2SHA, errorLogs string, runIdx int, baseURL, model, apiKeyEnv string, promptPrice, compPrice, cachedPrice float64, openRealPR bool) runResult {
	t.Helper()
	start := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	tmp := t.TempDir()
	st, err := store.Open(ctx, config.StorageConfig{Driver: "sqlite", DSN: filepath.Join(tmp, "bench.db")})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	led := ledger.New(st)

	// Clone a fresh bare origin locally unless opening a real GitHub PR, so git push works cleanly
	repoURL := spec.RepoURL
	var fg forge.Client
	fgCfg := config.ForgeConfig{BaseBranch: "main"}
	if openRealPR {
		fgCfg.Provider = "github"
		fgCfg.TokenEnv = "GITHUB_SENTINEL_TOKEN"
		fg = forge.NewHTTPClient(fgCfg)
	} else {
		bareDir := filepath.Join(tmp, "origin.git")
		if out, err := exec.Command("git", "clone", "--bare", spec.RepoDir, bareDir).CombinedOutput(); err != nil {
			t.Fatalf("bare clone: %v (%s)", err, out)
		}
		repoURL = "file://" + bareDir
		fg = &recordingForge{}
	}

	budget := llm.NewBudgetTracker(120000, 0.10)
	llmCli := llm.NewHTTPClient(config.LLMConfig{
		Endpoints: []config.LLMEndpointConfig{{
			Name:                   "bench-endpoint",
			Protocol:               "openai",
			BaseURL:                baseURL,
			Model:                  model,
			APIKeyEnv:              apiKeyEnv,
			PromptPricePer1M:       &promptPrice,
			CompletionPricePer1M:   &compPrice,
			CachedPromptPricePer1M: &cachedPrice,
		}},
	}, budget)

	sbx := sandbox.NewLocal()
	disc := discovery.New(sbx, llmCli, led)
	jdg := judge.New(sbx, led).WithDiscoverer(disc).WithLLM(llmCli)
	ag := fixagent.New(llmCli, led, 14)
	res := resolver.New(nil)
	fp := engine.NewFixPipeline(res, ag, jdg, fg, fgCfg, st, led, notify.NoopNotifier{}, budget).
		WithEndpointReporter(llmCli)

	incID := fmt.Sprintf("bench-%s-%d-%d", spec.Name, runIdx, time.Now().UnixNano()%100000)
	inc := core.Incident{
		ID:       incID,
		EntityID: core.EntityID(spec.Entity),
		Scope:    "bench",
		Title:    spec.RootCause,
		Severity: core.SeverityCritical,
		State:    core.IncidentMitigating,
		Investigation: func() *core.InvestigationResult {
			inv := &core.InvestigationResult{RootCauseDefect: spec.RootCause}
			if spec.IncludeBlame {
				v1Out, _ := exec.Command("git", "-C", spec.RepoDir, "rev-parse", "v1").CombinedOutput()
				v1SHA := strings.TrimSpace(string(v1Out))
				inv.TriggerChange = &core.Change{
					Summary: "Rollout " + spec.Name + ":v1 -> " + spec.Name + ":v2",
					Before:  map[string]any{"images": spec.Name + ":v1", "revision": v1SHA},
					After:   map[string]any{"images": spec.Name + ":v2", "revision": v2SHA},
				}
			}
			return inv
		}(),
		OpenedAt:  time.Now().UTC(),
		UpdatedAt: time.Now().UTC(),
	}
	if err := st.SaveIncident(ctx, inc); err != nil {
		t.Fatal(err)
	}
	entity := core.Entity{
		ID:    core.EntityID(spec.Entity),
		Name:  spec.Name,
		Scope: "bench",
		Annotations: map[string]string{
			"org.opencontainers.image.source":   repoURL,
			"org.opencontainers.image.revision": v2SHA,
		},
	}

	fp.Run(ctx, inc, entity, spec.Name+":v2", errorLogs)

	latest, _ := st.GetIncident(ctx, incID)
	entries, _ := st.ListLedger(ctx, incID, 200)
	tokens := 0
	estUSD := 0.0
	lastReason := ""
	for _, e := range entries {
		if e.Kind == "attempt_result" {
			var payload struct {
				Tokens  int      `json:"tokens"`
				EstUSD  float64  `json:"est_usd"`
				Reasons []string `json:"reasons"`
			}
			_ = json.Unmarshal([]byte(e.PayloadJSON), &payload)
			if payload.Tokens > tokens {
				tokens = payload.Tokens
			}
			if payload.EstUSD > estUSD {
				estUSD = payload.EstUSD
			}
			if len(payload.Reasons) > 0 {
				lastReason = strings.Join(payload.Reasons, "; ")
			}
		}
	}
	tier := string(latest.VerificationTier)
	tierA := latest.VerificationTier == core.TierASealedDifferential && latest.PRURL != ""
	if !tierA && lastReason == "" {
		lastReason = latest.FixStatus
	}
	return runResult{
		Fixture:       spec.Name,
		Run:           runIdx,
		TierA:         tierA,
		Tier:          tier,
		Tokens:        tokens,
		EstUSD:        estUSD,
		DurationSec:   time.Since(start).Seconds(),
		FailureReason: lastReason,
		PRURL:         latest.PRURL,
	}
}
