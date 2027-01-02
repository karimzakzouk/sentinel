package fixagent

import (
	"context"
	"fmt"
	"github.com/karimzakzouk/sentinel/internal/reprobuild"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// LastGoodResult is the outcome of running a candidate reproduction test on the
// last known good revision recorded by change tracking.
type LastGoodResult struct {
	// Checked is true when the last-good revision was checked out and the test command ran.
	Checked bool
	// Passed is true when that run exited 0.
	Passed bool
	// Inconclusive is true when the run failed before any test executed, so the
	// result cannot say whether the reproduction asserts previously healthy behavior.
	Inconclusive bool
	Output       string
}

// CheckReproOnLastGood runs reproPath+reproContent against revision in a temporary
// checkout of repoDir. A reproduction that asserts the incident's broken behavior
// fails here, because the last known good revision still behaves correctly.
// A failure that happens before tests execute is reported as inconclusive.
func CheckReproOnLastGood(ctx context.Context, repoDir, revision, reproPath, reproContent string, runner TestRunner) (LastGoodResult, error) {
	revision = strings.TrimSpace(revision)
	if revision == "" || runner == nil {
		return LastGoodResult{}, nil
	}
	if _, err := os.Stat(filepath.Join(repoDir, ".git")); err != nil {
		return LastGoodResult{}, nil
	}

	tmp, err := os.MkdirTemp("", "sentinel-lastgood-*")
	if err != nil {
		return LastGoodResult{}, err
	}
	defer os.RemoveAll(tmp)

	cloneDir := filepath.Join(tmp, "repo")
	if out, err := exec.CommandContext(ctx, "git", "clone", "--no-local", "--no-checkout", repoDir, cloneDir).CombinedOutput(); err != nil {
		return LastGoodResult{}, fmt.Errorf("clone for last-good check: %w (%s)", err, strings.TrimSpace(string(out)))
	}
	if out, err := exec.CommandContext(ctx, "git", "-C", cloneDir, "checkout", "--detach", revision).CombinedOutput(); err != nil {
		// Revision is not present in this checkout; do not treat that as a repro failure.
		_ = out
		return LastGoodResult{}, nil
	}

	rel := filepath.ToSlash(filepath.Clean(reproPath))
	if rel == "." || strings.HasPrefix(rel, "../") || filepath.IsAbs(rel) {
		return LastGoodResult{}, nil
	}
	abs := filepath.Join(cloneDir, filepath.FromSlash(rel))
	if _, err := os.Stat(abs); err == nil {
		// The path already exists on the last good revision, so this is not a new test file.
		return LastGoodResult{}, nil
	}
	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		return LastGoodResult{}, err
	}
	if err := os.WriteFile(abs, []byte(reproContent), 0o644); err != nil {
		return LastGoodResult{}, err
	}
	// Register the repro in build systems that enumerate test sources (CMake targets,
	// binary-only Rust crate modules) so the last-good run actually compiles it.
	_, _, _ = reprobuild.RegisterReproInBuildConfig(cloneDir, rel)

	runRes, err := runner(ctx, cloneDir)
	if err != nil {
		return LastGoodResult{}, err
	}
	res := LastGoodResult{Checked: true, Output: runRes.Output}
	if runRes.ExitCode == 0 {
		res.Passed = true
		return res, nil
	}
	if !testsExecuted(runRes) {
		res.Inconclusive = true
	}
	return res, nil
}

func testsExecuted(run TestRunResult) bool {
	if run.CountOK && run.TestCount > 0 {
		return true
	}
	out := run.Output
	markers := []string{
		"--- FAIL:",
		"--- PASS:",
		"--- SKIP:",
		"ℹ tests ",
		"# tests ",
		"Ran ",
		" passed",
		" failed",
	}
	for _, m := range markers {
		if strings.Contains(out, m) {
			return true
		}
	}
	return false
}
