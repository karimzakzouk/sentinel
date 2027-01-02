package fixpath

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/karimzakzouk/sentinel/internal/codemap"
	"github.com/karimzakzouk/sentinel/internal/failureid"
	"github.com/karimzakzouk/sentinel/internal/fixagent"
	"github.com/karimzakzouk/sentinel/internal/judge"
	"github.com/karimzakzouk/sentinel/internal/llm"
	"github.com/karimzakzouk/sentinel/pkg/core"
)

// ReproStageRequest carries the clean, isolated inputs for Stage 2 model-written repro generation.
type ReproStageRequest struct {
	IncidentID                    string
	WorkspaceDir                  string
	RepoMap                       *codemap.RepoMap
	Localization                  LocalizationResult
	FailureIdentity               failureid.FailureIdentity
	CrashVitals                   string
	LogTail                       string
	TestCommand                   []string
	BaselineTestCount             int
	FrozenTestFiles               map[string]bool
	DiscoveredTestFiles           []string
	DependencySummary             string
	SkipPatterns                  []string
	LastGoodRevision              string
	SandboxImage                  string
	MaxAttempts                   int
	TestRunner                    fixagent.TestRunner
	CorrespondenceCheck           func(ctx context.Context, output string) failureid.CorrespondenceResult
	CorrespondenceCheckWithSource func(ctx context.Context, output, reproSource string, inc failureid.FailureIdentity) failureid.CorrespondenceResult
	OnReproAttempt                func(rec core.ReproAttemptRecord)
}

// ReproArtifact is an empirically verified reproduction test (failed on base with matching
// failure facts, compiled & executed, did not assert the buggy error, and passed on last-good).
type ReproArtifact struct {
	Path       string
	Content    string
	BaseOutput string
	BaseExit   int
}

// GenerateIsolatedRepro runs Stage 2 in a clean, isolated context using plain-text PATH + code-block
// output (no JSON tool calling), deterministic Tree-sitter syntax checking, test-execution verification,
// error-assertion rejection, hardened failure correspondence, and last-known-good verification.
func GenerateIsolatedRepro(ctx context.Context, prov llm.Provider, req ReproStageRequest) (*ReproArtifact, string, error) {
	if prov == nil || req.TestRunner == nil {
		return nil, "no LLM provider or test runner for Stage 2 repro", nil
	}
	maxAttempts := req.MaxAttempts
	if maxAttempts <= 0 {
		maxAttempts = 5
	}
	absWS, err := filepath.Abs(req.WorkspaceDir)
	if err != nil {
		return nil, "", err
	}

	basePrompt := buildStage2Prompt(req)
	lastFeedback := ""
	lastReason := "no valid reproduction test produced"

	for attempt := 1; attempt <= maxAttempts; attempt++ {
		userMsg := basePrompt
		if lastFeedback != "" {
			userMsg += "\n\nPrevious attempt failed verification:\n" + lastFeedback + "\nFix the issue above and output a complete replacement PATH and code block."
		}

		resp, err := prov.Chat(ctx, llm.ChatRequest{
			Messages: []llm.Message{
				{
					Role: llm.RoleSystem,
					Content: "You write a single NEW standalone reproduction test file for a production bug. " +
						"Exercise the real production code—do NOT mock out the failing component. " +
						"Assert the CORRECT expected behavior so the test FAILS on the buggy code and PASSES once fixed " +
						"(never assert that the buggy exception/error is raised). " +
						"Output ONLY:\nPATH: <relative/path/to/new_test_file>\n```<lang>\n<complete file content>\n```",
				},
				{Role: llm.RoleUser, Content: userMsg},
			},
			Temperature: 0,
		})
		if err != nil {
			if isBudgetOrCancel(err) {
				return nil, lastReason, err
			}
			lastReason = fmt.Sprintf("LLM error: %v", err)
			lastFeedback = lastReason
			continue
		}

		reproPath, content, parseErr := parsePlainTextFileBlock(resp.Message.Content, req.RepoMap)
		if parseErr != nil {
			lastReason = parseErr.Error()
			lastFeedback = parseErr.Error()
			continue
		}

		// Conform path to runner conventions (Go package dir, Rust Cargo tests/*.rs, etc.).
		reproPath = filepath.ToSlash(filepath.Clean(strings.TrimPrefix(reproPath, "./")))
		var existingTests []string
		existingTests = append(existingTests, req.DiscoveredTestFiles...)
		for tf := range req.FrozenTestFiles {
			existingTests = append(existingTests, tf)
		}
		reproPath = judge.ResolveReproTestPathWithTests(absWS, reproPath, content, existingTests)

		// Must be a NEW file, never overwriting existing or frozen tests.
		if req.FrozenTestFiles[reproPath] || fileExists(filepath.Join(absWS, filepath.FromSlash(reproPath))) {
			reproPath = suggestUniqueReproPath(absWS, reproPath)
		}

		// Reject skip directives (both recipe-specific and generic directives like t.Skip / pytest.skip / xit).
		if hasAnySkip(content, req.SkipPatterns) || judge.ContainsSkipDirective(content, req.SkipPatterns) {
			lastReason = "reproduction test contains skip directive"
			lastFeedback = "Remove any test-skipping directive (e.g. t.Skip, pytest.skip, xit); the reproduction test must actually execute and fail on the buggy base commit."
			continue
		}

		// Deterministic Tree-sitter syntax gate BEFORE touching the sandbox.
		if syn := codemap.CheckSyntax(reproPath, []byte(content)); syn.Supported && !syn.Valid {
			lastReason = "syntax error in reproduction test"
			lastFeedback = syn.FormatErrors()
			continue
		}

		// Write candidate repro file temporarily, run in sealed sandbox, then clean up if rejected.
		absPath := filepath.Join(absWS, filepath.FromSlash(reproPath))
		if err := os.MkdirAll(filepath.Dir(absPath), 0o755); err != nil {
			return nil, "", err
		}
		if err := os.WriteFile(absPath, []byte(content), 0o644); err != nil {
			return nil, "", err
		}
		regFile, regOrig, regChanged := judge.RegisterReproInBuildConfig(absWS, reproPath)
		cleanupRepro := func() {
			_ = os.Remove(absPath)
			if regChanged && regFile != "" {
				_ = os.WriteFile(regFile, regOrig, 0o644)
			}
		}

		runRes, runErr := req.TestRunner(ctx, absWS)
		if runErr != nil {
			cleanupRepro()
			lastReason = fmt.Sprintf("sandbox execution error: %v", runErr)
			lastFeedback = lastReason
			continue
		}

		rec := core.ReproAttemptRecord{
			Attempt:      attempt,
			Step:         attempt,
			Phase:        "stage2_repro",
			TestPath:     reproPath,
			TestSource:   failureid.BoundSource(content, failureid.MaxPersistedSourceBytes),
			Command:      append([]string(nil), req.TestCommand...),
			SandboxImage: req.SandboxImage,
			ExitCode:     runRes.ExitCode,
			Output:       failureid.BoundOutput(runRes.Output, failureid.MaxPersistedOutputBytes),
			RecordedAt:   time.Now().UTC(),
		}

		// Reject tests reported as skipped by the test runner (generic output/count check) at Stage 2.
		if skipped, skipEvidence := detectSkippedTestOutput(runRes.Output); skipped {
			cleanupRepro()
			rec.Accepted = false
			rec.RejectedAs = "skipped_test"
			rec.FailureReason = fmt.Sprintf("test runner reported skipped test (%s)", skipEvidence)
			lastReason = rec.FailureReason
			lastFeedback = fmt.Sprintf("Your reproduction test was SKIPPED by the test runner (%s). Do not call t.Skip/pytest.skip/xit or conditionally skip when a resource is missing — write a test that actually executes and fails on the buggy base commit.", skipEvidence)
			if req.OnReproAttempt != nil {
				req.OnReproAttempt(rec)
			}
			continue
		}

		// Exit 127 = command/executable not found -> classify as not_executed, never unrelated.
		if runRes.ExitCode == 127 {
			cleanupRepro()
			rec.Accepted = false
			rec.RejectedAs = "not_executed"
			rec.FailureReason = "test command exited 127 (executable not found; test was not executed)"
			lastReason = rec.FailureReason
			lastFeedback = fmt.Sprintf("TEST NOT EXECUTED (exit 127): the test runner executable was not found. Salient output:\n%s", ExtractSalientFailure(runRes.Output, 1600))
			if req.OnReproAttempt != nil {
				req.OnReproAttempt(rec)
			}
			continue
		}

		// A repro that never ran (compile error, missing runner) is not an oracle problem.
		// Classify it before any oracle check so the feedback carries the compiler/runner output.
		if runRes.ExitCode != 0 {
			if notExec, why := failureid.DetectNotExecutedFailure(runRes.Output); notExec {
				cleanupRepro()
				rec.Accepted = false
				rec.RejectedAs = "not_executed"
				rec.FailureReason = "repro didn't run: " + why
				lastReason = rec.FailureReason
				lastFeedback = fmt.Sprintf("REPRO DIDN'T RUN: the test runner could not be invoked (%s). Use the repository's own test command and its declared dependencies.\nRunner output:\n%s", why, ExtractSalientFailure(runRes.Output, 2400))
				if req.OnReproAttempt != nil {
					req.OnReproAttempt(rec)
				}
				continue
			}
			if ident := failureid.ExtractFromOutput(runRes.Output, nil); ident.IsCompileOrSetupError {
				cleanupRepro()
				rec.Accepted = false
				rec.RejectedAs = "compile_or_setup_error"
				rec.FailureReason = "repro didn't run: compile/setup error: " + ident.CompileReason
				lastReason = rec.FailureReason
				lastFeedback = fmt.Sprintf("REPRO DIDN'T RUN (compile/setup error: %s). Fix EVERY compiler/parser error below and output a complete replacement file that builds against the repository's existing code.\nExact compiler output:\n%s", ident.CompileReason, ExtractSalientFailure(runRes.Output, 2400))
				if req.OnReproAttempt != nil {
					req.OnReproAttempt(rec)
				}
				continue
			}
		}

		if inverted, invReason := failureid.BaseFailureIsInvertedOracle(runRes.Output); inverted {
			cleanupRepro()
			rec.Accepted = false
			rec.RejectedAs = "inverted_raise_oracle"
			rec.FailureReason = invReason
			lastReason = invReason
			lastFeedback = fmt.Sprintf("Your reproduction test failed on base only because an exception was NOT raised (%s). Assert that the incident's observed bad outcome is ABSENT after the fix (concrete healthy behavior/state), not merely that an exception is raised or a >=1 count holds.", invReason)
			if req.OnReproAttempt != nil {
				req.OnReproAttempt(rec)
			}
			continue
		}

		if runRes.ExitCode == 0 {
			cleanupRepro()
			if runRes.CountOK && req.BaselineTestCount > 0 && runRes.TestCount <= req.BaselineTestCount {
				rec.RejectedAs = "not_executed"
				rec.FailureReason = fmt.Sprintf("repro file %q was not compiled or executed by the test runner (test count remained %d)", reproPath, runRes.TestCount)
				lastFeedback = rec.FailureReason + ". Place the test file in a directory and filename pattern discovered by `" + strings.Join(req.TestCommand, " ") + "`."
			} else {
				rec.RejectedAs = "passed_on_base"
				rec.FailureReason = "reproduction test PASSED on unpatched base commit"
				lastFeedback = "Your test PASSED on the buggy base commit. Make sure it triggers the exact failing input/code path and asserts the CORRECT behavior."
			}
			lastReason = rec.FailureReason
			if req.OnReproAttempt != nil {
				req.OnReproAttempt(rec)
			}
			continue
		}

		// Verify structured failure correspondence (hardened against test-name spoofing).
		if req.CorrespondenceCheckWithSource != nil || req.CorrespondenceCheck != nil {
			var corr failureid.CorrespondenceResult
			if req.CorrespondenceCheckWithSource != nil {
				corr = req.CorrespondenceCheckWithSource(ctx, runRes.Output, content, req.FailureIdentity)
			} else {
				corr = req.CorrespondenceCheck(ctx, runRes.Output)
			}
			rec.MatchedFacts = corr.MatchedFacts
			rec.MissingFacts = corr.MissingFacts
			if !corr.Matched {
				cleanupRepro()
				rec.Accepted = false
				rec.RejectedAs = corr.RejectedAs
				rec.FailureReason = corr.Reason
				lastReason = corr.Reason
				salient := ExtractSalientFailure(runRes.Output, 2200)
				switch corr.RejectedAs {
				case "environmental_failure":
					depInfo := req.DependencySummary
					if depInfo == "" {
						depInfo = "none (sealed sandbox)"
					}
					lastFeedback = fmt.Sprintf("ENVIRONMENTAL FAILURE (not the production bug): %s\nActive sandbox dependencies: %s\nExercise the production code directly in-process (e.g. httptest.NewServer, TestClient(app), supertest, or unit call) or connect only to the active sandbox dependencies listed above rather than an unstarted localhost server or unreachable external host.\nSalient output:\n%s", corr.Reason, depInfo, salient)
				case "compile_or_setup_error":
					lastFeedback = fmt.Sprintf("COMPILE / SYNTAX / RUNNER ERROR (%s): %s\nCheck the repository's build/test config and existing test conventions above, fix EVERY compiler/parser error below, and output a complete replacement file.\nExact compiler/runner output:\n%s", corr.RejectedAs, corr.Reason, ExtractSalientFailure(runRes.Output, 2400))
				case "not_executed":
					namingHint := ""
					if len(req.DiscoveredTestFiles) > 0 {
						namingHint = fmt.Sprintf("\nYour new test file MUST follow the exact directory and filename convention used by existing tests (e.g. %s) so the test runner discovers and executes it.", strings.Join(req.DiscoveredTestFiles[:min(3, len(req.DiscoveredTestFiles))], ", "))
					}
					lastFeedback = fmt.Sprintf("TEST NOT EXECUTED: %s%s\nSalient output:\n%s", corr.Reason, namingHint, salient)
				default:
					lastFeedback = fmt.Sprintf("Test failed for the wrong reason (%s): %s\nSalient test/compiler output:\n%s", corr.RejectedAs, corr.Reason, salient)
				}
				if req.OnReproAttempt != nil {
					req.OnReproAttempt(rec)
				}
				continue
			}
		}

		// Verify pass-on-last-known-good when a previous good revision exists.
		if req.LastGoodRevision != "" {
			lg, _ := fixagent.CheckReproOnLastGood(ctx, absWS, req.LastGoodRevision, reproPath, content, req.TestRunner)
			if lg.Checked && !lg.Passed && !lg.Inconclusive {
				cleanupRepro()
				rec.Accepted = false
				rec.RejectedAs = "failed_on_last_good"
				rec.FailureReason = fmt.Sprintf("repro test ALSO failed on last-known-good revision %s", req.LastGoodRevision)
				lastReason = rec.FailureReason
				salient := ExtractSalientFailure(lg.Output, 1800)
				lastFeedback = rec.FailureReason + ". Your test must PASS on the last-known-good code and FAIL only on the buggy commit.\nLast-good salient output:\n" + salient
				if req.OnReproAttempt != nil {
					req.OnReproAttempt(rec)
				}
				continue
			}
		}

		// Accepted! Leave the file in absWS? Clean up and return the artifact cleanly so callers control workspace state.
		cleanupRepro()
		rec.Accepted = true
		if req.OnReproAttempt != nil {
			req.OnReproAttempt(rec)
		}
		return &ReproArtifact{
			Path:       reproPath,
			Content:    content,
			BaseOutput: runRes.Output,
			BaseExit:   runRes.ExitCode,
		}, "", nil
	}

	return nil, lastReason, nil
}

func buildStage2Prompt(req ReproStageRequest) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Root Cause Hypothesis: %s\n", req.Localization.RootCauseHypothesis)
	if req.CrashVitals != "" {
		fmt.Fprintf(&b, "Crash Vitals: %s\n", req.CrashVitals)
	}
	if summary := req.FailureIdentity.Summary(); summary != "" {
		fmt.Fprintf(&b, "Incident Failure Facts: %s\n", summary)
	}
	if len(req.TestCommand) > 0 {
		fmt.Fprintf(&b, "Test Command: %s (baseline test count: %d)\n", strings.Join(req.TestCommand, " "), req.BaselineTestCount)
	}
	if req.DependencySummary != "" {
		fmt.Fprintf(&b, "Active Sandbox Dependencies: %s\n", req.DependencySummary)
	}
	if logs := strings.TrimSpace(req.LogTail); logs != "" {
		if len(logs) > 2500 {
			logs = logs[len(logs)-2500:]
		}
		fmt.Fprintf(&b, "\nError Log Tail:\n%s\n", logs)
	}

	// Include localized files cleanly (bounded).
	if req.RepoMap != nil {
		b.WriteString("\nLocalized Source Files:\n")
		chars := 0
		for _, loc := range req.Localization.Locations {
			lines, ok := req.RepoMap.FileLines[loc.File]
			if !ok {
				continue
			}
			var snippet string
			if len(lines) <= 200 {
				snippet, _ = req.RepoMap.ReadRange(loc.File, 1, len(lines))
			} else if loc.StartLine > 0 && loc.EndLine >= loc.StartLine {
				s := loc.StartLine - 20
				if s < 1 {
					s = 1
				}
				e := loc.EndLine + 20
				snippet, _ = req.RepoMap.ReadRange(loc.File, s, e)
			} else {
				snippet, _ = req.RepoMap.ReadRange(loc.File, 1, 180)
			}
			if chars+len(snippet) > 14000 {
				break
			}
			chars += len(snippet)
			b.WriteString(snippet)
			b.WriteString("\n")
		}

		// Include root build/test runner config files (bounded) so the model matches exact compiler/runner syntax.
		cfgChars := 0
		cfgShown := 0
		for _, f := range req.RepoMap.Files {
			if !isBuildOrTestConfigFile(f) {
				continue
			}
			if rng, err := req.RepoMap.ReadRange(f, 1, 80); err == nil {
				if cfgChars+len(rng) > 5500 {
					break
				}
				if cfgShown == 0 {
					b.WriteString("\nProject Build & Test Runner Configuration:\n")
				}
				b.WriteString(rng)
				b.WriteString("\n")
				cfgChars += len(rng)
				cfgShown++
				if cfgShown >= 4 {
					break
				}
			}
		}

		// Show test bootstrap/helper files (e.g. conftest, spec_helper, test_helper, setup) first,
		// then 1-2 existing test files (up to 100 lines) so the model sees exact app initialization,
		// DB/fixture wiring, module loading, and runner conventions without hitting setup errors.
		shownTests := 0
		shownSet := map[string]bool{}
		writeTestRef := func(f string, maxLines int) {
			if shownSet[f] {
				return
			}
			if shownTests == 0 {
				b.WriteString("\nExisting Test & Fixture Convention Reference (do NOT modify these files; create a NEW file):\n")
			}
			if rng, err := req.RepoMap.ReadRange(f, 1, maxLines); err == nil {
				b.WriteString(rng)
				b.WriteString("\n")
				shownSet[f] = true
				shownTests++
			}
		}
		for _, f := range req.RepoMap.Files {
			if isTestBootstrapFile(f) {
				writeTestRef(f, 100)
				if shownTests >= 2 {
					break
				}
			}
		}
		for _, f := range req.RepoMap.Files {
			if req.FrozenTestFiles[f] || isLikelyTestFile(f) {
				writeTestRef(f, 100)
				if shownTests >= 4 {
					break
				}
			}
		}
	}

	// Include discovered build/test configuration files from the repo root so the model follows
	// exact test roots, transforms, markers, crate layout (e.g. binary vs lib), and build targets.
	if req.WorkspaceDir != "" {
		cfgNames := []string{
			"pyproject.toml", "pytest.ini", "setup.cfg",
			"jest.config.js", "jest.config.ts", "jest.config.cjs", "jest.config.mjs", "vitest.config.ts", "package.json",
			"Cargo.toml", "CMakeLists.txt", "pom.xml", "build.gradle", "go.mod", "Gemfile",
		}
		shownCfg := 0
		for _, name := range cfgNames {
			data, rerr := os.ReadFile(filepath.Join(req.WorkspaceDir, name))
			if rerr != nil || len(data) == 0 {
				continue
			}
			if shownCfg == 0 {
				b.WriteString("\nRepository Build/Test Configuration (follow these conventions, markers, and targets):\n")
			}
			body := strings.TrimSpace(string(data))
			if len(body) > 1500 {
				body = body[:1500] + "\n... (truncated)"
			}
			fmt.Fprintf(&b, "--- %s ---\n%s\n", name, body)
			shownCfg++
			if shownCfg >= 2 {
				break
			}
		}
		// Include top-level src/ layout as generic workspace evidence (no per-language hardcoding).
		if entries, rerr := os.ReadDir(filepath.Join(req.WorkspaceDir, "src")); rerr == nil && len(entries) > 0 {
			var names []string
			for _, e := range entries {
				names = append(names, e.Name())
				if len(names) >= 12 {
					break
				}
			}
			fmt.Fprintf(&b, "Workspace src/ entries: %s\n", strings.Join(names, ", "))
		}
	}
	if len(req.DiscoveredTestFiles) > 0 {
		limit := len(req.DiscoveredTestFiles)
		if limit > 8 {
			limit = 8
		}
		fmt.Fprintf(&b, "\nExisting Test Files (place your new test alongside these): %s\n", strings.Join(req.DiscoveredTestFiles[:limit], ", "))
	}

	b.WriteString("\nWrite ONE new reproduction test file that exercises the real production code, fails on base with the incident failure, and will pass once the bug is fixed.\n")
	return b.String()
}

var (
	rePathLine  = regexp.MustCompile("(?im)^[\\s#*>_-]*(?:\\*\\*)?(?:PATH|FILE)(?:\\*\\*)?:\\s*(?:\\*\\*)?`?([^\\s`*\"']+)(?:\\*\\*)?`?\\s*$")
	reCodeFence = regexp.MustCompile("(?s)```([^\\n]*)\\n(.*?)```")
)

func parsePlainTextFileBlock(text string, rm *codemap.RepoMap) (string, string, error) {
	cm := reCodeFence.FindStringSubmatch(text)
	if len(cm) < 3 || strings.TrimSpace(cm[2]) == "" {
		return "", "", fmt.Errorf("missing fenced code block with test source in response")
	}
	langHint := strings.ToLower(strings.TrimSpace(cm[1]))
	code := cm[2]

	if pm := rePathLine.FindStringSubmatch(text); len(pm) >= 2 {
		return strings.TrimSpace(pm[1]), code, nil
	}

	// Lenient fallback: infer a new test path from the repository's existing test files
	// so small models that omit the PATH: header are not rejected on formatting alone.
	if rm != nil {
		for _, f := range rm.Files {
			if isLikelyTestFile(f) {
				dir := filepath.Dir(f)
				ext := filepath.Ext(f)
				baseName := "test_sentinel_repro" + ext
				if strings.HasSuffix(f, "_test.go") {
					baseName = "sentinel_repro_test.go"
				} else if strings.HasSuffix(f, ".test.ts") {
					baseName = "sentinel_repro.test.ts"
				} else if strings.HasSuffix(f, ".test.js") {
					baseName = "sentinel_repro.test.js"
				} else if strings.HasSuffix(f, "_spec.rb") {
					baseName = "sentinel_repro_spec.rb"
				}
				return filepath.ToSlash(filepath.Join(dir, baseName)), code, nil
			}
		}
	}
	if langHint != "" {
		return "sentinel_repro_test." + langHint, code, nil
	}
	return "", "", fmt.Errorf("missing 'PATH: <relative/path>' header in response")
}

func fileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

func suggestUniqueReproPath(absWS, rel string) string {
	ext := filepath.Ext(rel)
	base := strings.TrimSuffix(rel, ext)
	for i := 1; i <= 20; i++ {
		cand := fmt.Sprintf("%s_sentinel_repro_%d%s", base, i, ext)
		if !fileExists(filepath.Join(absWS, filepath.FromSlash(cand))) {
			return cand
		}
	}
	return base + "_sentinel_repro" + ext
}

func hasAnySkip(content string, patterns []string) bool {
	low := strings.ToLower(content)
	for _, p := range patterns {
		if p != "" && strings.Contains(low, strings.ToLower(p)) {
			return true
		}
	}
	return false
}

var (
	rePytestSkipped = regexp.MustCompile(`(?i)\b[1-9]\d*\s+skipped\b`)
	reJUnitSkipped  = regexp.MustCompile(`(?i)Skipped:\s*[1-9]\d*\b`)
	reCargoIgnored  = regexp.MustCompile(`(?i)\b[1-9]\d*\s+ignored\b`)
	rePendingCount  = regexp.MustCompile(`(?i)\b[1-9]\d*\s+pending\b`)
)

func detectSkippedTestOutput(output string) (bool, string) {
	if strings.Contains(output, "--- SKIP:") {
		return true, "--- SKIP:"
	}
	if m := rePytestSkipped.FindString(output); m != "" {
		return true, m
	}
	if m := reJUnitSkipped.FindString(output); m != "" {
		return true, m
	}
	if m := reCargoIgnored.FindString(output); m != "" {
		return true, m
	}
	if m := rePendingCount.FindString(output); m != "" {
		return true, m
	}
	return false, ""
}


func isTestBootstrapFile(path string) bool {
	p := strings.ToLower(filepath.ToSlash(path))
	base := filepath.Base(p)
	inTestDir := strings.Contains(p, "/test") || strings.Contains(p, "/spec") || strings.HasPrefix(p, "test") || strings.HasPrefix(p, "spec")
	if strings.Contains(base, "conftest") || strings.Contains(base, "spec_helper") || strings.Contains(base, "test_helper") {
		return true
	}
	return inTestDir && (strings.Contains(base, "helper") || strings.Contains(base, "setup") || strings.Contains(base, "fixture"))
}

func isBuildOrTestConfigFile(path string) bool {
	if strings.Contains(filepath.ToSlash(path), "/") {
		return false
	}
	low := strings.ToLower(path)
	switch {
	case low == "package.json" || low == "pom.xml" || low == "cargo.toml" || low == "pyproject.toml" || low == "pytest.ini" || low == "go.mod" || low == "cmakelists.txt" || low == "gemfile":
		return true
	case strings.HasPrefix(low, "tsconfig") || strings.HasPrefix(low, "jest.config") || strings.HasPrefix(low, "babel.config") || strings.HasPrefix(low, "vitest.config") || strings.HasPrefix(low, "build.gradle"):
		return true
	}
	return false
}
