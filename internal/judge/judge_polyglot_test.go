package judge

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/karimzakzouk/sentinel/internal/fixagent"
	"github.com/karimzakzouk/sentinel/pkg/core"
	"github.com/karimzakzouk/sentinel/plugins/sandbox"
)

func TestResolveTestCommand(t *testing.T) {
	dir := t.TempDir()
	if cmd := ResolveTestCommand(dir, nil); len(cmd) != 0 {
		t.Fatalf("empty dir should return nil, got %v", cmd)
	}
	_ = os.WriteFile(filepath.Join(dir, "Cargo.toml"), []byte("[package]\nname=\"a\"\n"), 0o644)
	cmd := ResolveTestCommand(dir, nil)
	if len(cmd) != 2 || cmd[0] != "cargo" {
		t.Fatalf("expected cargo test, got %v", cmd)
	}
	// Config override wins
	override := ResolveTestCommand(dir, map[string][]string{"Cargo.toml": {"cargo", "nextest", "run"}})
	if len(override) != 3 || override[1] != "nextest" {
		t.Fatalf("expected override, got %v", override)
	}
}

func TestJudge_TierCFallbackWhenToolchainUnavailable(t *testing.T) {
	repo := t.TempDir()
	run := func(args ...string) {
		t.Helper()
		c := exec.Command("git", append([]string{"-C", repo}, args...)...)
		c.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
		if out, err := c.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v (%s)", args, err, string(out))
		}
	}
	run("init")
	_ = os.WriteFile(filepath.Join(repo, "app.py"), []byte("def f():\n    return 1\n"), 0o644)
	_ = os.WriteFile(filepath.Join(repo, "test_existing.py"), []byte("def test_ok():\n    assert True\n"), 0o644)
	run("add", "-A")
	run("commit", "-m", "init")

	j := New(sandbox.NewLocal(), nil)
	patch := "diff --git a/app.py b/app.py\n--- a/app.py\n+++ b/app.py\n@@ -1,2 +1,2 @@\n def f():\n-    return 1\n+    return 2\n"

	jdg, err := j.Evaluate(context.Background(), EvalRequest{
		IncidentID:  "inc-tierc",
		BaseRepoDir: repo,
		Proposal: fixagent.FixProposal{
			Summary:          "fix return value",
			CodePatch:        patch,
			ReproTestPath:    "test_repro_inc.py",
			ReproTestContent: "def test_repro():\n    assert True\n",
		},
		TestCommand: []string{"nonexistent-toolchain-xyz-12345", "test"},
		Timeout:     30 * time.Second,
	})
	if err != nil {
		t.Fatalf("Evaluate error: %v", err)
	}
	if !jdg.Approved || jdg.Tier != core.TierCDraftUnverified {
		t.Fatalf("expected Tier C approval, got approved=%v tier=%s reasons=%v", jdg.Approved, jdg.Tier, jdg.Reasons)
	}

	// Anti-gaming still rejects tampering with existing test files even in Tier C fallback
	badPatch := "diff --git a/test_existing.py b/test_existing.py\n--- a/test_existing.py\n+++ b/test_existing.py\n@@ -1,2 +1,2 @@\n def test_ok():\n-    assert True\n+    assert 1 == 1\n"
	badJdg, err := j.Evaluate(context.Background(), EvalRequest{
		IncidentID:  "inc-tierc-bad",
		BaseRepoDir: repo,
		Proposal: fixagent.FixProposal{
			Summary:          "tamper test",
			CodePatch:        badPatch,
			ReproTestPath:    "test_repro_inc.py",
			ReproTestContent: "def test_repro():\n    assert True\n",
		},
		TestCommand: []string{"nonexistent-toolchain-xyz-12345", "test"},
		Timeout:     30 * time.Second,
	})
	if err != nil {
		t.Fatalf("Evaluate bad error: %v", err)
	}
	if badJdg.Approved {
		t.Fatalf("expected anti-gaming rejection even in Tier C fallback")
	}
}
