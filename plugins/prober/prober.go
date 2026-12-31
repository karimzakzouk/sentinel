package prober

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"time"

	"github.com/karimzakzouk/sentinel/pkg/core"
	"github.com/karimzakzouk/sentinel/pkg/plugin"
)

// Prober is a zero-dependency built-in HTTP/TCP synthetic prober implementing plugin.CheckPlugin.
// It guarantees Verification can distinguish "genuinely healthy" from "silenced / zero traffic".
type Prober struct {
	httpClient *http.Client
}

func New(timeout time.Duration) *Prober {
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	return &Prober{httpClient: &http.Client{Timeout: timeout}}
}

func (p *Prober) Info() plugin.PluginInfo {
	return plugin.PluginInfo{Name: "prober", Version: "3.0.0", Capabilities: []string{"check"}}
}

func (p *Prober) Health(context.Context) error { return nil }
func (p *Prober) Close() error                 { return nil }

func (p *Prober) CheckKinds() []core.CheckKind {
	return []core.CheckKind{core.CheckSyntheticProbe}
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
