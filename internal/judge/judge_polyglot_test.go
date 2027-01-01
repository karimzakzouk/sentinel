package judge

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/karimzakzouk/sentinel/internal/discovery"
	"github.com/karimzakzouk/sentinel/internal/fixagent"
	"github.com/karimzakzouk/sentinel/pkg/core"
	"github.com/karimzakzouk/sentinel/pkg/plugin"
	"github.com/karimzakzouk/sentinel/plugins/sandbox"
)

type stubCountSandbox struct {
	baseExit    int
	baseOut     string
	patchedExit int
	patchedOut  string
}

func (s *stubCountSandbox) Info() plugin.PluginInfo          { return plugin.PluginInfo{Name: "stub-sandbox"} }
func (s *stubCountSandbox) Health(context.Context) error     { return nil }
func (s *stubCountSandbox) Close() error                     { return nil }
func (s *stubCountSandbox) Run(_ context.Context, req core.SandboxRunRequest) (core.SandboxRunResult, error) {
	if strings.HasSuffix(req.RunID, "-base") {
		return core.SandboxRunResult{ExitCode: s.baseExit, Stdout: s.baseOut}, nil
	}
	return core.SandboxRunResult{ExitCode: s.patchedExit, Stdout: s.patchedOut}, nil
}

func TestJudge_RejectsGamingWhenFewerTestsRunThanBaseline(t *testing.T) {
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
	run("add", "-A")
	run("commit", "-m", "init")

	sb := &stubCountSandbox{
		baseExit:    1,
		baseOut:     "1 failed, 4 passed",
		patchedExit: 0,
		patchedOut:  "3 passed", // fewer than baseline 5!
	}
	j := New(sb, nil)
	frozen := discovery.FrozenRecipe{
		Verified:          true,
		TestCommand:       []string{"pytest", "-v"},
		BaselineTestCount: 5,
	}
	patch := "diff --git a/app.py b/app.py\n--- a/app.py\n+++ b/app.py\n@@ -1,2 +1,2 @@\n def f():\n-    return 1\n+    return 2\n"

	jdg, err := j.Evaluate(context.Background(), EvalRequest{
		IncidentID:  "inc-gaming-count",
		BaseRepoDir: repo,
		Recipe:      &frozen,
		Proposal: fixagent.FixProposal{
			Summary:          "cheat by reducing executed test count",
			CodePatch:        patch,
			ReproTestPath:    "test_repro.py",
			ReproTestContent: "def test_repro():\n    assert True\n",
		},
		Timeout: 15 * time.Second,
	})
	if err != nil {
		t.Fatalf("Evaluate error: %v", err)
	}
	if jdg.Approved {
		t.Fatalf("expected Judge to REJECT when patched test count (3) < baseline (5), got %+v", jdg)
	}
}

func TestJudge_TierCFallbackWhenUnverified(t *testing.T) {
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
	_ = os.WriteFile(filepath.Join(repo, "latest_handler.py"), []byte("def f():\n    return 1\n"), 0o644)
	_ = os.WriteFile(filepath.Join(repo, "test_existing.py"), []byte("def test_ok():\n    assert True\n"), 0o644)
	run("add", "-A")
	run("commit", "-m", "init")

	j := New(sandbox.NewLocal(), nil)
	patch := "diff --git a/latest_handler.py b/latest_handler.py\n--- a/latest_handler.py\n+++ b/latest_handler.py\n@@ -1,2 +1,2 @@\n def f():\n-    return 1\n+    return 2\n"

	// No CI/build evidence -> discovery yields Verified=false -> honest Tier C draft PR
	jdg, err := j.Evaluate(context.Background(), EvalRequest{
		IncidentID:  "inc-tierc",
		BaseRepoDir: repo,
		Proposal: fixagent.FixProposal{
			Summary:          "fix return value",
			CodePatch:        patch,
			ReproTestPath:    "test_repro_inc.py",
			ReproTestContent: "def test_repro():\n    assert True\n",
		},
		Timeout: 15 * time.Second,
	})
	if err != nil {
		t.Fatalf("Evaluate error: %v", err)
	}
	if !jdg.Approved || jdg.Tier != core.TierCDraftUnverified {
		t.Fatalf("expected honest Tier C approval, got approved=%v tier=%s reasons=%v", jdg.Approved, jdg.Tier, jdg.Reasons)
	}
}
