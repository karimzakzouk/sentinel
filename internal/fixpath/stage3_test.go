package fixpath

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/karimzakzouk/sentinel/internal/codemap"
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
