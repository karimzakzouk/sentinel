package fixpath

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/karimzakzouk/sentinel/internal/codemap"
	"github.com/karimzakzouk/sentinel/internal/fixagent"
	"github.com/karimzakzouk/sentinel/internal/llm"
)

func initGitRepo(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for rel, content := range files {
		p := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, args := range [][]string{
		{"init"},
		{"config", "user.email", "test@example.com"},
		{"config", "user.name", "test"},
		{"add", "."},
		{"commit", "-m", "init"},
	} {
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	return dir
}

func TestStage3_SyntaxGateAndLenientSearchReplace(t *testing.T) {
	repo := initGitRepo(t, map[string]string{
		"region.go": "package app\n\nfunc Normalize(r string) string {\n\treturn r\n}\n",
	})
	rm, err := codemap.Build(repo)
	if err != nil {
		t.Fatal(err)
	}

	// Candidate 1 attempt 1: syntax error -> caught by Tree-sitter syntax gate!
	// Candidate 1 attempt 2: valid whole-file fix -> accepted!
	// Candidate 2 attempt 1: lenient SEARCH/REPLACE with wrong indentation -> still applies!
	prov := &scriptProvider{
		replies: []llm.ChatResponse{
			{Message: llm.Message{Content: "SUMMARY: broken\nFILE: region.go\n```go\npackage app\nfunc Normalize(r string { return r }\n```\n"}},
			{Message: llm.Message{Content: "SUMMARY: uppercase region\nFILE: region.go\n```go\npackage app\n\nimport \"strings\"\n\nfunc Normalize(r string) string {\n\treturn strings.ToUpper(r)\n}\n```\n"}},
			{Message: llm.Message{Content: "SUMMARY: uppercase via SR\nFILE: region.go\n<<<<<<< SEARCH\n    return r\n=======\n\treturn strings.ToUpper(r)\n>>>>>>> REPLACE\n"}},
		},
	}

	cands, _, err := GenerateCandidates(context.Background(), prov, RepairRequest{
		BaseRepoDir: repo,
		RepoMap:     rm,
		Localization: LocalizationResult{
			Locations:           []CandidateLocation{{File: "region.go", Symbol: "Normalize"}},
			RootCauseHypothesis: "missing ToUpper",
		},
		NumCandidates: 2,
		MaxRetries:    2,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(cands) != 2 {
		t.Fatalf("expected 2 syntax-valid candidates, got %d: %+v", len(cands), cands)
	}
	if cands[0].ApplyRetries != 1 {
		t.Fatalf("expected candidate 1 to retry once after syntax error, got %d", cands[0].ApplyRetries)
	}
	if !strings.Contains(cands[0].CodePatch, "strings.ToUpper") {
		t.Fatalf("expected ToUpper in patch:\n%s", cands[0].CodePatch)
	}
}

func TestGenerateCandidates_TestFailureFeedbackLoopFixesPatch(t *testing.T) {
	dir := initGitRepo(t, map[string]string{
		"app.go": "package app\n\nfunc Div(a, b int) int {\n\treturn a / b\n}\n",
	})
	rm, err := codemap.Build(dir)
	if err != nil {
		t.Fatalf("codemap.Build: %v", err)
	}
	prov := &scriptProvider{replies: []llm.ChatResponse{
		{Message: llm.Message{Content: "SUMMARY: incomplete fix\nFILE: app.go\n```go\npackage app\n\nfunc Div(a, b int) int {\n\tif b == 0 { return 1 }\n\treturn a / b\n}\n```\n"}},
		{Message: llm.Message{Content: "SUMMARY: return 0 on divide by zero\nFILE: app.go\n```go\npackage app\n\nfunc Div(a, b int) int {\n\tif b == 0 { return 0 }\n\treturn a / b\n}\n```\n"}},
	}}
	calls := 0
	runner := func(_ context.Context, wsDir string) (fixagent.TestRunResult, error) {
		calls++
		b, _ := os.ReadFile(filepath.Join(wsDir, "app.go"))
		if strings.Contains(string(b), "return 0") {
			return fixagent.TestRunResult{ExitCode: 0, Output: "PASS"}, nil
		}
		return fixagent.TestRunResult{ExitCode: 1, Output: "--- FAIL: TestDivZero\n    app_test.go:10: got 1, want 0\nFAIL"}, nil
	}
	cands, _, err := GenerateCandidates(context.Background(), prov, RepairRequest{
		IncidentID:           "inc-s3-fb",
		BaseRepoDir:          dir,
		RepoMap:              rm,
		Localization:         LocalizationResult{RootCauseHypothesis: "div by zero", Locations: []CandidateLocation{{File: "app.go"}}},
		ReproPath:            "app_repro_test.go",
		ReproContent:         "package app\n",
		NumCandidates:        1,
		MaxRetries:           1,
		TestRunner:           runner,
		MaxTestFeedbackIters: 2,
	})
	if err != nil {
		t.Fatalf("GenerateCandidates: %v", err)
	}
	if calls != 2 || len(cands) != 1 || !strings.Contains(cands[0].CodePatch, "return 0") {
		t.Fatalf("expected 2 test runner calls and fixed patch returning 0; calls=%d cands=%+v", calls, cands)
	}
}
