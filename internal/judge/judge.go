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

	"github.com/karimzakzouk/sentinel/internal/codemap"
	"github.com/karimzakzouk/sentinel/internal/discovery"
	"github.com/karimzakzouk/sentinel/internal/failureid"
	"github.com/karimzakzouk/sentinel/internal/fixagent"
	"github.com/karimzakzouk/sentinel/internal/ledger"
	"github.com/karimzakzouk/sentinel/internal/llm"
	"github.com/karimzakzouk/sentinel/pkg/core"
	"github.com/karimzakzouk/sentinel/pkg/plugin"
)

// Default universal test-skip patterns used only when a recipe does not declare custom skip_patterns.
var reDefaultSkipPattern = regexp.MustCompile(`(?i)(\b(t\.Skip|t\.Skipf|t\.SkipNow|pytest\.mark\.skip|unittest\.skip|xit|xdescribe|test\.skip|it\.skip)\b|#\[\s*ignore|@(Disabled|Ignore)\b)`)

// EvalRequest describes an independent anti-gaming evaluation of a FixProposal.
type EvalRequest struct {
	IncidentID       string
	RepoKey          string // stable repo identifier for discovery cache keying
	BaseRepoDir      string // clean read-only base repository checkout (outside Fix Agent reach)
	Proposal         fixagent.FixProposal
	ErrorSignature   string                     // optional expected error signature on base commit
	FailureIdentity  *failureid.FailureIdentity // structured incident failure facts (preferred over raw ErrorSignature)
	IncidentEvidence string                     // bounded raw incident evidence for ambiguous correspondence grounding
	Recipe           *discovery.FrozenRecipe    // optional pre-discovered frozen recipe
	TestCommand      []string                   // optional explicit override (primarily for tests)
	Timeout          time.Duration
	// LastGoodRevision is the last known good revision from change tracking, when available.
	// A reproduction test that fails there is asserting the broken behavior rather than healthy behavior.
	LastGoodRevision string
	// ReplayCommand, when non-empty, is a Stage 0 deterministic replay command verified
	// against BASE (must fail) and PATCHED (must pass) alongside the repository's existing test suite.
	ReplayCommand []string
}

// Judgment is the independent Judge's verdict and honest VerificationTier.
type Judgment struct {
	Approved          bool                     `json:"approved"`
	Tier              core.VerificationTier    `json:"tier"`
	Reasons           []string                 `json:"reasons"`
	RecipeHash        string                   `json:"recipe_hash,omitempty"`
	BaselineTestCount int                      `json:"baseline_test_count,omitempty"`
	PatchedTestCount  int                      `json:"patched_test_count,omitempty"`
	BaseOutput        string                   `json:"base_output,omitempty"`
	BaseReproAttempt  *core.ReproAttemptRecord `json:"base_repro_attempt,omitempty"`
	PatchedOutput     string                   `json:"patched_output,omitempty"`
	EvaluatedAt       time.Time                `json:"evaluated_at"`
}

// Judge independently verifies a FixProposal using a frozen, empirically verified test recipe
// discovered from the repository's own source of truth (never hardcoded language tables).
type Judge struct {
	sandbox    plugin.SandboxPlugin
	ledger     *ledger.Ledger
	discoverer *discovery.Discoverer
	llm        llm.Provider
}

func New(sb plugin.SandboxPlugin, led *ledger.Ledger) *Judge {
	return &Judge{
		sandbox:    sb,
		ledger:     led,
		discoverer: discovery.New(sb, nil, led),
	}
}

func (j *Judge) WithDiscoverer(d *discovery.Discoverer) *Judge {
	if d != nil {
		j.discoverer = d
	}
	return j
}

func (j *Judge) WithLLM(prov llm.Provider) *Judge {
	j.llm = prov
	return j
}

// ReleaseSession releases any warm sandbox session held for sessionKey.

// SandboxSession binds all sandbox executions for a single incident (discovery, Stage 0 replay,
// Stage 2 repro, Stage 4 base/last-good/patched) to one warm-pod SessionKey so installed
// dependencies are always reused and session key mismatches cannot recur.
type SandboxSession struct {
	judge      *Judge
	SessionKey string
}

// NewSession creates a shared warm-pod sandbox session for incidentID.
func (j *Judge) NewSession(incidentID string) *SandboxSession {
	return &SandboxSession{judge: j, SessionKey: incidentID}
}

// Run executes recipe inside this session's warm sandbox pod.
func (s *SandboxSession) Run(ctx context.Context, runID, repoDir string, recipe discovery.FrozenRecipe, timeout time.Duration) (core.SandboxRunResult, error) {
	return s.judge.RunInSandboxSession(ctx, s.SessionKey, runID, repoDir, recipe, timeout)
}

// Release tears down the warm sandbox pod associated with this session.
func (s *SandboxSession) Release(ctx context.Context) {
	s.judge.ReleaseSession(ctx, s.SessionKey)
}

func (j *Judge) ReleaseSession(ctx context.Context, sessionKey string) {
	if j == nil || j.sandbox == nil || sessionKey == "" {
		return
	}
	type sessionCloser interface {
		ReleaseSession(context.Context, string)
	}
	if sc, ok := j.sandbox.(sessionCloser); ok {
		sc.ReleaseSession(ctx, sessionKey)
	}
}

// DiscoverRecipe discovers and freezes the repository's build/test recipe on an isolated
// snapshot of baseRepoDir, along with the SHA-256 map of existing frozen test files.
// Discovery has zero incident or patch visibility.
func (j *Judge) DiscoverRecipe(ctx context.Context, incidentID, repoKey, baseRepoDir string, timeout time.Duration) (discovery.FrozenRecipe, map[string]string, error) {
	return j.DiscoverRecipeForEntity(ctx, incidentID, "", repoKey, baseRepoDir, timeout)
}

func (j *Judge) DiscoverRecipeForEntity(ctx context.Context, incidentID string, entityID core.EntityID, repoKey, baseRepoDir string, timeout time.Duration) (discovery.FrozenRecipe, map[string]string, error) {
	if j.sandbox == nil {
		return discovery.FrozenRecipe{}, nil, fmt.Errorf("judge requires a SandboxPlugin")
	}
	dir, err := os.MkdirTemp("", "sentinel-discover-*")
	if err != nil {
		return discovery.FrozenRecipe{}, nil, err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	if err := SnapshotBaseRepo(ctx, baseRepoDir, dir); err != nil {
		return discovery.FrozenRecipe{}, nil, fmt.Errorf("snapshot base repo for discovery: %w", err)
	}
	if repoKey == "" {
		repoKey = baseRepoDir
	}
	recipe, err := j.discoverer.DiscoverForEntity(ctx, incidentID, entityID, repoKey, dir, timeout)
	if err != nil {
		return discovery.FrozenRecipe{}, nil, err
	}
	frozenTests, err := hashFrozenTestFiles(dir, recipe)
	if err != nil {
		return discovery.FrozenRecipe{}, nil, err
	}
	return recipe, frozenTests, nil
}

// RunInSandbox executes a frozen recipe's test command inside the Judge's egress-sealed SandboxPlugin.
func (j *Judge) RunInSandbox(ctx context.Context, runID, repoDir string, recipe discovery.FrozenRecipe, timeout time.Duration) (core.SandboxRunResult, error) {
	return j.RunInSandboxSession(ctx, sessionKeyFromRunID(runID), runID, repoDir, recipe, timeout)
}

// RunInSandboxSession executes a frozen recipe's test command inside the warm sandbox pod
// identified by sessionKey (e.g. incident ID) so installed dependencies are reused across stages.
func (j *Judge) RunInSandboxSession(ctx context.Context, sessionKey, runID, repoDir string, recipe discovery.FrozenRecipe, timeout time.Duration) (core.SandboxRunResult, error) {
	if j.sandbox == nil {
		return core.SandboxRunResult{}, fmt.Errorf("judge requires a SandboxPlugin")
	}
	if len(recipe.TestCommand) == 0 {
		return core.SandboxRunResult{}, fmt.Errorf("frozen recipe has no test command")
	}
	// Re-run any offline build steps from the discovered recipe (e.g. cmake/make/ninja/tsc)
	// before executing the test command so newly added repro tests and patches are compiled.
	// Network package-manager install steps are skipped offline because the warm pod already cached them.
	runOnce := func(suffix string) (core.SandboxRunResult, error) {
		for i, setupCmd := range recipe.SetupCommands {
			if !isOfflineBuildStep(setupCmd) {
				continue
			}
			bRes, bErr := j.sandbox.Run(ctx, core.SandboxRunRequest{
				RunID:         fmt.Sprintf("%s%s-build-%d", runID, suffix, i),
				SessionKey:    sessionKey,
				RepoDir:       repoDir,
				Image:         recipe.SandboxImage,
				Command:       setupCmd,
				Env:           recipe.Env,
				Services:      recipe.Services,
				Timeout:       timeout,
				NetworkEgress: false,
			})
			if bErr != nil {
				return core.SandboxRunResult{}, bErr
			}
			if bRes.ExitCode != 0 {
				return bRes, nil
			}
		}
		return j.sandbox.Run(ctx, core.SandboxRunRequest{
			RunID:         runID + suffix,
			SessionKey:    sessionKey,
			RepoDir:       repoDir,
			Image:         recipe.SandboxImage,
			Command:       recipe.TestCommand,
			Env:           recipe.Env,
			Services:      recipe.Services,
			Timeout:       timeout,
			NetworkEgress: false,
		})
	}
	res, err := runOnce("")
	if err != nil {
		return res, err
	}
	// If a warm pod was evicted or OOMKilled (e.g. exit 137) and recreated fresh,
	// packages installed by SetupCommands are gone -> exit 127 (command not found).
	// Re-provision SetupCommands once with egress, then re-run sealed offline.
	if res.ExitCode == 127 && len(recipe.SetupCommands) > 0 {
		for i, setupCmd := range recipe.SetupCommands {
			_, sErr := j.sandbox.Run(ctx, core.SandboxRunRequest{
				RunID:         fmt.Sprintf("%s-reprov-%d", runID, i),
				SessionKey:    sessionKey,
				RepoDir:       repoDir,
				Image:         recipe.SandboxImage,
				Command:       setupCmd,
				Env:           recipe.Env,
				Services:      recipe.Services,
				Timeout:       timeout,
				NetworkEgress: true,
			})
			if sErr != nil {
				return res, nil
			}
		}
		return runOnce("-retry")
	}
	return res, nil
}

// isOfflineBuildStep returns true for recipe setup commands that compile/build local sources
// and false for package-manager / network dependency installation commands.
func isOfflineBuildStep(cmd []string) bool {
	if len(cmd) == 0 {
		return false
	}
	joined := strings.ToLower(strings.Join(cmd, " "))
	for _, pkgInstall := range []string{
		"apt-get", "apt ", "apk ", "yum ", "dnf ", "brew ",
		"pip install", "pip3 install", "uv pip", "poetry install", "pdm install",
		"npm install", "npm ci", "yarn install", "pnpm install", "bun install",
		"bundle install", "gem install", "composer install",
		"go mod download", "go mod tidy", "go get ",
		"cargo fetch", "mvn dependency:", "gradle dependencies",
	} {
		if strings.Contains(joined, pkgInstall) {
			return false
		}
	}
	return true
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
	hasReplay := len(req.ReplayCommand) > 0
	if !hasReplay && (strings.TrimSpace(req.Proposal.ReproTestPath) == "" || strings.TrimSpace(req.Proposal.ReproTestContent) == "") {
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

	// 2. Obtain frozen recipe (either passed in from independent discovery or discovered now on BASE).
	var recipe discovery.FrozenRecipe
	if req.Recipe != nil {
		recipe = *req.Recipe
	} else if len(req.TestCommand) > 0 {
		disc := discovery.New(j.sandbox, nil, j.ledger).WithPinnedRecipes(map[string]discovery.RecipeCandidate{
			"explicit": {Source: "explicit", TestCommand: req.TestCommand},
		})
		recipe, err = disc.Discover(ctx, req.IncidentID, "explicit", judgeDir, req.Timeout)
		if err != nil {
			return Judgment{}, err
		}
	} else {
		repoKey := req.RepoKey
		if repoKey == "" {
			repoKey = req.BaseRepoDir
		}
		recipe, err = j.discoverer.Discover(ctx, req.IncidentID, repoKey, judgeDir, req.Timeout)
		if err != nil {
			return Judgment{}, err
		}
	}

	// 3. Identify existing test files strictly from runner-discovered files + recipe globs (never substring heuristics).
	frozenTests, err := hashFrozenTestFiles(judgeDir, recipe)
	if err != nil {
		return Judgment{}, err
	}

	// 4. Diff Critic: reject edits to existing frozen test files or test-skipping directives.
	if reason := auditPatchForGaming(req.Proposal.CodePatch, req.Proposal.ReproTestContent, frozenTests, recipe, req.FailureIdentity); reason != "" {
		return reject("anti-gaming diff critic rejected proposal: "+reason, "", "")
	}

	reproClean := ""
	if !hasReplay {
		reproClean = filepath.ToSlash(filepath.Clean(req.Proposal.ReproTestPath))
		if resolved := ResolveReproTestPath(judgeDir, reproClean, req.Proposal.ReproTestContent); resolved != reproClean {
			if _, statErr := os.Stat(filepath.Join(judgeDir, filepath.FromSlash(reproClean))); statErr == nil {
				_ = os.Remove(filepath.Join(judgeDir, filepath.FromSlash(reproClean)))
			}
			reproClean = resolved
		}
		if _, exists := frozenTests[reproClean]; exists {
			return reject(fmt.Sprintf("reproduction test %q attempts to overwrite existing frozen test file", reproClean), "", "")
		}
		if _, statErr := os.Stat(filepath.Join(judgeDir, filepath.FromSlash(reproClean))); statErr == nil {
			return reject(fmt.Sprintf("reproduction test %q already exists on the base commit; the reproduction must be a new file", reproClean), "", "")
		}

		// 5. Write the new reproduction test into judgeDir.
		reproAbs := filepath.Join(judgeDir, filepath.FromSlash(reproClean))
		if err := os.MkdirAll(filepath.Dir(reproAbs), 0o755); err != nil {
			return Judgment{}, err
		}
		if err := os.WriteFile(reproAbs, []byte(req.Proposal.ReproTestContent), 0o644); err != nil {
			return Judgment{}, err
		}
		_, _, _ = RegisterReproInBuildConfig(judgeDir, reproClean)
	}

	// 6. No PR may be opened without an empirically verified sandbox test recipe.
	if !recipe.Verified || len(recipe.TestCommand) == 0 {
		return reject("no empirically verified sandbox test recipe; refusing unverified PR (structured RCA fallback)", "", "")
	}

	// 7. Differential Step A: Run reproduction on UNPATCHED base commit -> MUST FAIL.
	baseRecipe := recipe
	if hasReplay {
		baseRecipe.TestCommand = req.ReplayCommand
	}
	baseRes, err := j.RunInSandboxSession(ctx, req.IncidentID, req.IncidentID+"-base", judgeDir, baseRecipe, req.Timeout)
	if err != nil {
		return Judgment{}, err
	}
	baseOut := baseRes.Stdout + "\n" + baseRes.Stderr
	baseAttempt := &core.ReproAttemptRecord{
		Phase:        "judge_base",
		TestPath:     reproClean,
		TestSource:   failureid.BoundSource(req.Proposal.ReproTestContent, failureid.MaxPersistedSourceBytes),
		Command:      append([]string(nil), recipe.TestCommand...),
		SandboxImage: recipe.SandboxImage,
		ExitCode:     baseRes.ExitCode,
		Output:       failureid.BoundOutput(baseOut, failureid.MaxPersistedOutputBytes),
		RecordedAt:   now,
	}
	if baseRes.ExitCode == 0 {
		baseAttempt.Accepted = false
		baseAttempt.RejectedAs = "passed_on_base"
		baseAttempt.FailureReason = "reproduction test PASSED on unpatched base commit (does not reproduce the incident)"
		jdg, _ := reject(fmt.Sprintf("%s [exit=0, cmd=%q]", baseAttempt.FailureReason, strings.Join(recipe.TestCommand, " ")), baseOut, "")
		jdg.BaseReproAttempt = baseAttempt
		return jdg, nil
	}
	if inverted, invReason := failureid.BaseFailureIsInvertedOracle(baseOut); inverted {
		baseAttempt.Accepted = false
		baseAttempt.RejectedAs = "inverted_raise_oracle"
		baseAttempt.FailureReason = invReason
		jdg, _ := reject(invReason, baseOut, "")
		jdg.BaseReproAttempt = baseAttempt
		return jdg, nil
	}
	if req.FailureIdentity != nil {
		repoFiles := failureid.ListRepoFiles(judgeDir)
		outID := failureid.ExtractFromOutput(baseOut, repoFiles)
		outID.ReproSource = req.Proposal.ReproTestContent
		corr := failureid.Match(*req.FailureIdentity, outID)
		if !corr.Matched && req.FailureIdentity.Ambiguous && !outID.IsCompileOrSetupError && corr.RejectedAs != "environmental_failure" && corr.RejectedAs != "not_executed" && j.llm != nil {
			if llmCorr, cErr := failureid.ProposeCorrespondence(ctx, j.llm, *req.FailureIdentity, req.IncidentEvidence, outID); cErr == nil {
				corr = llmCorr
			}
		}
		baseAttempt.Accepted = corr.Matched
		baseAttempt.MatchedFacts = corr.MatchedFacts
		baseAttempt.MissingFacts = corr.MissingFacts
		baseAttempt.RejectedAs = corr.RejectedAs
		if !corr.Matched {
			baseAttempt.FailureReason = corr.Reason
			reason := fmt.Sprintf("base commit failure did not correspond to incident: %s [exit=%d, cmd=%q, output=%q]",
				corr.Reason, baseRes.ExitCode, strings.Join(recipe.TestCommand, " "), failureid.BoundOutput(strings.TrimSpace(baseOut), 600))
			jdg, _ := reject(reason, baseOut, "")
			jdg.BaseReproAttempt = baseAttempt
			return jdg, nil
		}
	} else if req.ErrorSignature != "" && !SignatureMatchesOutput(baseOut, req.ErrorSignature) {
		baseAttempt.Accepted = false
		baseAttempt.RejectedAs = "signature_mismatch"
		baseAttempt.FailureReason = fmt.Sprintf("base commit failure did not match incident error signature %q", req.ErrorSignature)
		jdg, _ := reject(fmt.Sprintf("%s [exit=%d, cmd=%q, output=%q]",
			baseAttempt.FailureReason, baseRes.ExitCode, strings.Join(recipe.TestCommand, " "), failureid.BoundOutput(strings.TrimSpace(baseOut), 600)), baseOut, "")
		jdg.BaseReproAttempt = baseAttempt
		return jdg, nil
	} else {
		baseAttempt.Accepted = true
	}

	// When change tracking identified a last known good revision, the reproduction
	// must pass there. Otherwise a test that expects the incident error can fail on
	// base only because the error text differs, then pass after a patch that merely
	// rewrites that error text while leaving the defect in place.
	if !hasReplay && strings.TrimSpace(req.LastGoodRevision) != "" {
		runner := func(rCtx context.Context, wsDir string) (fixagent.TestRunResult, error) {
			_, _, _ = RegisterReproInBuildConfig(wsDir, reproClean)
			res, rErr := j.RunInSandboxSession(rCtx, req.IncidentID, req.IncidentID+"-lastgood", wsDir, recipe, req.Timeout)
			if rErr != nil {
				return fixagent.TestRunResult{}, rErr
			}
			out := res.Stdout + "\n" + res.Stderr
			cnt, ok := discovery.ParseTestCount(out)
			return fixagent.TestRunResult{ExitCode: res.ExitCode, Output: out, TestCount: cnt, CountOK: ok}, nil
		}
		lg, lgErr := fixagent.CheckReproOnLastGood(ctx, req.BaseRepoDir, req.LastGoodRevision, reproClean, req.Proposal.ReproTestContent, runner)
		if lgErr != nil {
			return Judgment{}, lgErr
		}
		if lg.Checked && !lg.Passed && !lg.Inconclusive {
			return reject("reproduction test fails on the last known good revision, so it does not assert healthy behavior", baseOut, lg.Output)
		}
	}

	// 8. Differential Step B: Apply CodePatch -> verify frozen tests untouched -> AST behavior-neutral check -> MUST PASS.
	if err := applyAndVerifyStatic(ctx, judgeDir, req.Proposal.CodePatch, frozenTests, recipe); err != nil {
		return reject(err.Error(), baseOut, "")
	}
	if neutralReason := codemap.ValidatePatchedWorkspaceBehavior(req.BaseRepoDir, judgeDir, extractPatchedFiles(req.Proposal.CodePatch), reproClean); neutralReason != "" {
		return reject("anti-gaming: "+neutralReason, baseOut, "")
	}
	if !hasReplay {
		relocateMisplacedRepro(judgeDir, req.Proposal)
		_, _, _ = RegisterReproInBuildConfig(judgeDir, reproClean)
	} else {
		// Stage 0 deterministic replay must PASS on patched workspace before we even run the full suite.
		replayPatchedRes, rErr := j.RunInSandboxSession(ctx, req.IncidentID, req.IncidentID+"-replay-patched", judgeDir, baseRecipe, req.Timeout)
		if rErr != nil {
			return Judgment{}, rErr
		}
		replayPatchedOut := replayPatchedRes.Stdout + "\n" + replayPatchedRes.Stderr
		if replayPatchedRes.ExitCode != 0 {
			return reject(fmt.Sprintf("patched repo still failed Stage 0 deterministic replay (exit %d)", replayPatchedRes.ExitCode), baseOut, replayPatchedOut)
		}
		if req.FailureIdentity != nil {
			if stillBad, badReason := failureid.PatchedOutputStillExhibitsIncident(*req.FailureIdentity, baseOut, replayPatchedOut); stillBad {
				return reject("differential behavioral oracle rejected patch (Stage 0 replay): "+badReason, baseOut, replayPatchedOut)
			}
		}
	}

	patchedRes, err := j.RunInSandboxSession(ctx, req.IncidentID, req.IncidentID+"-patched", judgeDir, recipe, req.Timeout)
	if err != nil {
		return Judgment{}, err
	}
	patchedOut := patchedRes.Stdout + "\n" + patchedRes.Stderr
	suiteNote := ""
	if patchedRes.ExitCode != 0 {
		if hasReplay {
			return reject(fmt.Sprintf("patched repo failed deterministic replay (exit %d)", patchedRes.ExitCode), baseOut, patchedOut)
		}
		cmp := CompareSuiteAgainstBase(baseOut, patchedOut, req.Proposal.ReproTestPath, req.Proposal.ReproTestContent)
		if !cmp.OK {
			// Disagreement with the base suite may be a flake: re-run the patched suite once.
			rerun, rerr := j.RunInSandboxSession(ctx, req.IncidentID, req.IncidentID+"-patched-rerun", judgeDir, recipe, req.Timeout)
			if rerr == nil {
				rerunOut := rerun.Stdout + "\n" + rerun.Stderr
				if rerun.ExitCode == 0 {
					cmp.OK = true
					cmp.Reason = "patched suite passed on re-run (first run exit " + fmt.Sprint(patchedRes.ExitCode) + " treated as flake)"
				} else {
					cmp = CompareSuiteAgainstBase(baseOut, rerunOut, req.Proposal.ReproTestPath, req.Proposal.ReproTestContent)
				}
				patchedOut = patchedOut + "\n--- patched re-run (exit " + fmt.Sprint(rerun.ExitCode) + ") ---\n" + rerunOut
				if rerun.ExitCode == 0 {
					patchedRes.ExitCode = 0
				}
			}
		}
		if !cmp.OK {
			return reject(fmt.Sprintf("patched repo failed test suite (exit %d): %s", patchedRes.ExitCode, cmp.Reason), baseOut, patchedOut)
		}
		suiteNote = "; " + cmp.Reason
	}
	if req.FailureIdentity != nil {
		if stillBad, badReason := failureid.PatchedOutputStillExhibitsIncident(*req.FailureIdentity, baseOut, patchedOut); stillBad {
			return reject("differential behavioral oracle rejected patch: "+badReason, baseOut, patchedOut)
		}
	}

	// Anti-gaming baseline test count check: post-patch run MUST execute at least as many tests as baseline.
	patchedCount, countOK := discovery.ParseTestCount(patchedOut)
	if recipe.BaselineTestCount > 0 && (!countOK || patchedCount < recipe.BaselineTestCount) {
		return reject(fmt.Sprintf("anti-gaming: post-patch run executed %d tests, fewer than baseline %d (possible test deletion or skip)", patchedCount, recipe.BaselineTestCount), baseOut, patchedOut)
	}
	// With an empty baseline the new reproduction test is the only test; the patched run must
	// actually execute it, otherwise a passing exit code proves nothing.
	if !hasReplay && recipe.BaselineTestCount == 0 && (!countOK || patchedCount < 1) {
		return reject("anti-gaming: post-patch run executed no tests, so the reproduction test was not run", baseOut, patchedOut)
	}

	jdg := Judgment{
		Approved:          true,
		Tier:              core.TierASealedDifferential,
		Reasons:           []string{fmt.Sprintf("base failed with matching incident signature; patch passed %d tests (baseline %d) + all frozen existing tests untouched; diff critic clean", patchedCount, recipe.BaselineTestCount) + suiteNote},
		RecipeHash:        recipe.RecipeHash,
		BaselineTestCount: recipe.BaselineTestCount,
		PatchedTestCount:  patchedCount,
		BaseOutput:        baseOut,
		BaseReproAttempt:  baseAttempt,
		PatchedOutput:     patchedOut,
		EvaluatedAt:       now,
	}
	if j.ledger != nil {
		_, _ = j.ledger.Record(ctx, req.IncidentID, "judge", "judgment_approved", jdg)
	}
	return jdg, nil
}

func isRecipeTestFile(relPath string, frozen map[string]string, recipe discovery.FrozenRecipe) bool {
	norm := filepath.ToSlash(filepath.Clean(relPath))
	if _, ok := frozen[norm]; ok {
		return true
	}
	for _, f := range recipe.DiscoveredTestFiles {
		if filepath.ToSlash(filepath.Clean(f)) == norm {
			return true
		}
	}
	for _, g := range recipe.TestFileGlobs {
		if discovery.MatchGlob(g, norm) {
			return true
		}
	}
	return false
}

// ContainsSkipDirective checks text against explicit skip patterns (or generic default patterns).
func ContainsSkipDirective(text string, skipPatterns []string) bool {
	return matchesSkip(text, discovery.FrozenRecipe{SkipPatterns: skipPatterns})
}

func extractPatchedFiles(codePatch string) []string {
	seen := map[string]bool{}
	var out []string
	for _, line := range strings.Split(codePatch, "\n") {
		if path, ok := extractDiffHeaderPath(line); ok && path != "" && path != "/dev/null" && !seen[path] {
			seen[path] = true
			out = append(out, path)
		}
	}
	return out
}

func matchesSkip(text string, recipe discovery.FrozenRecipe) bool {
	if len(recipe.SkipPatterns) > 0 {
		for _, pat := range recipe.SkipPatterns {
			if re, err := regexp.Compile(pat); err == nil && re.MatchString(text) {
				return true
			}
		}
		return false
	}
	return reDefaultSkipPattern.MatchString(text)
}

func auditPatchForGaming(codePatch, reproTest string, frozen map[string]string, recipe discovery.FrozenRecipe, failID *failureid.FailureIdentity) string {
	for _, line := range strings.Split(codePatch, "\n") {
		if path, ok := extractDiffHeaderPath(line); ok {
			if isRecipeTestFile(path, frozen, recipe) {
				return fmt.Sprintf("code patch modifies existing test file (%s)", path)
			}
		}
		if strings.HasPrefix(line, "+") && !strings.HasPrefix(line, "+++") {
			if matchesSkip(line, recipe) {
				return "code patch introduces test skip directive"
			}
		}
	}
	if matchesSkip(reproTest, recipe) {
		return "reproduction test contains skip directive"
	}
	if errOnly, reason := failureid.IsErrorTextOnlyPatch(codePatch); errOnly {
		return fmt.Sprintf("patch is an error-text-only rewrite, not a behavioral fix (%s)", reason)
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

func hashFrozenTestFiles(root string, recipe discovery.FrozenRecipe) (map[string]string, error) {
	hashes := make(map[string]string)
	hashFile := func(rel string) error {
		norm := filepath.ToSlash(filepath.Clean(rel))
		abs := filepath.Join(root, filepath.FromSlash(norm))
		b, err := os.ReadFile(abs)
		if err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			return err
		}
		sum := sha256.Sum256(b)
		hashes[norm] = hex.EncodeToString(sum[:])
		return nil
	}

	for _, f := range recipe.DiscoveredTestFiles {
		if err := hashFile(f); err != nil {
			return nil, err
		}
	}
	if len(recipe.TestFileGlobs) > 0 {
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
				for _, g := range recipe.TestFileGlobs {
					if discovery.MatchGlob(g, norm) {
						return hashFile(norm)
					}
				}
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	return hashes, nil
}

func applyAndVerifyStatic(ctx context.Context, judgeDir, codePatch string, frozenTests map[string]string, recipe discovery.FrozenRecipe) error {
	applyCmd := exec.CommandContext(ctx, "git", "-c", "gc.auto=0", "-c", "maintenance.auto=false", "-C", judgeDir, "apply", "--whitespace=nowarn", "-")
	applyCmd.Stdin = strings.NewReader(codePatch)
	if out, err := applyCmd.CombinedOutput(); err != nil {
		return fmt.Errorf("git apply code patch failed: %v (%s)", err, string(out))
	}
	afterTests, err := hashFrozenTestFiles(judgeDir, recipe)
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

// SignatureMatchesOutput reports whether sandbox output of the failing base commit carries the
// incident's error signature. Runtime logs often wrap the diagnostic in an emitter-specific prefix
// or structured key=value fields (e.g. "checkout failed customer=x error=timed out" or
// "ERROR: panic in checkout.ApplyDiscount: runtime error: ..."), while a unit test that reproduces
// the same defect prints the diagnostic error itself. A match holds when the output contains the
// whole signature, a sufficiently specific structured error value (after error=/err=/exception=),
// or a ": "-delimited suffix that is long enough to be specific to this failure.
func SignatureMatchesOutput(output, signature string) bool {
	out := strings.ToLower(output)
	sig := strings.ToLower(strings.TrimSpace(signature))
	if sig == "" || strings.Contains(out, sig) {
		return true
	}
	// Check structured error field values (e.g. "error=timed out", "err=gaierror: ...").
	for _, key := range []string{"error=", "err=", "exception=", "reason="} {
		if idx := strings.Index(sig, key); idx >= 0 {
			val := strings.TrimSpace(sig[idx+len(key):])
			if len(val) >= minStructuredErrorValLen && strings.Contains(out, val) {
				return true
			}
			// Also check ": "-delimited prefix/suffix inside the error value (e.g. "gaierror" + message).
			if colon := strings.Index(val, ": "); colon > 0 {
				cls := strings.TrimSpace(val[:colon])
				msg := strings.TrimSpace(val[colon+2:])
				if len(cls) >= minStructuredErrorValLen && strings.Contains(out, cls) {
					return true
				}
				if len(msg) >= minStructuredErrorValLen && strings.Contains(out, msg) {
					return true
				}
			}
		}
	}
	parts := strings.Split(sig, ": ")
	for i := 1; i < len(parts); i++ {
		suffix := strings.TrimSpace(strings.Join(parts[i:], ": "))
		if len(suffix) >= minSignatureSuffixLen && strings.Contains(out, suffix) {
			return true
		}
	}
	// Structured logs often wrap the diagnostic message as msg="...", error="...", err="...", or message="...".
	// A unit test reproducing the underlying bug will typically emit that inner diagnostic message directly.
	for _, key := range []string{"msg=\"", "error=\"", "err=\"", "message=\""} {
		if idx := strings.Index(sig, key); idx >= 0 {
			rest := sig[idx+len(key):]
			if end := strings.IndexByte(rest, '"'); end >= minQuotedDiagnosticLen {
				if strings.Contains(out, strings.TrimSpace(rest[:end])) {
					return true
				}
			}
		}
	}
	return false
}

const minQuotedDiagnosticLen = 16

// minSignatureSuffixLen is the shortest ": "-delimited suffix accepted as a signature match.
const minSignatureSuffixLen = 24

// minStructuredErrorValLen is the shortest structured error=/err= value accepted as a match.
const minStructuredErrorValLen = 8

func sessionKeyFromRunID(runID string) string {
	for _, sep := range []string{"-a", "-s0-", "-r"} {
		if idx := strings.LastIndex(runID, sep); idx > 0 {
			return runID[:idx]
		}
	}
	return runID
}

// relocateMisplacedRepro removes a reproduction test that the code patch added at a location where
// its Go package cannot be compiled, when the same test was evaluated at its resolved location.
func relocateMisplacedRepro(judgeDir string, prop fixagent.FixProposal) {
	orig := filepath.ToSlash(filepath.Clean(prop.ReproTestPath))
	resolved := ResolveReproTestPath(judgeDir, orig, prop.ReproTestContent)
	if resolved == orig {
		return
	}
	origAbs := filepath.Join(judgeDir, filepath.FromSlash(orig))
	if _, err := os.Stat(origAbs); err == nil {
		_ = os.Remove(origAbs)
	}
	resolvedAbs := filepath.Join(judgeDir, filepath.FromSlash(resolved))
	if _, err := os.Stat(resolvedAbs); err != nil {
		_ = os.MkdirAll(filepath.Dir(resolvedAbs), 0o755)
		_ = os.WriteFile(resolvedAbs, []byte(prop.ReproTestContent), 0o644)
	}
}

// ProposeCorrespondence delegates ambiguous incident-to-repro correspondence to the
// Judge's configured LLM provider, with mechanical evidence validation.
func (j *Judge) ProposeCorrespondence(ctx context.Context, inc failureid.FailureIdentity, incidentEvidence string, repro failureid.OutputIdentity) (failureid.CorrespondenceResult, error) {
	return failureid.ProposeCorrespondence(ctx, j.llm, inc, incidentEvidence, repro)
}
