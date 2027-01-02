package failureid

import (
	"fmt"
	"math"
	"strconv"
	"strings"
)

// CorrespondenceResult is the mechanical, evidence-backed verdict on whether a
// reproduction test's base-commit failure corresponds to the incident.
type CorrespondenceResult struct {
	Matched      bool     `json:"matched"`
	Confidence   string   `json:"confidence"` // "high" | "medium" | "none"
	MatchedFacts []string `json:"matched_facts,omitempty"`
	MissingFacts []string `json:"missing_facts,omitempty"`
	RejectedAs   string   `json:"rejected_as,omitempty"` // "compile_or_setup_error" | "unrelated_failure" | "empty_output"
	Reason       string   `json:"reason"`
}

// LLMCorrespondenceProposal is an optional proposal returned when structured
// extraction is ambiguous; acceptance still requires mechanical evidence checks.
type LLMCorrespondenceProposal struct {
	Corresponds  bool   `json:"corresponds"`
	ReproQuote   string `json:"repro_quote"`
	IncidentFact string `json:"incident_fact"`
	Rationale    string `json:"rationale"`
}

var genericTokens = map[string]bool{
	"error": true, "errors": true, "failed": true, "failure": true, "exception": true,
	"test": true, "tests": true, "assert": true, "assertion": true, "line": true,
	"file": true, "expected": true, "actual": true, "true": true, "false": true,
	"with": true, "from": true, "that": true, "this": true, "into": true, "for": true,
	"the": true, "and": true, "not": true, "was": true, "are": true, "has": true,
}

// Match mechanically compares an incident's FailureIdentity against a repro test's
// OutputIdentity. A compile/setup failure or an unrelated runtime failure is rejected.
func Match(incident FailureIdentity, repro OutputIdentity) CorrespondenceResult {
	if strings.TrimSpace(repro.RawOutput) == "" {
		return CorrespondenceResult{
			Matched:    false,
			Confidence: "none",
			RejectedAs: "empty_output",
			Reason:     "reproduction test produced empty output on base commit",
		}
	}

	// Gate 0b: Reject missing-executable / not-executed failures (exit 127, command not found,
	// unable to find executable) as "not_executed" — NEVER "unrelated_failure".
	if isNotExec, notExecReason := DetectNotExecutedFailure(repro.RawOutput); isNotExec {
		return CorrespondenceResult{
			Matched:    false,
			Confidence: "none",
			RejectedAs: "not_executed",
			Reason:     notExecReason,
		}
	}

	// Gate 1: Reject compile / syntax / import / setup errors unless the incident itself had that error type.
	if repro.IsCompileOrSetupError && !incidentAllowsCompileError(incident, repro) {
		return CorrespondenceResult{
			Matched:    false,
			Confidence: "none",
			RejectedAs: "compile_or_setup_error",
			Reason:     fmt.Sprintf("reproduction test failed to compile/load (%s) rather than reproducing the runtime incident", repro.CompileReason),
		}
	}

	// Gate 1a: Reject standalone environment/connectivity repros that never exercise production code
	// (e.g. a test that only runs socket.getaddrinfo or opens a TCP socket without calling any project code).
	if repro.ReproSource != "" && (len(incident.ProjectFrames) > 0 || len(incident.LocalizedFiles) > 0) &&
		len(repro.ProjectFrames) == 0 && !reproSourceExercisesProjectCode(repro.ReproSource, incident) {
		return CorrespondenceResult{
			Matched:    false,
			Confidence: "none",
			RejectedAs: "environmental_failure",
			Reason:     "reproduction test did not exercise any localized production code (zero project stack frames and no production module reference); standalone environment/connectivity checks are not valid repros",
		}
	}

	// Gate 1b: Mechanically reject environmental/sandbox-dependency failures (connection refused
	// to an unstarted server or missing DB, DNS failures to unavailable external deps, missing
	// compiled test executable) when they are distinct from the production incident's mechanism.
	if isEnv, envReason := DetectEnvironmentalFailure(incident, repro); isEnv {
		return CorrespondenceResult{
			Matched:    false,
			Confidence: "none",
			RejectedAs: "environmental_failure",
			Reason:     envReason,
		}
	}

	// Gate 2: Reject unrelated HTTP 4xx / request-schema validation errors (e.g. 422 Pydantic
	// payload mismatch in a repro test) when the production incident was not a 4xx validation error.
	if isUnrelatedClientValidationFailure(incident, repro) {
		return CorrespondenceResult{
			Matched:    false,
			Confidence: "none",
			RejectedAs: "unrelated_failure",
			Reason:     "repro failed with an unrelated HTTP 4xx/request-validation error rather than the production incident mechanism",
		}
	}

	var matched []string
	var missing []string

	// Axis 1: Exact ErrorTypes overlap & canonical failure family overlap.
	exactTypeMatches := overlapLower(incident.ErrorTypes, repro.ErrorTypes, func(t string) bool {
		low := strings.ToLower(t)
		return low != "panic" && !strings.HasPrefix(low, "http_")
	})
	for _, m := range exactTypeMatches {
		matched = append(matched, "error_type:"+m)
	}
	familyMatches := overlapLower(incident.Families, repro.Families, nil)
	for _, f := range familyMatches {
		matched = append(matched, "family:"+f)
	}
	bothPanic := containsLower(incident.ErrorTypes, "panic") && containsLower(repro.ErrorTypes, "panic")
	if bothPanic {
		matched = append(matched, "error_type:panic")
	}

	// Axis 2: Project-owned stack frames / file:line overlap.
	frameMatches := matchProjectFrames(incident.ProjectFrames, repro.ProjectFrames, repro.AllFrames, repro.RawOutput)
	for _, fm := range frameMatches {
		matched = append(matched, fm)
	}

	// Axis 3: Message essence overlap.
	essenceMatches := matchEssence(incident.MessageEssence, repro.MessageEssence, repro.RawOutput)
	for _, em := range essenceMatches {
		matched = append(matched, "essence:"+em)
	}

	// Axis 4: HTTP golden-signal match (for eBPF/probe incidents without log stack traces).
	httpMatched := false
	if incident.HTTPStatus >= 400 && repro.HTTPStatus == incident.HTTPStatus {
		matched = append(matched, fmt.Sprintf("http_status:%d", incident.HTTPStatus))
		httpMatched = true
	}
	routeMatched := false
	if incident.HTTPRoute != "" {
		routePath := incident.HTTPRoute
		if parts := strings.Fields(routePath); len(parts) == 2 {
			routePath = parts[1]
		}
		if routePath != "" && strings.Contains(repro.RawOutput, routePath) {
			matched = append(matched, "http_route:"+routePath)
			routeMatched = true
		}
	}

	if len(incident.ErrorTypes) > 0 && len(exactTypeMatches) == 0 && len(familyMatches) == 0 && !bothPanic {
		missing = append(missing, "error_types:"+strings.Join(incident.ErrorTypes, ","))
	}
	if len(incident.ProjectFrames) > 0 && len(frameMatches) == 0 {
		var fs []string
		for _, fr := range incident.ProjectFrames {
			if fr.Line > 0 {
				fs = append(fs, fmt.Sprintf("%s:%d", fr.File, fr.Line))
			} else {
				fs = append(fs, fr.File)
			}
		}
		missing = append(missing, "project_frames:"+strings.Join(fs, ","))
	}
	if len(incident.MessageEssence) > 0 && len(essenceMatches) == 0 {
		missing = append(missing, "essence:"+incident.MessageEssence[0])
	}

	// Case A: Non-ambiguous incident with structured facts.
	if !incident.Ambiguous {
		if len(exactTypeMatches) > 0 {
			return CorrespondenceResult{
				Matched:      true,
				Confidence:   "high",
				MatchedFacts: matched,
				Reason:       fmt.Sprintf("repro matched incident error type(s): %s", strings.Join(matched, ", ")),
			}
		}
		if len(familyMatches) > 0 {
			return CorrespondenceResult{
				Matched:      true,
				Confidence:   "high",
				MatchedFacts: matched,
				Reason:       fmt.Sprintf("repro matched incident failure family: %s", strings.Join(matched, ", ")),
			}
		}
		if len(frameMatches) > 0 && (bothPanic || len(essenceMatches) > 0 || (len(incident.ErrorTypes) == 0 && len(incident.Families) == 0 && (len(repro.ErrorTypes) > 0 || len(repro.Families) > 0))) {
			return CorrespondenceResult{
				Matched:      true,
				Confidence:   "high",
				MatchedFacts: matched,
				Reason:       fmt.Sprintf("repro matched project frame and failure evidence: %s", strings.Join(matched, ", ")),
			}
		}
		hasUnmatchedTypedException := len(incident.ErrorTypes) > 0 && len(exactTypeMatches) == 0 && !bothPanic && !onlyGenericOrHTTP(incident.ErrorTypes)
		if len(essenceMatches) > 0 && !hasUnmatchedTypedException {
			return CorrespondenceResult{
				Matched:      true,
				Confidence:   "medium",
				MatchedFacts: matched,
				Reason:       fmt.Sprintf("repro matched incident diagnostic essence: %s", strings.Join(matched, ", ")),
			}
		}
		// Mechanism-level correspondence for behavioral / logic incidents that have no typed
		// exception or crash family: a unit-level repro that exercises the localized production
		// file/symbol and fails a genuine test assertion reproduces the failure mechanism even
		// when it does not emit the outer HTTP layer's log message.
		if !hasUnmatchedTypedException && len(incident.Families) == 0 && hasTestAssertionFailure(repro.RawOutput) && !hasUnrelatedRuntimeException(incident, repro) {
			if mechFact := matchLocalizedMechanism(incident, repro); mechFact != "" {
				return CorrespondenceResult{
					Matched:      true,
					Confidence:   "medium",
					MatchedFacts: append(matched, mechFact),
					Reason:       fmt.Sprintf("repro failed a behavioral assertion while exercising localized code (%s)", mechFact),
				}
			}
		}
		return CorrespondenceResult{
			Matched:      false,
			Confidence:   "none",
			MatchedFacts: matched,
			MissingFacts: missing,
			RejectedAs:   "unrelated_failure",
			Reason:       fmt.Sprintf("repro failure did not match incident facts (missing: %s; repro saw: %s)", strings.Join(missing, "; "), repro.FailureIdentity.Summary()),
		}
	}

	// Case B: Ambiguous incident (e.g. eBPF-only HTTP 502 with no pod logs, or bare crash exit code).
	if len(exactTypeMatches) > 0 || len(familyMatches) > 0 || len(frameMatches) > 0 || len(essenceMatches) > 0 {
		return CorrespondenceResult{
			Matched:      true,
			Confidence:   "medium",
			MatchedFacts: matched,
			Reason:       fmt.Sprintf("repro matched available incident facts: %s", strings.Join(matched, ", ")),
		}
	}
	if bothPanic && len(repro.ProjectFrames) > 0 {
		return CorrespondenceResult{
			Matched:      true,
			Confidence:   "medium",
			MatchedFacts: append(matched, "project_frame:"+repro.ProjectFrames[0].File),
			Reason:       fmt.Sprintf("repro triggered panic in project-owned code (%s)", repro.ProjectFrames[0].File),
		}
	}
	if incident.HTTPStatus >= 500 && len(repro.ProjectFrames) > 0 && (containsLower(repro.ErrorTypes, "panic") || len(repro.Families) > 0) {
		return CorrespondenceResult{
			Matched:      true,
			Confidence:   "medium",
			MatchedFacts: append(matched, "project_frame:"+repro.ProjectFrames[0].File),
			Reason:       fmt.Sprintf("repro triggered unhandled runtime failure in project-owned code (%s) matching HTTP %d incident", repro.ProjectFrames[0].File, incident.HTTPStatus),
		}
	}
	if httpMatched || (routeMatched && hasTestAssertionFailure(repro.RawOutput)) {
		return CorrespondenceResult{
			Matched:      true,
			Confidence:   "medium",
			MatchedFacts: matched,
			Reason:       fmt.Sprintf("repro matched HTTP golden-signal incident facts: %s", strings.Join(matched, ", ")),
		}
	}

	return CorrespondenceResult{
		Matched:      false,
		Confidence:   "none",
		MatchedFacts: matched,
		MissingFacts: missing,
		RejectedAs:   "unrelated_failure",
		Reason:       fmt.Sprintf("repro failure did not match ambiguous incident facts (incident: %s; repro saw: %s)", incident.Summary(), repro.FailureIdentity.Summary()),
	}
}

// VerifyLLMProposal mechanically validates an LLM's proposed correspondence for an
// ambiguous incident. Acceptance is strictly evidence-backed.
func VerifyLLMProposal(prop LLMCorrespondenceProposal, incident FailureIdentity, incidentEvidence string, repro OutputIdentity) CorrespondenceResult {
	if isEnv, envReason := DetectEnvironmentalFailure(incident, repro); isEnv {
		return CorrespondenceResult{
			Matched:    false,
			Confidence: "none",
			RejectedAs: "environmental_failure",
			Reason:     envReason,
		}
	}
	if !prop.Corresponds {
		return CorrespondenceResult{
			Matched:    false,
			Confidence: "none",
			RejectedAs: "unrelated_failure",
			Reason:     "correspondence check rejected: " + strings.TrimSpace(prop.Rationale),
		}
	}
	if repro.IsCompileOrSetupError {
		return CorrespondenceResult{
			Matched:    false,
			Confidence: "none",
			RejectedAs: "compile_or_setup_error",
			Reason:     "reproduction test failed to compile/load: " + repro.CompileReason,
		}
	}
	rq := strings.TrimSpace(prop.ReproQuote)
	inf := strings.TrimSpace(prop.IncidentFact)
	if len(rq) < 8 || !strings.Contains(strings.ToLower(repro.RawOutput), strings.ToLower(rq)) {
		return CorrespondenceResult{
			Matched:    false,
			Confidence: "none",
			RejectedAs: "unrelated_failure",
			Reason:     "proposed repro quote not grounded verbatim in sandbox test output",
		}
	}
	if len(inf) < 4 || !strings.Contains(strings.ToLower(incidentEvidence), strings.ToLower(inf)) {
		return CorrespondenceResult{
			Matched:    false,
			Confidence: "none",
			RejectedAs: "unrelated_failure",
			Reason:     "proposed incident fact not grounded verbatim in incident evidence",
		}
	}
	if isEnv, envReason := DetectEnvironmentalFailure(incident, repro); isEnv {
		return CorrespondenceResult{
			Matched:    false,
			Confidence: "none",
			RejectedAs: "environmental_failure",
			Reason:     envReason,
		}
	}
	if isUnrelatedClientValidationFailure(incident, repro) || hasUnrelatedRuntimeException(incident, repro) {
		return CorrespondenceResult{
			Matched:    false,
			Confidence: "none",
			RejectedAs: "unrelated_failure",
			Reason:     "repro failed with an unrelated 4xx/runtime error contradicting the incident mechanism",
		}
	}
	if !hasTestAssertionFailure(repro.RawOutput) {
		return CorrespondenceResult{
			Matched:    false,
			Confidence: "none",
			RejectedAs: "unrelated_failure",
			Reason:     "repro output does not show an executed test failure",
		}
	}
	// Mechanical corroboration: LLM proposes a mapping, but acceptance requires either
	// non-generic token overlap between the grounded quotes OR localized-code exercise.
	mechFact := matchLocalizedMechanism(incident, repro)
	if !hasNonGenericTokenOverlap(rq, inf) && mechFact == "" {
		return CorrespondenceResult{
			Matched:    false,
			Confidence: "none",
			RejectedAs: "unrelated_failure",
			Reason:     "proposed quotes lack mechanical overlap or localized-code evidence",
		}
	}
	facts := []string{"grounded_quote:" + truncateStr(rq, 80), "incident_fact:" + truncateStr(inf, 80)}
	if mechFact != "" {
		facts = append(facts, mechFact)
	}
	return CorrespondenceResult{
		Matched:      true,
		Confidence:   "medium",
		MatchedFacts: facts,
		Reason:       "evidence-backed correspondence verified: " + truncateStr(strings.TrimSpace(prop.Rationale), 160),
	}
}

func incidentAllowsCompileError(inc FailureIdentity, repro OutputIdentity) bool {
	if len(inc.ErrorTypes) == 0 {
		return false
	}
	lowReason := strings.ToLower(repro.CompileReason)
	for _, et := range inc.ErrorTypes {
		if strings.Contains(lowReason, strings.ToLower(et)) {
			return true
		}
	}
	return false
}

func onlyGenericOrHTTP(types []string) bool {
	for _, t := range types {
		low := strings.ToLower(t)
		if low != "panic" && !strings.HasPrefix(low, "http_") {
			return false
		}
	}
	return true
}

func overlapLower(a, b []string, filter func(string) bool) []string {
	bSet := make(map[string]bool, len(b))
	for _, x := range b {
		bSet[strings.ToLower(x)] = true
	}
	var out []string
	for _, x := range a {
		if filter != nil && !filter(x) {
			continue
		}
		if bSet[strings.ToLower(x)] {
			addUnique(&out, x)
		}
	}
	return out
}

func containsLower(list []string, target string) bool {
	t := strings.ToLower(target)
	for _, x := range list {
		if strings.ToLower(x) == t {
			return true
		}
	}
	return false
}

func matchProjectFrames(incFrames, reproProjFrames, reproAllFrames []StackFrame, rawOut string) []string {
	var out []string
	reproFrames := reproProjFrames
	if len(reproFrames) == 0 {
		reproFrames = reproAllFrames
	}
	for _, ifr := range incFrames {
		matched := false
		for _, rfr := range reproFrames {
			if sameFile(ifr.File, rfr.File) {
				if ifr.Line > 0 && rfr.Line > 0 && math.Abs(float64(ifr.Line-rfr.Line)) <= 10 {
					addUnique(&out, fmt.Sprintf("frame:%s:%d", ifr.File, ifr.Line))
				} else {
					addUnique(&out, "file:"+ifr.File)
				}
				matched = true
				break
			}
		}
		if !matched && ifr.File != "" && strings.Contains(rawOut, ifr.File) {
			addUnique(&out, "file:"+ifr.File)
		}
	}
	return out
}

func sameFile(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	if a == b {
		return true
	}
	return strings.HasSuffix(b, "/"+a) || strings.HasSuffix(a, "/"+b)
}

func matchEssence(incEss, reproEss []string, rawOut string) []string {
	var out []string
	lowOut := strings.ToLower(rawOut)
	for _, ie := range incEss {
		if len(ie) < 6 {
			continue
		}
		if len(ie) >= 8 && strings.Contains(lowOut, ie) {
			addUnique(&out, ie)
			continue
		}
		iToks := significantTokens(ie)
		if len(iToks) < 2 {
			continue
		}
		for _, re := range reproEss {
			rToks := significantTokens(re)
			if len(rToks) == 0 {
				continue
			}
			shared := 0
			for tok := range iToks {
				if rToks[tok] {
					shared++
				}
			}
			if shared >= 2 && float64(shared)/float64(len(iToks)) >= 0.6 {
				addUnique(&out, ie)
				break
			}
		}
	}
	return out
}

func significantTokens(s string) map[string]bool {
	out := map[string]bool{}
	for _, f := range strings.FieldsFunc(strings.ToLower(s), func(r rune) bool {
		return !((r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '_')
	}) {
		if len(f) < 3 || genericTokens[f] {
			continue
		}
		if _, err := strconv.Atoi(f); err == nil {
			continue
		}
		out[f] = true
	}
	return out
}

func hasTestAssertionFailure(out string) bool {
	low := strings.ToLower(out)
	for _, marker := range []string{"--- fail:", "fail	", "failed", "assertionerror", "assertion failed", "failures:", "expected ", "got ", "!= ", "panic:"} {
		if strings.Contains(low, marker) {
			return true
		}
	}
	return false
}


// isUnrelatedClientValidationFailure returns true when the repro failed with an HTTP 4xx
// request/schema validation error (e.g. 422 Pydantic validation error from a malformed test
// payload) while the production incident itself was NOT a 4xx or validation error.
func isUnrelatedClientValidationFailure(incident FailureIdentity, repro OutputIdentity) bool {
	if incident.HTTPStatus >= 400 && incident.HTTPStatus < 500 {
		return false
	}
	for _, et := range incident.ErrorTypes {
		low := strings.ToLower(et)
		if strings.Contains(low, "validation") || strings.Contains(low, "http_4") || strings.Contains(low, "badrequest") {
			return false
		}
	}
	for _, e := range incident.MessageEssence {
		low := strings.ToLower(e)
		if strings.Contains(low, "validation") || strings.Contains(low, "422") || strings.Contains(low, "400") {
			return false
		}
	}
	if repro.HTTPStatus >= 400 && repro.HTTPStatus < 500 {
		return true
	}
	lowOut := strings.ToLower(repro.RawOutput)
	for _, marker := range []string{
		"validationerror",
		"input should be a valid",
		"unprocessable entity",
		"assert 422 ==",
		"422 {\"detail\":",
		"failed: 422 ",
		"status 422",
		"status_code == 422",
	} {
		if strings.Contains(lowOut, marker) {
			return true
		}
	}
	return false
}

// hasUnrelatedRuntimeException returns true when the repro crashed with a typed runtime
// exception (e.g. TypeError, AttributeError, KeyError) that is NOT an AssertionError and
// does not appear in the incident.
func hasUnrelatedRuntimeException(incident FailureIdentity, repro OutputIdentity) bool {
	if len(repro.ErrorTypes) == 0 {
		return false
	}
	for _, et := range repro.ErrorTypes {
		low := strings.ToLower(et)
		if low == "assertionerror" || low == "assertionfailederror" || low == "panic" || strings.HasPrefix(low, "http_") {
			continue
		}
		if containsLower(incident.ErrorTypes, et) {
			continue
		}
		return true
	}
	return false
}

// matchLocalizedMechanism checks mechanically whether the repro test exercised one of
// the Stage-1 localized production files or symbols (via stack frames, output, or test source).
func matchLocalizedMechanism(incident FailureIdentity, repro OutputIdentity) string {
	haystack := strings.ToLower(repro.RawOutput + "\n" + repro.ReproSource)
	for _, f := range incident.LocalizedFiles {
		fNorm := strings.ToLower(strings.TrimSpace(f))
		if fNorm == "" {
			continue
		}
		for _, fr := range repro.AllFrames {
			if strings.HasSuffix(strings.ToLower(fr.File), fNorm) || strings.HasSuffix(fNorm, strings.ToLower(fr.File)) {
				return "mechanism_frame:" + f
			}
		}
		// Module import or path stem check in repro source/output (e.g. inventory/stock.py -> inventory.stock or from stock import)
		noExt := strings.TrimSuffix(fNorm, ".py")
		noExt = strings.TrimSuffix(noExt, ".go")
		noExt = strings.TrimSuffix(noExt, ".ts")
		noExt = strings.TrimSuffix(noExt, ".js")
		noExt = strings.TrimSuffix(noExt, ".rb")
		noExt = strings.TrimSuffix(noExt, ".rs")
		noExt = strings.TrimSuffix(noExt, ".java")
		modPath := strings.ReplaceAll(noExt, "/", ".")
		baseStem := noExt
		if idx := strings.LastIndex(baseStem, "/"); idx >= 0 {
			baseStem = baseStem[idx+1:]
		}
		if strings.Contains(haystack, fNorm) || (len(modPath) >= 4 && strings.Contains(haystack, modPath)) || (len(baseStem) >= 4 && baseStem != "main" && baseStem != "index" && baseStem != "server" && strings.Contains(haystack, baseStem)) {
			return "mechanism_file:" + f
		}
	}
	for _, sym := range incident.LocalizedSymbols {
		s := strings.ToLower(strings.TrimSpace(sym))
		if len(s) >= 4 && !genericTokens[s] && strings.Contains(haystack, s) {
			return "mechanism_symbol:" + sym
		}
	}
	return ""
}

func hasNonGenericTokenOverlap(a, b string) bool {
	toksA := significantWords(a)
	if len(toksA) == 0 {
		return false
	}
	toksB := significantWords(b)
	for w := range toksA {
		if toksB[w] {
			return true
		}
	}
	return false
}

func significantWords(s string) map[string]bool {
	out := map[string]bool{}
	var cur strings.Builder
	flush := func() {
		w := strings.ToLower(cur.String())
		allDigits := len(w) >= 3
		for _, ch := range w {
			if ch < '0' || ch > '9' {
				allDigits = false
				break
			}
		}
		if (len(w) >= 4 || allDigits) && !genericTokens[w] {
			out[w] = true
		}
		cur.Reset()
	}
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' {
			cur.WriteRune(r)
		} else {
			flush()
		}
	}
	flush()
	return out
}


// DetectEnvironmentalFailure mechanically identifies repro failures caused by missing
// sandbox dependencies or an unstarted local server (connection refused, unreachable DB,
// DNS failure to unavailable external host, missing test executable) when the production
// incident itself did not fail with that mechanism.
func DetectEnvironmentalFailure(incident FailureIdentity, repro OutputIdentity) (bool, string) {
	lowOut := strings.ToLower(repro.RawOutput)
	incText := strings.ToLower(incident.Summary() + " " + incident.PrimaryEvidence)

	// 1. Missing test executable (e.g. CTest without built binary).
	for _, m := range []string{"unable to find executable", "could not find executable", "executable file not found"} {
		if strings.Contains(lowOut, m) {
			return true, "environmental failure: test executable missing in sandbox (" + m + ")"
		}
	}

	// 2. TCP connection refused (unstarted localhost server or missing DB/Redis in sealed sandbox).
	incIsConnRefused := strings.Contains(incText, "connection refused") || strings.Contains(incText, "econnrefused") || strings.Contains(incText, "connectionrefusederror")
	if !incIsConnRefused {
		for _, m := range []string{
			"connection refused",
			"econnrefused",
			"connectionrefusederror",
			"connect call failed ('127.0.0.1'",
			"connect call failed ('::1'",
			"all connection attempts failed",
			"connection to localhost:",
			"failed to connect to database",
		} {
			if strings.Contains(lowOut, m) {
				return true, "environmental failure: repro hit connection refused (" + m + ") against an unstarted local server or unavailable dependency in the sealed sandbox"
			}
		}
	}

	// 3. DNS resolution failure to unavailable external dependency when incident was NOT a DNS/gaierror failure.
	incIsDNS := strings.Contains(incText, "gaierror") || strings.Contains(incText, "name or service not known") || strings.Contains(incText, "enotfound") || strings.Contains(incText, "no such host") || strings.Contains(incText, "dns")
	if !incIsDNS {
		for _, m := range []string{
			"name or service not known",
			"temporary failure in name resolution",
			"getaddrinfo enotfound",
			"nodename nor servname provided",
		} {
			if strings.Contains(lowOut, m) {
				return true, "environmental failure: repro hit DNS resolution failure (" + m + ") in sealed sandbox without external egress"
			}
		}
	}

	return false, ""
}


// DetectNotExecutedFailure checks whether test runner output indicates the test command
// or executable was missing / could not be invoked (exit 127, command not found, etc.).
func DetectNotExecutedFailure(rawOutput string) (bool, string) {
	low := strings.ToLower(rawOutput)
	markers := []string{
		": not found",
		"command not found",
		"executable file not found",
		"unable to find executable",
		"could not find executable",
		"can't find executable",
		"failed to load command:",
		"no such file or directory",
	}
	for _, m := range markers {
		if !strings.Contains(low, m) {
			continue
		}
		if m == "no such file or directory" {
			if !strings.Contains(low, "exec:") &&
				!strings.Contains(low, "sh:") &&
				!strings.Contains(low, "bash:") &&
				!strings.Contains(low, "exit status 127") &&
				!strings.Contains(low, "ctest") {
				continue
			}
		}
		return true, fmt.Sprintf("test command/executable was not executed (%s)", m)
	}
	return false, ""
}

// reproSourceExercisesProjectCode checks whether a model-written repro test actually imports
// or references at least one localized production file/module/symbol (not just stdlib/socket checks).
func reproSourceExercisesProjectCode(src string, inc FailureIdentity) bool {
	if strings.TrimSpace(src) == "" {
		return true
	}
	lowSrc := strings.ToLower(src)
	for _, sym := range inc.LocalizedSymbols {
		s := strings.ToLower(strings.TrimSpace(sym))
		if len(s) >= 3 && strings.Contains(lowSrc, s) {
			return true
		}
	}
	checkFile := func(f string) bool {
		f = strings.TrimSpace(f)
		if f == "" {
			return false
		}
		base := strings.ToLower(f)
		if idx := strings.LastIndexAny(base, "/\\"); idx >= 0 {
			base = base[idx+1:]
		}
		if dot := strings.LastIndexByte(base, '.'); dot > 0 {
			base = base[:dot]
		}
		if len(base) >= 3 && base != "main" && base != "init" && base != "index" && strings.Contains(lowSrc, base) {
			return true
		}
		// Check dotted module path (e.g. app/tasks.py -> app.tasks or from app import tasks)
		mod := strings.ToLower(strings.TrimSuffix(f, ".py"))
		mod = strings.ReplaceAll(mod, "/", ".")
		if len(mod) >= 4 && strings.Contains(lowSrc, mod) {
			return true
		}
		return false
	}
	for _, f := range inc.LocalizedFiles {
		if checkFile(f) {
			return true
		}
	}
	for _, fr := range inc.ProjectFrames {
		if checkFile(fr.File) {
			return true
		}
	}
	return false
}
