package logs

import (
	"encoding/json"
	"math"
	"regexp"
	"sort"
	"strings"
	"sync"
)

var (
	reWildcard     = regexp.MustCompile(`<(?:TS|UUID|IP|HEX|NUM|\*)>`)
	reLeadingTag   = regexp.MustCompile(`^\s*(?:\[[^\]]+\]\s*)+`)
	reStructuredLv = regexp.MustCompile(`(?i)\b(?:level|severity|lvl)\s*[:=]\s*"?(?:error|err|fatal|panic|crit|critical|emerg|alert)"?\b`)
)

// TemplateObservation is one template's count and sample line within a single scan window.
type TemplateObservation struct {
	ID       string
	Template string
	Count    int
	Sample   string
}

// TemplateAnomaly represents a Drain template that is new or spiking relative to a workload's learned baseline.
type TemplateAnomaly struct {
	ID           string
	Template     string
	Count        int
	BaselineMean float64
	Reason       string // "new_template" | "spike"
	Sample       string
}

type tmplStats struct {
	windowsSeen int
	totalHits   float64
	maxHits     int
}

type workloadBaseline struct {
	scans int
	tmpls map[string]*tmplStats
}

// BaselineTracker learns normal Drain log templates per workload and detects
// new or spiking templates without relying on hardcoded English regexes.
type BaselineTracker struct {
	mu             sync.Mutex
	minWarmupScans int
	spikeFactor    float64
	minSpikeCount  int
	workloads      map[string]*workloadBaseline
}

// NewBaselineTracker creates a tracker that considers a workload warmed up after
// minWarmupScans healthy observation windows.
func NewBaselineTracker(minWarmupScans int) *BaselineTracker {
	if minWarmupScans <= 0 {
		minWarmupScans = 3
	}
	return &BaselineTracker{
		minWarmupScans: minWarmupScans,
		spikeFactor:    3.0,
		minSpikeCount:  3,
		workloads:      make(map[string]*workloadBaseline),
	}
}

// IsWarmedUp reports whether the workload has enough healthy scans to detect anomalies purely from baseline.
func (b *BaselineTracker) IsWarmedUp(workloadKey string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	wb, ok := b.workloads[workloadKey]
	return ok && wb.scans >= b.minWarmupScans
}

// ObserveWindow compares a scan window's mined Drain templates against the workload's learned baseline.
// When isNewRevision is true and a baseline already exists for the workload, templates are evaluated
// against the existing healthy baseline without polluting it. Otherwise, healthy windows update the baseline.
func (b *BaselineTracker) ObserveWindow(workloadKey string, isNewRevision bool, obs []TemplateObservation) (anomalies []TemplateAnomaly, warmedUp bool) {
	b.mu.Lock()
	defer b.mu.Unlock()

	wb, ok := b.workloads[workloadKey]
	if !ok {
		wb = &workloadBaseline{tmpls: make(map[string]*tmplStats)}
		b.workloads[workloadKey] = wb
	}

	warmedUp = wb.scans >= b.minWarmupScans
	if warmedUp {
		for _, o := range obs {
			st, seen := wb.tmpls[o.ID]
			if !seen {
				anomalies = append(anomalies, TemplateAnomaly{
					ID:       o.ID,
					Template: o.Template,
					Count:    o.Count,
					Reason:   "new_template",
					Sample:   o.Sample,
				})
				continue
			}
			mean := st.totalHits / float64(max(wb.scans, 1))
			threshold := math.Max(float64(b.minSpikeCount), mean*b.spikeFactor)
			if float64(o.Count) >= threshold && o.Count > st.maxHits {
				anomalies = append(anomalies, TemplateAnomaly{
					ID:           o.ID,
					Template:     o.Template,
					Count:        o.Count,
					BaselineMean: mean,
					Reason:       "spike",
					Sample:       o.Sample,
				})
			}
		}
		sort.Slice(anomalies, func(i, j int) bool {
			if anomalies[i].Reason != anomalies[j].Reason {
				return anomalies[i].Reason == "new_template"
			}
			return anomalies[i].Count > anomalies[j].Count
		})
	}

	// Only fold non-anomalous, non-new-revision windows into the healthy baseline.
	if !isNewRevision && len(anomalies) == 0 {
		wb.scans++
		for _, o := range obs {
			st, exists := wb.tmpls[o.ID]
			if !exists {
				st = &tmplStats{}
				wb.tmpls[o.ID] = st
			}
			st.windowsSeen++
			st.totalHits += float64(o.Count)
			if o.Count > st.maxHits {
				st.maxHits = o.Count
			}
		}
	}
	return anomalies, warmedUp
}

// IsStructuredErrorLine checks structured log metadata (JSON level/severity fields or key=value level)
// as a language-neutral cold-start signal before a workload's Drain baseline has warmed up.
func IsStructuredErrorLine(line string) bool {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" {
		return false
	}
	if strings.HasPrefix(trimmed, "{") && strings.HasSuffix(trimmed, "}") {
		var obj map[string]any
		if json.Unmarshal([]byte(trimmed), &obj) == nil {
			for _, k := range []string{"level", "severity", "lvl"} {
				if v, ok := obj[k]; ok {
					s := strings.ToLower(strings.TrimSpace(toString(v)))
					switch s {
					case "error", "err", "fatal", "panic", "crit", "critical", "emerg", "alert":
						return true
					}
				}
			}
		}
	}
	return reStructuredLv.MatchString(trimmed)
}

func toString(v any) string {
	s, _ := v.(string)
	return s
}

var (
	rePanicThread        = regexp.MustCompile("(?i)thread '[^']*' panicked at ([^\\r\\n]+)")
	reStructuredErrField = regexp.MustCompile(`(?i)(?:^|\s)(?:err|error|exception|reason)=([^\r\n]+)`)
	reRequestMetaKV      = regexp.MustCompile(`(?i)\b(?:id|req_id|request_id|trace_id|span_id|correlation_id|customer|customer_id|user|user_id|email|tid|pid|worker)=\S+`)
)

// StableSignatureFromTemplate extracts a stable, request-independent diagnostic phrase from a
// Drain template so the Judge can match it reliably against base-commit test output in any language.
func StableSignatureFromTemplate(tmpl string) string {
	if strings.TrimSpace(tmpl) == "" {
		return ""
	}
	if diag := quotedDiagnosticSignature(tmpl); diag != "" {
		return diag
	}
	// If the template carries a structured error field (e.g. "err=gaierror: ..." or "error=timed out"),
	// prefer its wildcard-free diagnostic value over surrounding log tags or request IDs.
	if m := reStructuredErrField.FindStringSubmatch(tmpl); len(m) == 2 {
		val := strings.TrimSpace(m[1])
		// Stop before any trailing unrelated key=value field.
		val = reRequestMetaKV.ReplaceAllString(val, "")
		if sub := longestWildcardFreePhrase(val); len(sub) >= 6 {
			return capSigLen(sub)
		}
	}
	// A panic header names the runtime thread that happened to be executing. A reproduction
	// test runs on its own test thread, so the thread name is not part of the defect.
	// Keep the panic location, which is stable across threads.
	if m := rePanicThread.FindStringSubmatch(tmpl); len(m) == 2 {
		if sub := longestWildcardFreePhrase(m[1]); len(sub) >= 4 {
			return capSigLen("panicked at " + sub)
		}
	}
	// Strip request-specific metadata (customer=..., id=..., trace_id=..., pid=...) so unit tests
	// reproducing the same defect are not required to emit a production request's exact IDs.
	cleaned := reRequestMetaKV.ReplaceAllString(tmpl, " <*> ")
	best := longestWildcardFreePhrase(cleaned)
	if len(best) < 4 {
		best = longestWildcardFreePhrase(tmpl)
	}
	if len(best) < 4 {
		return ""
	}
	return capSigLen(best)
}

func longestWildcardFreePhrase(s string) string {
	parts := reWildcard.Split(s, -1)
	best := ""
	for _, p := range parts {
		p = reLeadingTag.ReplaceAllString(p, "")
		p = strings.Join(strings.Fields(p), " ")
		p = strings.Trim(strings.TrimSpace(p), "[](){}:;,-|")
		p = strings.TrimSpace(p)
		if len(p) > len(best) {
			best = p
		}
	}
	return best
}

func capSigLen(s string) string {
	if len(s) > 120 {
		return strings.TrimSpace(s[:120])
	}
	return s
}

// ExtractSignatureFromLogs mines Drain templates over raw incident logs and derives a stable
// signature from the rarest / highest-signal template (preferring error-like lines when present,
// otherwise the rarest non-empty template).
func ExtractSignatureFromLogs(logText string) string {
	lines := strings.Split(logText, "\n")
	d := NewDrain(4, 0.5)
	type cand struct {
		tmpl    string
		count   int
		isErr   bool
		isStruc bool
	}
	byID := map[string]*cand{}
	var order []string
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		res := d.Add(trimmed)
		c, ok := byID[res.ID]
		if !ok {
			c = &cand{tmpl: res.Template}
			byID[res.ID] = c
			order = append(order, res.ID)
		}
		c.tmpl = res.Template
		c.count++
		if res.IsError {
			c.isErr = true
		}
		if IsStructuredErrorLine(trimmed) {
			c.isStruc = true
		}
	}
	if len(order) == 0 {
		return ""
	}
	// Prefer structured-error or Drain-error templates first, then rarest template.
	bestID := ""
	for _, id := range order {
		c := byID[id]
		sig := StableSignatureFromTemplate(c.tmpl)
		if sig == "" {
			continue
		}
		if bestID == "" {
			bestID = id
			continue
		}
		b := byID[bestID]
		cPri := 0
		if c.isStruc || c.isErr {
			cPri = 1
		}
		bPri := 0
		if b.isStruc || b.isErr {
			bPri = 1
		}
		if cPri > bPri || (cPri == bPri && c.count < b.count) {
			bestID = id
		}
	}
	if bestID == "" {
		return ""
	}
	return StableSignatureFromTemplate(byID[bestID].tmpl)
}

// quotedDiagnosticSignature returns a structured-log diagnostic field (msg/error/err/message)
// when the template carries one. The longest wildcard-free chunk is often request metadata
// (path, query fields) rather than the failure itself, which makes a correct reproduction
// look like the wrong failure.
func quotedDiagnosticSignature(tmpl string) string {
	lower := strings.ToLower(tmpl)
	best := ""
	for _, key := range []string{"msg=\"", "error=\"", "err=\"", "message=\""} {
		idx := strings.Index(lower, key)
		if idx < 0 {
			continue
		}
		rest := tmpl[idx:]
		end := strings.IndexByte(rest[len(key):], '"')
		if end < 0 {
			continue
		}
		field := strings.TrimSpace(rest[:len(key)+end+1])
		if len(field) > len(best) {
			best = field
		}
	}
	if len(best) < 12 {
		return ""
	}
	if len(best) > 120 {
		best = strings.TrimSpace(best[:120])
	}
	return best
}
