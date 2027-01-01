package fixagent

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestBuildEvidenceContext_IncludesDeployDiffAndDiscoversNonCrashFiles(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "src"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "src", "config.mjs"), []byte("export const timeoutMs = 5;\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "src", "allocator.py"), []byte("def reserve():\n    return 'reservation rejected: insufficient stock'\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	req := FixRequest{
		TriggerChangeSummary: "Rollout v1 -> v2",
		RecentDeployDiff:     "--- a/src/config.mjs\n+++ b/src/config.mjs\n-export const timeoutMs = 5000;\n+export const timeoutMs = 5;\n",
		ErrorLogs:            `ERROR status=500 path=/reserve msg="reservation rejected: insufficient stock"`,
	}
	ctxStr := buildEvidenceContext(dir, req)
	if !strings.Contains(ctxStr, "Recent deploy / blamed change evidence:") {
		t.Fatalf("expected deploy diff section in evidence context, got:\n%s", ctxStr)
	}
	if !strings.Contains(ctxStr, "src/config.mjs") {
		t.Fatalf("expected file from deploy diff to be surfaced in implicated files")
	}
	if !strings.Contains(ctxStr, "src/allocator.py") {
		t.Fatalf("expected file matching quoted log error literal to be surfaced in implicated files")
	}
}

func TestGitTrackedDiff_ExcludesBinarySideEffects(t *testing.T) {
	dir := t.TempDir()
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v (%s)", args, err, out)
		}
	}
	run("init", "-b", "main")
	if err := os.WriteFile(filepath.Join(dir, "app.py"), []byte("x = 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "cache.pyc"), []byte{0x00, 0x01, 0x02, 0xff}, 0o644); err != nil {
		t.Fatal(err)
	}
	run("add", "-A")
	run("commit", "-m", "init")

	// Mutate both text and binary tracked files
	if err := os.WriteFile(filepath.Join(dir, "app.py"), []byte("x = 2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "cache.pyc"), []byte{0x00, 0x09, 0x08, 0xfe}, 0o644); err != nil {
		t.Fatal(err)
	}

	diff, err := gitTrackedDiff(dir)
	if err != nil {
		t.Fatalf("gitTrackedDiff: %v", err)
	}
	if !strings.Contains(diff, "app.py") || strings.Contains(diff, "cache.pyc") {
		t.Fatalf("expected only text file diff without binary file, got:\n%s", diff)
	}
}
