package fixagent

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

var (
	reFileLineColon  = regexp.MustCompile(`([A-Za-z0-9_./-]+\.(?:go|py|ts|tsx|js|jsx|mjs|cjs|rs|java|kt|rb|php|cs|cpp|cc|c|h|hpp)):(\d+)`)
	rePythonFileLine = regexp.MustCompile(`File "([^"]+)", line (\d+)`)
	reSymbolHint     = regexp.MustCompile(`\b([a-zA-Z_][a-zA-Z0-9_]*)\.([a-zA-Z_][a-zA-Z0-9_]*)\b`)
	reDiffPlusFile   = regexp.MustCompile(`(?m)^\+\+\+ b/(.+)$`)
	reQuotedLiteral  = regexp.MustCompile(`"([^"\n]{12,120})"`)
)

type fileLocation struct {
	relPath string
	line    int
}

// buildEvidenceContext constructs a compact, language-agnostic context section from the
// repository workspace, the incident evidence, and the discovered frozen test recipe.
// Zero fixture-specific or hardcoded language tables.
func buildEvidenceContext(absWS string, req FixRequest) string {
	allFiles := listRepoFiles(absWS, 120)
	var b strings.Builder

	if len(allFiles) > 0 {
		b.WriteString("Repository files:\n")
		limit := len(allFiles)
		if limit > 80 {
			limit = 80
		}
		for _, f := range allFiles[:limit] {
			b.WriteString("- " + f + "\n")
		}
		if len(allFiles) > limit {
			fmt.Fprintf(&b, "- ... (%d more files; use list_files if needed)\n", len(allFiles)-limit)
		}
		b.WriteString("\n")
	}

	if len(req.TestCommand) > 0 {
		fmt.Fprintf(&b, "Discovered test command (frozen, runs in sandbox): %s\n", strings.Join(req.TestCommand, " "))
		if req.BaselineTestCount > 0 {
			fmt.Fprintf(&b, "Baseline passing tests on unpatched commit: %d\n", req.BaselineTestCount)
		}
		b.WriteString("\n")
	}

	frozenList := sortedKeys(req.FrozenTestFiles)
	if len(frozenList) > 0 {
		b.WriteString("Existing test files (FROZEN / READ-ONLY — NEVER edit or overwrite these):\n")
		for _, f := range frozenList {
			b.WriteString("- " + f + "\n")
		}
		b.WriteString("\n")
	}

	if strings.TrimSpace(req.TriggerChangeSummary) != "" || strings.TrimSpace(req.RecentDeployDiff) != "" {
		b.WriteString("Recent deploy / blamed change evidence:\n")
		if s := strings.TrimSpace(req.TriggerChangeSummary); s != "" {
			b.WriteString("Trigger change: " + s + "\n")
		}
		if d := strings.TrimSpace(req.RecentDeployDiff); d != "" {
			if len(d) > 6000 {
				d = d[:6000] + "\n...[diff truncated]..."
			}
			b.WriteString(d + "\n")
		}
		b.WriteString("\n")
	}

	implicated := discoverImplicatedFiles(absWS, allFiles, req.FrozenTestFiles, req.ErrorLogs+"\n"+req.ErrorSignature+"\n"+req.RootCauseDefect, req.RecentDeployDiff)
	implicatedDirs := make(map[string]bool)
	if len(implicated) > 0 {
		b.WriteString("Implicated source file(s) from incident evidence (1-indexed line numbers):\n")
		for _, loc := range implicated {
			implicatedDirs[filepath.ToSlash(filepath.Dir(loc.relPath))] = true
			raw, err := os.ReadFile(filepath.Join(absWS, filepath.FromSlash(loc.relPath)))
			if err != nil {
				continue
			}
			excerpt := formatRelevantFileExcerpt(string(raw), loc.line, 180)
			if loc.line > 0 {
				fmt.Fprintf(&b, "\n--- %s (near line %d) ---\n%s\n", loc.relPath, loc.line, excerpt)
			} else {
				fmt.Fprintf(&b, "\n--- %s ---\n%s\n", loc.relPath, excerpt)
			}
		}
		b.WriteString("\n")
	}

	sampleTests := selectSampleTestFiles(frozenList, implicatedDirs, 2)
	if len(sampleTests) > 0 {
		b.WriteString("Existing test file conventions (READ-ONLY reference for package/imports/runner style):\n")
		for _, tf := range sampleTests {
			raw, err := os.ReadFile(filepath.Join(absWS, filepath.FromSlash(tf)))
			if err != nil {
				continue
			}
			fmt.Fprintf(&b, "\n--- %s (READ-ONLY) ---\n%s\n", tf, formatRelevantFileExcerpt(string(raw), 0, 100))
		}
		b.WriteString("\n")
	}

	return b.String()
}

func listRepoFiles(absWS string, maxFiles int) []string {
	var files []string
	_ = filepath.WalkDir(absWS, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			name := d.Name()
			if path != absWS && (name == ".git" || name == "node_modules" || name == "vendor" || name == "__pycache__" || name == ".venv" || name == "venv" || name == "dist" || name == "build") {
				return filepath.SkipDir
			}
			return nil
		}
		rel, err := filepath.Rel(absWS, path)
		if err != nil {
			return nil
		}
		files = append(files, filepath.ToSlash(rel))
		if maxFiles > 0 && len(files) >= maxFiles {
			return filepath.SkipAll
		}
		return nil
	})
	sort.Strings(files)
	return files
}

func discoverImplicatedFiles(absWS string, repoFiles []string, frozenTests map[string]bool, evidence string, deployDiff string) []fileLocation {
	const maxImplicated = 3
	seen := make(map[string]bool)
	var out []fileLocation

	add := func(rel string, line int) {
		rel = filepath.ToSlash(filepath.Clean(rel))
		if rel == "" || seen[rel] || frozenTests[rel] || len(out) >= maxImplicated {
			return
		}
		seen[rel] = true
		out = append(out, fileLocation{relPath: rel, line: line})
	}

	matchToRepo := func(rawPath string) string {
		norm := filepath.ToSlash(strings.TrimSpace(rawPath))
		norm = strings.TrimPrefix(norm, "./")
		for _, f := range repoFiles {
			if f == norm {
				return f
			}
		}
		var suffixMatches []string
		for _, f := range repoFiles {
			if strings.HasSuffix(norm, "/"+f) {
				suffixMatches = append(suffixMatches, f)
			}
		}
		if len(suffixMatches) == 1 {
			return suffixMatches[0]
		}
		base := filepath.Base(norm)
		var baseMatches []string
		for _, f := range repoFiles {
			if filepath.Base(f) == base {
				baseMatches = append(baseMatches, f)
			}
		}
		if len(baseMatches) == 1 {
			return baseMatches[0]
		}
		return ""
	}

	for _, m := range rePythonFileLine.FindAllStringSubmatch(evidence, -1) {
		if rel := matchToRepo(m[1]); rel != "" {
			ln, _ := strconv.Atoi(m[2])
			add(rel, ln)
		}
	}
	for _, m := range reFileLineColon.FindAllStringSubmatch(evidence, -1) {
		if rel := matchToRepo(m[1]); rel != "" {
			ln, _ := strconv.Atoi(m[2])
			add(rel, ln)
		}
	}

	if len(out) < maxImplicated {
		for _, m := range reSymbolHint.FindAllStringSubmatch(evidence, -1) {
			pkgHint, symHint := strings.ToLower(m[1]), m[2]
			if len(symHint) < 3 {
				continue
			}
			for _, f := range repoFiles {
				if frozenTests[f] || seen[f] || len(out) >= maxImplicated {
					continue
				}
				lowerF := strings.ToLower(f)
				if !strings.Contains(lowerF, pkgHint) {
					continue
				}
				raw, err := os.ReadFile(filepath.Join(absWS, filepath.FromSlash(f)))
				if err != nil {
					continue
				}
				if idx := strings.Index(string(raw), symHint); idx >= 0 {
					lineNum := 1 + strings.Count(string(raw)[:idx], "\n")
					add(f, lineNum)
				}
			}
		}
	}
	// Files modified in the blamed deploy diff (critical for config/regression bugs with no stack trace).
	if len(out) < maxImplicated && strings.TrimSpace(deployDiff) != "" {
		for _, m := range reDiffPlusFile.FindAllStringSubmatch(deployDiff, -1) {
			if rel := matchToRepo(m[1]); rel != "" {
				add(rel, 0)
			}
		}
	}

	// Fallback for non-crash HTTP/logic bugs without a stack trace: search for quoted literals and ": "-delimited error phrases from logs.
	if len(out) < maxImplicated {
		var phrases []string
		for _, m := range reQuotedLiteral.FindAllStringSubmatch(evidence, -1) {
			if lit := strings.TrimSpace(m[1]); len(lit) >= 12 {
				phrases = append(phrases, lit)
			}
		}
		for _, line := range strings.Split(evidence, "\n") {
			parts := strings.Split(line, ": ")
			for i := 1; i < len(parts); i++ {
				p := strings.TrimSpace(parts[i])
				// Strip trailing dynamic quoted arg (e.g. 'unsupported tax region "eu"' -> 'unsupported tax region')
				if q := strings.IndexByte(p, '"'); q >= 10 {
					p = strings.TrimSpace(p[:q])
				}
				if len(p) >= 10 && len(p) <= 80 {
					phrases = append(phrases, p)
				}
			}
		}
		for _, lit := range phrases {
			for _, f := range repoFiles {
				if frozenTests[f] || seen[f] || len(out) >= maxImplicated {
					continue
				}
				raw, err := os.ReadFile(filepath.Join(absWS, filepath.FromSlash(f)))
				if err != nil || len(raw) > 256*1024 {
					continue
				}
				if idx := strings.Index(string(raw), lit); idx >= 0 {
					lineNum := 1 + strings.Count(string(raw)[:idx], "\n")
					add(f, lineNum)
				}
			}
		}
	}

	// Fallback for incidents whose signals carry no file:line or stack trace (e.g. eBPF 502s,
	// bare container crashes, or generic timeout logs): inline up to maxImplicated core
	// non-test source files matching incident tokens (route/handler/service) or the smallest
	// source files in the repo so the repro agent starts with real code instead of spending
	// its entire step budget calling read_file one by one.
	if len(out) == 0 {
		for _, f := range selectFallbackSourceFiles(absWS, repoFiles, frozenTests, evidence, maxImplicated) {
			add(f, 0)
		}
	}
	return out
}

func selectFallbackSourceFiles(absWS string, repoFiles []string, frozenTests map[string]bool, evidence string, limit int) []string {
	type cand struct {
		path  string
		score int
		size  int64
	}
	evLow := strings.ToLower(evidence)
	var cands []cand
	for _, f := range repoFiles {
		if frozenTests[f] || !isLikelySourceFile(f) {
			continue
		}
		low := strings.ToLower(f)
		if strings.Contains(low, "test") || strings.Contains(low, "spec") || strings.Contains(low, "mock") {
			continue
		}
		fi, err := os.Stat(filepath.Join(absWS, filepath.FromSlash(f)))
		if err != nil || fi.IsDir() || fi.Size() == 0 || fi.Size() > 64*1024 {
			continue
		}
		score := 0
		base := strings.TrimSuffix(filepath.Base(low), filepath.Ext(low))
		if len(base) >= 3 && strings.Contains(evLow, base) {
			score += 5
		}
		if strings.HasPrefix(low, "src/") || strings.HasPrefix(low, "app/") || strings.HasPrefix(low, "internal/") || strings.HasPrefix(low, "pkg/") {
			score += 2
		}
		if base == "main" || base == "server" || base == "index" {
			score += 1
		}
		cands = append(cands, cand{path: f, score: score, size: fi.Size()})
	}
	sort.Slice(cands, func(i, j int) bool {
		if cands[i].score != cands[j].score {
			return cands[i].score > cands[j].score
		}
		return cands[i].size < cands[j].size
	})
	var out []string
	for i := 0; i < len(cands) && i < limit; i++ {
		out = append(out, cands[i].path)
	}
	return out
}

func isLikelySourceFile(p string) bool {
	switch strings.ToLower(filepath.Ext(p)) {
	case ".go", ".py", ".ts", ".tsx", ".js", ".jsx", ".rs", ".java", ".kt", ".rb", ".php", ".cs", ".cpp", ".cc", ".cxx", ".c", ".hpp", ".h":
		return true
	default:
		return false
	}
}

func selectSampleTestFiles(frozenList []string, implicatedDirs map[string]bool, limit int) []string {
	if len(frozenList) == 0 || limit <= 0 {
		return nil
	}
	var sameDir, other []string
	for _, f := range frozenList {
		dir := filepath.ToSlash(filepath.Dir(f))
		if implicatedDirs[dir] {
			sameDir = append(sameDir, f)
		} else {
			other = append(other, f)
		}
	}
	combined := append(sameDir, other...)
	if len(combined) > limit {
		combined = combined[:limit]
	}
	return combined
}

func formatRelevantFileExcerpt(content string, focusLine, maxLines int) string {
	allLines := strings.Split(strings.ReplaceAll(content, "\r\n", "\n"), "\n")
	if len(allLines) <= maxLines || focusLine <= 0 {
		end := len(allLines)
		if end > maxLines {
			end = maxLines
		}
		out := formatNumberedLinesSlice(allLines, 1, end)
		if len(allLines) > end {
			out += fmt.Sprintf("\n... (%d more lines; use read_file to view)", len(allLines)-end)
		}
		return out
	}
	half := maxLines / 2
	start := focusLine - half
	if start < 1 {
		start = 1
	}
	end := start + maxLines - 1
	if end > len(allLines) {
		end = len(allLines)
		start = end - maxLines + 1
		if start < 1 {
			start = 1
		}
	}
	var b strings.Builder
	if start > 1 {
		fmt.Fprintf(&b, "... (lines 1-%d omitted)\n", start-1)
	}
	b.WriteString(formatNumberedLinesSlice(allLines, start, end))
	if end < len(allLines) {
		fmt.Fprintf(&b, "\n... (lines %d-%d omitted)", end+1, len(allLines))
	}
	return b.String()
}

func formatNumberedLinesSlice(allLines []string, startLine, endLine int) string {
	if startLine < 1 {
		startLine = 1
	}
	if endLine > len(allLines) {
		endLine = len(allLines)
	}
	var b strings.Builder
	for i := startLine; i <= endLine; i++ {
		if i > startLine {
			b.WriteByte('\n')
		}
		fmt.Fprintf(&b, "%4d | %s", i, allLines[i-1])
	}
	return b.String()
}

func tailOutput(s string, maxChars int) string {
	s = strings.TrimSpace(s)
	if maxChars <= 0 || len(s) <= maxChars {
		return s
	}
	return "...[truncated earlier output]...\n" + s[len(s)-maxChars:]
}

func sortedKeys(m map[string]bool) []string {
	if len(m) == 0 {
		return nil
	}
	out := make([]string, 0, len(m))
	for k, v := range m {
		if v {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}
