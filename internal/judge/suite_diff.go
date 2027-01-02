package judge

import (
	"regexp"
	"sort"
	"strings"
)

// Failed-test identities as printed by common test runners. These describe
// runner report formats, not incident-specific knowledge.
var failedTestPatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?m)^--- FAIL: (\S+)`),
	regexp.MustCompile(`(?m)^FAILED\s+(\S+)`),
	regexp.MustCompile(`(?m)^ERROR\s+(\S+::\S+|\S+\.py\S*)`),
	regexp.MustCompile(`(?m)^test (\S+) \.\.\. FAILED`),
	regexp.MustCompile(`(?m)\[ERROR\]\s+(\S+?)\s+--\s+Time elapsed:[^\n]*<<<\s+(?:FAILURE|ERROR)!`),
	regexp.MustCompile(`(?m)^\s*(\S+ > \S.*?)\s+(?:FAILED)`),
	regexp.MustCompile(`(?m)^\s*✕\s+(.+?)(?:\s+\(\d+\s*m?s\))?$`),
	regexp.MustCompile(`(?m)^\s*●\s+(.+?)\s*$`),
	regexp.MustCompile(`(?m)^\s*rspec\s+(\S+:\d+)`),
	regexp.MustCompile(`(?m)^\s*\d+/\d+\s+Test\s+#\d+:\s+(\S+)\s+[.\s*]*(?:Failed|Exception|Timeout)`),
}

var reMinitestFailure = regexp.MustCompile(`(?m)^\s*\d+\)\s+(?:Failure|Error):\n(\S+)`)

// SuiteFailures returns the set of failing test identities found in runner output.
func SuiteFailures(out string) map[string]bool {
	fails := map[string]bool{}
	for _, re := range failedTestPatterns {
		for _, m := range re.FindAllStringSubmatch(out, -1) {
			if len(m) > 1 {
				fails[strings.TrimSpace(m[1])] = true
			}
		}
	}
	for _, m := range reMinitestFailure.FindAllStringSubmatch(out, -1) {
		fails[strings.TrimSpace(m[1])] = true
	}
	return fails
}

func sortedKeys(m map[string]bool) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// reproIdentifiers are names that identify the reproduction test in runner output:
// its file stem and the test functions/cases it declares.
func reproIdentifiers(reproPath, reproSource string) []string {
	var ids []string
	base := reproPath
	if i := strings.LastIndexAny(base, "/\\"); i >= 0 {
		base = base[i+1:]
	}
	if i := strings.LastIndex(base, "."); i > 0 {
		base = base[:i]
	}
	if len(base) >= 4 {
		ids = append(ids, base)
	}
	decl := regexp.MustCompile(`(?m)(?:func\s+(Test\w+)|def\s+(test\w+)|void\s+(\w+)\s*\(|(?:it|test)\s*\(\s*['"]([^'"]+)|fn\s+(\w+)\s*\()`)
	for _, m := range decl.FindAllStringSubmatch(reproSource, -1) {
		for _, g := range m[1:] {
			if len(strings.TrimSpace(g)) >= 4 {
				ids = append(ids, strings.TrimSpace(g))
			}
		}
	}
	return ids
}

func mentionsRepro(testID string, ids []string) bool {
	low := strings.ToLower(testID)
	for _, id := range ids {
		if strings.Contains(low, strings.ToLower(id)) {
			return true
		}
	}
	return false
}

// SuiteComparison is the outcome of comparing the patched suite against the base suite.
type SuiteComparison struct {
	OK       bool
	Reason   string
	NewFails []string
}

// CompareSuiteAgainstBase accepts a non-zero patched suite only when every failing
// test on the patched run was already failing on the unpatched base run (a
// pre-existing failure is not caused by the patch) and the reproduction test
// itself is not among the patched failures.
func CompareSuiteAgainstBase(baseOut, patchedOut, reproPath, reproSource string) SuiteComparison {
	base := SuiteFailures(baseOut)
	patched := SuiteFailures(patchedOut)
	if len(patched) == 0 {
		return SuiteComparison{Reason: "patched suite exited non-zero and no failing test could be identified (build failure, crash, or unrecognized runner report)"}
	}
	ids := reproIdentifiers(reproPath, reproSource)
	var newFails, reproFails []string
	for _, f := range sortedKeys(patched) {
		if mentionsRepro(f, ids) {
			reproFails = append(reproFails, f)
			continue
		}
		if !base[f] {
			newFails = append(newFails, f)
		}
	}
	if len(reproFails) > 0 {
		return SuiteComparison{Reason: "reproduction test still fails on patched repo: " + strings.Join(reproFails, ", "), NewFails: reproFails}
	}
	if len(newFails) > 0 {
		return SuiteComparison{Reason: "patch introduced new test failures not present on base: " + strings.Join(newFails, ", "), NewFails: newFails}
	}
	return SuiteComparison{OK: true, Reason: "patched suite failures are pre-existing on base (" + strings.Join(sortedKeys(patched), ", ") + ") and the reproduction test passed"}
}
