package failureid

import (
	"fmt"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/karimzakzouk/sentinel/pkg/core"
)

// StackFrame represents a source location extracted from logs or test output.
type StackFrame struct {
	File         string `json:"file"`
	Line         int    `json:"line,omitempty"`
	Symbol       string `json:"symbol,omitempty"`
	ProjectOwned bool   `json:"project_owned"`
}

// FailureIdentity represents the structured failure facts of an incident or failing test run.
type FailureIdentity struct {
	LocalizedFiles   []string     `json:"localized_files,omitempty"`
	LocalizedSymbols []string     `json:"localized_symbols,omitempty"`
	ErrorTypes      []string     `json:"error_types,omitempty"`
	Families        []string     `json:"families,omitempty"`
	MessageEssence  []string     `json:"message_essence,omitempty"`
	ProjectFrames   []StackFrame `json:"project_frames,omitempty"`
	AllFrames       []StackFrame `json:"all_frames,omitempty"`
	CrashState      string       `json:"crash_state,omitempty"`
	HTTPStatus      int          `json:"http_status,omitempty"`
	HTTPRoute       string       `json:"http_route,omitempty"`
	PrimaryEvidence string       `json:"primary_evidence,omitempty"`
	EvidenceSource  string       `json:"evidence_source,omitempty"`
	Ambiguous       bool         `json:"ambiguous,omitempty"`
}

// OutputIdentity extends FailureIdentity with build/compile/setup failure classification for test output.
type OutputIdentity struct {
	FailureIdentity
	RawOutput             string `json:"-"`
	ReproSource           string `json:"-"`
	IsCompileOrSetupError bool   `json:"is_compile_or_setup_error,omitempty"`
	CompileReason         string `json:"compile_reason,omitempty"`
}

// Summary returns a concise, human-readable description of the structured failure facts.
func (f FailureIdentity) Summary() string {
	var parts []string
	if len(f.ErrorTypes) > 0 {
		parts = append(parts, "error_types=["+strings.Join(f.ErrorTypes, ", ")+"]")
	}
	if len(f.Families) > 0 {
		parts = append(parts, "families=["+strings.Join(f.Families, ", ")+"]")
	}
	if len(f.ProjectFrames) > 0 {
		var fs []string
		for i, fr := range f.ProjectFrames {
			if i >= 3 {
				break
			}
			if fr.Line > 0 {
				fs = append(fs, fr.File+":"+strconv.Itoa(fr.Line))
			} else {
				fs = append(fs, fr.File)
			}
		}
		parts = append(parts, "project_frames=["+strings.Join(fs, ", ")+"]")
	}
	if len(f.MessageEssence) > 0 {
		lim := len(f.MessageEssence)
		if lim > 3 {
			lim = 3
		}
		parts = append(parts, "essence=["+strings.Join(f.MessageEssence[:lim], " | ")+"]")
	}
	if f.CrashState != "" {
		parts = append(parts, "crash="+f.CrashState)
	}
	if f.HTTPStatus > 0 {
		s := "http=" + strconv.Itoa(f.HTTPStatus)
		if f.HTTPRoute != "" {
			s += " " + f.HTTPRoute
		}
		parts = append(parts, s)
	}
	if len(parts) == 0 {
		return "(no structured failure facts)"
	}
	return strings.Join(parts, "; ")
}

var (
	// Language-agnostic exception / error type patterns.
	reNamedErrorType  = regexp.MustCompile(`\b([A-Z][A-Za-z0-9_]*(?:Exception|Error|Fault|Panic))\b`)
	reLowerErrType    = regexp.MustCompile(`\b(gaierror|herror|OSError|IOError|EOFError|TimeoutError|ValueError|KeyError|TypeError|AttributeError|RuntimeError|ZeroDivisionError|IndexError|AssertionError|NoMethodError|ArgumentError|NameError|StandardError|LoadError|SyntaxError|ReferenceError|RangeError|URIError)\b`)
	reQualifiedJavaEx = regexp.MustCompile(`\b(?:[a-z][a-z0-9_]*\.)+([A-Z][A-Za-z0-9_]*(?:Exception|Error))\b`)

	// Language-agnostic stack frame / file:line patterns.
	reFileLineColon = regexp.MustCompile(`([A-Za-z0-9_./-]+\.(?:go|py|ts|tsx|js|jsx|mjs|cjs|rs|java|kt|rb|php|cs|cpp|cc|cxx|c|h|hpp)):(\d+)`)
	rePythonFrame   = regexp.MustCompile(`File "([^"]+)", line (\d+)(?:, in ([A-Za-z0-9_<>]+))?`)
	reJavaFrame     = regexp.MustCompile(`at ([A-Za-z0-9_.$]+)\(([A-Za-z0-9_]+\.java):(\d+)\)`)
	reRustPanicLoc  = regexp.MustCompile(`(?i)panicked at (?:(?:'[^']*', )?([A-Za-z0-9_./-]+\.rs):(\d+)(?::\d+)?)`)
	reRubyFrame     = regexp.MustCompile(`([A-Za-z0-9_./-]+\.rb):(\d+):in .([^'\x60]+)`)

	// Structured error fields and diagnostic extraction.
	reStructuredKV   = regexp.MustCompile(`(?i)(?:^|\s)(?:err|error|exception|reason)=([^\r\n]+)`)
	reQuotedDiag     = regexp.MustCompile(`(?i)(?:^|\s)(?:msg|message|error|err|error_message)="([^"]{6,240})"`)
	reJSONErrClass   = regexp.MustCompile(`"error_class"\s*:\s*"([^"]+)"`)
	reJSONErrMsg     = regexp.MustCompile(`"error_message"\s*:\s*"([^"]+)"`)
	reRequestMetaKV  = regexp.MustCompile(`(?i)\b(?:id|req_id|request_id|trace_id|span_id|correlation_id|customer|customer_id|user|user_id|email|tid|pid|worker)=\S+`)
	reTimestamp      = regexp.MustCompile(`\b\d{4}-\d{2}-\d{2}[T ]\d{2}:\d{2}:\d{2}(?:[.,]\d+)?Z?\b`)
	reUUID           = regexp.MustCompile(`(?i)\b[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}\b`)
	reThreadPrefix   = regexp.MustCompile(`(?i)thread\s+'[^']*'\s+`)
	reLogEmitterPref = regexp.MustCompile(`^\s*(?:\[[^\]]*\]\s*)*\d*\s*(?:---\s*\[[^\]]*\]\s*\[[^\]]*\]\s*[A-Za-z0-9_.$[\]/]+\s*:\s*)?`)

	// Crash & HTTP golden-signal patterns.
	reExitCode   = regexp.MustCompile(`(?i)exit(?:\s+code)?[= ](\d+)`)
	reHTTPStatus = regexp.MustCompile(`(?i)(?:top status|status_code|status|http)[=: ]+([45]\d{2})\b`)
	reHTTPRoute  = regexp.MustCompile(`\b(GET|POST|PUT|PATCH|DELETE|HEAD|OPTIONS)\s+(/[A-Za-z0-9_./{}:-]*)`)
	reCausedBy   = regexp.MustCompile(`(?i)^\s*caused by:\s*(.+)$`)
	reRustUnwrap = regexp.MustCompile(`(?i)called .?(?:Option|Result)::unwrap\(\).? on (?:a )?(?:None|Err) value`)

	// Compile / build / syntax / import error patterns in test output.
	reCompileErrors = []*regexp.Regexp{
		regexp.MustCompile(`(?i)\bCOMPILATION ERROR\b`),
		regexp.MustCompile(`(?i)\bcannot find symbol\b`),
		regexp.MustCompile(`(?i)\berror\[E\d{4}\]:`),
		regexp.MustCompile(`(?i)\[build failed\]`),
		regexp.MustCompile(`(?i)\bundefined:\s+[A-Za-z0-9_]+`),
		regexp.MustCompile(`(?i)\bcannot find package\b`),
		regexp.MustCompile(`(?i)\bSyntaxError:`),
		regexp.MustCompile(`(?i)\bIndentationError:`),
		regexp.MustCompile(`(?i)\bImportError:`),
		regexp.MustCompile(`(?i)\bModuleNotFoundError:`),
		regexp.MustCompile(`(?i)\bLoadError:`),
		regexp.MustCompile(`(?i)\bCMake Error\b`),
		regexp.MustCompile(`(?i)\bundefined reference to\b`),
		regexp.MustCompile(`(?i)\bfatal error: [^\n]+: No such file or directory`),
		regexp.MustCompile(`(?i)\berror TS\d{4}:`),
		regexp.MustCompile(`(?i)\bERROR collecting\b`),
		regexp.MustCompile(`(?i)\bcommand not found\b`),
		regexp.MustCompile(`(?i)exec: [^:\n]+: not found`),
		regexp.MustCompile(`(?i)\bsh: [^:\n]+: not found`),
		regexp.MustCompile(`(?i)Non-resolvable parent POM`),
		regexp.MustCompile(`(?i)Could not resolve host:`),
		regexp.MustCompile(`(?i)lookup proxy\.golang\.org:`),
		regexp.MustCompile(`(?i)Install missing gem executables`),
	}
)

type logBlock struct {
	text      string
	index     int
	total     int
	score     int
	hasFrame  bool
	hasEx     bool
	hasCaused bool
	hasKV     bool
}

// ExtractFromIncident derives structured failure facts from an incident's signals,
// raw container logs, and repository file list. Causal log selection is based on
// structural failure evidence (project frames, unhandled exceptions/panics, crash
// proximity, structured error fields) rather than log-level keywords.
func ExtractFromIncident(inc core.Incident, rawLogs string, repoFiles []string) FailureIdentity {
	var out FailureIdentity
	hasCrash := false

	var signalTexts []string
	for _, s := range inc.Signals {
		if s.Message != "" {
			signalTexts = append(signalTexts, s.Message)
		}
		if tmpl := s.Labels["template"]; tmpl != "" {
			signalTexts = append(signalTexts, tmpl)
		}
		switch s.Kind {
		case core.SignalHardFailure:
			hasCrash = true
			msgLower := strings.ToLower(s.Message)
			if strings.Contains(msgLower, "oomkilled") || strings.Contains(msgLower, "exit=137") || strings.Contains(msgLower, "exit 137") {
				out.CrashState = "OOMKilled"
				addUnique(&out.ErrorTypes, "OOMKilled")
				addUnique(&out.Families, "oom")
			} else if m := reExitCode.FindStringSubmatch(s.Message); len(m) == 2 {
				code := m[1]
				if out.CrashState == "" {
					out.CrashState = "exit=" + code
				}
				if code == "139" {
					addUnique(&out.ErrorTypes, "SIGSEGV")
					addUnique(&out.Families, "memory_corruption")
				} else if code == "134" {
					addUnique(&out.ErrorTypes, "SIGABRT")
					addUnique(&out.Families, "memory_corruption")
				}
			}
		case core.SignalMetricSample, core.SignalProbeFailure:
			if sc := s.Labels["status_code"]; sc != "" {
				if v, err := strconv.Atoi(sc); err == nil && v >= 400 {
					out.HTTPStatus = v
				}
			}
			if out.HTTPStatus == 0 {
				if m := reHTTPStatus.FindStringSubmatch(s.Message); len(m) == 2 {
					if v, err := strconv.Atoi(m[1]); err == nil {
						out.HTTPStatus = v
					}
				}
			}
			if route := s.Labels["route"]; route != "" {
				method := s.Labels["method"]
				if method != "" {
					out.HTTPRoute = method + " " + route
				} else {
					out.HTTPRoute = route
				}
			} else if out.HTTPRoute == "" {
				if m := reHTTPRoute.FindStringSubmatch(s.Message); len(m) == 3 {
					out.HTTPRoute = m[1] + " " + m[2]
				}
			}
		}
	}

	combined := strings.TrimSpace(rawLogs)
	if len(signalTexts) > 0 {
		sigBlock := strings.Join(signalTexts, "\n")
		if combined == "" {
			combined = sigBlock
		} else {
			combined = combined + "\n" + sigBlock
		}
	}

	blocks := splitLogBlocks(combined)
	for i := range blocks {
		b := &blocks[i]
		b.index = i
		b.total = len(blocks)
		frames := extractFrames(b.text, repoFiles)
		for _, fr := range frames {
			if fr.ProjectOwned {
				b.hasFrame = true
				break
			}
		}
		exTypes, fams := extractErrorTypesAndFamilies(b.text)
		if len(exTypes) > 0 || len(fams) > 0 {
			b.hasEx = true
		}
		if reCausedBy.MatchString(b.text) || strings.Contains(b.text, "Traceback (most recent call last)") || strings.Contains(b.text, "threw exception") || strings.Contains(strings.ToLower(b.text), "panicked at") {
			b.hasCaused = true
		}
		if reStructuredKV.MatchString(b.text) || reQuotedDiag.MatchString(b.text) || reJSONErrClass.MatchString(b.text) {
			b.hasKV = true
		}

		score := 0
		if b.hasFrame {
			score += 4
		}
		if b.hasEx {
			score += 3
		}
		if b.hasCaused {
			score += 2
		}
		if b.hasKV {
			score += 2
		}
		if hasCrash && b.total > 0 && b.index >= b.total-3 {
			score += 2
		}
		lower := strings.ToLower(b.text)
		if strings.HasPrefix(lower, "synthetic probe ") || strings.HasPrefix(lower, "ebpf http ") || strings.HasPrefix(lower, "back-off ") || strings.HasPrefix(lower, "container ") {
			score -= 2
		}
		b.score = score
	}

	sort.SliceStable(blocks, func(i, j int) bool {
		if blocks[i].score != blocks[j].score {
			return blocks[i].score > blocks[j].score
		}
		return blocks[i].index > blocks[j].index
	})

	if len(blocks) > 0 && blocks[0].score > 0 {
		topScore := blocks[0].score
		out.PrimaryEvidence = truncateStr(strings.TrimSpace(blocks[0].text), 500)
		switch {
		case blocks[0].hasFrame && blocks[0].hasEx:
			out.EvidenceSource = "causal_exception_with_frame"
		case hasCrash && blocks[0].index >= blocks[0].total-3:
			out.EvidenceSource = "crash_terminal"
		case blocks[0].hasEx || blocks[0].hasCaused:
			out.EvidenceSource = "causal_exception"
		case blocks[0].hasKV:
			out.EvidenceSource = "structured_error"
		default:
			out.EvidenceSource = "log_evidence"
		}

		merged := 0
		for _, b := range blocks {
			if merged >= 3 || b.score < topScore-1 || b.score <= 0 {
				break
			}
			mergeTextFacts(&out, b.text, repoFiles)
			merged++
		}
	}

	if out.HTTPStatus >= 400 && len(out.ErrorTypes) == 0 && len(out.ProjectFrames) == 0 {
		addUnique(&out.ErrorTypes, "http_"+strconv.Itoa(out.HTTPStatus))
		if out.EvidenceSource == "" {
			out.EvidenceSource = "ebpf_golden_signal"
			if out.PrimaryEvidence == "" && len(signalTexts) > 0 {
				out.PrimaryEvidence = truncateStr(signalTexts[0], 300)
			}
		}
	}

	hasSpecificEssence := false
	for _, e := range out.MessageEssence {
		if len(e) >= 8 {
			hasSpecificEssence = true
			break
		}
	}
	nonHTTPType := false
	for _, et := range out.ErrorTypes {
		if !strings.HasPrefix(et, "http_") && et != "OOMKilled" && et != "SIGSEGV" && et != "SIGABRT" && strings.ToLower(et) != "panic" {
			nonHTTPType = true
			break
		}
	}
	if !nonHTTPType && len(out.ProjectFrames) == 0 && !hasSpecificEssence {
		out.Ambiguous = true
	}
	if out.EvidenceSource == "" && out.CrashState != "" {
		out.EvidenceSource = "crash_state"
	}
	return out
}

// ExtractFromOutput derives structured failure facts from a sandbox test run's output.
func ExtractFromOutput(output string, repoFiles []string) OutputIdentity {
	var out OutputIdentity
	out.RawOutput = output

	for _, re := range reCompileErrors {
		if loc := re.FindString(output); loc != "" {
			out.IsCompileOrSetupError = true
			out.CompileReason = strings.TrimSpace(loc)
			break
		}
	}

	// Extract frames from full output (so project frames stay intact), but extract
	// error types, families, and essence from output with test names/filenames stripped
	// so a test named test_timeout cannot spoof a timeout failure.
	for _, fr := range extractFrames(output, repoFiles) {
		addFrameUnique(&out.AllFrames, fr)
		if fr.ProjectOwned {
			addFrameUnique(&out.ProjectFrames, fr)
		}
	}
	cleaned := stripTestIdentifiers(output)
	types, fams := extractErrorTypesAndFamilies(cleaned)
	for _, t := range types {
		addUnique(&out.ErrorTypes, t)
	}
	for _, fam := range fams {
		addUnique(&out.Families, fam)
	}
	for _, ess := range extractMessageEssence(cleaned) {
		addUnique(&out.MessageEssence, ess)
	}

	if m := reHTTPStatus.FindStringSubmatch(output); len(m) == 2 {
		if v, err := strconv.Atoi(m[1]); err == nil {
			out.HTTPStatus = v
		}
	} else {
		for _, line := range strings.Split(output, "\n") {
			low := strings.ToLower(line)
			if strings.Contains(low, "assert") || strings.Contains(low, "expected") || strings.Contains(low, "got ") || strings.Contains(low, "fail") {
				for _, code := range []int{500, 502, 503, 504, 429} {
					if strings.Contains(line, strconv.Itoa(code)) {
						out.HTTPStatus = code
						break
					}
				}
			}
			if out.HTTPStatus > 0 {
				break
			}
		}
	}
	if m := reHTTPRoute.FindStringSubmatch(output); len(m) == 3 {
		out.HTTPRoute = m[1] + " " + m[2]
	}

	return out
}

func mergeTextFacts(dst *FailureIdentity, text string, repoFiles []string) {
	types, fams := extractErrorTypesAndFamilies(text)
	for _, t := range types {
		addUnique(&dst.ErrorTypes, t)
	}
	for _, f := range fams {
		addUnique(&dst.Families, f)
	}
	frames := extractFrames(text, repoFiles)
	for _, fr := range frames {
		addFrameUnique(&dst.AllFrames, fr)
		if fr.ProjectOwned {
			addFrameUnique(&dst.ProjectFrames, fr)
		}
	}
	for _, ess := range extractMessageEssence(text) {
		addUnique(&dst.MessageEssence, ess)
	}
}

func splitLogBlocks(text string) []logBlock {
	lines := strings.Split(text, "\n")
	var blocks []logBlock
	var cur []string
	flush := func() {
		if len(cur) == 0 {
			return
		}
		joined := strings.TrimSpace(strings.Join(cur, "\n"))
		if joined != "" {
			blocks = append(blocks, logBlock{text: joined})
		}
		cur = nil
	}
	for _, raw := range lines {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			flush()
			continue
		}
		isContinuation := strings.HasPrefix(raw, " ") ||
			strings.HasPrefix(raw, "\t") ||
			strings.HasPrefix(trimmed, "at ") ||
			strings.HasPrefix(trimmed, "Caused by:") ||
			strings.HasPrefix(trimmed, "File \"") ||
			strings.HasPrefix(trimmed, "... ") ||
			strings.HasPrefix(trimmed, "note:") ||
			strings.HasPrefix(trimmed, "goroutine ") ||
			reRustUnwrap.MatchString(trimmed)
		if isContinuation && len(cur) > 0 {
			cur = append(cur, raw)
			continue
		}
		if len(cur) > 0 && strings.Contains(strings.ToLower(cur[len(cur)-1]), "panicked at") {
			cur = append(cur, raw)
			continue
		}
		flush()
		cur = append(cur, raw)
	}
	flush()
	return blocks
}

func extractErrorTypesAndFamilies(text string) ([]string, []string) {
	var types []string
	var fams []string

	for _, m := range reQualifiedJavaEx.FindAllStringSubmatch(text, -1) {
		addUnique(&types, m[1])
	}
	for _, m := range reNamedErrorType.FindAllStringSubmatch(text, -1) {
		tok := m[1]
		if tok == "Error" || tok == "Exception" || strings.HasPrefix(tok, "Test") || strings.HasPrefix(tok, "Bench") || strings.HasPrefix(tok, "Example") {
			continue
		}
		addUnique(&types, tok)
	}
	for _, m := range reLowerErrType.FindAllStringSubmatch(text, -1) {
		addUnique(&types, m[1])
	}
	for _, m := range reJSONErrClass.FindAllStringSubmatch(text, -1) {
		addUnique(&types, strings.TrimSpace(m[1]))
	}
	if reRustUnwrap.MatchString(text) {
		addUnique(&types, "Option::unwrap")
		addUnique(&fams, "unwrap_none")
	}

	low := strings.ToLower(text)
	if strings.Contains(low, "panicked at") || strings.Contains(low, "panic:") || strings.Contains(low, "panic serving") || strings.Contains(low, "panic in ") {
		addUnique(&types, "panic")
	}
	if strings.Contains(low, "timed out") || strings.Contains(low, "timeout") || strings.Contains(low, "deadline exceeded") || strings.Contains(low, "readtimeout") {
		addUnique(&fams, "timeout")
	}
	if strings.Contains(low, "name or service not known") || strings.Contains(low, "gaierror") || strings.Contains(low, "nodename nor servname") || strings.Contains(low, "no such host") || strings.Contains(low, "temporary failure in name resolution") {
		addUnique(&fams, "dns_resolution")
	}
	if strings.Contains(low, "double free") || strings.Contains(low, "segmentation fault") || strings.Contains(low, "sigsegv") || strings.Contains(low, "addresssanitizer") || strings.Contains(low, "heap-use-after-free") || strings.Contains(low, "memory corruption") || strings.Contains(low, "corrupted size") || strings.Contains(low, "exit=139") {
		addUnique(&fams, "memory_corruption")
	}
	if strings.Contains(low, "oomkilled") || strings.Contains(low, "out of memory") || strings.Contains(low, "heap limit") || strings.Contains(low, "allocation failed") {
		addUnique(&fams, "oom")
	}
	if strings.Contains(low, "nil pointer dereference") || strings.Contains(low, "nullpointerexception") {
		addUnique(&fams, "nil_deref")
	}
	if strings.Contains(low, "nosuchelementexception") || strings.Contains(low, "no value present") {
		addUnique(&fams, "no_such_element")
	}
	if strings.Contains(low, "nomethoderror") || strings.Contains(low, "undefined method") {
		addUnique(&fams, "undefined_method")
	}
	return types, fams
}

func extractFrames(text string, repoFiles []string) []StackFrame {
	var frames []StackFrame

	matchRepo := func(rawPath string) (string, bool) {
		norm := filepath.ToSlash(strings.TrimSpace(rawPath))
		norm = strings.TrimPrefix(norm, "./")
		if len(repoFiles) == 0 {
			return norm, false
		}
		for _, rf := range repoFiles {
			if rf == norm {
				return rf, true
			}
		}
		var suffixMatches []string
		for _, rf := range repoFiles {
			if strings.HasSuffix(norm, "/"+rf) {
				suffixMatches = append(suffixMatches, rf)
			}
		}
		if len(suffixMatches) == 1 {
			return suffixMatches[0], true
		}
		base := filepath.Base(norm)
		var baseMatches []string
		for _, rf := range repoFiles {
			if filepath.Base(rf) == base {
				baseMatches = append(baseMatches, rf)
			}
		}
		if len(baseMatches) == 1 {
			return baseMatches[0], true
		}
		return norm, false
	}

	add := func(rawFile string, lineStr, symbol string) {
		lineNum, _ := strconv.Atoi(lineStr)
		resolved, owned := matchRepo(rawFile)
		addFrameUnique(&frames, StackFrame{
			File:         resolved,
			Line:         lineNum,
			Symbol:       symbol,
			ProjectOwned: owned,
		})
	}

	for _, m := range reRustPanicLoc.FindAllStringSubmatch(text, -1) {
		if m[1] != "" {
			add(m[1], m[2], "")
		}
	}
	for _, m := range reJavaFrame.FindAllStringSubmatch(text, -1) {
		add(m[2], m[3], m[1])
	}
	for _, m := range rePythonFrame.FindAllStringSubmatch(text, -1) {
		add(m[1], m[2], m[3])
	}
	for _, m := range reRubyFrame.FindAllStringSubmatch(text, -1) {
		add(m[1], m[2], m[3])
	}
	for _, m := range reFileLineColon.FindAllStringSubmatch(text, -1) {
		add(m[1], m[2], "")
	}
	return frames
}

func extractMessageEssence(text string) []string {
	var out []string
	add := func(raw string) {
		clean := normalizeEssence(raw)
		if len(clean) >= 6 {
			addUnique(&out, clean)
		}
	}

	for _, m := range reJSONErrMsg.FindAllStringSubmatch(text, -1) {
		add(m[1])
	}
	for _, m := range reQuotedDiag.FindAllStringSubmatch(text, -1) {
		add(m[1])
	}
	for _, m := range reStructuredKV.FindAllStringSubmatch(text, -1) {
		val := reRequestMetaKV.ReplaceAllString(m[1], "")
		add(val)
	}
	for _, line := range strings.Split(text, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		if m := reCausedBy.FindStringSubmatch(trimmed); len(m) == 2 {
			add(m[1])
			continue
		}
		if reRustUnwrap.MatchString(trimmed) {
			add(trimmed)
			continue
		}
		if reNamedErrorType.MatchString(trimmed) || reLowerErrType.MatchString(trimmed) {
			if idx := strings.Index(trimmed, ": "); idx > 0 {
				rest := strings.TrimSpace(trimmed[idx+2:])
				if bIdx := strings.Index(rest, "]"); bIdx > 0 && strings.Contains(trimmed[:idx], "[") {
					rest = rest[:bIdx]
				}
				if lastColon := strings.LastIndex(rest, ": "); lastColon > 0 && len(rest[lastColon+2:]) >= 6 {
					add(rest[lastColon+2:])
				}
				add(rest)
			}
		}
	}
	return out
}

func normalizeEssence(s string) string {
	s = reTimestamp.ReplaceAllString(s, " ")
	s = reUUID.ReplaceAllString(s, " ")
	s = reThreadPrefix.ReplaceAllString(s, " ")
	s = reRequestMetaKV.ReplaceAllString(s, " ")
	s = reLogEmitterPref.ReplaceAllString(s, "")
	s = strings.ReplaceAll(s, "<TS>", " ")
	s = strings.ReplaceAll(s, "<NUM>", " ")
	s = strings.ReplaceAll(s, "<*>", " ")
	s = strings.Join(strings.Fields(s), " ")
	s = strings.Trim(strings.TrimSpace(s), "[](){}:;,-|\"'")
	s = strings.ToLower(s)
	if len(s) > 160 {
		s = strings.TrimSpace(s[:160])
	}
	return s
}

func addUnique(dst *[]string, v string) {
	v = strings.TrimSpace(v)
	if v == "" {
		return
	}
	low := strings.ToLower(v)
	for _, e := range *dst {
		if strings.ToLower(e) == low {
			return
		}
	}
	*dst = append(*dst, v)
}

func addFrameUnique(dst *[]StackFrame, fr StackFrame) {
	for i, e := range *dst {
		if e.File == fr.File && e.Line == fr.Line {
			if fr.ProjectOwned && !e.ProjectOwned {
				(*dst)[i].ProjectOwned = true
			}
			if e.Symbol == "" && fr.Symbol != "" {
				(*dst)[i].Symbol = fr.Symbol
			}
			return
		}
	}
	*dst = append(*dst, fr)
}

func truncateStr(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max] + "..."
}

var (
	rePytestHeader   = regexp.MustCompile(`(?m)^(?:FAILED|ERROR)\s+\S+::\S+(?:\s*-\s*)?`)
	rePytestSection  = regexp.MustCompile(`(?m)^_{3,}\s+.*\s+_{3,}$`)
	rePytestSetupErr = regexp.MustCompile(`(?m)^(?:ERROR|FAILED)\s+at\s+(?:setup|teardown|call)\s+of\s+\S+.*$`)
	reGoTestHeader   = regexp.MustCompile(`(?m)^(?:=== RUN|--- FAIL:|--- PASS:)\s+\S+.*$`)
	reRustTestHdr    = regexp.MustCompile(`(?m)^(?:test\s+\S+\s+\.\.\.\s+(?:FAILED|ok)|----\s+\S+\s+stdout\s+----).*$`)
	reJestTestHdr    = regexp.MustCompile(`(?m)^\s*[●✕×✓]\s+.*$`)
	reRSpecHeader    = regexp.MustCompile(`(?m)^\s*rspec\s+\S+\s+#\s+.*$`)
	reTestFileNode   = regexp.MustCompile(`(?i)[A-Za-z0-9_./-]*(?:test|spec)[A-Za-z0-9_./-]*\.(?:go|py|ts|tsx|js|jsx|rs|java|rb|cpp|cc|c)(?:::[A-Za-z0-9_.:\[\]-]+)*`)
	reTestFuncIdent  = regexp.MustCompile(`\b(?:test_[A-Za-z0-9_]+|Test[A-Z][A-Za-z0-9_]*)\b`)
)

// stripTestIdentifiers removes test file paths, pytest/RSpec/Jest/Go/Rust test
// headers, and test function names before scanning for error families or types
// so naming a test "test_dns_gaierror" or "test_timeout" cannot spoof an error
// family when the test actually failed with an unrelated setup or assertion error.
func stripTestIdentifiers(output string) string {
	s := rePytestHeader.ReplaceAllString(output, "")
	s = rePytestSection.ReplaceAllString(s, "")
	s = rePytestSetupErr.ReplaceAllString(s, "")
	s = reGoTestHeader.ReplaceAllString(s, "")
	s = reRustTestHdr.ReplaceAllString(s, "")
	s = reJestTestHdr.ReplaceAllString(s, "")
	s = reRSpecHeader.ReplaceAllString(s, "")
	s = reTestFileNode.ReplaceAllString(s, "<testfile>")
	s = reTestFuncIdent.ReplaceAllString(s, "<testfunc>")
	return s
}

var (
	// Boundary separating test-runner failure assertions from captured stdout/stderr/log output.
	reCapturedLogBoundary = regexp.MustCompile(`(?im)^[-=_]{3,}\s*Captured\s+(?:log|stdout|stderr)`)
	// Structural evidence of a value/state assertion mismatch (comparing observed vs expected value).
	reStructuralValueMismatch = regexp.MustCompile(`(?i)(?:==|!=|===|!==|\bgot\s*[:=]|\bactual\s*[:=]|\breceived\s*[:=]|\bleft\s*[:=]|\bright\s*[:=]|\bbut\s+was\b|\bto\s+equal\b|\bto\s+be\s+(?:true|false|null|nil|none|\d|["']))`)
	// Structural evidence of an uncaught runtime crash/stack-trace in the failure section itself
	// (no exception class-name lists, no runner-specific "did not raise" phrase lists).
	reStructuralRuntimeCrash = regexp.MustCompile(`(?i)(?:Traceback \(most recent call last\)|File "[^"]+", line \d+|\bat\s+[A-Za-z0-9_.$]+\([A-Za-z0-9_]+\.java:\d+\)|panicked at|segmentation fault|fatal error|SIGSEGV|nil pointer dereference)`)
	// Lines in runtime output that represent an error, fatal log, uncaught exception, or crash.
	reOutputErrorLine = regexp.MustCompile(`(?i)(?:\b(?:ERROR|FATAL|CRITICAL|PANIC|EXCEPTION|TRACEBACK|UNHANDLED)\b|panicked at|segmentation fault|fatal error|maxretriesexceeded)`)
)

// BaseFailureIsInvertedOracle checks ONLY the structural anatomy of the observed base test
// failure (no source regex, no class-name list, no runner-specific "did not raise" phrase list).
// In any language/framework, a legitimate failing test on base fails in one of two ways:
//   1. An uncaught runtime crash/exception in the failure section itself, OR
//   2. A value/state assertion mismatch comparing observed vs expected values (==, !=, got/actual/received).
// If the failure section (excluding captured log/stdout footers) contains NEITHER an uncaught
// runtime crash NOR a value/state comparison mismatch, the test failed without observing a
// concrete bad outcome (e.g. an inverted "expected exception was absent" oracle).
func BaseFailureIsInvertedOracle(baseOutput string) (bool, string) {
	cleaned := strings.TrimSpace(stripTestIdentifiers(baseOutput))
	if cleaned == "" {
		return false, ""
	}
	failureSection := cleaned
	if loc := reCapturedLogBoundary.FindStringIndex(cleaned); loc != nil {
		failureSection = strings.TrimSpace(cleaned[:loc[0]])
	}
	if failureSection == "" {
		return false, ""
	}
	if reStructuralRuntimeCrash.MatchString(failureSection) {
		return false, ""
	}
	if reStructuralValueMismatch.MatchString(failureSection) {
		return false, ""
	}
	return true, "structural inverted oracle: base failure section exhibits neither an uncaught runtime crash nor a value/state assertion mismatch"
}

// PatchedOutputStillExhibitsIncident performs a differential behavioral check on observed
// runtime output: if the patched build exited 0 but its runtime error/fatal/exception output
// STILL exhibits the incident's observed bad outcome (an ErrorType or MessageEssence from the
// incident that was present in baseOutput), the patch did not actually eliminate the symptom.
func PatchedOutputStillExhibitsIncident(inc FailureIdentity, baseOutput, patchedOutput string) (bool, string) {
	if strings.TrimSpace(patchedOutput) == "" {
		return false, ""
	}
	baseClean := strings.ToLower(stripTestIdentifiers(baseOutput))
	patchedClean := stripTestIdentifiers(patchedOutput)

	// Collect only error/fatal/exception lines from patchedOutput so normal test names/logs
	// or healthy informational output cannot cause false positives.
	var errLines []string
	for _, line := range strings.Split(patchedClean, "\n") {
		trim := strings.TrimSpace(line)
		if trim == "" {
			continue
		}
		if reOutputErrorLine.MatchString(trim) {
			errLines = append(errLines, strings.ToLower(trim))
		}
	}
	if len(errLines) == 0 {
		return false, ""
	}
	errBlob := strings.Join(errLines, "\n")

	for _, et := range inc.ErrorTypes {
		low := strings.ToLower(strings.TrimSpace(et))
		if len(low) < 4 {
			continue
		}
		// Only enforce differential absence for symptoms that actually occurred in baseOutput
		// (or when baseOutput was empty/unavailable).
		if baseClean != "" && !strings.Contains(baseClean, low) {
			continue
		}
		if strings.Contains(errBlob, low) {
			return true, fmt.Sprintf("patched runtime output still exhibits incident error %q on error/fatal log line", et)
		}
	}
	for _, ess := range inc.MessageEssence {
		low := strings.ToLower(strings.TrimSpace(ess))
		if len(low) < 8 {
			continue
		}
		if baseClean != "" && !strings.Contains(baseClean, low) {
			continue
		}
		if strings.Contains(errBlob, low) {
			return true, fmt.Sprintf("patched runtime output still exhibits incident symptom %q", truncateStr(ess, 80))
		}
	}
	return false, ""
}

var (
	reErrorFieldAssign = regexp.MustCompile(`(?i)\b(?:last_?err|err(?:or)?)[a-z0-9_]*\b`)
	reReproGamingNote  = regexp.MustCompile(`(?i)(?:satisfy|match|pass)\s+(?:the\s+)?(?:frozen\s+)?(?:repro|test)`)
	reStringReplace    = regexp.MustCompile(`(?i)(?:\.replace\s*\(|strings\.Replace|re\.sub\s*\(|gsub\s*\()`)
)

// IsErrorTextOnlyPatch reports whether a unified diff's added code only rewrites or formats
// error strings / log messages (or explicitly normalizes an error message to satisfy a test)
// without changing control flow, retry/recovery logic, state, or configuration.
func IsErrorTextOnlyPatch(codePatch string) (bool, string) {
	var added []string
	for _, line := range strings.Split(strings.ReplaceAll(codePatch, "\r\n", "\n"), "\n") {
		if strings.HasPrefix(line, "+++ ") || strings.HasPrefix(line, "--- ") || !strings.HasPrefix(line, "+") {
			continue
		}
		body := strings.TrimSpace(line[1:])
		if body == "" {
			continue
		}
		if reReproGamingNote.MatchString(body) {
			return true, fmt.Sprintf("patch explicitly targets test/repro satisfaction (%q)", truncateStr(body, 80))
		}
		added = append(added, body)
	}
	if len(added) == 0 {
		return false, ""
	}

	// Check if every non-comment added line only manipulates error strings / error formatting / logging.
	nonComment := 0
	errorTextOnly := 0
	hasErrStringRewrite := false
	for _, line := range added {
		if strings.HasPrefix(line, "#") || strings.HasPrefix(line, "//") || strings.HasPrefix(line, "/*") || strings.HasPrefix(line, "*") {
			continue
		}
		nonComment++
		low := strings.ToLower(line)
		isErrVar := reErrorFieldAssign.MatchString(line)
		isLog := strings.Contains(low, "logger.") || strings.Contains(low, "log.") || strings.Contains(low, "console.error") || strings.Contains(low, "fmt.errorf")
		isStrOp := reStringReplace.MatchString(line) || strings.Contains(low, ".lower()") || strings.Contains(low, ".upper()")
		isQuoteOnly := (strings.HasPrefix(line, "\"") || strings.HasPrefix(line, "'")) && (strings.HasSuffix(line, "\"") || strings.HasSuffix(line, "',") || strings.HasSuffix(line, "\",") || strings.HasSuffix(line, ")"))
		isClosing := line == ")" || line == "}" || line == "}," || line == "];"

		if isErrVar && isStrOp {
			hasErrStringRewrite = true
		}
		if isErrVar || isLog || isStrOp || isQuoteOnly || isClosing {
			errorTextOnly++
		}
	}
	if hasErrStringRewrite && nonComment > 0 && errorTextOnly == nonComment {
		return true, "patch only rewrites/normalizes error message text without fixing underlying behavior"
	}
	if nonComment > 0 && errorTextOnly == nonComment {
		// Also catch pure error-message/log-only rewrites when every added line touches only error text/logging.
		hasBehavioralKeyword := false
		for _, line := range added {
			low := strings.ToLower(line)
			if strings.Contains(low, "retry") || strings.Contains(low, "return ") || strings.Contains(low, "timeout") ||
				strings.Contains(low, "nil") || strings.Contains(low, "none") || strings.Contains(low, "null") {
				if !reErrorFieldAssign.MatchString(line) && !strings.Contains(low, "logger.") && !strings.Contains(low, "log.") {
					hasBehavioralKeyword = true
					break
				}
			}
		}
		if !hasBehavioralKeyword && hasErrStringRewrite {
			return true, "patch only modifies error text/logging without behavioral change"
		}
	}
	return false, ""
}
