package ebpf

import (
	"context"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/karimzakzouk/sentinel/internal/config"
	"github.com/karimzakzouk/sentinel/internal/verify"
	"github.com/karimzakzouk/sentinel/pkg/core"
	"github.com/karimzakzouk/sentinel/pkg/plugin"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8s "k8s.io/client-go/kubernetes"
)

const (
	defaultLabelSelector = "app.kubernetes.io/component=ebpf-agent,app.kubernetes.io/part-of=sentinel"
	defaultMetricsPort   = 8999
	defaultMetricsPath   = "/metrics"
)

// RecentChangeChecker checks whether an entity had a recent change (e.g. rollout/deploy)
// so anomalies on newly deployed revisions are flagged without polluting the healthy baseline.
// SelfTrafficProvider reports Sentinel's own synthetic probe rate and metrics paths
// so eBPF excludes Sentinel's self-generated requests from real user traffic.
type SelfTrafficProvider interface {
	OwnProbeRPS(entityID core.EntityID) float64
	MetricsPaths(entityID core.EntityID) []string
}

type RecentChangeChecker interface {
	RecentChangesForNeighborhood(ctx context.Context, entityID core.EntityID, maxHops int, since time.Time, limit int) ([]core.Change, error)
}

// PluginStatus reports the live operational state of the eBPF HTTP/gRPC signal source.
type PluginStatus struct {
	Available         bool   `json:"available"`
	Reason            string `json:"reason,omitempty"`
	ActiveTargets     int    `json:"active_targets"`
	ObservedWorkloads int    `json:"observed_workloads"`
}

// Plugin implements plugin.SourcePlugin using OpenTelemetry eBPF Instrumentation (OBI)
// DaemonSet Prometheus endpoints to collect language-agnostic HTTP/gRPC golden signals
// (request rate, error rate by status class, latency) with zero application changes.
type Plugin struct {
	cfg           config.EBPFConfig
	client        k8s.Interface
	httpClient    *http.Client
	mapper        *WorkloadMapper
	tracker       *GoldenBaselineTracker
	deltas        *seriesDeltaTracker
	changes       RecentChangeChecker
	selfTraffic   SelfTrafficProvider
	rolloutWindow time.Duration

	mu        sync.RWMutex
	available bool
	reason    string
	active    int
	lastLog   string
	cancel    context.CancelFunc
	wg        sync.WaitGroup
}

// New creates a new eBPF golden-signals SourcePlugin. client may be nil when using static_targets
// or running outside a Kubernetes cluster (in which case it degrades honestly).
func New(cfg config.EBPFConfig, client k8s.Interface) *Plugin {
	timeout := cfg.ScrapeTimeout
	if timeout <= 0 {
		timeout = 4 * time.Second
	}
	policy := SensitivityPolicy{
		MinWarmupWindows:      cfg.MinWarmupWindows,
		MinRequestsPerWindow:  cfg.MinRequestsPerWindow,
		ErrorRateMultiplier:   cfg.ErrorRateMultiplier,
		ErrorRateSigma:        cfg.ErrorRateSigma,
		ZeroBaselineErrorRate: cfg.ZeroBaselineErrorRate,
		ColdStartErrorRate:    cfg.ColdStartErrorRate,
		LatencyMultiplier:     cfg.LatencyMultiplier,
		LatencySigma:          cfg.LatencySigma,
		ConsecutiveAnomalies:  cfg.ConsecutiveAnomalies,
	}
	p := &Plugin{
		cfg:           cfg,
		client:        client,
		httpClient:    &http.Client{Timeout: timeout},
		mapper:        NewWorkloadMapper(client, cfg.ExcludeNamespaces),
		tracker:       NewGoldenBaselineTracker(policy),
		deltas:        newSeriesDeltaTracker(),
		rolloutWindow: 30 * time.Minute,
	}
	if !cfg.ShouldEnable() {
		p.available = false
		p.reason = "disabled by configuration (ebpf.enabled=false)"
	} else {
		p.available = false
		p.reason = "initializing eBPF agent discovery"
	}
	return p
}

// WithSelfTrafficProvider attaches Sentinel's synthetic prober so self-generated probe
// and metrics scrape traffic is subtracted from eBPF-measured user traffic.
func (p *Plugin) WithSelfTrafficProvider(s SelfTrafficProvider) *Plugin {
	p.selfTraffic = s
	return p
}

// WithChangeChecker attaches a graph/change checker to correlate anomalies with recent deploys.
func (p *Plugin) WithChangeChecker(c RecentChangeChecker, rolloutRecency time.Duration) *Plugin {
	p.changes = c
	if rolloutRecency > 0 {
		p.rolloutWindow = rolloutRecency
	}
	return p
}

func (p *Plugin) Info() plugin.PluginInfo {
	return plugin.PluginInfo{
		Name:         "ebpf",
		Version:      "3.0.0",
		Capabilities: []string{"source", "traffic"},
	}
}

// Health returns nil when eBPF HTTP/gRPC scraping is active, or an honest degradation error
// prefixed with "HTTP signal unavailable: " explaining why it cannot run in this environment.
func (p *Plugin) Health(_ context.Context) error {
	p.mu.RLock()
	avail := p.available
	reason := p.reason
	p.mu.RUnlock()
	if avail {
		return nil
	}
	if reason == "" {
		reason = "no healthy eBPF agent endpoints reachable"
	}
	return fmt.Errorf("HTTP signal unavailable: %s", reason)
}

// Status returns a structured snapshot of the eBPF plugin's availability and coverage.
func (p *Plugin) Status() PluginStatus {
	p.mu.RLock()
	avail := p.available
	reason := p.reason
	active := p.active
	p.mu.RUnlock()
	return PluginStatus{
		Available:         avail,
		Reason:            reason,
		ActiveTargets:     active,
		ObservedWorkloads: p.tracker.ObservedWorkloadCount(),
	}
}

func (p *Plugin) Close() error {
	p.mu.Lock()
	cancel := p.cancel
	p.cancel = nil
	p.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	p.wg.Wait()
	return nil
}

// Start launches the background OBI DaemonSet discovery & scrape loop.
// It never returns a fatal error when eBPF is unavailable in the cluster; instead it
// degrades honestly, reporting "HTTP signal unavailable: <reason>" via Health() and logs.
func (p *Plugin) Start(ctx context.Context, sink plugin.EventSink) error {
	if !p.cfg.ShouldEnable() {
		p.setUnavailable("disabled by configuration (ebpf.enabled=false)")
		return nil
	}
	interval := p.cfg.ScrapeInterval
	if interval <= 0 {
		interval = 5 * time.Second
	}

	loopCtx, cancel := context.WithCancel(ctx)
	p.mu.Lock()
	p.cancel = cancel
	p.mu.Unlock()

	p.wg.Add(1)
	go func() {
		defer p.wg.Done()
		// Immediate first scrape to seed counters and diagnose availability early.
		p.ScrapeOnce(loopCtx, sink)

		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-loopCtx.Done():
				return
			case <-ticker.C:
				p.ScrapeOnce(loopCtx, sink)
			}
		}
	}()
	return nil
}

// ScrapeOnce discovers OBI scrape targets, pulls Prometheus metrics, computes per-workload
// golden-signal deltas, updates learned baselines, and emits signals on confirmed anomalies.
func (p *Plugin) ScrapeOnce(ctx context.Context, sink plugin.EventSink) {
	targets, diagReason := p.discoverTargets(ctx)
	if len(targets) == 0 {
		p.setUnavailable(diagReason)
		return
	}

	now := time.Now().UTC()
	accums := make(map[string]*workloadAccum)
	var maxDT time.Duration
	okTargets := 0
	var lastErr error

	for _, target := range targets {
		body, err := p.fetchMetrics(ctx, target)
		if err != nil {
			lastErr = err
			continue
		}
		okTargets++
		samples := ParsePrometheusText(body)
		dt, seeded := p.deltas.DeltaFromScrape(target, now, samples, func(labels map[string]string) (core.EntityID, string, string, bool) {
			return p.mapper.Resolve(ctx, labels)
		}, func(entityID core.EntityID, route string) bool {
			return p.isInternalRoute(ctx, entityID, route)
		}, accums)
		if !seeded && dt > maxDT {
			maxDT = dt
		}
	}

	if okTargets == 0 {
		reason := "failed to scrape eBPF agent endpoints"
		if lastErr != nil {
			reason = fmt.Sprintf("failed to scrape eBPF agent endpoints: %v", lastErr)
		}
		p.setUnavailable(reason)
		return
	}

	p.setAvailable(okTargets)
	if len(accums) == 0 || sink == nil {
		return
	}

	windows := finalizeWindows(accums, maxDT, now)
	for _, w := range windows {
		// Subtract Sentinel's own synthetic probe RPS so self-probes are never mistaken for user traffic.
		if p.selfTraffic != nil && w.Protocol == "http" {
			own := p.selfTraffic.OwnProbeRPS(w.EntityID)
			if own > 0 {
				w.RequestRateRPS -= own
				if w.RequestRateRPS < 0 {
					w.RequestRateRPS = 0
				}
			}
		}
		recentChange := p.hasRecentChange(ctx, w.EntityID, now)
		anomalies := p.tracker.Observe(w, recentChange)

		// Emit periodic metric sample for request rate so telemetry is visible in the pipeline.
		_ = sink.EmitSignal(ctx, core.Signal{
			ID:       "ebpf-rps-" + uuid.NewString()[:8],
			EntityID: w.EntityID,
			Kind:     core.SignalMetricSample,
			Name:     w.Protocol + ".request_rate",
			Severity: core.SeverityInfo,
			Value:    w.RequestRateRPS,
			Unit:     "req/s",
			Message:  fmt.Sprintf("%s %.2f req/s, error_rate=%.1f%%, p95=%.1fms", w.Protocol, w.RequestRateRPS, w.ErrorRate*100, w.P95LatencyMs),
			Labels: func() map[string]string {
				m := map[string]string{
					"source":    "ebpf",
					"protocol":  w.Protocol,
					"namespace": w.Namespace,
				}
				if w.TopMethod != "" {
					m["top_method"] = w.TopMethod
				}
				if w.TopRoute != "" {
					m["top_route"] = w.TopRoute
				}
				return m
			}(),
			ObservedAt: w.ObservedAt,
		})

		for _, a := range anomalies {
			sev := core.SeverityCritical
			sigName := a.Protocol + ".error_rate_anomaly"
			unit := "ratio"
			if a.Kind == "latency_regression" {
				sev = core.SeverityWarning
				sigName = a.Protocol + ".latency_anomaly"
				unit = "ms"
			}
			labels := map[string]string{
				"source":           "ebpf",
				"protocol":         a.Protocol,
				"namespace":        a.Namespace,
				"baseline_anomaly": "true",
				"anomaly_kind":     a.Kind,
				"baseline_mean":    strconv.FormatFloat(a.BaselineMean, 'f', 4, 64),
				"z_score":          strconv.FormatFloat(a.ZScore, 'f', 2, 64),
				"request_rate_rps": strconv.FormatFloat(a.Window.RequestRateRPS, 'f', 2, 64),
				"error_rate":       strconv.FormatFloat(a.Window.ErrorRate, 'f', 4, 64),
			}
			if a.NewRevision {
				labels["new_revision"] = "true"
			}
			if a.Window.TopErrorCode != "" {
				labels["status_code"] = a.Window.TopErrorCode
			}
			if a.Window.TopErrorMethod != "" {
				labels["method"] = a.Window.TopErrorMethod
			}
			if a.Window.TopErrorRoute != "" {
				labels["route"] = a.Window.TopErrorRoute
			}

			_ = sink.EmitSignal(ctx, core.Signal{
				ID:         "ebpf-anom-" + uuid.NewString()[:8],
				EntityID:   a.EntityID,
				Kind:       core.SignalMetricSample,
				Name:       sigName,
				Severity:   sev,
				Value:      a.Value,
				Unit:       unit,
				Message:    a.Summary,
				Labels:     labels,
				ObservedAt: a.Window.ObservedAt,
			})
		}
	}
}

// EnrichSnapshot fills a verify.Snapshot with eBPF-measured RPS and error-rate samples
// when fresh telemetry is available for entityID, enabling real-traffic verification
// without requiring application /metrics endpoints or hardcoded counter names.
func (p *Plugin) EnrichSnapshot(entityID core.EntityID, snap *verify.Snapshot) bool {
	if snap == nil || !p.cfg.ShouldEnable() {
		return false
	}
	maxAge := p.cfg.ScrapeInterval * 4
	if maxAge < 30*time.Second {
		maxAge = 30 * time.Second
	}
	ts, ok := p.tracker.TrafficFor(entityID, maxAge)
	if !ok {
		return false
	}
	// If Prober already has a verified application traffic counter (RequireTraffic=true),
	// trust its freshly scraped user RPS (including 0 when loadgen stops) rather than
	// overwriting a verified 0 with a trailing eBPF window.
	if !snap.RequireTraffic && ts.RPS > snap.ObservedTrafficRPS {
		snap.ObservedTrafficRPS = ts.RPS
	}
	if len(snap.PreErrorSamples) == 0 && len(ts.PreErrorSamples) > 0 {
		snap.PreErrorSamples = ts.PreErrorSamples
	}
	if len(snap.PostErrorSamples) == 0 && len(ts.PostErrorSamples) > 0 {
		snap.PostErrorSamples = ts.PostErrorSamples
	}
	return true
}

func (p *Plugin) isInternalRoute(ctx context.Context, entityID core.EntityID, route string) bool {
	norm := normalizeRoutePath(route)
	if norm == "" {
		return false
	}
	if probePaths := p.mapper.DiscoveredProbePaths(ctx, entityID); probePaths != nil && probePaths[norm] {
		return true
	}
	if p.selfTraffic != nil {
		for _, mp := range p.selfTraffic.MetricsPaths(entityID) {
			if normalizeRoutePath(mp) == norm {
				return true
			}
		}
	}
	return false
}

func (p *Plugin) hasRecentChange(ctx context.Context, entityID core.EntityID, now time.Time) bool {
	if p.changes == nil {
		return false
	}
	chgs, err := p.changes.RecentChangesForNeighborhood(ctx, entityID, 2, now.Add(-p.rolloutWindow), 10)
	return err == nil && len(chgs) > 0
}

func (p *Plugin) discoverTargets(ctx context.Context) ([]string, string) {
	if len(p.cfg.StaticTargets) > 0 {
		return append([]string(nil), p.cfg.StaticTargets...), ""
	}
	if p.client == nil {
		return nil, "no kubernetes cluster client and no static_targets configured"
	}

	ns := p.cfg.AgentNamespace
	selector := p.cfg.AgentLabelSelector
	if selector == "" {
		selector = defaultLabelSelector
	}
	port := p.cfg.MetricsPort
	if port <= 0 {
		port = defaultMetricsPort
	}
	path := p.cfg.MetricsPath
	if path == "" {
		path = defaultMetricsPath
	}
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}

	pods, err := p.client.CoreV1().Pods(ns).List(ctx, metav1.ListOptions{LabelSelector: selector})
	if err != nil {
		return nil, fmt.Sprintf("cannot list eBPF agent pods: %v", err)
	}
	if len(pods.Items) == 0 {
		return nil, p.diagnoseNoPods(ctx, ns, selector)
	}

	var urls []string
	var failureReasons []string
	for _, pod := range pods.Items {
		if pod.Status.Phase == corev1.PodRunning && pod.Status.PodIP != "" && isPodReady(&pod) {
			urls = append(urls, fmt.Sprintf("http://%s:%d%s", pod.Status.PodIP, port, path))
			continue
		}
		failureReasons = append(failureReasons, describePodUnavailable(&pod))
	}
	if len(urls) > 0 {
		return urls, ""
	}
	if len(failureReasons) > 0 {
		return nil, strings.Join(failureReasons, "; ")
	}
	return nil, "eBPF agent pods exist but none are Ready"
}

func (p *Plugin) diagnoseNoPods(ctx context.Context, ns, selector string) string {
	dsList, err := p.client.AppsV1().DaemonSets(ns).List(ctx, metav1.ListOptions{LabelSelector: selector})
	if err == nil && len(dsList.Items) > 0 {
		ds := dsList.Items[0]
		if ds.Status.DesiredNumberScheduled == 0 {
			return fmt.Sprintf("eBPF DaemonSet %s/%s scheduled 0 pods (node taints, PodSecurity Admission, or Autopilot restriction)", ds.Namespace, ds.Name)
		}
		return fmt.Sprintf("eBPF DaemonSet %s/%s has 0 pods created (desired=%d, ready=%d — check PodSecurity/capabilities/BTF)", ds.Namespace, ds.Name, ds.Status.DesiredNumberScheduled, ds.Status.NumberReady)
	}
	return fmt.Sprintf("no eBPF agent DaemonSet or pods matching %q (install with ebpf.enabled=true)", selector)
}

func describePodUnavailable(pod *corev1.Pod) string {
	for _, cs := range pod.Status.ContainerStatuses {
		if cs.State.Waiting != nil && cs.State.Waiting.Reason != "" {
			msg := strings.TrimSpace(cs.State.Waiting.Message)
			if msg != "" {
				return fmt.Sprintf("pod %s/%s waiting (%s: %s)", pod.Namespace, pod.Name, cs.State.Waiting.Reason, msg)
			}
			return fmt.Sprintf("pod %s/%s waiting (%s — kernel BTF or CAP_BPF/CAP_PERFMON may be unavailable)", pod.Namespace, pod.Name, cs.State.Waiting.Reason)
		}
		if cs.LastTerminationState.Terminated != nil {
			t := cs.LastTerminationState.Terminated
			return fmt.Sprintf("pod %s/%s terminated (exit=%d reason=%s %s)", pod.Namespace, pod.Name, t.ExitCode, t.Reason, strings.TrimSpace(t.Message))
		}
	}
	for _, cond := range pod.Status.Conditions {
		if cond.Type == corev1.PodScheduled && cond.Status == corev1.ConditionFalse {
			return fmt.Sprintf("pod %s/%s unschedulable (%s: %s)", pod.Namespace, pod.Name, cond.Reason, cond.Message)
		}
	}
	return fmt.Sprintf("pod %s/%s phase=%s not ready", pod.Namespace, pod.Name, pod.Status.Phase)
}

func isPodReady(pod *corev1.Pod) bool {
	for _, c := range pod.Status.Conditions {
		if c.Type == corev1.PodReady && c.Status == corev1.ConditionTrue {
			return true
		}
	}
	return false
}

func (p *Plugin) fetchMetrics(ctx context.Context, url string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", err
	}
	resp, err := p.httpClient.Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("GET %s returned HTTP %d", url, resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return "", err
	}
	return string(body), nil
}

func (p *Plugin) setAvailable(active int) {
	p.mu.Lock()
	wasAvail := p.available
	p.available = true
	p.reason = ""
	p.active = active
	p.lastLog = ""
	p.mu.Unlock()
	if !wasAvail {
		log.Printf("ebpf: HTTP/gRPC golden-signals active (%d OBI agent endpoint(s))", active)
	}
}

func (p *Plugin) setUnavailable(reason string) {
	p.mu.Lock()
	wasAvail := p.available
	p.available = false
	p.reason = reason
	p.active = 0
	shouldLog := wasAvail || p.lastLog != reason
	if shouldLog {
		p.lastLog = reason
	}
	p.mu.Unlock()
	if shouldLog {
		log.Printf("ebpf: HTTP signal unavailable: %s", reason)
	}
}
