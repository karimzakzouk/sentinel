package verify_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/karimzakzouk/sentinel/internal/config"
	"github.com/karimzakzouk/sentinel/internal/ledger"
	"github.com/karimzakzouk/sentinel/internal/store"
	"github.com/karimzakzouk/sentinel/internal/verify"
	"github.com/karimzakzouk/sentinel/pkg/core"
	"github.com/karimzakzouk/sentinel/plugins/prober"
)

func TestVerifierCatchesSilencedZeroTrafficAndLeaksAndPassesRealFix(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	led := ledger.New(st)
	v := verify.New(config.Default().Verification, st, led)
	eid := core.EntityID("k8s://prod/deployment/checkout")

	// 1. Silenced service: 0 errors, ready pods, but 0 traffic and no synthetic probe -> MUST FAIL.
	repSilenced := v.VerifyShort(ctx, "inc-1", eid, verify.Snapshot{
		ReadyEndpoints:     2,
		DesiredEndpoints:   2,
		ObservedTrafficRPS: 0,
		PreErrorSamples:    []float64{0.01, 0.01, 0.02, 0.01},
		PostErrorSamples:   []float64{0, 0, 0, 0},
	})
	if repSilenced.Passed {
		t.Fatalf("expected silenced zero-traffic snapshot to FAIL verification: %+v", repSilenced)
	}

	// 2. Real synthetic HTTP probe passes -> traffic gate satisfied.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	pr := prober.New(2 * time.Second)
	probeRes, err := pr.RunCheck(ctx, core.Entity{ID: eid}, map[string]any{"url": srv.URL})
	if err != nil || !probeRes.Passed {
		t.Fatalf("expected HTTP probe to pass, got %+v err=%v", probeRes, err)
	}

	// 3. Rising memory leak (time bomb) -> MUST FAIL.
	repLeak := v.VerifyShort(ctx, "inc-1", eid, verify.Snapshot{
		ReadyEndpoints:   2,
		DesiredEndpoints: 2,
		SyntheticProbe:   &probeRes,
		PreErrorSamples:  []float64{0.01, 0.02, 0.01, 0.01},
		PostErrorSamples: []float64{0.01, 0.01, 0.02, 0.01},
		SaturationSeries: []float64{45, 55, 65, 75, 86},
	})
	if repLeak.Passed {
		t.Fatalf("expected monotonic saturation leak to FAIL verification: %+v", repLeak)
	}

	// 4. Statistically elevated post-action error rate -> MUST FAIL Mann-Whitney U.
	repReg := v.VerifyShort(ctx, "inc-1", eid, verify.Snapshot{
		ReadyEndpoints:     2,
		DesiredEndpoints:   2,
		ObservedTrafficRPS: 50,
		PreErrorSamples:    []float64{0.01, 0.01, 0.02, 0.01, 0.01},
		PostErrorSamples:   []float64{0.15, 0.18, 0.22, 0.19, 0.25},
	})
	if repReg.Passed {
		t.Fatalf("expected error regression to FAIL Mann-Whitney U: %+v", repReg)
	}

	// 5. Genuine recovery with passing synthetic probe, normal error baseline, flat saturation -> PASS.
	repOK := v.VerifyShort(ctx, "inc-1", eid, verify.Snapshot{
		ReadyEndpoints:   2,
		DesiredEndpoints: 2,
		SyntheticProbe:   &probeRes,
		PreErrorSamples:  []float64{0.01, 0.02, 0.01, 0.02},
		PostErrorSamples: []float64{0.01, 0.01, 0.02, 0.01},
		SaturationSeries: []float64{42, 43, 41, 42, 43},
	})
	if !repOK.Passed {
		t.Fatalf("expected healthy recovery to PASS: %+v", repOK)
	}

	// 6. Schedule long-horizon watch and verify persistence.
	w, err := v.ScheduleLongWatch(ctx, "inc-1", eid, "k8s.deployment.rollback")
	if err != nil {
		t.Fatal(err)
	}
	active, err := st.ListActiveWatches(ctx)
	if err != nil || len(active) != 1 || active[0].ID != w.ID {
		t.Fatalf("expected 1 persisted long-horizon watch, got %+v err=%v", active, err)
	}
}
