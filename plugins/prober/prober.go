package prober

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/karimzakzouk/sentinel/internal/config"
	"github.com/karimzakzouk/sentinel/internal/graph"
	"github.com/karimzakzouk/sentinel/internal/verify"
	"github.com/karimzakzouk/sentinel/pkg/core"
	"github.com/karimzakzouk/sentinel/pkg/plugin"
)

type targetState struct {
	cfg               config.ProbeTargetConfig
	samples           []float64 // 0.0 = ok, 1.0 = error
	preBaseline       []float64
	lastReqCount      int64
	lastReqTime       time.Time
	hasReqSample      bool
	observedRPS       float64
	probesSinceScrape int64
	everSucceeded     bool
}

// Prober is a zero-dependency built-in HTTP/TCP synthetic prober implementing plugin.CheckPlugin.
// It also runs continuous background probes and scrapes real traffic counters (metrics_url)
// so Verification uses genuinely measured traffic and probe results.
type Prober struct {
	httpClient *http.Client

	mu      sync.RWMutex
	targets map[core.EntityID]*targetState
	cancel  context.CancelFunc
	wg      sync.WaitGroup
}

func New(timeout time.Duration) *Prober {
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	return &Prober{
		httpClient: &http.Client{Timeout: timeout},
		targets:    make(map[core.EntityID]*targetState),
	}
}

func (p *Prober) Info() plugin.PluginInfo {
	return plugin.PluginInfo{Name: "prober", Version: "3.0.0", Capabilities: []string{"check", "source"}}
}

func (p *Prober) Health(context.Context) error { return nil }

func (p *Prober) Close() error {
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

func (p *Prober) CheckKinds() []core.CheckKind {
	return []core.CheckKind{core.CheckSyntheticProbe}
}

// Start launches continuous background probing for each configured target.
func (p *Prober) Start(ctx context.Context, sink plugin.EventSink, targets []config.ProbeTargetConfig) {
	if len(targets) == 0 {
		return
	}
	runCtx, cancel := context.WithCancel(ctx)
	p.mu.Lock()
	p.cancel = cancel
	for _, t := range targets {
		if t.EntityID == "" || t.URL == "" {
			continue
		}
		if t.Interval <= 0 {
			t.Interval = 3 * time.Second
		}
		if t.ErrorThreshold <= 0 {
			t.ErrorThreshold = 0.4
		}
		if t.WindowSize <= 0 {
			t.WindowSize = 8
		}
		eid := core.EntityID(t.EntityID)
		st := &targetState{cfg: t}
		p.targets[eid] = st
		p.wg.Add(1)
		go p.runTarget(runCtx, sink, eid, st)
	}
	p.mu.Unlock()
}

func (p *Prober) runTarget(ctx context.Context, sink plugin.EventSink, eid core.EntityID, st *targetState) {
	defer p.wg.Done()
	ticker := time.NewTicker(st.cfg.Interval)
	defer ticker.Stop()

	for {
		p.tickTarget(ctx, sink, eid, st)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (p *Prober) tickTarget(ctx context.Context, sink plugin.EventSink, eid core.EntityID, st *targetState) {
	now := time.Now().UTC()
	res, err := p.probeHTTP(ctx, eid, st.cfg.URL, now)
	sample := 0.0
	if err != nil || !res.Passed {
		sample = 1.0
	} else {
		p.mu.Lock()
		if !st.everSucceeded {
			st.everSucceeded = true
			// Clear any pre-deployment DNS/connection errors accumulated before the service existed.
			st.samples = nil
		}
		p.mu.Unlock()
	}
	p.mu.Lock()
	st.probesSinceScrape++
	p.mu.Unlock()

	var rps float64
	if st.cfg.MetricsURL != "" {
		rps = p.scrapeRPS(ctx, st, now)
	}

	p.mu.Lock()
	st.samples = append(st.samples, sample)
	if len(st.samples) > st.cfg.WindowSize {
		st.samples = st.samples[len(st.samples)-st.cfg.WindowSize:]
	}
	if sample == 0.0 && len(st.preBaseline) < st.cfg.WindowSize {
		st.preBaseline = append(st.preBaseline, 0.0)
	}
	if st.cfg.MetricsURL != "" {
		st.observedRPS = rps
	}

	var errRate float64
	var recentCount int
	if len(st.samples) >= 2 {
		n := min(len(st.samples), 4)
		recentCount = n
		sum := 0.0
		for _, v := range st.samples[len(st.samples)-n:] {
			sum += v
		}
		errRate = sum / float64(n)
	}
	p.mu.Unlock()

	p.mu.RLock()
	seenOK := st.everSucceeded
	p.mu.RUnlock()
	if sink != nil && seenOK && sample == 1.0 && recentCount >= 2 && errRate >= st.cfg.ErrorThreshold {
		_ = sink.EmitSignal(ctx, core.Signal{
			ID:         uuid.NewString(),
			EntityID:   eid,
			Kind:       core.SignalProbeFailure,
			Name:       "http_probe_failure",
			Severity:   core.SeverityCritical,
			Value:      errRate,
			Unit:       "error_rate",
			Message:    fmt.Sprintf("synthetic probe %s failing: %.0f%% error rate (%s)", st.cfg.URL, errRate*100, res.Detail),
			Labels:     map[string]string{"url": st.cfg.URL, "new_revision": "true"},
			ObservedAt: now,
		})
	}
}

func (p *Prober) scrapeRPS(ctx context.Context, st *targetState, now time.Time) float64 {
	count, ok := p.fetchRequestCount(ctx, st.cfg.MetricsURL)
	p.mu.Lock()
	defer p.mu.Unlock()
	if !ok {
		st.hasReqSample = false
		return 0.0
	}
	if !st.hasReqSample {
		st.lastReqCount = count
		st.lastReqTime = now
		st.hasReqSample = true
		return 0.0
	}
	dt := now.Sub(st.lastReqTime).Seconds()
	minWindow := st.cfg.Interval.Seconds() * 0.5
	if minWindow > 1.0 {
		minWindow = 1.0
	}
	if minWindow < 0.02 {
		minWindow = 0.02
	}
	if dt < minWindow {
		// Too soon to re-measure a rate without clobbering the last full-window measurement.
		// But the counter itself is exact: if user requests (excluding our own probes) arrived
		// since the last accepted sample, traffic is present even if the previous window saw none.
		// Report that evidence instead of a stale 0, without moving the window anchor.
		if st.observedRPS == 0 {
			if userDelta := (count - st.lastReqCount) - st.probesSinceScrape; userDelta > 0 {
				elapsed := dt
				if elapsed < minWindow/2 {
					elapsed = minWindow / 2
				}
				return float64(userDelta) / elapsed
			}
		}
		return st.observedRPS
	}
	delta := count - st.lastReqCount
	ownProbes := st.probesSinceScrape
	st.lastReqCount = count
	st.lastReqTime = now
	st.probesSinceScrape = 0
	if delta < 0 {
		// Counter reset (pod restarted / rolled back); use new count over dt.
		delta = count
	}
	userDelta := delta - ownProbes
	if userDelta < 0 {
		userDelta = 0
	}
	st.observedRPS = float64(userDelta) / dt
	return st.observedRPS
}

func (p *Prober) fetchRequestCount(ctx context.Context, metricsURL string) (int64, bool) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, metricsURL, nil)
	if err != nil {
		return 0, false
	}
	resp, err := p.httpClient.Do(req)
	if err != nil {
		return 0, false
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return 0, false
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err != nil {
		return 0, false
	}
	txt := strings.TrimSpace(string(body))
	// Support JSON {"requests_total": N}
	if strings.HasPrefix(txt, "{") {
		var m map[string]any
		if err := json.Unmarshal([]byte(txt), &m); err == nil {
			if v, ok := m["requests_total"].(float64); ok {
				return int64(v), true
			}
		}
	}
	// Support Prometheus text format: requests_total 123
	for _, line := range strings.Split(txt, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "requests_total ") {
			fields := strings.Fields(line)
			if len(fields) >= 2 {
				if v, err := strconv.ParseFloat(fields[1], 64); err == nil {
					return int64(v), true
				}
			}
		}
	}
	return 0, false
}

// CollectSnapshot builds a genuine multi-signal verify.Snapshot for entityID using
// real graph readiness attributes, live HTTP synthetic probe, and real measured RPS.
func (p *Prober) CollectSnapshot(ctx context.Context, g *graph.Graph, entityID core.EntityID) verify.Snapshot {
	snap := verify.Snapshot{}
	if g != nil {
		if ent, ok := g.GetEntity(entityID); ok {
			snap.ReadyEndpoints = attrInt(ent.Attributes, "ready_replicas")
			snap.DesiredEndpoints = attrInt(ent.Attributes, "replicas")
		}
	}

	p.mu.RLock()
	st := p.targets[entityID]
	var cfg config.ProbeTargetConfig
	var rps float64
	var pre, post []float64
	if st != nil {
		cfg = st.cfg
		rps = st.observedRPS
		pre = append(pre, st.preBaseline...)
		post = append(post, st.samples...)
	}
	p.mu.RUnlock()

	if st != nil {
		chk, err := p.probeHTTP(ctx, entityID, cfg.URL, time.Now().UTC())
		p.mu.Lock()
		st.probesSinceScrape++
		p.mu.Unlock()
		if err == nil {
			snap.SyntheticProbe = &chk
		}
		if cfg.MetricsURL != "" {
			snap.RequireTraffic = true
			// Fresh scrape if we have a metrics endpoint so RPS reflects real current traffic.
			freshRPS := p.scrapeRPS(ctx, st, time.Now().UTC())
			if freshRPS > 0 || rps == 0 {
				rps = freshRPS
			} else {
				// If fresh scrape is 0 (load generator stopped or pod down), trust 0.
				rps = freshRPS
			}
			snap.ObservedTrafficRPS = rps
		} else {
			snap.ObservedTrafficRPS = rps
		}
		if len(pre) >= 3 && len(post) >= 3 {
			// Use only the most recent 3 post samples so pre-rollback errors age out cleanly.
			snap.PreErrorSamples = pre
			snap.PostErrorSamples = post[len(post)-3:]
		}
	}
	return snap
}

func attrInt(attrs map[string]any, key string) int {
	if attrs == nil {
		return 0
	}
	switch v := attrs[key].(type) {
	case int:
		return v
	case int32:
		return int(v)
	case int64:
		return int(v)
	case float64:
		return int(v)
	default:
		return 0
	}
}

// RunCheck executes an HTTP probe (params["url"]) or TCP dial probe (params["tcp_addr"]).
func (p *Prober) RunCheck(ctx context.Context, entity core.Entity, params map[string]any) (core.CheckResult, error) {
	now := time.Now().UTC()
	if url, _ := params["url"].(string); url != "" {
		return p.probeHTTP(ctx, entity.ID, url, now)
	}
	if addr, _ := params["tcp_addr"].(string); addr != "" {
		return p.probeTCP(ctx, entity.ID, addr, now)
	}
	return core.CheckResult{
		CheckID:   "prober.synthetic",
		EntityID:  entity.ID,
		Kind:      core.CheckSyntheticProbe,
		Passed:    false,
		Detail:    "missing url or tcp_addr parameter",
		CheckedAt: now,
	}, nil
}

func (p *Prober) probeHTTP(ctx context.Context, entityID core.EntityID, url string, now time.Time) (core.CheckResult, error) {
	start := time.Now()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return core.CheckResult{}, err
	}
	resp, err := p.httpClient.Do(req)
	durMs := float64(time.Since(start).Milliseconds())
	if err != nil {
		return core.CheckResult{
			CheckID:    "prober.http",
			EntityID:   entityID,
			Kind:       core.CheckSyntheticProbe,
			Passed:     false,
			Value:      durMs,
			SampleSize: 1,
			Detail:     fmt.Sprintf("HTTP probe failed: %v", err),
			CheckedAt:  now,
		}, nil
	}
	defer func() { _ = resp.Body.Close() }()
	passed := resp.StatusCode >= 200 && resp.StatusCode < 400
	return core.CheckResult{
		CheckID:    "prober.http",
		EntityID:   entityID,
		Kind:       core.CheckSyntheticProbe,
		Passed:     passed,
		Value:      durMs,
		SampleSize: 1,
		Detail:     fmt.Sprintf("HTTP %d in %.0fms", resp.StatusCode, durMs),
		CheckedAt:  now,
	}, nil
}

func (p *Prober) probeTCP(ctx context.Context, entityID core.EntityID, addr string, now time.Time) (core.CheckResult, error) {
	start := time.Now()
	var d net.Dialer
	conn, err := d.DialContext(ctx, "tcp", addr)
	durMs := float64(time.Since(start).Milliseconds())
	if err != nil {
		return core.CheckResult{
			CheckID:    "prober.tcp",
			EntityID:   entityID,
			Kind:       core.CheckSyntheticProbe,
			Passed:     false,
			Value:      durMs,
			SampleSize: 1,
			Detail:     fmt.Sprintf("TCP dial failed: %v", err),
			CheckedAt:  now,
		}, nil
	}
	_ = conn.Close()
	return core.CheckResult{
		CheckID:    "prober.tcp",
		EntityID:   entityID,
		Kind:       core.CheckSyntheticProbe,
		Passed:     true,
		Value:      durMs,
		SampleSize: 1,
		Detail:     fmt.Sprintf("TCP connected in %.0fms", durMs),
		CheckedAt:  now,
	}, nil
}
