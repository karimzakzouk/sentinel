package fixpath

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/karimzakzouk/sentinel/internal/codemap"
	"github.com/karimzakzouk/sentinel/internal/failureid"
	"github.com/karimzakzouk/sentinel/internal/llm"
)

// CandidateLocation is a ranked file/symbol location identified by Stage 1 localization.
type CandidateLocation struct {
	File      string `json:"file"`
	Symbol    string `json:"symbol,omitempty"`
	StartLine int    `json:"start_line,omitempty"`
	EndLine   int    `json:"end_line,omitempty"`
	Rationale string `json:"rationale,omitempty"`
}

// LocalizationRequest carries all Stage 1 inputs (seeded evidence + RepoMap).
type LocalizationRequest struct {
	IncidentID       string
	RepoMap          *codemap.RepoMap
	FailureIdentity  failureid.FailureIdentity
	CapturedRequest  *CapturedRequest
	RootCauseDefect  string
	CrashVitals      string
	LogTail          string
	RecentDeployDiff string
	MaxSteps         int
}

// LocalizationResult is the ranked output of Stage 1.
type LocalizationResult struct {
	Locations           []CandidateLocation
	RootCauseHypothesis string
	SeedFiles           []string
	Steps               int
}

var reDiffFile = regexp.MustCompile(`(?m)^diff --git a/(\S+) b/(\S+)`)

// CollectSeedFiles gathers starting anchor files from stack frames, deploy diff, and eBPF route.
func CollectSeedFiles(rm *codemap.RepoMap, failID failureid.FailureIdentity, recentDiff string, capReq *CapturedRequest) []string {
	seen := map[string]bool{}
	var seeds []string
	add := func(p string) {
		clean := filepath.ToSlash(filepath.Clean(strings.TrimSpace(p)))
		if clean == "" || clean == "." || seen[clean] {
			return
		}
		if rm != nil {
			if _, ok := rm.FileLines[clean]; !ok {
				// Suffix match against indexed repo files
				matched := ""
				for _, f := range rm.Files {
					if strings.HasSuffix(f, "/"+clean) || strings.HasSuffix(clean, "/"+f) {
						matched = f
						break
					}
				}
				if matched == "" {
					return
				}
				clean = matched
			}
		}
		if !seen[clean] {
			seen[clean] = true
			seeds = append(seeds, clean)
		}
	}

	for _, fr := range failID.ProjectFrames {
		add(fr.File)
	}
	for _, m := range reDiffFile.FindAllStringSubmatch(recentDiff, -1) {
		if len(m) == 3 {
			add(m[2])
		}
	}
	if capReq != nil && capReq.Path != "" && rm != nil {
		// Search for route path literal (without query string)
		routePath := capReq.Path
		if idx := strings.IndexByte(routePath, '?'); idx >= 0 {
			routePath = routePath[:idx]
		}
		if len(routePath) >= 2 {
			for _, f := range rm.Files {
				for _, line := range rm.FileLines[f] {
					if strings.Contains(line, routePath) {
						add(f)
						break
					}
				}
			}
		}
	}
	return seeds
}

// Localize runs Stage 1: seeded, read-only structured localization using the Tree-sitter RepoMap
// and bounded navigation tools (inspect_symbol, find_callers, find_callees, read_range, search).
// Falls back cleanly to single-shot plain-text localization if tool calling fails (e.g. small models).
func Localize(ctx context.Context, prov llm.Provider, req LocalizationRequest) (LocalizationResult, error) {
	maxSteps := req.MaxSteps
	if maxSteps <= 0 {
		maxSteps = 8
	}
	seeds := CollectSeedFiles(req.RepoMap, req.FailureIdentity, req.RecentDeployDiff, req.CapturedRequest)
	repoMapText := ""
	if req.RepoMap != nil {
		repoMapText = req.RepoMap.RenderMap(seeds, 1500)
	}

	evidenceBlock := buildStage1Evidence(req, seeds, repoMapText)
	if prov == nil {
		return fallbackLocalization(seeds, req.RepoMap, req.RootCauseDefect, 0), nil
	}

	tools := []llm.ToolDef{
		{
			Name:        "inspect_symbol",
			Description: "Show the full numbered source code of a function, method, class, or type definition.",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"name": map[string]any{"type": "string", "description": "Symbol name"},
					"file": map[string]any{"type": "string", "description": "Optional file path hint"},
				},
				"required": []string{"name"},
			},
		},
		{
			Name:        "find_callers",
			Description: "Find all files, lines, and enclosing symbols that reference or call a symbol.",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"symbol": map[string]any{"type": "string"},
				},
				"required": []string{"symbol"},
			},
		},
		{
			Name:        "find_callees",
			Description: "Find project symbols called/referenced inside a symbol's body.",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"symbol": map[string]any{"type": "string"},
					"file":   map[string]any{"type": "string"},
				},
				"required": []string{"symbol"},
			},
		},
		{
			Name:        "read_range",
			Description: "Read a bounded 1-indexed line range from a repository file.",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"path":       map[string]any{"type": "string"},
					"start_line": map[string]any{"type": "integer"},
					"end_line":   map[string]any{"type": "integer"},
				},
				"required": []string{"path"},
			},
		},
		{
			Name:        "search",
			Description: "Case-insensitive substring search across repository files.",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"query":       map[string]any{"type": "string"},
					"path_prefix": map[string]any{"type": "string"},
				},
				"required": []string{"query"},
			},
		},
		{
			Name:        "submit_localization",
			Description: "Submit the ranked list of candidate bug locations and your root-cause hypothesis.",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"root_cause_hypothesis": map[string]any{"type": "string"},
					"locations": map[string]any{
						"type": "array",
						"items": map[string]any{
							"type": "object",
							"properties": map[string]any{
								"file":       map[string]any{"type": "string"},
								"symbol":     map[string]any{"type": "string"},
								"start_line": map[string]any{"type": "integer"},
								"end_line":   map[string]any{"type": "integer"},
								"rationale":  map[string]any{"type": "string"},
							},
							"required": []string{"file"},
						},
					},
				},
				"required": []string{"locations", "root_cause_hypothesis"},
			},
		},
	}

	sysPrompt := "You are a read-only root-cause localizer. " +
		"Your job is ONLY to locate the true root cause of the production incident—do NOT write patches yet. " +
		"The stack trace or error log is a starting seed, NOT a boundary: the root cause often lives in a caller, callee, middleware, or config file. " +
		"Use inspect_symbol, find_callers, find_callees, read_range, and search to trace the defect, then call submit_localization with up to 5 ranked candidate locations."

	msgs := []llm.Message{
		{Role: llm.RoleSystem, Content: sysPrompt},
		{Role: llm.RoleUser, Content: evidenceBlock},
	}

	inspectedFiles := append([]string(nil), seeds...)
	addInspected := func(f string) {
		clean := filepath.ToSlash(filepath.Clean(strings.TrimSpace(f)))
		if clean == "" || clean == "." {
			return
		}
		if req.RepoMap != nil {
			if _, ok := req.RepoMap.FileLines[clean]; !ok {
				return
			}
		}
		for _, e := range inspectedFiles {
			if e == clean {
				return
			}
		}
		inspectedFiles = append(inspectedFiles, clean)
	}

	for step := 1; step <= maxSteps; step++ {
		resp, err := prov.Chat(ctx, llm.ChatRequest{
			Messages:    msgs,
			Tools:       tools,
			Temperature: 0,
		})
		if err != nil {
			// If tool-calling fails on step 1 (e.g. small model or provider quirk), try plain-text single-shot localization.
			if step == 1 && !isBudgetOrCancel(err) {
				ptRes, ptErr := localizePlainText(ctx, prov, req, seeds, evidenceBlock)
				if ptErr == nil && len(ptRes.Locations) > 0 {
					return ptRes, nil
				}
			}
			if isBudgetOrCancel(err) {
				return fallbackLocalization(inspectedFiles, req.RepoMap, req.RootCauseDefect, step), err
			}
			return fallbackLocalization(inspectedFiles, req.RepoMap, req.RootCauseDefect, step), nil
		}

		// Plain-text response with no tool calls: parse FILE:/SYMBOL:/HYPOTHESIS: if present.
		if len(resp.Message.ToolCalls) == 0 {
			parsed := parsePlainTextLocalization(resp.Message.Content, req.RepoMap)
			if len(parsed.Locations) > 0 {
				parsed.SeedFiles = seeds
				parsed.Steps = step
				return parsed, nil
			}
			if step == 1 {
				// Ask once more in plain-text format.
				ptRes, ptErr := localizePlainText(ctx, prov, req, seeds, evidenceBlock)
				if ptErr == nil && len(ptRes.Locations) > 0 {
					return ptRes, nil
				}
			}
			break
		}

		msgs = append(msgs, llm.Message{Role: llm.RoleAssistant, Content: resp.Message.Content, ToolCalls: resp.Message.ToolCalls})
		for _, tc := range resp.Message.ToolCalls {
			if tc.Name == "submit_localization" {
				res, parseErr := parseSubmitLocalization(tc.Arguments, req.RepoMap)
				if parseErr == nil && len(res.Locations) > 0 {
					res.SeedFiles = seeds
					res.Steps = step
					return res, nil
				}
				errMsg := "invalid submit_localization arguments; provide non-empty locations with valid repo file paths"
				if parseErr != nil {
					errMsg = parseErr.Error()
				}
				msgs = append(msgs, llm.Message{Role: llm.RoleTool, ToolCallID: tc.ID, Content: "ERROR: " + errMsg})
				continue
			}

			out := execStage1NavTool(req.RepoMap, tc.Name, tc.Arguments, addInspected)
			if len(out) > 6000 {
				out = out[:6000] + "\n... (truncated)"
			}
			msgs = append(msgs, llm.Message{Role: llm.RoleTool, ToolCallID: tc.ID, Content: out})
		}
	}

	return fallbackLocalization(inspectedFiles, req.RepoMap, req.RootCauseDefect, maxSteps), nil
}

func localizePlainText(ctx context.Context, prov llm.Provider, req LocalizationRequest, seeds []string, evidenceBlock string) (LocalizationResult, error) {
	// Include excerpts of seed files so a single-shot plain-text call has full visibility.
	var seedSnippets strings.Builder
	if req.RepoMap != nil {
		for i, sf := range seeds {
			if i >= 4 {
				break
			}
			if rng, err := req.RepoMap.ReadRange(sf, 1, 150); err == nil {
				seedSnippets.WriteString("\n")
				seedSnippets.WriteString(rng)
			}
		}
	}
	prompt := evidenceBlock + seedSnippets.String() + "\n\n" +
		"Identify the root cause and list up to 5 candidate files/symbols in plain text using this exact format:\n" +
		"HYPOTHESIS: <one sentence root cause>\n" +
		"FILE: <relative/path> SYMBOL: <symbol_name> RATIONALE: <why>\n"

	resp, err := prov.Chat(ctx, llm.ChatRequest{
		Messages: []llm.Message{
			{Role: llm.RoleSystem, Content: "You are a root-cause localizer. Reply in plain text only using HYPOTHESIS: and FILE: lines."},
			{Role: llm.RoleUser, Content: prompt},
		},
		Temperature: 0,
	})
	if err != nil {
		return LocalizationResult{}, err
	}
	res := parsePlainTextLocalization(resp.Message.Content, req.RepoMap)
	res.SeedFiles = seeds
	res.Steps = 1
	return res, nil
}

func buildStage1Evidence(req LocalizationRequest, seeds []string, repoMapText string) string {
	var b strings.Builder
	if req.RootCauseDefect != "" {
		fmt.Fprintf(&b, "Incident Summary: %s\n", req.RootCauseDefect)
	}
	if req.CrashVitals != "" {
		fmt.Fprintf(&b, "Crash Vitals: %s\n", req.CrashVitals)
	}
	if summary := req.FailureIdentity.Summary(); summary != "" {
		fmt.Fprintf(&b, "Structured Failure Facts: %s\n", summary)
	}
	if req.CapturedRequest != nil {
		fmt.Fprintf(&b, "Captured Failing Request (%s): %s %s (HTTP %d)\n",
			req.CapturedRequest.Source, req.CapturedRequest.Method, req.CapturedRequest.Path, req.CapturedRequest.StatusCode)
	}
	if len(seeds) > 0 {
		fmt.Fprintf(&b, "Seed Files (starting anchors, not boundaries): %s\n", strings.Join(seeds, ", "))
	}
	if diff := strings.TrimSpace(req.RecentDeployDiff); diff != "" {
		if len(diff) > 3500 {
			diff = diff[:3500] + "\n... (diff truncated)"
		}
		fmt.Fprintf(&b, "\nRecent Deploy Diff:\n%s\n", diff)
	}
	if logs := strings.TrimSpace(req.LogTail); logs != "" {
		if len(logs) > 3500 {
			logs = logs[len(logs)-3500:]
		}
		fmt.Fprintf(&b, "\nError Log Tail:\n%s\n", logs)
	}
	if repoMapText != "" {
		fmt.Fprintf(&b, "\n%s\n", repoMapText)
	}
	return b.String()
}

func execStage1NavTool(rm *codemap.RepoMap, name, rawArgs string, onFile func(string)) string {
	if rm == nil {
		return "repository map unavailable"
	}
	var args map[string]any
	if err := json.Unmarshal([]byte(rawArgs), &args); err != nil {
		return fmt.Sprintf("invalid JSON arguments: %v", err)
	}
	strArg := func(k string) string {
		if v, ok := args[k].(string); ok {
			return strings.TrimSpace(v)
		}
		return ""
	}
	intArg := func(k string) int {
		switch v := args[k].(type) {
		case float64:
			return int(v)
		case int:
			return v
		case string:
			n, _ := strconv.Atoi(v)
			return n
		}
		return 0
	}

	switch name {
	case "inspect_symbol":
		sym := strArg("name")
		file := strArg("file")
		if file != "" {
			onFile(file)
		} else if defs := rm.ByName[sym]; len(defs) > 0 {
			onFile(defs[0].File)
		}
		return rm.InspectSymbol(sym, file)
	case "find_callers":
		return rm.FindCallers(strArg("symbol"), 25)
	case "find_callees":
		return rm.FindCallees(strArg("symbol"), strArg("file"))
	case "read_range":
		path := strArg("path")
		if path == "" {
			return "ERROR: missing required \"path\" argument"
		}
		onFile(path)
		out, err := rm.ReadRange(path, intArg("start_line"), intArg("end_line"))
		if err != nil {
			return "ERROR: " + err.Error()
		}
		return out
	case "search":
		return rm.Search(strArg("query"), strArg("path_prefix"), 25)
	default:
		return fmt.Sprintf("unknown navigation tool %q", name)
	}
}

func parseSubmitLocalization(rawArgs string, rm *codemap.RepoMap) (LocalizationResult, error) {
	var payload struct {
		RootCauseHypothesis string              `json:"root_cause_hypothesis"`
		Locations           []CandidateLocation `json:"locations"`
	}
	if err := json.Unmarshal([]byte(rawArgs), &payload); err != nil {
		return LocalizationResult{}, err
	}
	var valid []CandidateLocation
	seen := map[string]bool{}
	for _, loc := range payload.Locations {
		f := resolveRepoFile(loc.File, rm)
		if f == "" {
			continue
		}
		key := f + "#" + loc.Symbol
		if seen[key] {
			continue
		}
		seen[key] = true
		loc.File = f
		valid = append(valid, loc)
		if len(valid) >= 6 {
			break
		}
	}
	if len(valid) == 0 {
		return LocalizationResult{}, fmt.Errorf("no valid repository files in submitted locations")
	}
	return LocalizationResult{
		Locations:           valid,
		RootCauseHypothesis: strings.TrimSpace(payload.RootCauseHypothesis),
	}, nil
}

var (
	rePlainHyp  = regexp.MustCompile(`(?im)^HYPOTHESIS:\s*(.+)$`)
	rePlainFile = regexp.MustCompile(`(?im)^(?:FILE:\s*|\d+\.\s*|-\s*)([A-Za-z0-9_./-]+\.[A-Za-z0-9]+)(?:\s+SYMBOL:\s*([A-Za-z0-9_.:-]+))?(?:\s+RATIONALE:\s*(.+))?$`)
)

func parsePlainTextLocalization(text string, rm *codemap.RepoMap) LocalizationResult {
	var res LocalizationResult
	if m := rePlainHyp.FindStringSubmatch(text); len(m) == 2 {
		res.RootCauseHypothesis = strings.TrimSpace(m[1])
	}
	seen := map[string]bool{}
	for _, m := range rePlainFile.FindAllStringSubmatch(text, -1) {
		f := resolveRepoFile(m[1], rm)
		if f == "" || seen[f+"#"+m[2]] {
			continue
		}
		seen[f+"#"+m[2]] = true
		res.Locations = append(res.Locations, CandidateLocation{
			File:      f,
			Symbol:    strings.TrimSpace(m[2]),
			Rationale: strings.TrimSpace(m[3]),
		})
		if len(res.Locations) >= 6 {
			break
		}
	}
	// Fallback: mention of any repo file in text
	if len(res.Locations) == 0 && rm != nil {
		for _, f := range rm.Files {
			if strings.Contains(text, f) {
				res.Locations = append(res.Locations, CandidateLocation{File: f})
				if len(res.Locations) >= 5 {
					break
				}
			}
		}
	}
	return res
}

func resolveRepoFile(candidate string, rm *codemap.RepoMap) string {
	clean := filepath.ToSlash(filepath.Clean(strings.TrimSpace(candidate)))
	clean = strings.TrimPrefix(clean, "./")
	if clean == "" || clean == "." {
		return ""
	}
	if rm == nil {
		return clean
	}
	if _, ok := rm.FileLines[clean]; ok {
		return clean
	}
	for _, f := range rm.Files {
		if strings.HasSuffix(f, "/"+clean) || strings.HasSuffix(clean, "/"+f) {
			return f
		}
	}
	return ""
}

func fallbackLocalization(files []string, rm *codemap.RepoMap, hypothesis string, steps int) LocalizationResult {
	var locs []CandidateLocation
	seen := map[string]bool{}
	for _, f := range files {
		rf := resolveRepoFile(f, rm)
		if rf == "" || seen[rf] {
			continue
		}
		seen[rf] = true
		locs = append(locs, CandidateLocation{File: rf, Rationale: "seed/inspected file"})
		if len(locs) >= 5 {
			break
		}
	}
	if len(locs) == 0 && rm != nil {
		for _, f := range rm.RankFiles(nil) {
			if isLikelyTestFile(f) {
				continue
			}
			locs = append(locs, CandidateLocation{File: f, Rationale: "top-ranked file in repo map"})
			if len(locs) >= 3 {
				break
			}
		}
	}
	return LocalizationResult{
		Locations:           locs,
		RootCauseHypothesis: hypothesis,
		SeedFiles:           files,
		Steps:               steps,
	}
}

func isLikelyTestFile(p string) bool {
	low := strings.ToLower(filepath.Base(p))
	return strings.Contains(low, "_test.") || strings.Contains(low, ".test.") ||
		strings.Contains(low, ".spec.") || strings.HasPrefix(low, "test_") || strings.HasSuffix(low, "_spec.rb")
}

func isBudgetOrCancel(err error) bool {
	if err == nil {
		return false
	}
	var exhausted *llm.AllEndpointsExhaustedError
	if errors.As(err, &exhausted) {
		return true
	}
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, llm.ErrBudgetExceeded) || strings.Contains(err.Error(), "budget exceeded")
}
