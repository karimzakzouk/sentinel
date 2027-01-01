package engine

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/karimzakzouk/sentinel/pkg/core"
)

func TestExtractRecentDeployDiff(t *testing.T) {
	dir := t.TempDir()
	run := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.com",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v (%s)", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	run("init", "-b", "main")
	if err := os.WriteFile(filepath.Join(dir, "cfg.txt"), []byte("timeout=5000\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run("add", "-A")
	run("commit", "-m", "v1 good")
	v1SHA := run("rev-parse", "HEAD")

	if err := os.WriteFile(filepath.Join(dir, "cfg.txt"), []byte("timeout=5\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run("add", "-A")
	run("commit", "-m", "v2 bad")

	inc := core.Incident{
		Investigation: &core.InvestigationResult{
			TriggerChange: &core.Change{
				Summary: "Rollout v1 -> v2",
				Before:  map[string]any{"revision": v1SHA},
			},
		},
	}
	diff, summary, _ := extractRecentDeployDiff(context.Background(), dir, inc, "")
	if summary != "Rollout v1 -> v2" {
		t.Fatalf("unexpected summary %q", summary)
	}
	if !strings.Contains(diff, "-timeout=5000") || !strings.Contains(diff, "+timeout=5") {
		t.Fatalf("expected v1..v2 diff, got:\n%s", diff)
	}
}
