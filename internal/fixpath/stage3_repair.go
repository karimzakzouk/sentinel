package fixpath

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"

	"github.com/karimzakzouk/sentinel/internal/codemap"
	"github.com/karimzakzouk/sentinel/internal/fixagent"
	"github.com/karimzakzouk/sentinel/internal/judge"
	"github.com/karimzakzouk/sentinel/internal/llm"
)

// EditFormat represents the plain-text edit format requested from the model.
type EditFormat string

const (
	EditFormatWholeFile     EditFormat = "whole_file"
	EditFormatSearchReplace EditFormat = "search_replace"
)

// RepairRequest carries the focused, minimal context for Stage 3 candidate generation.
type RepairRequest struct {
	IncidentID           string
	BaseRepoDir          string
	RepoMap              *codemap.RepoMap
	Localization         LocalizationResult
	CrashVitals          string
	LogTail              string
	RecentDeployDiff     string
	ReproPath            string
	ReproContent         string
	ReproBaseOutput      string
	FrozenTestFiles      map[string]bool
	SkipPatterns         []string
	NumCandidates        int                 // default 4
	MaxRetries           int                 // syntax/apply retries per candidate (default 2)
	TestRunner           fixagent.TestRunner // optional sandbox test runner for bounded test-failure feedback
	MaxTestFeedbackIters int                 // bounded test-failure repair iterations per candidate (default 2)
}

// RepairCandidate is one syntax-valid, diff-extracted candidate patch produced by Stage 3.
type RepairCandidate struct {
	Index        int
	Summary      string
	CodePatch    string
	EditedFiles  []string
	EditFormat   EditFormat
	SyntaxValid  bool
	ApplyRetries int
}

// GenerateCandidates runs Stage 3: produces up to K syntax-valid plain-text candidate patches
// without JSON/function-calling for edits. Adapts edit format empirically on apply failures
// and enforces the deterministic Tree-sitter syntax gate before returning any candidate.
func GenerateCandidates(ctx context.Context, prov llm.Provider, req RepairRequest) ([]RepairCandidate, EditFormat, error) {
	if prov == nil {
		return nil, EditFormatWholeFile, fmt.Errorf("repair stage requires an LLM provider")
	}
	k := req.NumCandidates
	if k <= 0 {
		k = 4
	}
	maxRetries := req.MaxRetries
	if maxRetries <= 0 {
		maxRetries = 2
	}

	initialFormat := chooseInitialEditFormat(req.RepoMap, req.Localization)
	usedFormat := initialFormat
	baseContext := buildStage3Context(req)
	temps := candidateTemperatures(k)

	// Run candidate 0 first (temp=0) so we can empirically detect SEARCH/REPLACE apply failures
	// and adapt the format for the remaining K-1 parallel candidates (never based on model name).
	results := make([]*RepairCandidate, k)
	firstCand, firstApplyFailed, firstErr := generateOneCandidate(ctx, prov, req, baseContext, 1, temps[0], initialFormat, maxRetries)
	if firstErr != nil && isBudgetOrCancel(firstErr) {
		return nil, usedFormat, firstErr
	}
	results[0] = firstCand

	restFormat := initialFormat
	if restFormat == EditFormatSearchReplace && firstApplyFailed {
		restFormat = EditFormatWholeFile
		usedFormat = EditFormatWholeFile
	}

	if k > 1 && ctx.Err() == nil {
		var wg sync.WaitGroup
		for i := 1; i < k; i++ {
			idx := i
			wg.Add(1)
			go func() {
				defer wg.Done()
				cand, _, _ := generateOneCandidate(ctx, prov, req, baseContext, idx+1, temps[idx], restFormat, maxRetries)
				results[idx] = cand
			}()
		}
		wg.Wait()
	}

	var candidates []RepairCandidate
	for _, c := range results {
		if c != nil {
			candidates = append(candidates, *c)
		}
	}
	return candidates, usedFormat, nil
}

func candidateTemperatures(k int) []float64 {
	schedule := []float64{0.0, 0.25, 0.45, 0.65, 0.75, 0.85}
	out := make([]float64, k)
	for i := 0; i < k; i++ {
		if i < len(schedule) {
			out[i] = schedule[i]
		} else {
			out[i] = 0.7
		}
	}
	return out
}

func chooseInitialEditFormat(rm *codemap.RepoMap, loc LocalizationResult) EditFormat {
	if rm == nil || len(loc.Locations) == 0 {
		return EditFormatWholeFile
	}
	maxLines := 0
	for _, l := range loc.Locations {
		if lines, ok := rm.FileLines[l.File]; ok && len(lines) > maxLines {
			maxLines = len(lines)
		}
	}
	if maxLines > 200 {
		return EditFormatSearchReplace
	}
	return EditFormatWholeFile
}

func generateOneCandidate(
	ctx context.Context,
	prov llm.Provider,
	req RepairRequest,
	baseContext string,
	candIdx int,
	temp float64,
	format EditFormat,
	maxRetries int,
) (*RepairCandidate, bool, error) {
	wsDir, err := os.MkdirTemp("", fmt.Sprintf("sentinel-cand-%d-*", candIdx))
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = os.RemoveAll(wsDir) }()
	if err := judge.SnapshotBaseRepo(ctx, req.BaseRepoDir, wsDir); err != nil {
		return nil, false, err
	}

	curFormat := format
	feedback := ""
	anyApplyFailure := false
	maxTestIters := req.MaxTestFeedbackIters
	if maxTestIters <= 0 {
		maxTestIters = 2
	}
	testItersUsed := 0
	var lastSyntaxValid *RepairCandidate
	totalBudget := maxRetries + maxTestIters + 1

	for attempt := 0; attempt < totalBudget; attempt++ {
		// Reset workspace before each retry so partial edits don't accumulate.
		if attempt > 0 {
			_ = os.RemoveAll(wsDir)
			if err := os.MkdirAll(wsDir, 0o755); err != nil {
				return nil, anyApplyFailure, err
			}
			if err := judge.SnapshotBaseRepo(ctx, req.BaseRepoDir, wsDir); err != nil {
				return nil, anyApplyFailure, err
			}
		}

		sysPrompt := repairSystemPrompt(curFormat)
		userPrompt := baseContext
		if feedback != "" {
			userPrompt += "\n\nPrevious edit attempt failed:\n" + feedback + "\nProvide the corrected edit."
		}

		resp, err := prov.Chat(ctx, llm.ChatRequest{
			Messages: []llm.Message{
				{Role: llm.RoleSystem, Content: sysPrompt},
				{Role: llm.RoleUser, Content: userPrompt},
			},
			Temperature: temp,
		})
		if err != nil {
			return nil, anyApplyFailure, err
		}

		edits, summary, parseErr := parsePlainTextEdits(resp.Message.Content, curFormat, req.RepoMap)
		if parseErr != nil {
			anyApplyFailure = true
			if curFormat == EditFormatSearchReplace {
				curFormat = EditFormatWholeFile
			}
			feedback = fmt.Sprintf("Could not parse edit (%v). Follow the exact FILE: format.", parseErr)
			continue
		}

		// Apply edits + check frozen tests + deterministic Tree-sitter syntax gate.
		var editedFiles []string
		var syntaxErrors []string
		var applyErrors []string

		for _, ed := range edits {
			rel := filepath.ToSlash(filepath.Clean(strings.TrimPrefix(ed.File, "./")))
			if req.FrozenTestFiles[rel] || rel == req.ReproPath {
				applyErrors = append(applyErrors, fmt.Sprintf("cannot modify frozen test file %q; fix production code only", rel))
				continue
			}
			absPath := filepath.Join(wsDir, filepath.FromSlash(rel))
			origBytes, rerr := os.ReadFile(absPath)
			if rerr != nil {
				applyErrors = append(applyErrors, fmt.Sprintf("file %q does not exist in repo", rel))
				continue
			}

			var updated string
			if ed.WholeFile != "" {
				updated = ed.WholeFile
			} else {
				var aerr error
				updated, aerr = applyLenientSearchReplace(string(origBytes), ed.Blocks, rel)
				if aerr != nil {
					applyErrors = append(applyErrors, aerr.Error())
					anyApplyFailure = true
					continue
				}
			}

			// Deterministic Tree-sitter syntax gate BEFORE running any tests!
			if syn := codemap.CheckSyntax(rel, []byte(updated)); syn.Supported && !syn.Valid {
				syntaxErrors = append(syntaxErrors, fmt.Sprintf("%s: %s", rel, syn.FormatErrors()))
				continue
			}

			if err := os.WriteFile(absPath, []byte(updated), 0o644); err != nil {
				applyErrors = append(applyErrors, err.Error())
				continue
			}
			editedFiles = append(editedFiles, rel)
		}

		if len(applyErrors) > 0 {
			if curFormat == EditFormatSearchReplace {
				curFormat = EditFormatWholeFile
			}
			feedback = "Edit apply failed:\n" + strings.Join(applyErrors, "\n")
			continue
		}
		if len(syntaxErrors) > 0 {
			feedback = "Deterministic syntax check failed:\n" + strings.Join(syntaxErrors, "\n")
			continue
		}

		diffOut, diffErr := gitDiffTracked(ctx, wsDir)
		if diffErr != nil || strings.TrimSpace(diffOut) == "" {
			feedback = "Your edit produced no changes to any tracked file. Output the actual fix."
			continue
		}

		cand := &RepairCandidate{
			Index:        candIdx,
			Summary:      summary,
			CodePatch:    diffOut,
			EditedFiles:  editedFiles,
			EditFormat:   curFormat,
			SyntaxValid:  true,
			ApplyRetries: attempt,
		}
		lastSyntaxValid = cand

		// Bounded test-failure feedback loop: run the repro + test suite against this
		// syntax-valid candidate and feed back the salient failure if tests still fail.
		if req.TestRunner != nil && req.ReproPath != "" && req.ReproContent != "" && testItersUsed < maxTestIters {
			testItersUsed++
			reproAbs := filepath.Join(wsDir, filepath.FromSlash(req.ReproPath))
			_ = os.MkdirAll(filepath.Dir(reproAbs), 0o755)
			if werr := os.WriteFile(reproAbs, []byte(req.ReproContent), 0o644); werr == nil {
				regFile, regOrig, regChanged := judge.RegisterReproInBuildConfig(wsDir, req.ReproPath)
				runRes, rerr := req.TestRunner(ctx, wsDir)
				_ = os.Remove(reproAbs)
				if regChanged && regFile != "" {
					_ = os.WriteFile(regFile, regOrig, 0o644)
				}
				if rerr == nil && runRes.ExitCode == 0 {
					return cand, anyApplyFailure, nil
				}
				if rerr == nil && runRes.ExitCode != 0 && testItersUsed < maxTestIters {
					salient := ExtractSalientFailure(runRes.Output, 2000)
					feedback = fmt.Sprintf("Your candidate patch failed the test suite (exit %d):\n%s\nFix the root cause so both the reproduction test and existing tests pass.", runRes.ExitCode, salient)
					continue
				}
			}
		}

		return cand, anyApplyFailure, nil
	}

	return lastSyntaxValid, anyApplyFailure, nil
}

func repairSystemPrompt(format EditFormat) string {
	base := "You are a root-cause software repair engineer. Fix the underlying bug cleanly in production code—do NOT silence errors, swallow exceptions, modify test files, or hardcode special cases. Keep the diff strictly minimal: change ONLY what is required to fix the reproduced incident; do NOT add speculative input validations, defensive null/blank checks on unrelated fields, or unrelated refactors, even inside the same method. "
	if format == EditFormatSearchReplace {
		return base + "Output plain text ONLY (no JSON, no tool calls). Start with SUMMARY: <one line>, then one or more blocks:\n" +
			"FILE: <relative/path>\n" +
			"<<<<<<< SEARCH\n<exact lines from the file>\n=======\n<replacement lines>\n>>>>>>> REPLACE"
	}
	return base + "Output plain text ONLY (no JSON, no tool calls). Start with SUMMARY: <one line>, then for each modified file:\n" +
		"FILE: <relative/path>\n" +
		"```<lang>\n<complete updated file content>\n```"
}

func buildStage3Context(req RepairRequest) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Root Cause Hypothesis: %s\n", req.Localization.RootCauseHypothesis)
	if req.CrashVitals != "" {
		fmt.Fprintf(&b, "Crash Vitals: %s\n", req.CrashVitals)
	}
	if diff := strings.TrimSpace(req.RecentDeployDiff); diff != "" {
		if len(diff) > 2500 {
			diff = diff[:2500] + "\n... (diff truncated)"
		}
		fmt.Fprintf(&b, "\nRecent Deploy Diff:\n%s\n", diff)
	}
	if logs := strings.TrimSpace(req.LogTail); logs != "" {
		if len(logs) > 2500 {
			logs = logs[len(logs)-2500:]
		}
		fmt.Fprintf(&b, "\nError Log Tail:\n%s\n", logs)
	}
	if req.ReproContent != "" {
		repro := req.ReproContent
		if len(repro) > 3000 {
			repro = repro[:3000] + "\n... (truncated)"
		}
		fmt.Fprintf(&b, "\nFailing Reproduction Test (%s):\n%s\n", req.ReproPath, repro)
	}
	if out := strings.TrimSpace(req.ReproBaseOutput); out != "" {
		fmt.Fprintf(&b, "\nFailing Test Output on Base:\n%s\n", ExtractSalientFailure(out, 2000))
	}

	if req.RepoMap != nil {
		// Compact repo map (~900 tokens)
		seedFiles := make([]string, 0, len(req.Localization.Locations))
		for _, l := range req.Localization.Locations {
			seedFiles = append(seedFiles, l.File)
		}
		b.WriteString("\n")
		b.WriteString(req.RepoMap.RenderMap(seedFiles, 900))

		// Full content (or focused ranges) of localized files + callers/callees.
		b.WriteString("\nLocalized Files to Edit:\n")
		chars := 0
		seenFiles := map[string]bool{}
		for _, loc := range req.Localization.Locations {
			if seenFiles[loc.File] {
				continue
			}
			seenFiles[loc.File] = true
			lines, ok := req.RepoMap.FileLines[loc.File]
			if !ok {
				continue
			}
			var snippet string
			if len(lines) <= 250 {
				snippet, _ = req.RepoMap.ReadRange(loc.File, 1, len(lines))
			} else if loc.StartLine > 0 && loc.EndLine >= loc.StartLine {
				s := loc.StartLine - 40
				if s < 1 {
					s = 1
				}
				e := loc.EndLine + 40
				snippet, _ = req.RepoMap.ReadRange(loc.File, s, e)
			} else {
				snippet, _ = req.RepoMap.ReadRange(loc.File, 1, 220)
			}
			if chars+len(snippet) > 16000 {
				break
			}
			chars += len(snippet)
			b.WriteString(snippet)
			b.WriteString("\n")
			if loc.Symbol != "" {
				callers := req.RepoMap.FindCallers(loc.Symbol, 8)
				if !strings.HasPrefix(callers, "no callers") {
					b.WriteString(callers)
					b.WriteString("\n")
				}
			}
		}
	}
	return b.String()
}

type searchReplaceBlock struct {
	Search  string
	Replace string
}

type parsedFileEdit struct {
	File      string
	WholeFile string
	Blocks    []searchReplaceBlock
}

var (
	reSummaryLine = regexp.MustCompile(`(?im)^SUMMARY:\s*(.+)$`)
	reFileHeader  = regexp.MustCompile("(?im)^[\\s#*>_-]*(?:\\*\\*)?(?:FILE|PATH)(?:\\*\\*)?:\\s*(?:\\*\\*)?`?([^\\s`*\"']+)(?:\\*\\*)?`?\\s*$")
	reSRBlock     = regexp.MustCompile(`(?s)<<<<<<<\s*SEARCH\r?\n(.*?)\r?\n=======\r?\n(.*?)\r?\n>>>>>>>\s*REPLACE`)
)

func parsePlainTextEdits(text string, format EditFormat, rm *codemap.RepoMap) ([]parsedFileEdit, string, error) {
	summary := "fix root cause"
	if m := reSummaryLine.FindStringSubmatch(text); len(m) == 2 {
		summary = strings.TrimSpace(m[1])
	}

	// Split by FILE: headers.
	locs := reFileHeader.FindAllStringSubmatchIndex(text, -1)
	if len(locs) == 0 {
		return nil, summary, fmt.Errorf("no 'FILE: <path>' header found")
	}

	var edits []parsedFileEdit
	for i, loc := range locs {
		rawPath := strings.TrimSpace(text[loc[2]:loc[3]])
		resolved := resolveRepoFile(rawPath, rm)
		if resolved == "" {
			resolved = filepath.ToSlash(filepath.Clean(strings.TrimPrefix(rawPath, "./")))
		}
		secStart := loc[1]
		secEnd := len(text)
		if i+1 < len(locs) {
			secEnd = locs[i+1][0]
		}
		section := text[secStart:secEnd]

		// Try SEARCH/REPLACE blocks first if present (regardless of requested format—lenient!).
		srMatches := reSRBlock.FindAllStringSubmatch(section, -1)
		if len(srMatches) > 0 {
			var blocks []searchReplaceBlock
			for _, m := range srMatches {
				blocks = append(blocks, searchReplaceBlock{Search: m[1], Replace: m[2]})
			}
			edits = append(edits, parsedFileEdit{File: resolved, Blocks: blocks})
			continue
		}

		// Otherwise extract fenced code block as whole-file replacement.
		cm := reCodeFence.FindStringSubmatch(section)
		if len(cm) >= 3 && strings.TrimSpace(cm[2]) != "" {
			edits = append(edits, parsedFileEdit{File: resolved, WholeFile: cm[2]})
			continue
		}
	}

	if len(edits) == 0 {
		return nil, summary, fmt.Errorf("no code block or SEARCH/REPLACE block found after FILE: header")
	}
	return edits, summary, nil
}

// applyLenientSearchReplace applies SEARCH/REPLACE blocks with exact match first,
// then whitespace/indentation-normalized line matching (lessons from fix-proposer-small-models).
func applyLenientSearchReplace(orig string, blocks []searchReplaceBlock, displayPath string) (string, error) {
	cur := strings.ReplaceAll(orig, "\r\n", "\n")
	for idx, blk := range blocks {
		search := strings.ReplaceAll(blk.Search, "\r\n", "\n")
		replace := strings.ReplaceAll(blk.Replace, "\r\n", "\n")

		// 1. Exact unique match
		if cnt := strings.Count(cur, search); cnt == 1 {
			cur = strings.Replace(cur, search, replace, 1)
			continue
		} else if cnt > 1 {
			return "", fmt.Errorf("SEARCH block #%d matched %d locations in %s; include more surrounding context", idx+1, cnt, displayPath)
		}

		// 2. Whitespace-trimmed line-by-line match
		origLines := strings.Split(cur, "\n")
		searchLines := strings.Split(search, "\n")
		var matchStarts []int
		for i := 0; i <= len(origLines)-len(searchLines); i++ {
			ok := true
			for j := range searchLines {
				if strings.TrimSpace(origLines[i+j]) != strings.TrimSpace(searchLines[j]) {
					ok = false
					break
				}
			}
			if ok {
				matchStarts = append(matchStarts, i)
			}
		}
		if len(matchStarts) == 1 {
			start := matchStarts[0]
			repLines := strings.Split(replace, "\n")
			out := make([]string, 0, len(origLines)-len(searchLines)+len(repLines))
			out = append(out, origLines[:start]...)
			out = append(out, repLines...)
			out = append(out, origLines[start+len(searchLines):]...)
			cur = strings.Join(out, "\n")
			continue
		}
		return "", fmt.Errorf("SEARCH block #%d not found in %s", idx+1, displayPath)
	}
	return cur, nil
}

func gitDiffTracked(ctx context.Context, dir string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", "-C", dir, "diff", "--no-color", "--binary")
	out, err := cmd.Output()
	return string(out), err
}
