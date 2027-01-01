package detect

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strconv"
	"time"

	"github.com/karimzakzouk/sentinel/internal/config"
	"github.com/karimzakzouk/sentinel/internal/graph"
	"github.com/karimzakzouk/sentinel/internal/store"
	"github.com/karimzakzouk/sentinel/pkg/core"
)

// Detection is emitted when a hard signal, statistical baseline spike, or novel post-change error fires.
type Detection struct {
	EntityID      core.EntityID `json:"entity_id"`
	Kind          string        `json:"kind"` // "hard_failure", "statistical_spike", "novel_error_after_change"
	Signal        core.Signal   `json:"signal"`
	ZScore        float64       `json:"z_score,omitempty"`
	BaselineMean  float64       `json:"baseline_mean,omitempty"`
	RecentChanges []core.Change `json:"recent_changes,omitempty"`
	Summary       string        `json:"summary"`
	DetectedAt    time.Time     `json:"detected_at"`
}

// Detector implements deterministic zero-cold-start hard signal detection +
// seasonal Gamma-Poisson statistical baseline learning in Go (never the LLM).
type Detector struct {
	cfg   config.DetectionConfig
	store store.StateStore
	graph *graph.Graph
	now   func() time.Time
}

func New(cfg config.DetectionConfig, st store.StateStore, g *graph.Graph) *Detector {
	return &Detector{
		cfg:   cfg,
		store: st,
		graph: g,
		now:   func() time.Time { return time.Now().UTC() },
	}
}

func (d *Detector) WithClock(fn func() time.Time) *Detector {
	d.now = fn
	return d
}

// Evaluate ingests one Signal, updates its seasonal baseline, and returns a Detection if anomalous.
func (d *Detector) Evaluate(ctx context.Context, s core.Signal) (*Detection, error) {
	if !d.cfg.Enabled {
		return nil, nil
	}
	now := s.ObservedAt
	if now.IsZero() {
		now = d.now()
	}

	var recentChanges []core.Change
	if d.graph != nil {
		recency := d.cfg.RolloutRecency
		if recency <= 0 {
			recency = 30 * time.Minute
		}
		recentChanges, _ = d.graph.RecentChangesForNeighborhood(ctx, s.EntityID, 3, now.Add(-recency), 20)
	}

	// 1. Zero-cold-start hard signals (works from minute 1).
	if s.Kind == core.SignalHardFailure || s.Kind == core.SignalProbeFailure ||
		(s.Kind == core.SignalAlertWebhook && s.Severity == core.SeverityCritical) {
		return &Detection{
			EntityID:      s.EntityID,
			Kind:          "hard_failure",
			Signal:        s,
			RecentChanges: recentChanges,
			Summary:       fmt.Sprintf("hard failure %s on %s: %s", s.Name, s.EntityID, s.Message),
			DetectedAt:    now,
		}, nil
	}

	// 1b. Baseline-learned golden-signal anomaly (e.g. eBPF HTTP/gRPC 5xx or latency regression).
	if s.Kind == core.SignalMetricSample && s.Labels["baseline_anomaly"] == "true" {
		z, _ := strconv.ParseFloat(s.Labels["z_score"], 64)
		bm, _ := strconv.ParseFloat(s.Labels["baseline_mean"], 64)
		return &Detection{
			EntityID:      s.EntityID,
			Kind:          "golden_signal_anomaly",
			Signal:        s,
			ZScore:        z,
			BaselineMean:  bm,
			RecentChanges: recentChanges,
			Summary:       fmt.Sprintf("%s on %s: %s", s.Name, s.EntityID, s.Message),
			DetectedAt:    now,
		}, nil
	}

	// 2. Novel error log template immediately following a change.
	if s.Kind == core.SignalLogError && s.Labels["is_new_template"] == "true" && len(recentChanges) > 0 {
		return &Detection{
			EntityID:      s.EntityID,
			Kind:          "novel_error_after_change",
			Signal:        s,
			RecentChanges: recentChanges,
			Summary:       fmt.Sprintf("novel error template %s appeared on %s after %d recent change(s)", s.TemplateID, s.EntityID, len(recentChanges)),
			DetectedAt:    now,
		}, nil
	}

	// 2b. Sustained error logs exceeding configured threshold (detects latent bugs without requiring a recent rollout).
	if s.Kind == core.SignalLogError && d.cfg.LogErrorThreshold > 0 && s.Value >= float64(d.cfg.LogErrorThreshold) {
		return &Detection{
			EntityID:      s.EntityID,
			Kind:          "sustained_log_errors",
			Signal:        s,
			RecentChanges: recentChanges,
			Summary:       fmt.Sprintf("sustained error logs on %s (%d errors): %s", s.EntityID, int(s.Value), s.Message),
			DetectedAt:    now,
		}, nil
	}

	// 3. Seasonal Gamma-Poisson baseline (per entity, signal key, hour of day).
	if d.store == nil {
		return nil, nil
	}
	sigKey := s.Name
	if s.TemplateID != "" {
		sigKey = s.Name + ":" + s.TemplateID
	}
	hour := now.UTC().Hour()

	b, err := d.store.GetBaseline(ctx, s.EntityID, sigKey, hour)
	if errors.Is(err, store.ErrNotFound) {
		b = store.BaselineBucket{
			EntityID:  s.EntityID,
			SignalKey: sigKey,
			HourOfDay: hour,
			Alpha:     1.0,
			Beta:      1.0,
			Count:     0,
			FirstSeen: now,
			UpdatedAt: now,
		}
	} else if err != nil {
		return nil, err
	}

	var det *Detection
	warmedUp := now.Sub(b.FirstSeen) >= d.cfg.WarmupDuration && int(b.Count) >= d.cfg.MinBaselineHits
	if warmedUp && s.Value >= 2.0 {
		mean := b.Alpha / b.Beta
		variance := mean * (1.0 + 1.0/b.Beta)
		if variance < 1e-6 {
			variance = 1e-6
		}
		z := (s.Value - mean) / math.Sqrt(variance)
		if z >= d.cfg.ZScoreThreshold {
			det = &Detection{
				EntityID:      s.EntityID,
				Kind:          "statistical_spike",
				Signal:        s,
				ZScore:        z,
				BaselineMean:  mean,
				RecentChanges: recentChanges,
				Summary:       fmt.Sprintf("statistical spike on %s (%s): value=%.2f baseline=%.2f z=%.2f", s.EntityID, sigKey, s.Value, mean, z),
				DetectedAt:    now,
			}
		}
	}

	if det == nil {
		val := s.Value
		if val < 0 {
			val = 0
		}
		b.Alpha += val
		b.Beta += 1.0
		b.Count++
		b.UpdatedAt = now
		if err := d.store.UpsertBaseline(ctx, b); err != nil {
			return det, err
		}
	}
	return det, nil
}
