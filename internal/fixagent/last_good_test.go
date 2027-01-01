package fixagent

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestCheckReproOnLastGood_RejectsTestThatExpectsTheBug(t *testing.T) {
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
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/lastgood\n\ngo 1.22\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "val.go"), []byte("package lastgood\n\nfunc Value() int { return 1 }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run("add", "-A")
	run("commit", "-m", "good")
	good, err := exec.Command("git", "-C", dir, "rev-parse", "HEAD").Output()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "val.go"), []byte("package lastgood\n\nfunc Value() int { return 2 }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run("add", "-A")
	run("commit", "-m", "bad")

	runner := func(ctx context.Context, ws string) (TestRunResult, error) {
		cmd := exec.CommandContext(ctx, "go", "test", "-v", "./...")
		cmd.Dir = ws
		out, _ := cmd.CombinedOutput()
		code := 0
		if cmd.ProcessState != nil {
			code = cmd.ProcessState.ExitCode()
		}
		return TestRunResult{ExitCode: code, Output: string(out)}, nil
	}

	healthy := "package lastgood\n\nimport \"testing\"\n\nfunc TestValue(t *testing.T) {\n\tif Value() != 1 {\n\t\tt.Fatalf(\"got %d\", Value())\n\t}\n}\n"
	got, err := CheckReproOnLastGood(context.Background(), dir, string(good), "healthy_test.go", healthy, runner)
	if err != nil {
		t.Fatal(err)
	}
	if !got.Checked || !got.Passed {
		t.Fatalf("healthy repro should pass on last good, got %+v\n%s", got, got.Output)
	}

	expectsBug := "package lastgood\n\nimport \"testing\"\n\nfunc TestValue(t *testing.T) {\n\tif Value() != 2 {\n\t\tt.Fatalf(\"expected buggy value 2, got %d\", Value())\n\t}\n}\n"
	bad, err := CheckReproOnLastGood(context.Background(), dir, string(good), "expects_bug_test.go", expectsBug, runner)
	if err != nil {
		t.Fatal(err)
	}
	if !bad.Checked || bad.Passed || bad.Inconclusive {
		t.Fatalf("repro that expects the bug should fail on last good, got %+v\n%s", bad, bad.Output)
	}
}
