package ebpf

import (
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/karimzakzouk/sentinel/pkg/core"
)

// PromSample represents one parsed sample line from Prometheus text exposition format.
type PromSample struct {
	Name   string
	Labels map[string]string
	Value  float64
}

// ParsePrometheusText parses Prometheus text exposition format (including OBI's
// target_info, http_server_request_duration_seconds_*, and rpc_server_call_duration_seconds_*).
func ParsePrometheusText(body string) []PromSample {
	var out []PromSample
	for _, rawLine := range strings.Split(body, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		sample, ok := parsePromLine(line)
		if ok {
			out = append(out, sample)
		}
	}
	return out
}

func parsePromLine(line string) (PromSample, bool) {
	var name string
	labels := make(map[string]string)
	rest := line

	if braceIdx := strings.IndexByte(line, '{'); braceIdx >= 0 {
		name = strings.TrimSpace(line[:braceIdx])
		endIdx := findClosingBrace(line, braceIdx+1)
		if endIdx < 0 {
			return PromSample{}, false
		}
		parsePromLabels(line[braceIdx+1:endIdx], labels)
		rest = strings.TrimSpace(line[endIdx+1:])
	} else {
		spIdx := strings.IndexAny(line, " \t")
		if spIdx < 0 {
			return PromSample{}, false
		}
		name = strings.TrimSpace(line[:spIdx])
		rest = strings.TrimSpace(line[spIdx+1:])
	}

	if name == "" || rest == "" {
		return PromSample{}, false
	}
	// Strip optional timestamp field after value.
	valStr := rest
	if spIdx := strings.IndexAny(rest, " \t"); spIdx >= 0 {
		valStr = rest[:spIdx]
	}
	val, err := strconv.ParseFloat(valStr, 64)
	if err != nil || math.IsNaN(val) || math.IsInf(val, 0) {
		return PromSample{}, false
	}
	return PromSample{Name: name, Labels: labels, Value: val}, true
}

func findClosingBrace(s string, start int) int {
	inQuote := false
	escaped := false
	for i := start; i < len(s); i++ {
		c := s[i]
		if escaped {
			escaped = false
			continue
		}
		if c == '\\' && inQuote {
			escaped = true
			continue
		}
		if c == '"' {
			inQuote = !inQuote
			continue
		}
		if c == '}' && !inQuote {
			return i
		}
	}
	return -1
}

func parsePromLabels(raw string, dst map[string]string) {
	i := 0
	n := len(raw)
	for i < n {
		for i < n && (raw[i] == ' ' || raw[i] == '\t' || raw[i] == ',') {
			i++
		}
		if i >= n {
			break
		}
		eq := strings.IndexByte(raw[i:], '=')
		if eq < 0 {
			break
		}
		key := strings.TrimSpace(raw[i : i+eq])
		i += eq + 1
		for i < n && (raw[i] == ' ' || raw[i] == '\t') {
			i++
		}
		if i >= n || raw[i] != '"' {
			break
		}
		i++ // skip opening quote
		var sb strings.Builder
		for i < n {
			c := raw[i]
			if c == '\\' && i+1 < n {
				next := raw[i+1]
				switch next {
				case 'n':
					sb.WriteByte('\n')
				case '\\':
					sb.WriteByte('\\')
				case '"':
					sb.WriteByte('"')
				default:
					sb.WriteByte(next)
				}
				i += 2
				continue
			}
			if c == '"' {
				i++
				break
			}
			sb.WriteByte(c)
			i++
		}
		if key != "" {
			dst[key] = sb.String()
		}
	}
}

// TargetInfoIndex indexes OBI/OpenTelemetry target_info resource attributes by
// instance / service_instance_id so metric series can be enriched with Kubernetes metadata.
type TargetInfoIndex struct {
	byInstance map[string]map[string]string
	byJob      map[string]map[string]string
}

func BuildTargetInfoIndex(samples []PromSample) TargetInfoIndex {
	idx := TargetInfoIndex{
		byInstance: make(map[string]map[string]string),
		byJob:      make(map[string]map[string]string),
	}
	for _, s := range samples {
		if s.Name != "target_info" {
			continue
		}
		if inst := s.Labels["instance"]; inst != "" {
			idx.byInstance[inst] = s.Labels
		}
		if sid := s.Labels["service_instance_id"]; sid != "" {
			idx.byInstance[sid] = s.Labels
		}
		if job := s.Labels["job"]; job != "" {
			if _, exists := idx.byJob[job]; !exists {
				idx.byJob[job] = s.Labels
			}
		}
	}
	return idx
}

func (t TargetInfoIndex) Enrich(labels map[string]string) map[string]string {
	var res map[string]string
	if inst := labels["instance"]; inst != "" {
		res = t.byInstance[inst]
	}
	if res == nil {
		if sid := labels["service_instance_id"]; sid != "" {
			res = t.byInstance[sid]
		}
	}
	if res == nil {
		if job := labels["job"]; job != "" {
			res = t.byJob[job]
		}
	}
	if res == nil {
		return labels
	}
	merged := make(map[string]string, len(res)+len(labels))
	for k, v := range res {
		merged[k] = v
	}
	for k, v := range labels {
		if v != "" {
			merged[k] = v
		}
	}
	return merged
}

// GoldenSignalWindow is the aggregated HTTP or gRPC golden-signal summary for one
// workload over a single scrape window.
type GoldenSignalWindow struct {
	EntityID            core.EntityID
	Namespace           string
	Protocol            string // "http" | "grpc"
	RevisionHint        string // e.g. k8s_replicaset_name or pod hash when observed
	TotalRequests       float64
	ErrorRequests       float64 // HTTP 5xx or gRPC server errors
	ClientErrorRequests float64 // HTTP 4xx
	StatusClasses       map[string]float64
	TopErrorCode        string
	TopErrorMethod      string
	TopErrorRoute       string
	TopMethod           string
	TopRoute            string
	RequestRateRPS      float64
	ErrorRate           float64
	MeanLatencyMs       float64
	P95LatencyMs        float64
	WindowDuration      time.Duration
	ObservedAt          time.Time
}

type seriesDeltaTracker struct {
	prevByTarget map[string]map[string]float64 // targetURL -> seriesKey -> last cumulative value
	lastScrape   map[string]time.Time
}

func newSeriesDeltaTracker() *seriesDeltaTracker {
	return &seriesDeltaTracker{
		prevByTarget: make(map[string]map[string]float64),
		lastScrape:   make(map[string]time.Time),
	}
}

type bucketSample struct {
	le    float64
	delta float64
}

type workloadAccum struct {
	entityID       core.EntityID
	namespace      string
	protocol       string
	revisions      map[string]bool
	totalCount     float64
	errorCount     float64
	clientErrCount float64
	sumSeconds     float64
	statusClasses  map[string]float64
	errCodeCounts  map[string]float64
	errMethodRoute map[string]float64
	allMethodRoute map[string]float64
	buckets        map[float64]float64
}

// DeltaFromScrape computes counter deltas for one scrape target and merges them into accumulators.
// On the very first scrape of a target, counters are seeded without emitting historical totals.
func (d *seriesDeltaTracker) DeltaFromScrape(
	target string,
	now time.Time,
	samples []PromSample,
	resolveEntity func(labels map[string]string) (core.EntityID, string, string, bool),
	excludeRoute func(entityID core.EntityID, route string) bool,
	accums map[string]*workloadAccum,
) (dt time.Duration, seeded bool) {
	prev, hadPrev := d.prevByTarget[target]
	lastTime := d.lastScrape[target]
	curr := make(map[string]float64, len(samples))

	ti := BuildTargetInfoIndex(samples)

	for _, s := range samples {
		proto, kind, ok := classifyOBIMetric(s.Name)
		if !ok {
			continue
		}
		enriched := ti.Enrich(s.Labels)
		entityID, ns, revHint, mapped := resolveEntity(enriched)
		if !mapped {
			continue
		}
		if proto == "http" && excludeRoute != nil {
			route := firstNonEmpty(enriched["http_route"], enriched["url_path"])
			if route != "" && excludeRoute(entityID, route) {
				continue
			}
		}

		sKey := metricSeriesKey(s.Name, enriched)
		curr[sKey] = s.Value

		if !hadPrev {
			continue
		}
		prevVal, seen := prev[sKey]
		var delta float64
		if !seen {
			// Brand-new series appearing after initial seed (e.g. first 502 error series):
			// its current value is the true delta since the previous scrape.
			delta = s.Value
		} else if s.Value >= prevVal {
			delta = s.Value - prevVal
		} else {
			// Counter reset (pod restart / OBI restart).
			delta = s.Value
		}
		if delta <= 0 {
			continue
		}

		accKey := string(entityID) + "|" + proto
		acc, exists := accums[accKey]
		if !exists {
			acc = &workloadAccum{
				entityID:       entityID,
				namespace:      ns,
				protocol:       proto,
				revisions:      make(map[string]bool),
				statusClasses:  make(map[string]float64),
				errCodeCounts:  make(map[string]float64),
				errMethodRoute: make(map[string]float64),
				allMethodRoute: make(map[string]float64),
				buckets:        make(map[float64]float64),
			}
			accums[accKey] = acc
		}
		if revHint != "" {
			acc.revisions[revHint] = true
		}

		switch kind {
		case metricCount:
			acc.totalCount += delta
			statusClass, code, isServerErr, isClientErr := classifyStatus(proto, enriched)
			if statusClass != "" {
				acc.statusClasses[statusClass] += delta
			}
			mrAll := formatMethodRoute(proto, enriched)
			if mrAll != "" {
				acc.allMethodRoute[mrAll] += delta
			}
			if isServerErr {
				acc.errorCount += delta
				if code != "" {
					acc.errCodeCounts[code] += delta
				}
				if mrAll != "" {
					acc.errMethodRoute[mrAll] += delta
				}
			} else if isClientErr {
				acc.clientErrCount += delta
			}
		case metricSum:
			acc.sumSeconds += delta
		case metricBucket:
			leStr := enriched["le"]
			if leStr == "+Inf" || leStr == "Inf" {
				acc.buckets[math.Inf(1)] += delta
			} else if le, err := strconv.ParseFloat(leStr, 64); err == nil {
				acc.buckets[le] += delta
			}
		}
	}

	d.prevByTarget[target] = curr
	d.lastScrape[target] = now
	if !hadPrev {
		return 0, true
	}
	dt = now.Sub(lastTime)
	if dt <= 0 {
		dt = time.Second
	}
	return dt, false
}

type metricKind int

const (
	metricCount metricKind = iota + 1
	metricSum
	metricBucket
)

// classifyOBIMetric recognizes OpenTelemetry eBPF Instrumentation (OBI / Beyla) server-side
// HTTP and gRPC duration histogram series. We intentionally observe server-side metrics only,
// and never request/response bodies or headers.
func classifyOBIMetric(name string) (proto string, kind metricKind, ok bool) {
	switch name {
	case "http_server_request_duration_seconds_count", "http_server_duration_seconds_count":
		return "http", metricCount, true
	case "http_server_request_duration_seconds_sum", "http_server_duration_seconds_sum":
		return "http", metricSum, true
	case "http_server_request_duration_seconds_bucket", "http_server_duration_seconds_bucket":
		return "http", metricBucket, true
	case "rpc_server_call_duration_seconds_count", "rpc_server_duration_seconds_count":
		return "grpc", metricCount, true
	case "rpc_server_call_duration_seconds_sum", "rpc_server_duration_seconds_sum":
		return "grpc", metricSum, true
	case "rpc_server_call_duration_seconds_bucket", "rpc_server_duration_seconds_bucket":
		return "grpc", metricBucket, true
	default:
		return "", 0, false
	}
}

func classifyStatus(proto string, labels map[string]string) (class, code string, serverErr, clientErr bool) {
	if proto == "http" {
		code = labels["http_response_status_code"]
		if code == "" {
			code = labels["http_status_code"]
		}
		n, err := strconv.Atoi(code)
		if err != nil || n <= 0 {
			return "unknown", code, false, false
		}
		switch {
		case n >= 500 && n < 600:
			return "5xx", code, true, false
		case n >= 400 && n < 500:
			return "4xx", code, false, true
		case n >= 300 && n < 400:
			return "3xx", code, false, false
		case n >= 200 && n < 300:
			return "2xx", code, false, false
		default:
			return "1xx", code, false, false
		}
	}
	// gRPC status codes (numeric or canonical name).
	code = labels["rpc_grpc_status_code"]
	if code == "" {
		code = labels["grpc_status_code"]
	}
	upper := strings.ToUpper(strings.TrimSpace(code))
	switch upper {
	case "", "0", "OK":
		return "ok", "0", false, false
	case "2", "UNKNOWN", "4", "DEADLINE_EXCEEDED", "8", "RESOURCE_EXHAUSTED",
		"12", "UNIMPLEMENTED", "13", "INTERNAL", "14", "UNAVAILABLE", "15", "DATA_LOSS":
		return "server_error", upper, true, false
	default:
		return "client_error", upper, false, true
	}
}

func formatMethodRoute(proto string, labels map[string]string) string {
	if proto == "http" {
		method := labels["http_request_method"]
		if method == "" {
			method = labels["http_method"]
		}
		route := labels["http_route"]
		if route == "" {
			route = labels["url_path"]
		}
		if method == "" && route == "" {
			return ""
		}
		if method == "" {
			return route
		}
		if route == "" {
			return method
		}
		return method + " " + route
	}
	method := labels["rpc_method"]
	svc := labels["rpc_service"]
	if svc != "" && method != "" {
		return svc + "/" + method
	}
	return method
}

func metricSeriesKey(name string, labels map[string]string) string {
	keys := make([]string, 0, len(labels))
	for k := range labels {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var sb strings.Builder
	sb.WriteString(name)
	sb.WriteByte('{')
	for i, k := range keys {
		if i > 0 {
			sb.WriteByte(',')
		}
		sb.WriteString(k)
		sb.WriteByte('=')
		sb.WriteString(labels[k])
	}
	sb.WriteByte('}')
	return sb.String()
}

func finalizeWindows(accums map[string]*workloadAccum, dt time.Duration, now time.Time) []GoldenSignalWindow {
	if dt <= 0 {
		dt = time.Second
	}
	dtSec := dt.Seconds()
	out := make([]GoldenSignalWindow, 0, len(accums))
	for _, acc := range accums {
		if acc.totalCount <= 0 {
			continue
		}
		meanMs := 0.0
		if acc.sumSeconds > 0 {
			meanMs = (acc.sumSeconds / acc.totalCount) * 1000.0
		}
		p95Ms := estimateHistogramQuantileMs(acc.buckets, 0.95)
		if p95Ms <= 0 {
			p95Ms = meanMs
		}

		topCode := topMapKey(acc.errCodeCounts)
		topMR := topMapKey(acc.errMethodRoute)
		topMethod, topRoute := splitMethodRoute(topMR)
		allMR := topMapKey(acc.allMethodRoute)
		allMethod, allRoute := splitMethodRoute(allMR)

		revHint := ""
		if len(acc.revisions) == 1 {
			for r := range acc.revisions {
				revHint = r
			}
		} else if len(acc.revisions) > 1 {
			revs := make([]string, 0, len(acc.revisions))
			for r := range acc.revisions {
				revs = append(revs, r)
			}
			sort.Strings(revs)
			revHint = strings.Join(revs, ",")
		}

		out = append(out, GoldenSignalWindow{
			EntityID:            acc.entityID,
			Namespace:           acc.namespace,
			Protocol:            acc.protocol,
			RevisionHint:        revHint,
			TotalRequests:       acc.totalCount,
			ErrorRequests:       acc.errorCount,
			ClientErrorRequests: acc.clientErrCount,
			StatusClasses:       acc.statusClasses,
			TopErrorCode:        topCode,
			TopErrorMethod:      topMethod,
			TopErrorRoute:       topRoute,
			TopMethod:           allMethod,
			TopRoute:            allRoute,
			RequestRateRPS:      acc.totalCount / dtSec,
			ErrorRate:           acc.errorCount / acc.totalCount,
			MeanLatencyMs:       meanMs,
			P95LatencyMs:        p95Ms,
			WindowDuration:      dt,
			ObservedAt:          now,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].EntityID != out[j].EntityID {
			return out[i].EntityID < out[j].EntityID
		}
		return out[i].Protocol < out[j].Protocol
	})
	return out
}

func estimateHistogramQuantileMs(buckets map[float64]float64, q float64) float64 {
	if len(buckets) == 0 {
		return 0
	}
	bs := make([]bucketSample, 0, len(buckets))
	for le, c := range buckets {
		bs = append(bs, bucketSample{le: le, delta: c})
	}
	sort.Slice(bs, func(i, j int) bool { return bs[i].le < bs[j].le })

	total := bs[len(bs)-1].delta
	if total <= 0 {
		return 0
	}
	rank := q * total
	prevLe := 0.0
	prevCount := 0.0
	for _, b := range bs {
		if b.delta >= rank {
			if math.IsInf(b.le, 1) {
				return prevLe * 1000.0
			}
			span := b.delta - prevCount
			if span <= 0 {
				return b.le * 1000.0
			}
			frac := (rank - prevCount) / span
			if frac < 0 {
				frac = 0
			}
			if frac > 1 {
				frac = 1
			}
			return (prevLe + frac*(b.le-prevLe)) * 1000.0
		}
		prevLe = b.le
		prevCount = b.delta
	}
	return 0
}

func topMapKey(m map[string]float64) string {
	bestK := ""
	bestV := -1.0
	for k, v := range m {
		if v > bestV || (v == bestV && k < bestK) {
			bestK = k
			bestV = v
		}
	}
	return bestK
}

func splitMethodRoute(mr string) (string, string) {
	if mr == "" {
		return "", ""
	}
	if sp := strings.IndexByte(mr, ' '); sp >= 0 {
		return mr[:sp], strings.TrimSpace(mr[sp+1:])
	}
	return mr, ""
}
