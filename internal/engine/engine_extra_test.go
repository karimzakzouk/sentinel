package engine_test

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/karimzakzouk/sentinel/internal/actor"
	"github.com/karimzakzouk/sentinel/internal/config"
	"github.com/karimzakzouk/sentinel/internal/detect"
	"github.com/karimzakzouk/sentinel/internal/engine"
	"github.com/karimzakzouk/sentinel/internal/graph"
	"github.com/karimzakzouk/sentinel/internal/investigate"
	"github.com/karimzakzouk/sentinel/internal/ledger"
	"github.com/karimzakzouk/sentinel/internal/notify"
	"github.com/karimzakzouk/sentinel/internal/policy"
	"github.com/karimzakzouk/sentinel/internal/store"
	"github.com/karimzakzouk/sentinel/internal/verify"
	"github.com/karimzakzouk/sentinel/pkg/core"
	"github.com/karimzakzouk/sentinel/pkg/plugin"
)

type stubActionPlugin struct {
	execCalls atomic.Int32
	undoCalls atomic.Int32
}

func (s *stubActionPlugin) Info() plugin.PluginInfo {
	return plugin.PluginInfo{Name: "stub-k8s", Version: "1.0", Capabilities: []string{"action"}}
}
func (s *stubActionPlugin) Health(context.Context) error { return nil }
func (s *stubActionPlugin) Close() error                 { return nil }
func (s *stubActionPlugin) Actions() []core.ActionSpec {
	return []core.ActionSpec{{
		ID:           "k8s.deployment.rollback",
		Plugin:       "stub-k8s",
		Description:  "rollback deployment",
		RiskTier:     core.RiskReversibleLow,
		SupportsUndo: true,
	}}
}
func (s *stubActionPlugin) Preview(_ context.Context, req core.ActionRequest) (core.ActionPreview, error) {
	return core.ActionPreview{Allowed: true, Summary: "preview " + req.ActionID}, nil
}
func (s *stubActionPlugin) Execute(_ context.Context, req core.ActionRequest) (core.ActionResult, error) {
	s.execCalls.Add(1)
	return core.ActionResult{
		Succeeded:  true,
		Summary:    "rolled back",
		UndoToken:  map[string]any{"revision": "1"},
		ExecutedAt: time.Now().UTC(),
	}, nil
}
func (s *stubActionPlugin) Verify(context.Context, core.ActionRequest, core.ActionResult) (core.CheckResult, error) {
	return core.CheckResult{Passed: true}, nil
}
func (s *stubActionPlugin) Undo(_ context.Context, req core.ActionRequest, _ core.ActionResult) (core.ActionResult, error) {
	s.undoCalls.Add(1)
	return core.ActionResult{Succeeded: true, Summary: "undone", ExecutedAt: time.Now().UTC()}, nil
}

func newTestEngine(t *testing.T, mode policy.Mode, collector engine.SnapshotCollector) (*engine.Engine, store.Store, *graph.Graph, *stubActionPlugin) {
	t.Helper()
	st, err := store.Open(context.Background(), config.StorageConfig{Driver: "sqlite", DSN: t.TempDir() + "/eng.db"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	led := ledger.New(st)
	g := graph.New(st)
	reg := plugin.NewRegistry()
	ap := &stubActionPlugin{}
	if err := reg.Register(ap); err != nil {
		t.Fatal(err)
	}
	pol, err := policy.NewCELEngine(policy.Preset("autonomous", mode))
	if err != nil {
		t.Fatal(err)
	}
	det := detect.New(config.DetectionConfig{Enabled: true, RolloutRecency: 30 * time.Minute}, st, g)
	inv := investigate.New(nil, g, reg, led, 4)
	act := actor.New(reg, pol, st, led, nil)
	verCfg := config.VerificationConfig{
		ShortHorizon:    500 * time.Millisecond,
		PollInterval:    40 * time.Millisecond,
		MinTrafficFloor: 1.0,
		Alpha:           0.05,
	}
	ver := verify.New(verCfg, st, led)
	eng := engine.New(st, led, g, det, inv, act, ver, notify.NoopNotifier{}).
		WithVerificationConfig(verCfg).
		WithCooldown(20 * time.Millisecond)
	if collector != nil {
		eng.WithSnapshotCollector(collector)
	}
	t.Cleanup(func() { _ = eng.Close() })
	return eng, st, g, ap
}

func seedRollout(t *testing.T, g *graph.Graph, ns, name string) (core.EntityID, core.EntityID) {
	t.Helper()
	ctx := context.Background()
	depID := core.EntityID("k8s://" + ns + "/deployment/" + name)
	podID := core.EntityID("k8s://" + ns + "/pod/" + name + "-abc")
	_ = g.UpsertEntity(ctx, core.Entity{ID: depID, Kind: "deployment", Name: name, Scope: ns})
	_ = g.UpsertEntity(ctx, core.Entity{ID: podID, Kind: "pod", Name: name + "-abc", Scope: ns})
	_ = g.UpsertRelation(ctx, core.Relation{From: depID, To: podID, Kind: "owns"})
	_ = g.RecordChange(ctx, core.Change{
		ID: "chg-" + name, EntityID: depID, Kind: "rollout",
		Summary: "image changed v1->v2", OccurredAt: time.Now().UTC(),
	})
	return depID, podID
}

func TestEngine_AutoMitigateVerifyPassAndUndo(t *testing.T) {
	collector := engine.SnapshotCollectorFunc(func(_ context.Context, id core.EntityID) verify.Snapshot {
		return verify.Snapshot{
			ReadyEndpoints:     1,
			DesiredEndpoints:   1,
			ObservedTrafficRPS: 5.0,
			RequireTraffic:     true,
			SyntheticProbe:     &core.CheckResult{CheckID: "probe", EntityID: id, Passed: true},
		}
	})
	eng, st, g, ap := newTestEngine(t, policy.ModeAuto, collector)
	_, podID := seedRollout(t, g, "staging", "checkout")

	sig := core.Signal{
		ID: "s1", EntityID: podID, Kind: core.SignalHardFailure, Name: "CrashLoopBackOff",
		Severity: core.SeverityCritical, Message: "crash", Labels: map[string]string{"new_revision": "true"},
		ObservedAt: time.Now().UTC(),
	}
	inc, err := eng.HandleSignal(context.Background(), sig, "", true)
	if err != nil || inc == nil {
		t.Fatalf("HandleSignal failed: %v", err)
	}
	if inc.PolicyVerdict == nil || inc.PolicyVerdict.Decision != "allow" {
		t.Fatalf("expected policy allow verdict, got %+v", inc.PolicyVerdict)
	}

	// Duplicate signal while verifying must deduplicate into the same incident.
	dup, err := eng.HandleSignal(context.Background(), sig, "", true)
	if err != nil || dup == nil || dup.ID != inc.ID {
		t.Fatalf("expected deduplication into %s, got %+v (err=%v)", inc.ID, dup, err)
	}

	// Wait for autonomous short-horizon verification to resolve the incident.
	deadline := time.Now().Add(2 * time.Second)
	var final core.Incident
	for time.Now().Before(deadline) {
		final, _ = st.GetIncident(context.Background(), inc.ID)
		if final.State == core.IncidentResolved {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if final.State != core.IncidentResolved || final.Verification == nil || !final.Verification.Passed {
		t.Fatalf("expected resolved+verified incident, got state=%s ver=%+v", final.State, final.Verification)
	}
	if ap.execCalls.Load() != 1 {
		t.Fatalf("expected exactly 1 rollback execution, got %d", ap.execCalls.Load())
	}

	// Undo must reverse the action.
	undone, err := eng.UndoIncident(context.Background(), inc.ID)
	if err != nil {
		t.Fatalf("UndoIncident failed: %v", err)
	}
	if ap.undoCalls.Load() != 1 || undone.State != core.IncidentOpen {
		t.Fatalf("expected 1 undo call and open state, got calls=%d state=%s", ap.undoCalls.Load(), undone.State)
	}
}

func TestEngine_VerifyFailsOnZeroTraffic(t *testing.T) {
	collector := engine.SnapshotCollectorFunc(func(_ context.Context, _ core.EntityID) verify.Snapshot {
		return verify.Snapshot{
			ReadyEndpoints:     1,
			DesiredEndpoints:   1,
			ObservedTrafficRPS: 0.0, // load generator stopped!
			RequireTraffic:     true,
		}
	})
	eng, st, g, _ := newTestEngine(t, policy.ModeAuto, collector)
	_, podID := seedRollout(t, g, "staging", "silenced")

	inc, err := eng.HandleSignal(context.Background(), core.Signal{
		ID: "s2", EntityID: podID, Kind: core.SignalHardFailure, Name: "CrashLoopBackOff",
		Severity: core.SeverityCritical, Labels: map[string]string{"new_revision": "true"},
		ObservedAt: time.Now().UTC(),
	}, "", true)
	if err != nil || inc == nil {
		t.Fatalf("HandleSignal failed: %v", err)
	}

	deadline := time.Now().Add(2 * time.Second)
	var final core.Incident
	for time.Now().Before(deadline) {
		final, _ = st.GetIncident(context.Background(), inc.ID)
		if final.State == core.IncidentEscalated {
			break
		}
		time.Sleep(30 * time.Millisecond)
	}
	if final.State != core.IncidentEscalated || final.Verification == nil || final.Verification.Passed {
		t.Fatalf("expected escalated with failed verification on zero traffic, got state=%s ver=%+v", final.State, final.Verification)
	}
}

func TestEngine_ApproveFlowAndObserveAndProtectedDeny(t *testing.T) {
	// Approve mode -> awaiting_approval -> ApproveIncident -> resolved
	collector := engine.SnapshotCollectorFunc(func(_ context.Context, id core.EntityID) verify.Snapshot {
		return verify.Snapshot{ReadyEndpoints: 1, DesiredEndpoints: 1, ObservedTrafficRPS: 3.0}
	})
	eng, st, g, ap := newTestEngine(t, policy.ModeApprove, collector)
	_, podID := seedRollout(t, g, "staging", "pay")

	inc, err := eng.HandleSignal(context.Background(), core.Signal{
		ID: "s3", EntityID: podID, Kind: core.SignalHardFailure, Name: "CrashLoopBackOff",
		Severity: core.SeverityCritical, Labels: map[string]string{"new_revision": "true"},
		ObservedAt: time.Now().UTC(),
	}, "", true)
	if err != nil || inc.State != core.IncidentAwaitingApprove {
		t.Fatalf("expected awaiting_approval, got %+v err=%v", inc, err)
	}
	approved, err := eng.ApproveIncident(context.Background(), inc.ID)
	if err != nil || approved.State != core.IncidentVerifyingShort {
		t.Fatalf("ApproveIncident failed: state=%s err=%v", approved.State, err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		cur, _ := st.GetIncident(context.Background(), inc.ID)
		if cur.State == core.IncidentResolved {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if ap.execCalls.Load() != 1 {
		t.Fatalf("expected 1 exec after approve, got %d", ap.execCalls.Load())
	}

	// Protected namespace "db" -> policy deny -> escalated, 0 execs
	_, dbPod := seedRollout(t, g, "db", "postgres")
	dbInc, err := eng.HandleSignal(context.Background(), core.Signal{
		ID: "s4", EntityID: dbPod, Kind: core.SignalHardFailure, Name: "OOMKilled",
		Severity: core.SeverityCritical, Labels: map[string]string{"new_revision": "true"},
		ObservedAt: time.Now().UTC(),
	}, "", true)
	if err != nil || dbInc.State != core.IncidentEscalated || dbInc.PolicyVerdict.Decision != "deny" {
		t.Fatalf("expected deny/escalated on db namespace, got %+v err=%v", dbInc, err)
	}

	// Observe mode -> open, 0 execs
	engObs, _, gObs, apObs := newTestEngine(t, policy.ModeObserve, nil)
	_, obsPod := seedRollout(t, gObs, "staging", "obsapp")
	obsInc, err := engObs.HandleSignal(context.Background(), core.Signal{
		ID: "s5", EntityID: obsPod, Kind: core.SignalHardFailure, Name: "CrashLoopBackOff",
		Severity: core.SeverityCritical, Labels: map[string]string{"new_revision": "true"},
		ObservedAt: time.Now().UTC(),
	}, "", true)
	if err != nil || obsInc.State != core.IncidentOpen || apObs.execCalls.Load() != 0 {
		t.Fatalf("expected observe/open with 0 execs, got state=%s execs=%d err=%v", obsInc.State, apObs.execCalls.Load(), err)
	}
}
