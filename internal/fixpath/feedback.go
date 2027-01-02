package fixpath

import (
	"regexp"
	"strings"
)

var (
	// Universal compiler / runtime file:line(:col)? and [line,col] patterns across languages.
	reDiagLoc     = regexp.MustCompile(`(?i)[A-Za-z0-9_./-]+\.[A-Za-z0-9_]+(?::\d+(?::\d+)?|:\[\d+,\d+\])`)
	rePyFileLine  = regexp.MustCompile(`(?i)File\s+"[^"]+",\s+line\s+\d+`)
	reSalientLine = regexp.MustCompile(`(?i)(?:^|\s)(?:error(?:\[[A-Z0-9]+\])?:|\[ERROR\]|COMPILATION ERROR|BUILD FAILURE|FAIL\b|FAILED\b|SyntaxError|TypeError|ReferenceError|ValueError|AttributeError|KeyError|ImportError|ModuleNotFoundError|IndentationError|AssertionError|NoMethodError|NullPointerException|RuntimeException|panic:|Traceback|Failure/Error:|Cannot\s+|Unable to find|Could not find|undefined\s+|not found|assignment mismatch|imported and not used|cannot inherit|cannot be applied|does not override|no method named|failed to resolve|unexpected token|ERROR collecting)`)
	reDiffLine    = regexp.MustCompile(`(?m)^(?:\s*E\s{2,}|\s*Expected\b|\s*Received\b|\s*Actual\b|\s*expected:|\s*got:|\s*want:|\s*[-+]{1,3}\s+\S)`)
	reNoiseLine   = regexp.MustCompile(`(?i)^\s*(?:Fresh\s+\S+|Downloading\s+|Downloaded\s+|Compiling\s+\S+|Running\s+[^\n]*\brustc\b|Caused by:\s*$|process didn't exit successfully:|\[INFO\]\s+(?:Scanning|Building|Copying|Nothing to compile|skip non existing|---|\s*$)|\[ERROR\]\s+(?:To see the full|Re-run Maven|For more information|\[Help)|Out of the box Jest|By default "node_modules"|Here's what you can do:|•\s+To have some of your|PytestDeprecationWarning|PydanticDeprecatedSince|Looked in the following places:|/work/build/(?:Release|Debug|MinSizeRel|RelWithDebInfo|Deployment|Development)/|work/build/)`)
)

// ExtractSalientFailure selects the most informative diagnostic lines from arbitrary
// sandbox test/build output without per-language tables:
//   - compiler / runtime diagnostic blocks (file:line:col and universal error markers)
//   - failing test names, assertion diffs, and exception top frames
//   - bounded head and tail context, excluding boilerplate noise
func ExtractSalientFailure(output string, maxChars int) string {
	trimmed := strings.TrimSpace(output)
	if trimmed == "" {
		return ""
	}
	if maxChars <= 0 {
		maxChars = 2200
	}
	if len(trimmed) <= maxChars {
		return trimmed
	}

	rawLines := strings.Split(trimmed, "\n")
	keep := make([]bool, len(rawLines))

	salientCount := 0
	for i, line := range rawLines {
		if strings.TrimSpace(line) == "" || reNoiseLine.MatchString(line) {
			continue
		}
		if reDiagLoc.MatchString(line) || rePyFileLine.MatchString(line) || reSalientLine.MatchString(line) || reDiffLine.MatchString(line) {
			salientCount++
			start := i - 1
			if start < 0 {
				start = 0
			}
			end := i + 3
			if end >= len(rawLines) {
				end = len(rawLines) - 1
			}
			for j := start; j <= end; j++ {
				if !reNoiseLine.MatchString(rawLines[j]) {
					keep[j] = true
				}
			}
		}
	}

	diagBudget := (maxChars * 68) / 100
	headBudget := (maxChars * 14) / 100
	tailBudget := maxChars - diagBudget - headBudget

	var b strings.Builder
	seen := make(map[string]bool)

	if salientCount > 0 {
		b.WriteString("[Salient Errors / Failures]\n")
		used := 0
		prevIdx := -2
		for i, line := range rawLines {
			if !keep[i] {
				continue
			}
			norm := strings.TrimSpace(line)
			if norm == "" || seen[norm] {
				continue
			}
			if prevIdx >= 0 && i > prevIdx+1 && used > 0 {
				if used+5 < diagBudget {
					b.WriteString("...\n")
					used += 4
				}
			}
			if len(line) > 300 {
				line = line[:300] + "..."
			}
			if used+len(line)+1 > diagBudget {
				break
			}
			b.WriteString(line)
			b.WriteByte('\n')
			seen[norm] = true
			used += len(line) + 1
			prevIdx = i
		}
	}

	var headLines []string
	headUsed := 0
	for i := 0; i < len(rawLines) && i < 12; i++ {
		line := rawLines[i]
		norm := strings.TrimSpace(line)
		if norm == "" || seen[norm] || reNoiseLine.MatchString(line) {
			continue
		}
		if len(line) > 200 {
			line = line[:200] + "..."
		}
		if headUsed+len(line)+1 > headBudget {
			break
		}
		headLines = append(headLines, line)
		seen[norm] = true
		headUsed += len(line) + 1
	}
	if len(headLines) > 0 {
		b.WriteString("\n[Output Head]\n")
		b.WriteString(strings.Join(headLines, "\n"))
		b.WriteByte('\n')
	}

	var tailLines []string
	tailUsed := 0
	for i := len(rawLines) - 1; i >= 0 && len(tailLines) < 12; i-- {
		line := rawLines[i]
		norm := strings.TrimSpace(line)
		if norm == "" || seen[norm] || reNoiseLine.MatchString(line) {
			continue
		}
		if len(line) > 200 {
			line = line[:200] + "..."
		}
		if tailUsed+len(line)+1 > tailBudget {
			break
		}
		tailLines = append([]string{line}, tailLines...)
		seen[norm] = true
		tailUsed += len(line) + 1
	}
	if len(tailLines) > 0 {
		b.WriteString("\n[Output Tail]\n")
		b.WriteString(strings.Join(tailLines, "\n"))
	}

	out := strings.TrimSpace(b.String())
	if out == "" {
		half := maxChars / 2
		return trimmed[:half] + "\n...\n" + trimmed[len(trimmed)-half:]
	}
	if len(out) > maxChars+200 {
		out = out[:maxChars+200]
	}
	return out
}
