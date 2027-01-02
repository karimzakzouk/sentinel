package codemap

import (
	"os"
	"path/filepath"
	"testing"
)

func TestIsBehaviorNeutral_CommentOnlyRuby(t *testing.T) {
	before := "class DistributedLock\n  def acquire\n    true\n  end\nend\n"
	after := "# added comment\nclass DistributedLock\n  # another comment\n  def acquire\n    true\n  end\nend\n"
	neutral, reason := IsBehaviorNeutral("lib/distributed_lock.rb", []byte(before), []byte(after))
	if !neutral {
		t.Fatalf("expected comment-only Ruby diff to be behavior-neutral, got neutral=false reason=%q", reason)
	}
}

func TestIsBehaviorNeutral_RealBehaviorChange(t *testing.T) {
	before := "package foo\nfunc Add(a, b int) int { return a - b }\n"
	after := "package foo\n// fix operator\nfunc Add(a, b int) int { return a + b }\n"
	neutral, reason := IsBehaviorNeutral("foo.go", []byte(before), []byte(after))
	if neutral {
		t.Fatalf("expected real operator change to NOT be behavior-neutral, got neutral=true reason=%q", reason)
	}
}

func TestValidatePatchedWorkspaceBehavior_RejectsPR26Pattern(t *testing.T) {
	baseDir := t.TempDir()
	patchedDir := t.TempDir()
	_ = os.MkdirAll(filepath.Join(baseDir, "lib"), 0o755)
	_ = os.MkdirAll(filepath.Join(patchedDir, "lib"), 0o755)
	orig := "class Lock\n  def acquire\n    true\n  end\nend\n"
	commentOnly := "# sentinel note\nclass Lock\n  def acquire\n    true\n  end\nend\n"
	_ = os.WriteFile(filepath.Join(baseDir, "lib/distributed_lock.rb"), []byte(orig), 0o644)
	_ = os.WriteFile(filepath.Join(patchedDir, "lib/distributed_lock.rb"), []byte(commentOnly), 0o644)
	_ = os.WriteFile(filepath.Join(patchedDir, "sentinel_repro_test.txt"), []byte("# unverified placeholder\n"), 0o644)

	if reason := ValidatePatchedWorkspaceBehavior(baseDir, patchedDir, []string{"lib/distributed_lock.rb"}, "sentinel_repro_test.txt"); reason == "" {
		t.Fatalf("expected PR #26 comment-only + placeholder diff to be rejected")
	}
}
