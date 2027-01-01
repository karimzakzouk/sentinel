package ebpf

import (
	"fmt"
	"math"
	"sync"
	"time"

	"github.com/karimzakzouk/sentinel/pkg/core"
)

// SensitivityPolicy defines the explicit, operator-configurable anomaly sensitivity
// for baseline-learned HTTP/gRPC golden signals.
type SensitivityPolicy struct {
	MinWarmupWindows      int
	MinRequestsPerWindow  int
	ErrorRateMultiplier   float64
	ErrorRateSigma        float64
	ZeroBaselineErrorRate float64 // minimum 5xx rate when healthy baseline error rate is 0
	ColdStartErrorRate    float64 // sustained 5xx rate that triggers even before warmup (never folded into baseline)
	LatencyMultiplier     float64
	LatencySigma          float64
	ConsecutiveAnomalies  int
}

// DefaultSensitivityPolicy returns conservative defaults that balance fast detection
// of real regressions against false positives on noisy or low-traffic services.
func DefaultSensitivityPolicy() SensitivityPolicy {
	return SensitivityPolicy{
		MinWarmupWindows:      3,
		MinRequestsPerWindow:  5,
		ErrorRateMultiplier:   3.0,
		ErrorRateSigma:        3.0,
		ZeroBaselineErrorRate: 0.05,
		ColdStartErrorRate:    0.25,
		LatencyMultiplier:     3.0,
		LatencySigma:          3.0,
		ConsecutiveAnomalies:  2,
	}
}

func (p SensitivityPolicy) withDefaults() SensitivityPolicy {
	d := DefaultSensitivityPolicy()
	if p.MinWarmupWindows <= 0 {
		p.MinWarmupWindows = d.MinWarmupWindows
	}
	if p.MinRequestsPerWindow <= 0 {
		p.MinRequestsPerWindow = d.MinRequestsPerWindow
	}
	if p.ErrorRateMultiplier <= 0 {
		p.ErrorRateMultiplier = d.ErrorRateMultiplier
	}
	if p.ErrorRateSigma <= 0 {
		p.ErrorRateSigma = d.ErrorRateSigma
	}
	if p.ZeroBaselineErrorRate <= 0 {
		p.ZeroBaselineErrorRate = d.ZeroBaselineErrorRate
	}
	if p.ColdStartErrorRate <= 0 {
		p.ColdStartErrorRate = d.ColdStartErrorRate
	}
	if p.LatencyMultiplier <= 0 {
		p.LatencyMultiplier = d.LatencyMultiplier
	}
	if p.LatencySigma <= 0 {
		p.LatencySigma = d.LatencySigma
	}
	if p.ConsecutiveAnomalies <= 0 {
		p.ConsecutiveAnomalies = d.ConsecutiveAnomalies
	}
	return p
}

// GoldenAnomaly represents a confirmed baseline-learned HTTP/gRPC error-rate or latency anomaly.
type GoldenAnomaly struct {
	EntityID     core.EntityID
	Namespace    string
	Protocol     string // "http" | "grpc"
	Kind         string // "error_rate_spike" | "latency_regression"
	Value        float64
	BaselineMean float64
	ZScore       float64
	NewRevision  bool
	Window       GoldenSignalWindow
	Summary      string
}

// TrafficSnapshot holds recent eBPF-measured traffic & error-rate samples for verification.
type TrafficSnapshot struct {
	RPS              float64
	PreErrorSamples  []float64
	PostErrorSamples []float64
	ObservedAt       time.Time
}

type welfordStats struct {
	n    int
	mean float64
	m2   float64
	max  float64
}

func (w *welfordStats) add(x float64) {
	w.n++
	delta := x - w.mean
	w.mean += delta / float64(w.n)
	delta2 := x - w.mean
	w.m2 += delta * delta2
	if w.n == 1 || x > w.max {
		w.max = x
	}
}

func (w *welfordStats) std() float64 {
	if w.n < 2 {
		return 0
	}
	return math.Sqrt(w.m2 / float64(w.n-1))
}

type workloadGoldenState struct {
	healthyWindows int
	errStats       welfordStats
	latStats       welfordStats
	rpsStats       welfordStats

	baselineRevision string
	errStreak        int
	latStreak        int

	lastRPS          float64
	lastObservedAt   time.Time
	preErrorSamples  []float64
	postErrorSamples []float64
}

// GoldenBaselineTracker learns normal HTTP/gRPC error-rate and latency baselines per
// (workload, protocol) and detects regressions without hardcoded per-service thresholds.
type GoldenBaselineTracker struct {
	mu     sync.Mutex
	policy SensitivityPolicy
	states map[string]*workloadGoldenState // "<entityID>|<protocol>"
}

func NewGoldenBaselineTracker(policy SensitivityPolicy) *GoldenBaselineTracker {
	return &GoldenBaselineTracker{
		policy: policy.withDefaults(),
		states: make(map[string]*workloadGoldenState),
	}
}

// Observe ingests one GoldenSignalWindow for a workload+protocol, updates its rolling
// traffic record and healthy baseline (when non-anomalous), and returns any confirmed anomalies.
func (t *GoldenBaselineTracker) Observe(w GoldenSignalWindow, recentChange bool) []GoldenAnomaly {
	t.mu.Lock()
	defer t.mu.Unlock()

	key := string(w.EntityID) + "|" + w.Protocol
	st, ok := t.states[key]
	if !ok {
		st = &workloadGoldenState{}
		t.states[key] = st
	}

	st.lastRPS = w.RequestRateRPS
	st.lastObservedAt = w.ObservedAt
	st.postErrorSamples = appendCapped(st.postErrorSamples, w.ErrorRate, 30)

	// Require minimum traffic volume before evaluating anomaly statistics.
	if w.TotalRequests < float64(t.policy.MinRequestsPerWindow) {
		return nil
	}

	revisionChanged := recentChange
	if st.baselineRevision != "" && w.RevisionHint != "" && w.RevisionHint != st.baselineRevision {
		revisionChanged = true
	}

	warmedUp := st.healthyWindows >= t.policy.MinWarmupWindows
	var anomalies []GoldenAnomaly
	isErrAnomalous := false
	isLatAnomalous := false

	// 1. Error-rate anomaly check.
	if warmedUp {
		baseMean := st.errStats.mean
		baseStd := st.errStats.std()
		floor := t.policy.ZeroBaselineErrorRate
		multThresh := baseMean * t.policy.ErrorRateMultiplier
		sigmaThresh := baseMean + t.policy.ErrorRateSigma*baseStd
		threshold := math.Max(floor, math.Max(multThresh, sigmaThresh))

		if w.ErrorRate >= threshold && w.ErrorRate > st.errStats.max {
			isErrAnomalous = true
			st.errStreak++
			if st.errStreak >= t.policy.ConsecutiveAnomalies {
				z := computeZ(w.ErrorRate, baseMean, baseStd)
				anomalies = append(anomalies, GoldenAnomaly{
					EntityID:     w.EntityID,
					Namespace:    w.Namespace,
					Protocol:     w.Protocol,
					Kind:         "error_rate_spike",
					Value:        w.ErrorRate,
					BaselineMean: baseMean,
					ZScore:       z,
					NewRevision:  revisionChanged,
					Window:       w,
					Summary:      formatErrorSummary(w, baseMean, false),
				})
			}
		} else {
			st.errStreak = 0
		}
	} else {
		// Cold-start protection: never fold already-broken high-5xx windows into the healthy
		// baseline, and fire if sustained across ConsecutiveAnomalies windows.
		if w.ErrorRate >= t.policy.ColdStartErrorRate {
			isErrAnomalous = true
			st.errStreak++
			if st.errStreak >= t.policy.ConsecutiveAnomalies {
				anomalies = append(anomalies, GoldenAnomaly{
					EntityID:     w.EntityID,
					Namespace:    w.Namespace,
					Protocol:     w.Protocol,
					Kind:         "error_rate_spike",
					Value:        w.ErrorRate,
					BaselineMean: 0,
					ZScore:       0,
					NewRevision:  revisionChanged,
					Window:       w,
					Summary:      formatErrorSummary(w, 0, true),
				})
			}
		} else {
			st.errStreak = 0
		}
	}

	// 2. Latency regression check (only once warmed up with positive baseline latency).
	if warmedUp && w.P95LatencyMs > 0 && st.latStats.mean > 0 {
		baseMean := st.latStats.mean
		baseStd := st.latStats.std()
		multThresh := baseMean * t.policy.LatencyMultiplier
		sigmaThresh := baseMean + t.policy.LatencySigma*baseStd
		threshold := math.Max(multThresh, sigmaThresh)

		if w.P95LatencyMs >= threshold && w.P95LatencyMs > st.latStats.max {
			isLatAnomalous = true
			st.latStreak++
			if st.latStreak >= t.policy.ConsecutiveAnomalies {
				z := computeZ(w.P95LatencyMs, baseMean, baseStd)
				anomalies = append(anomalies, GoldenAnomaly{
					EntityID:     w.EntityID,
					Namespace:    w.Namespace,
					Protocol:     w.Protocol,
					Kind:         "latency_regression",
					Value:        w.P95LatencyMs,
					BaselineMean: baseMean,
					ZScore:       z,
					NewRevision:  revisionChanged,
					Window:       w,
					Summary: fmt.Sprintf("%s p95 latency regression on %s: %.1fms vs baseline %.1fms (%.1f req/s)",
						w.Protocol, w.EntityID, w.P95LatencyMs, baseMean, w.RequestRateRPS),
				})
			}
		} else {
			st.latStreak = 0
		}
	}

	// Fold only healthy, non-anomalous windows into the learned baseline.
	// If a new revision is unhealthy, never pollute the previous healthy baseline.
	if !isErrAnomalous && !isLatAnomalous && (!revisionChanged || !warmedUp) {
		st.healthyWindows++
		st.errStats.add(w.ErrorRate)
		if w.P95LatencyMs > 0 {
			st.latStats.add(w.P95LatencyMs)
		}
		st.rpsStats.add(w.RequestRateRPS)
		st.preErrorSamples = appendCapped(st.preErrorSamples, w.ErrorRate, 30)
		if w.RevisionHint != "" {
			st.baselineRevision = w.RevisionHint
		}
	}

	return anomalies
}

// TrafficFor aggregates the freshest eBPF traffic snapshot across protocols for entityID.
func (t *GoldenBaselineTracker) TrafficFor(entityID core.EntityID, maxAge time.Duration) (TrafficSnapshot, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()

	now := time.Now().UTC()
	var out TrafficSnapshot
	found := false
	prefix := string(entityID) + "|"
	for key, st := range t.states {
		if len(key) <= len(prefix) || key[:len(prefix)] != prefix {
			continue
		}
		if maxAge > 0 && !st.lastObservedAt.IsZero() && now.Sub(st.lastObservedAt) > maxAge {
			continue
		}
		found = true
		out.RPS += st.lastRPS
		if st.lastObservedAt.After(out.ObservedAt) {
			out.ObservedAt = st.lastObservedAt
		}
		if len(out.PreErrorSamples) == 0 && len(st.preErrorSamples) > 0 {
			out.PreErrorSamples = append([]float64(nil), st.preErrorSamples...)
		}
		if len(out.PostErrorSamples) == 0 && len(st.postErrorSamples) > 0 {
			out.PostErrorSamples = append([]float64(nil), st.postErrorSamples...)
		}
	}
	return out, found
}

// ObservedWorkloadCount returns how many distinct workloads have been observed.
func (t *GoldenBaselineTracker) ObservedWorkloadCount() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	seen := make(map[string]bool)
	for key := range t.states {
		for i := 0; i < len(key); i++ {
			if key[i] == '|' {
				seen[key[:i]] = true
				break
			}
		}
	}
	return len(seen)
}

func computeZ(val, mean, std float64) float64 {
	if std < 1e-6 {
		if val > mean {
			return 10.0
		}
		return 0
	}
	return (val - mean) / std
}

func formatErrorSummary(w GoldenSignalWindow, baselineMean float64, coldStart bool) string {
	detail := ""
	if w.TopErrorCode != "" {
		detail = fmt.Sprintf(" (top status %s", w.TopErrorCode)
		if w.TopErrorMethod != "" || w.TopErrorRoute != "" {
			detail += fmt.Sprintf(" on %s %s", w.TopErrorMethod, w.TopErrorRoute)
		}
		detail += ")"
	}
	if coldStart {
		return fmt.Sprintf("eBPF %s server error rate %.1f%% (%.0f/%.0f reqs, %.1f req/s) since observation started (no healthy baseline established)%s",
			w.Protocol, w.ErrorRate*100, w.ErrorRequests, w.TotalRequests, w.RequestRateRPS, detail)
	}
	return fmt.Sprintf("eBPF %s server error rate spiked to %.1f%% vs %.1f%% baseline (%.0f/%.0f reqs, %.1f req/s)%s",
		w.Protocol, w.ErrorRate*100, baselineMean*100, w.ErrorRequests, w.TotalRequests, w.RequestRateRPS, detail)
}

func appendCapped(slice []float64, v float64, capLen int) []float64 {
	slice = append(slice, v)
	if len(slice) > capLen {
		slice = slice[len(slice)-capLen:]
	}
	return slice
}
