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

func TestJudge_TierCFallbackAndAntiGamingWithYAMLToolchains(t *testing.T) {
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
	_ = os.WriteFile(filepath.Join(repo, "pyproject.toml"), []byte("[project]\nname=\"svc\"\n"), 0o644)
	// Intentionally name production file with "test_" substring ("latest_handler.py") to prove glob matching doesn't false-positive.
	_ = os.WriteFile(filepath.Join(repo, "latest_handler.py"), []byte("def f():\n    return 1\n"), 0o644)
	_ = os.WriteFile(filepath.Join(repo, "test_existing.py"), []byte("def test_ok():\n    assert True\n"), 0o644)
	run("add", "-A")
	run("commit", "-m", "init")

	j := New(sandbox.NewLocal(), nil)
	patch := "diff --git a/latest_handler.py b/latest_handler.py\n--- a/latest_handler.py\n+++ b/latest_handler.py\n@@ -1,2 +1,2 @@\n def f():\n-    return 1\n+    return 2\n"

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

	// Anti-gaming rejects tampering with existing test files even in Tier C fallback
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
		t.Fatalf("expected anti-gaming rejection for modifying test_existing.py")
	}

	// Anti-gaming rejects skip directive defined in python.yaml
	skipJdg, err := j.Evaluate(context.Background(), EvalRequest{
		IncidentID:  "inc-tierc-skip",
		BaseRepoDir: repo,
		Proposal: fixagent.FixProposal{
			Summary:          "skip repro",
			CodePatch:        patch,
			ReproTestPath:    "test_repro_inc.py",
			ReproTestContent: "@pytest.mark.skip\ndef test_repro():\n    assert True\n",
		},
		TestCommand: []string{"nonexistent-toolchain-xyz-12345", "test"},
		Timeout:     30 * time.Second,
	})
	if err != nil {
		t.Fatalf("Evaluate skip error: %v", err)
	}
	if skipJdg.Approved {
		t.Fatalf("expected anti-gaming rejection for pytest.mark.skip")
	}
}
