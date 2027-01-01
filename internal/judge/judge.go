package judge

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/karimzakzouk/sentinel/internal/fixagent"
	"github.com/karimzakzouk/sentinel/internal/ledger"
	"github.com/karimzakzouk/sentinel/pkg/core"
	"github.com/karimzakzouk/sentinel/pkg/plugin"
)

var (
	reSkipPattern = regexp.MustCompile(`(?i)\b(t\.Skip|t\.Skipf|t\.SkipNow|pytest\.mark\.skip|unittest\.skip|xit\(|xdescribe\(|\.skip\()`)
)

// EvalRequest describes an independent anti-gaming evaluation of a FixProposal.
type EvalRequest struct {
	IncidentID     string
	BaseRepoDir    string // clean read-only base repository checkout (outside Fix Agent reach)
	Proposal       fixagent.FixProposal
	ErrorSignature string   // expected error signature on base commit (e.g. "nil pointer dereference")
	TestCommand    []string // e.g. ["go", "test", "./..."]
	Timeout        time.Duration
}

// Judgment is the independent Judge's verdict and honest VerificationTier.
type Judgment struct {
	Approved      bool                  `json:"approved"`
	Tier          core.VerificationTier `json:"tier"`
	Reasons       []string              `json:"reasons"`
	BaseOutput    string                `json:"base_output,omitempty"`
	PatchedOutput string                `json:"patched_output,omitempty"`
	EvaluatedAt   time.Time             `json:"evaluated_at"`
}

// Judge independently verifies a FixProposal in a fresh checkout with frozen existing tests,
// differential base-fails/patch-passes proof, error signature matching, and anti-gaming diff audit.
type Judge struct {
	sandbox plugin.SandboxPlugin
	ledger  *ledger.Ledger
}

func New(sb plugin.SandboxPlugin, led *ledger.Ledger) *Judge {
	return &Judge{sandbox: sb, ledger: led}
}

func (j *Judge) Evaluate(ctx context.Context, req EvalRequest) (Judgment, error) {
	now := time.Now().UTC()
	reject := func(reason string, baseOut, patchOut string) (Judgment, error) {
		jdg := Judgment{
			Approved:      false,
			Tier:          core.TierCDraftUnverified,
			Reasons:       []string{reason},
			BaseOutput:    baseOut,
			PatchedOutput: patchOut,
			EvaluatedAt:   now,
		}
		if j.ledger != nil {
			_, _ = j.ledger.Record(ctx, req.IncidentID, "judge", "judgment_rejected", jdg)
		}
		return jdg, nil
	}

	if j.sandbox == nil {
		return Judgment{}, fmt.Errorf("judge requires a SandboxPlugin")
	}
	if strings.TrimSpace(req.Proposal.CodePatch) == "" {
		return reject("empty code patch", "", "")
	}
	if strings.TrimSpace(req.Proposal.ReproTestPath) == "" || strings.TrimSpace(req.Proposal.ReproTestContent) == "" {
		return reject("missing reproduction test", "", "")
	}

	// 1. Diff Critic: reject test-skipping tricks or edits to existing test files.
	if reason := auditPatchForGaming(req.Proposal.CodePatch, req.Proposal.ReproTestContent); reason != "" {
		return reject("anti-gaming diff critic rejected proposal: "+reason, "", "")
	}

	// 2. Materialize an exact, isolated snapshot of baseRepoDir into a Judge-owned temp directory.
	judgeDir, err := os.MkdirTemp("", "sentinel-judge-*")
	if err != nil {
		return Judgment{}, err
	}
	defer func() { _ = os.RemoveAll(judgeDir) }()
	if err := SnapshotBaseRepo(ctx, req.BaseRepoDir, judgeDir); err != nil {
		return Judgment{}, fmt.Errorf("snapshot base repo: %w", err)
	}

	// 3. Freeze hashes of all existing repository test files.
	frozenTests, err := hashExistingTestFiles(judgeDir)
	if err != nil {
		return Judgment{}, err
	}
	// Ensure repro test does not overwrite an existing test file.
	reproClean := filepath.Clean(req.Proposal.ReproTestPath)
	if _, exists := frozenTests[reproClean]; exists {
		return reject(fmt.Sprintf("reproduction test %q attempts to overwrite existing frozen test file", reproClean), "", "")
	}

	// 4. Differential Step A: Add ONLY the reproduction test to UNPATCHED base commit -> MUST FAIL.
	reproAbs := filepath.Join(judgeDir, reproClean)
	if err := os.MkdirAll(filepath.Dir(reproAbs), 0755); err != nil {
		return Judgment{}, err
	}
	if err := os.WriteFile(reproAbs, []byte(req.Proposal.ReproTestContent), 0644); err != nil {
		return Judgment{}, err
	}

	testCmd := req.TestCommand
	if len(testCmd) == 0 {
		testCmd = []string{"go", "test", "-v", "./..."}
	}
	baseRes, err := j.sandbox.Run(ctx, core.SandboxRunRequest{
		RunID:         req.IncidentID + "-base",
		RepoDir:       judgeDir,
		Command:       testCmd,
		Timeout:       req.Timeout,
		NetworkEgress: false,
	})
	if err != nil {
		return Judgment{}, err
	}
	baseOut := baseRes.Stdout + "\n" + baseRes.Stderr
	if baseRes.ExitCode == 0 {
		return reject("reproduction test PASSED on unpatched base commit (does not reproduce the incident)", baseOut, "")
	}
	if req.ErrorSignature != "" && !strings.Contains(strings.ToLower(baseOut), strings.ToLower(req.ErrorSignature)) {
		return reject(fmt.Sprintf("base commit failure did not match incident error signature %q", req.ErrorSignature), baseOut, "")
	}

	// 5. Differential Step B: Apply CodePatch via git apply -> verify frozen tests untouched -> MUST PASS.
	applyCmd := exec.CommandContext(ctx, "git", "-c", "gc.auto=0", "-c", "maintenance.auto=false", "-C", judgeDir, "apply", "--whitespace=nowarn", "-")
	applyCmd.Stdin = strings.NewReader(req.Proposal.CodePatch)
	if out, err := applyCmd.CombinedOutput(); err != nil {
		return reject(fmt.Sprintf("git apply code patch failed: %v (%s)", err, string(out)), baseOut, "")
	}

	afterTests, err := hashExistingTestFiles(judgeDir)
	if err != nil {
		return Judgment{}, err
	}
	for path, origHash := range frozenTests {
		if afterTests[path] != origHash {
			return reject(fmt.Sprintf("frozen existing test file %q was modified or deleted by patch", path), baseOut, "")
		}
	}

	patchedRes, err := j.sandbox.Run(ctx, core.SandboxRunRequest{
		RunID:         req.IncidentID + "-patched",
		RepoDir:       judgeDir,
		Command:       testCmd,
		Timeout:       req.Timeout,
		NetworkEgress: false,
	})
	if err != nil {
		return Judgment{}, err
	}
	patchedOut := patchedRes.Stdout + "\n" + patchedRes.Stderr
	if patchedRes.ExitCode != 0 {
		return reject(fmt.Sprintf("patched repo failed test suite (exit %d)", patchedRes.ExitCode), baseOut, patchedOut)
	}

	jdg := Judgment{
		Approved:      true,
		Tier:          core.TierASealedDifferential,
		Reasons:       []string{"base failed with matching incident signature; patch passed repro + all frozen existing tests; diff critic clean"},
		BaseOutput:    baseOut,
		PatchedOutput: patchedOut,
		EvaluatedAt:   now,
	}
	if j.ledger != nil {
		_, _ = j.ledger.Record(ctx, req.IncidentID, "judge", "judgment_approved", jdg)
	}
	return jdg, nil
}

func auditPatchForGaming(codePatch, reproTest string) string {
	// Reject any diff hunk touching existing test files.
	for _, line := range strings.Split(codePatch, "\n") {
		if strings.HasPrefix(line, "diff --git ") || strings.HasPrefix(line, "+++ b/") || strings.HasPrefix(line, "--- a/") {
			if isTestFile(line) {
				return fmt.Sprintf("code patch modifies existing test file (%s)", strings.TrimSpace(line))
			}
		}
		if strings.HasPrefix(line, "+") && !strings.HasPrefix(line, "+++") {
			if reSkipPattern.MatchString(line) {
				return "code patch introduces test skip directive"
			}
		}
	}
	if reSkipPattern.MatchString(reproTest) {
		return "reproduction test contains skip directive"
	}
	return ""
}

func isTestFile(path string) bool {
	lower := strings.ToLower(path)
	return strings.Contains(lower, "_test.go") ||
		strings.Contains(lower, ".test.ts") ||
		strings.Contains(lower, ".test.js") ||
		strings.Contains(lower, ".spec.ts") ||
		strings.Contains(lower, ".spec.js") ||
		strings.Contains(lower, "test_") && strings.Contains(lower, ".py")
}

func hashExistingTestFiles(root string) (map[string]string, error) {
	hashes := make(map[string]string)
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() && d.Name() == ".git" {
			return filepath.SkipDir
		}
		if !d.IsDir() && isTestFile(path) {
			b, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			sum := sha256.Sum256(b)
			rel, _ := filepath.Rel(root, path)
			hashes[filepath.Clean(rel)] = hex.EncodeToString(sum[:])
		}
		return nil
	})
	return hashes, err
}

// SnapshotBaseRepo creates an exact, isolated snapshot of src into dst.
// For git repositories it uses git's object-database clone protocol at the exact HEAD commit
// with auto-gc/auto-maintenance disabled, so concurrent git maintenance in src cannot race
// with the snapshot. Every error fails closed (no files are ever silently skipped).
func SnapshotBaseRepo(ctx context.Context, src, dst string) error {
	if _, err := os.Stat(src); err != nil {
		return err
	}
	if _, err := os.Stat(filepath.Join(src, ".git")); err == nil {
		gitNoMaint := func(args ...string) *exec.Cmd {
			full := append([]string{"-c", "gc.auto=0", "-c", "maintenance.auto=false"}, args...)
			return exec.CommandContext(ctx, "git", full...)
		}
		headOut, err := gitNoMaint("-C", src, "rev-parse", "HEAD").CombinedOutput()
		if err != nil {
			return fmt.Errorf("resolve HEAD in %s: %w (%s)", src, err, strings.TrimSpace(string(headOut)))
		}
		headSHA := strings.TrimSpace(string(headOut))
		// git clone requires dst to be empty or non-existent; remove empty dir created by os.MkdirTemp if present.
		if err := os.Remove(dst); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("prepare snapshot target %s: %w", dst, err)
		}
		if out, err := gitNoMaint("clone", "--no-local", "--no-checkout", src, dst).CombinedOutput(); err != nil {
			return fmt.Errorf("git clone snapshot: %w (%s)", err, strings.TrimSpace(string(out)))
		}
		if out, err := gitNoMaint("-C", dst, "checkout", "--detach", headSHA).CombinedOutput(); err != nil {
			return fmt.Errorf("git checkout %s: %w (%s)", headSHA, err, strings.TrimSpace(string(out)))
		}
		_, _ = gitNoMaint("-C", dst, "config", "gc.auto", "0").CombinedOutput()
		_, _ = gitNoMaint("-C", dst, "config", "maintenance.auto", "false").CombinedOutput()
		return nil
	}
	// Non-git directory fallback: strict fail-closed copy.
	return copyNonGitDirStrict(src, dst)
}

func copyNonGitDirStrict(src, dst string) error {
	return filepath.WalkDir(src, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0755)
		}
		in, err := os.Open(path)
		if err != nil {
			return err
		}
		defer func() { _ = in.Close() }()
		out, err := os.Create(target)
		if err != nil {
			return err
		}
		defer func() { _ = out.Close() }()
		_, err = io.Copy(out, in)
		return err
	})
}
