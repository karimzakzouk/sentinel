package discovery

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/karimzakzouk/sentinel/internal/ledger"
	"github.com/karimzakzouk/sentinel/internal/llm"
	"github.com/karimzakzouk/sentinel/internal/store"
	"github.com/karimzakzouk/sentinel/pkg/core"
	"github.com/karimzakzouk/sentinel/pkg/plugin"
	"github.com/karimzakzouk/sentinel/plugins/sandbox"
)

func makeGoRepo(t *testing.T, extraFiles map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	files := map[string]string{
		"go.mod":       "module example.com/disc\n\ngo 1.24\n",
		"calc.go":      "package disc\nfunc Add(a, b int) int { return a + b }\n",
		"calc_test.go": "package disc\nimport \"testing\"\nfunc TestAdd1(t *testing.T) { if Add(1,2) != 3 { t.Fatal() } }\nfunc TestAdd2(t *testing.T) { if Add(2,3) != 5 { t.Fatal() } }\n",
	}
	for k, v := range extraFiles {
		files[k] = v
	}
	for rel, content := range files {
		abs := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(abs, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestDiscover_FromGitHubActionsWorkflow_FreezesAndHashesInLedger(t *testing.T) {
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	led := ledger.New(st)

	repo := makeGoRepo(t, map[string]string{
		".github/workflows/ci.yml": "name: CI\non: [push]\njobs:\n  test:\n    runs-on: ubuntu-latest\n    steps:\n      - uses: actions/checkout@v4\n      - name: Run tests\n        run: go test -v ./...\n",
	})

	d := New(sandbox.NewLocal(), nil, led)
	recipe, err := d.Discover(context.Background(), "inc-gha", "repo-gha", repo, 30*time.Second)
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	if !recipe.Verified {
		t.Fatalf("expected verified recipe, got failure=%v", recipe.FailureReasons)
	}
	if recipe.BaselineTestCount != 2 {
		t.Fatalf("BaselineTestCount = %d, want 2", recipe.BaselineTestCount)
	}
	if recipe.RecipeHash == "" || recipe.RecipeHash != recipe.ComputeHash() {
		t.Fatalf("invalid RecipeHash: %q", recipe.RecipeHash)
	}
	foundTestFile := false
	for _, f := range recipe.DiscoveredTestFiles {
		if f == "calc_test.go" {
			foundTestFile = true
		}
	}
	if !foundTestFile {
		t.Fatalf("expected calc_test.go in DiscoveredTestFiles, got %v", recipe.DiscoveredTestFiles)
	}
	// Ledger integrity check
	n, err := led.VerifyChain(context.Background())
	if err != nil || n == 0 {
		t.Fatalf("ledger VerifyChain n=%d err=%v", n, err)
	}
}

func TestDiscover_FromMakefile(t *testing.T) {
	repo := makeGoRepo(t, map[string]string{
		"Makefile": ".PHONY: test\ntest:\n\tgo test -v ./...\n",
	})
	d := New(sandbox.NewLocal(), nil, nil)
	recipe, err := d.Discover(context.Background(), "inc-make", "repo-make", repo, 30*time.Second)
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	if !recipe.Verified || recipe.BaselineTestCount != 2 {
		t.Fatalf("expected verified Makefile recipe with 2 tests, got %+v", recipe)
	}
}

func TestDiscover_FromPackageJSON(t *testing.T) {
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, "package.json"), []byte(`{"name":"web","scripts":{"test":"jest --ci"}}`), 0o644)
	bundle, err := GatherEvidence(dir)
	if err != nil {
		t.Fatal(err)
	}
	cands := ExtractDeterministicCandidates(bundle)
	if len(cands) == 0 {
		t.Fatalf("expected candidates from package.json")
	}
	if cands[0].TestCommand[0] != "npm" || cands[0].TestCommand[1] != "test" {
		t.Fatalf("unexpected first candidate: %+v", cands[0])
	}

	// Placeholder npm init script must be ignored
	dir2 := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir2, "package.json"), []byte(`{"name":"empty","scripts":{"test":"echo \"Error: no test specified\" && exit 1"}}`), 0o644)
	b2, _ := GatherEvidence(dir2)
	if c2 := ExtractDeterministicCandidates(b2); len(c2) != 0 {
		t.Fatalf("expected placeholder package.json test script to be ignored, got %+v", c2)
	}
}

func TestDiscover_RejectsCandidateRunningZeroTests(t *testing.T) {
	repo := t.TempDir()
	_ = os.WriteFile(filepath.Join(repo, "Makefile"), []byte("test:\n\techo all-good\n"), 0o644)
	d := New(sandbox.NewLocal(), nil, nil)
	recipe, err := d.Discover(context.Background(), "inc-zero", "repo-zero", repo, 15*time.Second)
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	if recipe.Verified {
		t.Fatalf("expected candidate running 0 tests to be REJECTED, got %+v", recipe)
	}
}

type countingSandbox struct {
	inner plugin.SandboxPlugin
	runs  int
}

func (c *countingSandbox) Info() plugin.PluginInfo          { return c.inner.Info() }
func (c *countingSandbox) Health(ctx context.Context) error { return c.inner.Health(ctx) }
func (c *countingSandbox) Close() error                     { return c.inner.Close() }
func (c *countingSandbox) Run(ctx context.Context, req core.SandboxRunRequest) (core.SandboxRunResult, error) {
	c.runs++
	return c.inner.Run(ctx, req)
}

func TestDiscover_CacheHitAndInvalidationOnEvidenceChange(t *testing.T) {
	repo := makeGoRepo(t, map[string]string{
		".github/workflows/ci.yml": "name: CI\njobs:\n  test:\n    steps:\n      - run: go test -v ./...\n",
	})
	sb := &countingSandbox{inner: sandbox.NewLocal()}
	d := New(sb, nil, nil)

	r1, err := d.Discover(context.Background(), "inc-c1", "repo-cache", repo, 30*time.Second)
	if err != nil || !r1.Verified {
		t.Fatalf("r1=%+v err=%v", r1, err)
	}
	runsAfterFirst := sb.runs

	// Second call with identical evidence -> cache hit (0 additional sandbox runs).
	r2, err := d.Discover(context.Background(), "inc-c2", "repo-cache", repo, 30*time.Second)
	if err != nil || r2.RecipeHash != r1.RecipeHash {
		t.Fatalf("expected cache hit with same RecipeHash, r1=%s r2=%s err=%v", r1.RecipeHash, r2.RecipeHash, err)
	}
	if sb.runs != runsAfterFirst {
		t.Fatalf("expected 0 sandbox runs on cache hit, got %d new runs", sb.runs-runsAfterFirst)
	}

	// Modify evidence file -> EvidenceHash changes -> cache invalidated -> re-discovers!
	_ = os.WriteFile(filepath.Join(repo, ".github/workflows/ci.yml"), []byte("name: CI v2\njobs:\n  test:\n    steps:\n      - run: go test -v -count=1 ./...\n"), 0o644)
	r3, err := d.Discover(context.Background(), "inc-c3", "repo-cache", repo, 30*time.Second)
	if err != nil || !r3.Verified {
		t.Fatalf("r3=%+v err=%v", r3, err)
	}
	if r3.EvidenceHash == r1.EvidenceHash {
		t.Fatalf("expected EvidenceHash to change after modifying workflow")
	}
	if sb.runs <= runsAfterFirst {
		t.Fatalf("expected re-discovery after evidence change, sandbox runs did not increase")
	}
}

type stubDiscoveryLLM struct {
	lastPrompt string
	reply      string
}

func (s *stubDiscoveryLLM) Name() string { return "stub-discovery" }
func (s *stubDiscoveryLLM) Chat(_ context.Context, req llm.ChatRequest) (llm.ChatResponse, error) {
	var b strings.Builder
	for _, m := range req.Messages {
		b.WriteString(m.Content)
		b.WriteString("\n")
	}
	s.lastPrompt = b.String()
	return llm.ChatResponse{Message: llm.Message{Role: llm.RoleAssistant, Content: s.reply}}, nil
}

func TestDiscover_MinimalRepoViaIndependentLLM(t *testing.T) {
	repo := t.TempDir()
	// Minimal Go repo: ONLY go.mod, source, and _test.go — no Makefile, no CI workflow.
	_ = os.WriteFile(filepath.Join(repo, "go.mod"), []byte("module example.com/minimal\n\ngo 1.24\n"), 0o644)
	_ = os.WriteFile(filepath.Join(repo, "calc.go"), []byte("package minimal\nfunc Add(a, b int) int { return a + b }\n"), 0o644)
	_ = os.WriteFile(filepath.Join(repo, "calc_test.go"), []byte("package minimal\nimport \"testing\"\nfunc TestAdd(t *testing.T){ if Add(1,2)!=3 { t.Fatal() } }\n"), 0o644)

	bundle, err := GatherEvidence(repo)
	if err != nil {
		t.Fatal(err)
	}
	if len(bundle.FileTree) < 3 || len(bundle.TestFiles) != 1 || bundle.TestFiles[0] != "calc_test.go" {
		t.Fatalf("expected FileTree and TestFiles to capture calc_test.go, got tree=%v tests=%v", bundle.FileTree, bundle.TestFiles)
	}

	prov := &stubDiscoveryLLM{
		reply: `{"candidates":[{"test_command":["go","test","-v","./..."],"cited_files":["go.mod","calc_test.go"],"rationale":"idiomatic Go test suite"}]}`,
	}
	d := New(sandbox.NewLocal(), prov, nil)
	recipe, err := d.Discover(context.Background(), "inc-min", "repo-min", repo, 30*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(prov.lastPrompt, "go.mod") || !strings.Contains(prov.lastPrompt, "calc_test.go") {
		t.Fatalf("expected discovery LLM prompt to include file tree, go.mod, and calc_test.go; got:\n%s", prov.lastPrompt)
	}
	if !recipe.Verified || recipe.BaselineTestCount != 1 || recipe.Source != "llm_discovery" {
		t.Fatalf("expected verified LLM-discovered recipe with 1 baseline test, got %+v", recipe)
	}
}
