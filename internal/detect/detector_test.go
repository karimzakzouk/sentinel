package detect_test

import (
	"context"
	"testing"
	"time"

	"github.com/karimzakzouk/sentinel/internal/config"
	"github.com/karimzakzouk/sentinel/internal/detect"
	"github.com/karimzakzouk/sentinel/internal/graph"
	"github.com/karimzakzouk/sentinel/internal/store"
	"github.com/karimzakzouk/sentinel/pkg/core"
)

func TestDetectorHardSignalColdStart(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	g := graph.New(st)
	det := detect.New(config.Default().Detection, st, g)

	res, err := det.Evaluate(ctx, core.Signal{
		ID:         "s1",
		EntityID:   "k8s://prod/pod/checkout-abc",
		Kind:       core.SignalHardFailure,
		Name:       "CrashLoopBackOff",
		Severity:   core.SeverityCritical,
		Value:      3,
		ObservedAt: time.Now().UTC(),
	})
	if err != nil || res == nil || res.Kind != "hard_failure" {
		t.Fatalf("expected hard_failure detection, got %+v err=%v", res, err)
	}
}

func TestDetectorSeasonalGammaPoissonBaselineAndWarmup(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	g := graph.New(st)

	cfg := config.Default().Detection
	cfg.WarmupDuration = 2 * time.Hour
	cfg.MinBaselineHits = 10
	cfg.ZScoreThreshold = 3.5

	det := detect.New(cfg, st, g)
	t0 := time.Date(2026, 12, 31, 14, 0, 0, 0, time.UTC)

	for i := 0; i < 15; i++ {
		ts := t0.AddDate(0, 0, i)
		res, err := det.Evaluate(ctx, core.Signal{
			ID:         "norm",
			EntityID:   "k8s://prod/deployment/checkout",
			Kind:       core.SignalLogError,
			Name:       "error_rate",
			Value:      2.0,
			ObservedAt: ts,
		})
		if err != nil || res != nil {
			t.Fatalf("unexpected detection during normal baseline at i=%d: %+v err=%v", i, res, err)
		}
	}

	spike, err := det.Evaluate(ctx, core.Signal{
		ID:         "spike",
		EntityID:   "k8s://prod/deployment/checkout",
		Kind:       core.SignalLogError,
		Name:       "error_rate",
		Value:      25.0,
		ObservedAt: t0.AddDate(0, 0, 16),
	})
	if err != nil || spike == nil || spike.Kind != "statistical_spike" || spike.ZScore < 3.5 {
		t.Fatalf("expected statistical_spike, got %+v err=%v", spike, err)
	}
}

func TestDetectorNovelTemplateAfterChange(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	g := graph.New(st)

	now := time.Now().UTC()
	eid := core.EntityID("k8s://prod/deployment/checkout")
	_ = g.RecordChange(ctx, core.Change{
		ID:         "chg-1",
		EntityID:   eid,
		Kind:       "rollout",
		Summary:    "v2.13 -> v2.14",
		OccurredAt: now.Add(-2 * time.Minute),
	})

	det := detect.New(config.Default().Detection, st, g)
	res, err := det.Evaluate(ctx, core.Signal{
		ID:         "s-new",
		EntityID:   eid,
		Kind:       core.SignalLogError,
		Name:       "log_error",
		TemplateID: "tmpl-nilptr",
		Value:      1,
		Labels:     map[string]string{"is_new_template": "true"},
		ObservedAt: now,
	})
	if err != nil || res == nil || res.Kind != "novel_error_after_change" || len(res.RecentChanges) != 1 {
		t.Fatalf("expected novel_error_after_change with 1 change, got %+v err=%v", res, err)
	}
}
