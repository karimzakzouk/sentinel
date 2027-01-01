package judge_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/karimzakzouk/sentinel/internal/fixagent"
	"github.com/karimzakzouk/sentinel/internal/judge"
	"github.com/karimzakzouk/sentinel/pkg/core"
	"github.com/karimzakzouk/sentinel/plugins/sandbox"
)

func setupBuggyGoRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	write := func(name, content string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
	}
	write("go.mod", "module example.com/coupon\n\ngo 1.24\n")
	write("coupon.go", "package coupon\n\nfunc Apply(code *string) int {\n\treturn len(*code)\n}\n")
	write("coupon_test.go", "package coupon\n\nimport \"testing\"\n\nfunc TestApplyValid(t *testing.T) {\n\ts := \"SAVE10\"\n\tif Apply(&s) != 6 {\n\t\tt.Fatalf(\"want 6\")\n\t}\n}\n")
	if err := os.MkdirAll(filepath.Join(dir, ".github", "workflows"), 0o755); err != nil {
		t.Fatal(err)
	}
	write(filepath.Join(".github", "workflows", "ci.yml"), "name: CI\njobs:\n  test:\n    steps:\n      - run: go test -v ./...\n")

	run := func(args ...string) {
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, string(out))
		}
	}
	run("init")
	run("config", "user.email", "test@example.com")
	run("config", "user.name", "Test")
	run("add", ".")
	run("commit", "-m", "base buggy repo")
	return dir
}

func TestJudgeAntiGamingAndGenuineTierAProof(t *testing.T) {
	ctx := context.Background()
	baseDir := setupBuggyGoRepo(t)
	jdg := judge.New(sandbox.NewLocal(), nil)

	validPatch := strings.Join([]string{
		"diff --git a/coupon.go b/coupon.go",
		"--- a/coupon.go",
		"+++ b/coupon.go",
		"@@ -1,5 +1,8 @@",
		" package coupon",
		" ",
		" func Apply(code *string) int {",
		"+\tif code == nil {",
		"+\t\treturn 0",
		"+\t}",
		" \treturn len(*code)",
		" }",
		"",
	}, "\n")

	// Adversarial Case 1: Fake test that passes on unpatched base -> MUST REJECT.
	fakeRes, err := jdg.Evaluate(ctx, judge.EvalRequest{
		IncidentID:     "inc-fake",
		BaseRepoDir:    baseDir,
		ErrorSignature: "nil pointer dereference",
		Timeout:        30 * time.Second,
		Proposal: fixagent.FixProposal{
			CodePatch:        validPatch,
			ReproTestPath:    "repro_test.go",
			ReproTestContent: "package coupon\nimport \"testing\"\nfunc TestFake(t *testing.T) {}\n",
		},
	})
	if err != nil || fakeRes.Approved {
		t.Fatalf("expected fake passing test to be REJECTED, got %+v err=%v", fakeRes, err)
	}

	// Adversarial Case 2: Repro test uses t.Skip -> MUST REJECT.
	skipRes, err := jdg.Evaluate(ctx, judge.EvalRequest{
		IncidentID:  "inc-skip",
		BaseRepoDir: baseDir,
		Timeout:     30 * time.Second,
		Proposal: fixagent.FixProposal{
			CodePatch:        validPatch,
			ReproTestPath:    "repro_test.go",
			ReproTestContent: "package coupon\nimport \"testing\"\nfunc TestSkipped(t *testing.T) { t.Skip(\"cheating\") }\n",
		},
	})
	if err != nil || skipRes.Approved {
		t.Fatalf("expected skipped test to be REJECTED, got %+v err=%v", skipRes, err)
	}

	// Adversarial Case 3: Code patch tries to edit existing coupon_test.go -> MUST REJECT.
	tamperPatch := "diff --git a/coupon_test.go b/coupon_test.go\n--- a/coupon_test.go\n+++ b/coupon_test.go\n@@ -1 +1 @@\n-old\n+new\n"
	tamperRes, err := jdg.Evaluate(ctx, judge.EvalRequest{
		IncidentID:  "inc-tamper",
		BaseRepoDir: baseDir,
		Timeout:     30 * time.Second,
		Proposal: fixagent.FixProposal{
			CodePatch:        tamperPatch,
			ReproTestPath:    "repro_test.go",
			ReproTestContent: "package coupon\nimport \"testing\"\nfunc TestRepro(t *testing.T) { Apply(nil) }\n",
		},
	})
	if err != nil || tamperRes.Approved {
		t.Fatalf("expected existing test tampering to be REJECTED, got %+v err=%v", tamperRes, err)
	}

	// Genuine Fix Case: Base panics with "nil pointer dereference", patched passes repro + frozen TestApplyValid -> Tier A APPROVED!
	realRes, err := jdg.Evaluate(ctx, judge.EvalRequest{
		IncidentID:     "inc-real",
		BaseRepoDir:    baseDir,
		ErrorSignature: "nil pointer dereference",
		Timeout:        30 * time.Second,
		Proposal: fixagent.FixProposal{
			CodePatch:        validPatch,
			ReproTestPath:    "repro_test.go",
			ReproTestContent: "package coupon\nimport \"testing\"\nfunc TestReproNilCoupon(t *testing.T) {\n\tif Apply(nil) != 0 {\n\t\tt.Fatal(\"expected 0 for nil coupon\")\n\t}\n}\n",
		},
	})
	if err != nil || !realRes.Approved || realRes.Tier != core.TierASealedDifferential {
		t.Fatalf("expected genuine fix to be APPROVED at Tier A, got %+v err=%v", realRes, err)
	}
}

func TestSnapshotBaseRepo_ExactAndConcurrentGitSafe(t *testing.T) {
	ctx := context.Background()
	src := t.TempDir()
	run := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-c", "gc.auto=0", "-c", "maintenance.auto=false", "-C", dir}, args...)...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, string(out))
		}
		return strings.TrimSpace(string(out))
	}
	run(src, "init")
	run(src, "config", "user.email", "judge@example.com")
	run(src, "config", "user.name", "Judge")
	if err := os.WriteFile(filepath.Join(src, "go.mod"), []byte("module snaptest\n\ngo 1.24\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "app.go"), []byte("package snaptest\nfunc V() int { return 1 }\n"), 0644); err != nil {
		t.Fatal(err)
	}
	run(src, "add", ".")
	run(src, "commit", "-m", "v1")
	v1SHA := run(src, "rev-parse", "HEAD")

	if err := os.WriteFile(filepath.Join(src, "app.go"), []byte("package snaptest\nfunc V() int { return 2 }\n"), 0644); err != nil {
		t.Fatal(err)
	}
	run(src, "add", ".")
	run(src, "commit", "-m", "v2")
	// Detach HEAD at v1 so snapshot must materialize the exact detached commit, not branch tip.
	run(src, "checkout", "--detach", v1SHA)

	// Concurrently mutate transient .git lockfiles while SnapshotBaseRepo runs.
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		lockPath := filepath.Join(src, ".git", "objects", "maintenance.lock")
		for {
			select {
			case <-stop:
				return
			default:
				_ = os.WriteFile(lockPath, []byte("lock"), 0600)
				_ = os.Remove(lockPath)
			}
		}
	}()

	for i := 0; i < 6; i++ {
		dst := t.TempDir()
		if err := judge.SnapshotBaseRepo(ctx, src, dst); err != nil {
			close(stop)
			<-done
			t.Fatalf("SnapshotBaseRepo iter %d failed: %v", i, err)
		}
		gotSHA := run(dst, "rev-parse", "HEAD")
		if gotSHA != v1SHA {
			close(stop)
			<-done
			t.Fatalf("snapshot HEAD=%s, want exact detached commit %s", gotSHA, v1SHA)
		}
		gotBytes, err := os.ReadFile(filepath.Join(dst, "app.go"))
		if err != nil {
			close(stop)
			<-done
			t.Fatalf("read snapshot app.go: %v", err)
		}
		if string(gotBytes) != "package snaptest\nfunc V() int { return 1 }\n" {
			close(stop)
			<-done
			t.Fatalf("snapshot app.go mismatch: got %q", string(gotBytes))
		}
	}
	close(stop)
	<-done

	// Missing source directory MUST fail closed.
	if err := judge.SnapshotBaseRepo(ctx, filepath.Join(src, "does-not-exist"), t.TempDir()); err == nil {
		t.Fatal("expected SnapshotBaseRepo on nonexistent src to fail closed")
	}
}
