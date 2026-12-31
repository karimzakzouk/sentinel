package verify

import (
	"context"
	"fmt"
	"math"
	"sort"
	"time"

	"github.com/google/uuid"
	"github.com/karimzakzouk/sentinel/internal/config"
	"github.com/karimzakzouk/sentinel/internal/ledger"
	"github.com/karimzakzouk/sentinel/internal/store"
	"github.com/karimzakzouk/sentinel/pkg/core"
)

// Snapshot contains multi-signal telemetry for an entity during verification.
type Snapshot struct {
	ReadyEndpoints     int
	DesiredEndpoints   int
	ObservedTrafficRPS float64
	RequireTraffic     bool // when true, ObservedTrafficRPS >= MinTrafficFloor is strictly required (not bypassed by synthetic probe alone)
	SyntheticProbe     *core.CheckResult
	PreErrorSamples    []float64 // baseline error-rate samples before incident
	PostErrorSamples   []float64 // error-rate samples after mitigation
	SaturationSeries   []float64 // time-ordered memory/CPU saturation (0..100%) to catch leaks
}

// Report is the output of multi-signal verification.
type Report struct {
	Passed       bool               `json:"passed"`
	Reason       string             `json:"reason"`
	Checks       []core.CheckResult `json:"checks"`
	MannWhitneyP float64            `json:"mann_whitney_p,omitempty"`
	VerifiedAt   time.Time          `json:"verified_at"`
}

// Verifier proves whether a mitigation genuinely fixed an incident — never trusting
// "error rate == 0" when traffic dropped to 0, and catching slow saturation leaks.
type Verifier struct {
	cfg    config.VerificationConfig
	store  store.StateStore
	ledger *ledger.Ledger
	now    func() time.Time
}

func New(cfg config.VerificationConfig, st store.StateStore, led *ledger.Ledger) *Verifier {
	if cfg.Alpha <= 0 {
		cfg.Alpha = 0.05
	}
	return &Verifier{
		cfg:    cfg,
		store:  st,
		ledger: led,
		now:    func() time.Time { return time.Now().UTC() },
	}
}

// VerifyShort runs the multi-signal traffic/liveness gate, Mann-Whitney U regression check,
// and saturation leak check.
func (v *Verifier) VerifyShort(ctx context.Context, incidentID string, entityID core.EntityID, snap Snapshot) Report {
	now := v.now()
	var checks []core.CheckResult

	// 1. Readiness gate.
	readyOK := snap.DesiredEndpoints > 0 && snap.ReadyEndpoints >= snap.DesiredEndpoints
	checks = append(checks, core.CheckResult{
		CheckID:    "verify.readiness",
		EntityID:   entityID,
		Kind:       core.CheckReadiness,
		Passed:     readyOK,
		Value:      float64(snap.ReadyEndpoints),
		Baseline:   float64(snap.DesiredEndpoints),
		SampleSize: snap.DesiredEndpoints,
		Detail:     fmt.Sprintf("ready=%d desired=%d", snap.ReadyEndpoints, snap.DesiredEndpoints),
		CheckedAt:  now,
	})
	if !readyOK {
		return v.finalize(ctx, incidentID, Report{Passed: false, Reason: "readiness gate failed", Checks: checks, VerifiedAt: now})
	}

	// 2. Traffic or Synthetic Probe gate (prevents "errors=0 because traffic=0" false positives).
	probeOK := snap.SyntheticProbe != nil && snap.SyntheticProbe.Passed
	if snap.SyntheticProbe != nil {
		checks = append(checks, *snap.SyntheticProbe)
	}
	trafficOK := snap.ObservedTrafficRPS >= v.cfg.MinTrafficFloor
	gatePassed := trafficOK || probeOK
	if snap.RequireTraffic {
		gatePassed = trafficOK && (snap.SyntheticProbe == nil || probeOK)
	}
	checks = append(checks, core.CheckResult{
		CheckID:    "verify.traffic_or_probe",
		EntityID:   entityID,
		Kind:       core.CheckTraffic,
		Passed:     gatePassed,
		Value:      snap.ObservedTrafficRPS,
		Baseline:   v.cfg.MinTrafficFloor,
		SampleSize: 1,
		Detail:     fmt.Sprintf("rps=%.2f (floor=%.2f) synthetic_probe_ok=%v require_traffic=%v", snap.ObservedTrafficRPS, v.cfg.MinTrafficFloor, probeOK, snap.RequireTraffic),
		CheckedAt:  now,
	})
	if !gatePassed {
		return v.finalize(ctx, incidentID, Report{
			Passed:     false,
			Reason:     "traffic/liveness gate failed: zero traffic and no passing synthetic probe (service may be silenced)",
			Checks:     checks,
			VerifiedAt: now,
		})
	}

	// 3. Statistical regression check (one-sided Mann-Whitney U: is post error distribution > pre baseline?).
	pVal := 1.0
	if len(snap.PreErrorSamples) >= 3 && len(snap.PostErrorSamples) >= 3 {
		pVal = MannWhitneyUpperPValue(snap.PreErrorSamples, snap.PostErrorSamples)
		regOK := pVal >= v.cfg.Alpha
		checks = append(checks, core.CheckResult{
			CheckID:    "verify.error_regression",
			EntityID:   entityID,
			Kind:       core.CheckMetricRegression,
			Passed:     regOK,
			Value:      mean(snap.PostErrorSamples),
			Baseline:   mean(snap.PreErrorSamples),
			SampleSize: len(snap.PostErrorSamples),
			Detail:     fmt.Sprintf("post_mean=%.3f pre_mean=%.3f mann_whitney_p=%.4f", mean(snap.PostErrorSamples), mean(snap.PreErrorSamples), pVal),
			CheckedAt:  now,
		})
		if !regOK {
			return v.finalize(ctx, incidentID, Report{
				Passed:       false,
				Reason:       fmt.Sprintf("post-action error rate statistically higher than baseline (p=%.4f < %.2f)", pVal, v.cfg.Alpha),
				Checks:       checks,
				MannWhitneyP: pVal,
				VerifiedAt:   now,
			})
		}
	}

	// 4. Monotonic saturation ramp check (catches slow memory leaks / time bombs).
	if isMonotonicLeak(snap.SaturationSeries) {
		checks = append(checks, core.CheckResult{
			CheckID:    "verify.saturation_leak",
			EntityID:   entityID,
			Kind:       core.CheckMetricRegression,
			Passed:     false,
			Value:      snap.SaturationSeries[len(snap.SaturationSeries)-1],
			Baseline:   snap.SaturationSeries[0],
			SampleSize: len(snap.SaturationSeries),
			Detail:     "sustained monotonic saturation climb detected (possible memory/resource leak)",
			CheckedAt:  now,
		})
		return v.finalize(ctx, incidentID, Report{
			Passed:       false,
			Reason:       "saturation leak detected during verification window",
			Checks:       checks,
			MannWhitneyP: pVal,
			VerifiedAt:   now,
		})
	}

	return v.finalize(ctx, incidentID, Report{
		Passed:       true,
		Reason:       "all verification gates passed (readiness, traffic/probe, error baseline, saturation)",
		Checks:       checks,
		MannWhitneyP: pVal,
		VerifiedAt:   now,
	})
}

// ScheduleLongWatch persists a 1-7 day long-horizon watch job in StateStore.
func (v *Verifier) ScheduleLongWatch(ctx context.Context, incidentID string, entityID core.EntityID, actionID string) (store.LongHorizonWatch, error) {
	now := v.now()
	horizon := v.cfg.LongHorizon
	if horizon <= 0 {
		horizon = 24 * time.Hour
	}
	w := store.LongHorizonWatch{
		ID:         uuid.NewString(),
		IncidentID: incidentID,
		EntityID:   entityID,
		ActionID:   actionID,
		StartedAt:  now,
		ExpiresAt:  now.Add(horizon),
		LastCheck:  now,
		Status:     "active",
	}
	if v.store != nil {
		if err := v.store.SaveWatch(ctx, w); err != nil {
			return w, err
		}
	}
	return w, nil
}

func (v *Verifier) finalize(ctx context.Context, incidentID string, rep Report) Report {
	if v.ledger != nil {
		_, _ = v.ledger.Record(ctx, incidentID, "verifier", "verification_report", rep)
	}
	return rep
}

// MannWhitneyUpperPValue computes the one-sided normal-approximation p-value testing whether
// sample y (post-action) is stochastically greater than sample x (pre-incident baseline).
func MannWhitneyUpperPValue(x, y []float64) float64 {
	nx, ny := len(x), len(y)
	if nx == 0 || ny == 0 {
		return 1.0
	}
	type obs struct {
		val float64
		isY bool
	}
	all := make([]obs, 0, nx+ny)
	for _, v := range x {
		all = append(all, obs{val: v, isY: false})
	}
	for _, v := range y {
		all = append(all, obs{val: v, isY: true})
	}
	sort.Slice(all, func(i, j int) bool { return all[i].val < all[j].val })

	var rankSumY float64
	var tieCorrection float64
	n := float64(nx + ny)
	for i := 0; i < len(all); {
		j := i + 1
		for j < len(all) && all[j].val == all[i].val {
			j++
		}
		avgRank := float64(i+1+j) / 2.0
		t := float64(j - i)
		if t > 1 {
			tieCorrection += t*t*t - t
		}
		for k := i; k < j; k++ {
			if all[k].isY {
				rankSumY += avgRank
			}
		}
		i = j
	}
	uy := rankSumY - float64(ny*(ny+1))/2.0
	mu := float64(nx*ny) / 2.0
	varU := (float64(nx*ny) / 12.0) * ((n + 1.0) - tieCorrection/(n*(n-1.0)))
	if varU <= 0 {
		if mean(y) > mean(x) {
			return 0.0
		}
		return 1.0
	}
	z := (uy - mu - 0.5) / math.Sqrt(varU)
	return 0.5 * math.Erfc(z/math.Sqrt2)
}

func isMonotonicLeak(series []float64) bool {
	if len(series) < 5 {
		return false
	}
	increases := 0
	for i := 1; i < len(series); i++ {
		if series[i] > series[i-1]+0.5 {
			increases++
		}
	}
	delta := series[len(series)-1] - series[0]
	return increases >= len(series)-1 && delta >= 15.0 && series[len(series)-1] >= 70.0
}

func mean(xs []float64) float64 {
	if len(xs) == 0 {
		return 0
	}
	s := 0.0
	for _, v := range xs {
		s += v
	}
	return s / float64(len(xs))
}
