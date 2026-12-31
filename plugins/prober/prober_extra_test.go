package prober_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/karimzakzouk/sentinel/internal/config"
	"github.com/karimzakzouk/sentinel/internal/graph"
	"github.com/karimzakzouk/sentinel/pkg/core"
	"github.com/karimzakzouk/sentinel/plugins/prober"
)

func TestProber_ContinuousLoopRealRPSAndSnapshot(t *testing.T) {
	var failMode atomic.Bool
	var reqCount atomic.Int64

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/stats" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"requests_total":%d}`+"\n", reqCount.Load())
			return
		}
		reqCount.Add(1)
		if failMode.Load() {
			http.Error(w, "boom", http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	g := graph.New(nil)
	eid := core.EntityID("k8s://bb/deployment/web")
	_ = g.UpsertEntity(ctx, core.Entity{
		ID: eid, Kind: "deployment", Scope: "bb",
		Attributes: map[string]any{"replicas": int32(1), "ready_replicas": int32(1)},
	})

	var sigCount atomic.Int32
	g.OnSignal(func(_ context.Context, s core.Signal) {
		if s.Kind == core.SignalProbeFailure {
			sigCount.Add(1)
		}
	})

	p := prober.New(2 * time.Second)
	p.Start(ctx, g, []config.ProbeTargetConfig{{
		EntityID:       string(eid),
		URL:            srv.URL + "/checkout",
		MetricsURL:     srv.URL + "/stats",
		Interval:       40 * time.Millisecond,
		ErrorThreshold: 0.4,
		WindowSize:     6,
	}})
	defer func() { _ = p.Close() }()

	reqCount.Add(50)
	time.Sleep(120 * time.Millisecond)
	reqCount.Add(50)
	snapOK := p.CollectSnapshot(ctx, g, eid)
	if !snapOK.RequireTraffic || snapOK.ObservedTrafficRPS <= 0 || snapOK.SyntheticProbe == nil || !snapOK.SyntheticProbe.Passed {
		t.Fatalf("expected healthy snapshot with positive RPS, got %+v", snapOK)
	}

	failMode.Store(true)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && sigCount.Load() == 0 {
		time.Sleep(25 * time.Millisecond)
	}
	if sigCount.Load() == 0 {
		t.Fatalf("expected SignalProbeFailure to be emitted")
	}
}
