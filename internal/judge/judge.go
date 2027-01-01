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
	"strings"
	"time"

	"github.com/karimzakzouk/sentinel/internal/fixagent"
	"github.com/karimzakzouk/sentinel/internal/ledger"
	"github.com/karimzakzouk/sentinel/pkg/core"
	"github.com/karimzakzouk/sentinel/pkg/plugin"
	"github.com/karimzakzouk/sentinel/plugins/toolchains"
)

// EvalRequest describes an independent anti-gaming evaluation of a FixProposal.
type EvalRequest struct {
	IncidentID     string
	BaseRepoDir    string // clean read-only base repository checkout (outside Fix Agent reach)
	Proposal       fixagent.FixProposal
	ErrorSignature string   // optional expected error signature on base commit
	TestCommand    []string // optional explicit override (primarily for tests); normally resolved via toolchains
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
// All language/toolchain rules come from declarative YAML ToolchainDefinitions (zero hardcoded tables).
type Judge struct {
	sandbox    plugin.SandboxPlugin
	ledger     *ledger.Ledger
	toolchains *toolchains.Registry
}

func New(sb plugin.SandboxPlugin, led *ledger.Ledger) *Judge {
	reg, _ := toolchains.DefaultRegistry(nil, nil)
	return &Judge{sandbox: sb, ledger: led, toolchains: reg}
}

func (j *Judge) WithToolchains(reg *toolchains.Registry) *Judge {
	if reg != nil {
		j.toolchains = reg
	}
	return j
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

	// 1. Materialize an exact, isolated snapshot of baseRepoDir into a Judge-owned temp directory.
	judgeDir, err := os.MkdirTemp("", "sentinel-judge-*")
	if err != nil {
		return Judgment{}, err
	}
	defer func() { _ = os.RemoveAll(judgeDir) }()
	if err := SnapshotBaseRepo(ctx, req.BaseRepoDir, judgeDir); err != nil {
		return Judgment{}, fmt.Errorf("snapshot base repo: %w", err)
	}

	// 2. Resolve subproject toolchain(s) per changed path (supports polyglot monorepos & .sentinel.yaml precedence).
	changedPaths := extractChangedPaths(req.Proposal.CodePatch, req.Proposal.ReproTestPath)
	projects, err := j.toolchains.ResolveForPaths(judgeDir, changedPaths)
	if err != nil {
		return Judgment{}, fmt.Errorf("resolve toolchains: %w", err)
	}

	// 3. Diff Critic: reject test-skipping tricks or edits to existing test files using declarative globs & skip patterns.
	if reason := j.auditPatchForGaming(req.Proposal.CodePatch, req.Proposal.ReproTestContent, projects); reason != "" {
		return reject("anti-gaming diff critic rejected proposal: "+reason, "", "")
	}

	// 4. Freeze hashes of all existing repository test files (matched via proper globs, never substrings).
	frozenTests, err := j.hashExistingTestFiles(judgeDir, projects)
	if err != nil {
		return Judgment{}, err
	}
	reproClean := filepath.ToSlash(filepath.Clean(req.Proposal.ReproTestPath))
	if _, exists := frozenTests[reproClean]; exists {
		return reject(fmt.Sprintf("reproduction test %q attempts to overwrite existing frozen test file", reproClean), "", "")
	}

	// 5. Write the new reproduction test into judgeDir.
	reproAbs := filepath.Join(judgeDir, filepath.FromSlash(reproClean))
	if err := os.MkdirAll(filepath.Dir(reproAbs), 0o755); err != nil {
		return Judgment{}, err
	}
	if err := os.WriteFile(reproAbs, []byte(req.Proposal.ReproTestContent), 0o644); err != nil {
		return Judgment{}, err
	}

	draftFallback := func(reason, baseOut string) (Judgment, error) {
		if err := j.applyAndVerifyStatic(ctx, judgeDir, req.Proposal.CodePatch, frozenTests, projects); err != nil {
			return reject(err.Error(), baseOut, "")
		}
		jdg := Judgment{
			Approved:    true,
			Tier:        core.TierCDraftUnverified,
			Reasons:     []string{reason},
			BaseOutput:  baseOut,
			EvaluatedAt: now,
		}
		if j.ledger != nil {
			_, _ = j.ledger.Record(ctx, req.IncidentID, "judge", "judgment_approved_tier_c", jdg)
		}
		return jdg, nil
	}

	// Build concrete execution plan: either explicit TestCommand override or resolved subproject(s).
	type runTarget struct {
		subdir  string
		workDir string
		tc      toolchains.ToolchainDefinition
		cmd     []string
	}
	var targets []runTarget
	if len(req.TestCommand) > 0 {
		var tc toolchains.ToolchainDefinition
		if len(projects) > 0 {
			tc = projects[0].Toolchain
		}
		targets = append(targets, runTarget{subdir: ".", workDir: judgeDir, tc: tc, cmd: req.TestCommand})
	} else {
		for _, p := range projects {
			cmd := selectAvailableCommand(j.sandbox, p.Toolchain.Spec.TestCommands)
			if len(cmd) == 0 && len(p.Toolchain.Spec.TestCommands) > 0 {
				cmd = p.Toolchain.Spec.TestCommands[0]
			}
			workDir := judgeDir
			if p.Subdir != "" && p.Subdir != "." {
				workDir = filepath.Join(judgeDir, filepath.FromSlash(p.Subdir))
			}
			targets = append(targets, runTarget{subdir: p.Subdir, workDir: workDir, tc: p.Toolchain, cmd: cmd})
		}
	}

	if len(targets) == 0 {
		return draftFallback("no toolchain matched repository; patch integrity and anti-gaming checks passed (Tier C draft PR)", "")
	}

	// Verify all target commands are available in sandbox-local before running differential tests.
	for _, tgt := range targets {
		if len(tgt.cmd) == 0 {
			return draftFallback(fmt.Sprintf("toolchain %q defines no test command; patch integrity and anti-gaming checks passed (Tier C draft PR)", tgt.tc.Metadata.Name), "")
		}
		if j.sandbox.Info().Name == "sandbox-local" {
			if _, lookErr := exec.LookPath(tgt.cmd[0]); lookErr != nil {
				return draftFallback(fmt.Sprintf("sandbox toolchain %q (%s) unavailable locally; patch integrity and anti-gaming checks passed (Tier C draft PR)", tgt.cmd[0], tgt.tc.Metadata.Name), "")
			}
		}
	}

	// 6. Differential Step A: Run on unpatched base commit + repro test -> at least one target MUST fail.
	var baseOutputs []string
	anyBaseFailed := false
	for idx, tgt := range targets {
		baseRes, err := j.sandbox.Run(ctx, core.SandboxRunRequest{
			RunID:         fmt.Sprintf("%s-base-%d", req.IncidentID, idx),
			RepoDir:       tgt.workDir,
			Image:         tgt.tc.Spec.SandboxImage,
			Command:       tgt.cmd,
			Env:           tgt.tc.Spec.DependencyCache.Env,
			Timeout:       req.Timeout,
			NetworkEgress: false,
		})
		if err != nil {
			return Judgment{}, err
		}
		out := baseRes.Stdout + "\n" + baseRes.Stderr
		baseOutputs = append(baseOutputs, out)
		if baseRes.ExitCode != 0 {
			if tgt.tc.MatchesOfflineError(out) && j.baseRepoFailsOffline(ctx, req, tgt.subdir, tgt.tc, tgt.cmd) {
				return draftFallback(fmt.Sprintf("sealed sandbox lacks offline dependencies for %s (%s); patch integrity and anti-gaming checks passed (Tier C draft PR)", tgt.tc.Metadata.Name, tgt.subdir), strings.Join(baseOutputs, "\n"))
			}
			anyBaseFailed = true
		}
	}
	baseOut := strings.Join(baseOutputs, "\n")
	if !anyBaseFailed {
		return reject("reproduction test PASSED on unpatched base commit (does not reproduce the incident)", baseOut, "")
	}
	if req.ErrorSignature != "" && !strings.Contains(strings.ToLower(baseOut), strings.ToLower(req.ErrorSignature)) {
		return reject(fmt.Sprintf("base commit failure did not match incident error signature %q", req.ErrorSignature), baseOut, "")
	}

	// 7. Differential Step B: Apply CodePatch via git apply -> verify frozen tests untouched -> ALL targets MUST PASS.
	if err := j.applyAndVerifyStatic(ctx, judgeDir, req.Proposal.CodePatch, frozenTests, projects); err != nil {
		return reject(err.Error(), baseOut, "")
	}

	var patchedOutputs []string
	for idx, tgt := range targets {
		patchedRes, err := j.sandbox.Run(ctx, core.SandboxRunRequest{
			RunID:         fmt.Sprintf("%s-patched-%d", req.IncidentID, idx),
			RepoDir:       tgt.workDir,
			Image:         tgt.tc.Spec.SandboxImage,
			Command:       tgt.cmd,
			Env:           tgt.tc.Spec.DependencyCache.Env,
			Timeout:       req.Timeout,
			NetworkEgress: false,
		})
		if err != nil {
			return Judgment{}, err
		}
		out := patchedRes.Stdout + "\n" + patchedRes.Stderr
		patchedOutputs = append(patchedOutputs, out)
		if patchedRes.ExitCode != 0 {
			return reject(fmt.Sprintf("patched repo failed test suite in %s (exit %d)", tgt.subdir, patchedRes.ExitCode), baseOut, strings.Join(patchedOutputs, "\n"))
		}
	}

	jdg := Judgment{
		Approved:      true,
		Tier:          core.TierASealedDifferential,
		Reasons:       []string{"base failed with matching incident signature; patch passed repro + all frozen existing tests; diff critic clean"},
		BaseOutput:    baseOut,
		PatchedOutput: strings.Join(patchedOutputs, "\n"),
		EvaluatedAt:   now,
	}
	if j.ledger != nil {
		_, _ = j.ledger.Record(ctx, req.IncidentID, "judge", "judgment_approved", jdg)
	}
	return jdg, nil
}

func selectAvailableCommand(sb plugin.SandboxPlugin, cmds [][]string) []string {
	if len(cmds) == 0 {
		return nil
	}
	if sb != nil && sb.Info().Name == "sandbox-local" {
		for _, c := range cmds {
			if len(c) > 0 {
				if _, err := exec.LookPath(c[0]); err == nil {
					return c
				}
			}
		}
	}
	return cmds[0]
}

func (j *Judge) applyAndVerifyStatic(ctx context.Context, judgeDir, codePatch string, frozenTests map[string]string, projects []toolchains.ResolvedProject) error {
	applyCmd := exec.CommandContext(ctx, "git", "-c", "gc.auto=0", "-c", "maintenance.auto=false", "-C", judgeDir, "apply", "--whitespace=nowarn", "-")
	applyCmd.Stdin = strings.NewReader(codePatch)
	if out, err := applyCmd.CombinedOutput(); err != nil {
		return fmt.Errorf("git apply code patch failed: %v (%s)", err, string(out))
	}
	afterTests, err := j.hashExistingTestFiles(judgeDir, projects)
	if err != nil {
		return err
	}
	for path, origHash := range frozenTests {
		if afterTests[path] != origHash {
			return fmt.Errorf("frozen existing test file %q was modified or deleted by patch", path)
		}
	}
	return nil
}

// baseRepoFailsOffline verifies that the UNPATCHED base repo (without the agent's repro test)
// already fails with an offline-dependency error in the sealed sandbox.
func (j *Judge) baseRepoFailsOffline(ctx context.Context, req EvalRequest, subdir string, tc toolchains.ToolchainDefinition, testCmd []string) bool {
	cleanDir, err := os.MkdirTemp("", "sentinel-judge-clean-*")
	if err != nil {
		return false
	}
	defer func() { _ = os.RemoveAll(cleanDir) }()
	if err := SnapshotBaseRepo(ctx, req.BaseRepoDir, cleanDir); err != nil {
		return false
	}
	workDir := cleanDir
	if subdir != "" && subdir != "." {
		workDir = filepath.Join(cleanDir, filepath.FromSlash(subdir))
	}
	res, err := j.sandbox.Run(ctx, core.SandboxRunRequest{
		RunID:         req.IncidentID + "-clean-base",
		RepoDir:       workDir,
		Image:         tc.Spec.SandboxImage,
		Command:       testCmd,
		Env:           tc.Spec.DependencyCache.Env,
		Timeout:       req.Timeout,
		NetworkEgress: false,
	})
	if err != nil || res.ExitCode == 0 {
		return false
	}
	return tc.MatchesOfflineError(res.Stdout + "\n" + res.Stderr)
}

func (j *Judge) isTestFile(relPath string, projects []toolchains.ResolvedProject) bool {
	norm := filepath.ToSlash(filepath.Clean(relPath))
	for _, p := range projects {
		if p.Toolchain.IsTestFile(norm) {
			return true
		}
	}
	return j.toolchains.IsTestFile(norm)
}

func (j *Judge) matchesSkipPattern(text string, projects []toolchains.ResolvedProject) bool {
	for _, p := range projects {
		if p.Toolchain.MatchesSkipPattern(text) {
			return true
		}
	}
	return j.toolchains.MatchesSkipPattern(text)
}

func (j *Judge) auditPatchForGaming(codePatch, reproTest string, projects []toolchains.ResolvedProject) string {
	for _, line := range strings.Split(codePatch, "\n") {
		if path, ok := extractDiffHeaderPath(line); ok {
			if j.isTestFile(path, projects) {
				return fmt.Sprintf("code patch modifies existing test file (%s)", path)
			}
		}
		if strings.HasPrefix(line, "+") && !strings.HasPrefix(line, "+++") {
			if j.matchesSkipPattern(line, projects) {
				return "code patch introduces test skip directive"
			}
		}
	}
	if j.matchesSkipPattern(reproTest, projects) {
		return "reproduction test contains skip directive"
	}
	return ""
}

func extractDiffHeaderPath(line string) (string, bool) {
	switch {
	case strings.HasPrefix(line, "+++ b/"):
		return strings.TrimSpace(strings.TrimPrefix(line, "+++ b/")), true
	case strings.HasPrefix(line, "--- a/"):
		return strings.TrimSpace(strings.TrimPrefix(line, "--- a/")), true
	case strings.HasPrefix(line, "diff --git a/"):
		parts := strings.Fields(line)
		if len(parts) >= 4 {
			return strings.TrimPrefix(parts[3], "b/"), true
		}
	}
	return "", false
}

func extractChangedPaths(codePatch, reproTestPath string) []string {
	seen := make(map[string]bool)
	var out []string
	add := func(p string) {
		p = filepath.ToSlash(filepath.Clean(strings.TrimSpace(p)))
		if p == "" || p == "." || p == "/dev/null" || seen[p] {
			return
		}
		seen[p] = true
		out = append(out, p)
	}
	for _, line := range strings.Split(codePatch, "\n") {
		if p, ok := extractDiffHeaderPath(line); ok {
			add(p)
		}
	}
	if reproTestPath != "" {
		add(reproTestPath)
	}
	return out
}

func (j *Judge) hashExistingTestFiles(root string, projects []toolchains.ResolvedProject) (map[string]string, error) {
	hashes := make(map[string]string)
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() && d.Name() == ".git" {
			return filepath.SkipDir
		}
		if !d.IsDir() {
			rel, _ := filepath.Rel(root, path)
			norm := filepath.ToSlash(filepath.Clean(rel))
			if j.isTestFile(norm, projects) {
				b, err := os.ReadFile(path)
				if err != nil {
					return err
				}
				sum := sha256.Sum256(b)
				hashes[norm] = hex.EncodeToString(sum[:])
			}
		}
		return nil
	})
	return hashes, err
}

// SnapshotBaseRepo creates an exact, isolated snapshot of src into dst.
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
			return os.MkdirAll(target, 0o755)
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
		if _, err := io.Copy(out, in); err != nil {
			_ = out.Close()
			return err
		}
		return out.Close()
	})
}
