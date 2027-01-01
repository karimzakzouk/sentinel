package store_test

import (
	"context"
	"errors"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/karimzakzouk/sentinel/internal/ledger"
	"github.com/karimzakzouk/sentinel/internal/store"
	"github.com/karimzakzouk/sentinel/pkg/core"
)

func runStoreContractSuite(t *testing.T, st store.Store) {
	t.Helper()
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Millisecond)
	prefix := uuid.NewString()[:8]

	// Deferred fixes: save, update, list, delete.
	ds, ok := st.(store.DeferredFixStore)
	if !ok {
		t.Fatal("store does not implement DeferredFixStore")
	}
	deferredID := "deferred-" + prefix
	findDeferred := func() *store.DeferredFix {
		t.Helper()
		jobs, err := ds.ListDeferredFixes(ctx)
		if err != nil {
			t.Fatalf("ListDeferredFixes: %v", err)
		}
		for i := range jobs {
			if jobs[i].IncidentID == deferredID {
				return &jobs[i]
			}
		}
		return nil
	}
	dj := store.DeferredFix{IncidentID: deferredID, CommitSHA: "abc", NextRetryAt: now.Add(time.Hour), Notified: true}
	if err := ds.SaveDeferredFix(ctx, dj); err != nil {
		t.Fatalf("SaveDeferredFix: %v", err)
	}
	dj.Retries = 3
	if err := ds.SaveDeferredFix(ctx, dj); err != nil {
		t.Fatalf("update deferred fix: %v", err)
	}
	if got := findDeferred(); got == nil || got.Retries != 3 || got.CommitSHA != "abc" || !got.NextRetryAt.Equal(dj.NextRetryAt) || !got.Notified {
		t.Fatalf("unexpected deferred fix: %+v", got)
	}
	if err := ds.DeleteDeferredFix(ctx, deferredID); err != nil {
		t.Fatalf("DeleteDeferredFix: %v", err)
	}
	if got := findDeferred(); got != nil {
		t.Fatalf("deferred fix not deleted: %+v", got)
	}

	// 1. Incident CRUD
	incID := "inc-" + prefix
	inc := core.Incident{
		ID:        incID,
		EntityID:  core.EntityID("k8s://prod/deployment/checkout-" + prefix),
		Scope:     "prod-" + prefix,
		State:     core.IncidentOpen,
		Severity:  core.SeverityCritical,
		Title:     "OOMKilled",
		OpenedAt:  now,
		UpdatedAt: now,
	}
	if err := st.SaveIncident(ctx, inc); err != nil {
		t.Fatalf("SaveIncident: %v", err)
	}
	got, err := st.GetIncident(ctx, incID)
	if err != nil || got.Title != "OOMKilled" {
		t.Fatalf("GetIncident: %+v err=%v", got, err)
	}
	if _, err := st.GetIncident(ctx, "does-not-exist-"+prefix); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("expected ErrNotFound, got %v", err)
	}

	// 2. Changes
	chg := core.Change{ID: "chg-" + prefix, EntityID: inc.EntityID, Kind: "rollout", Summary: "v1->v2", OccurredAt: now}
	if err := st.RecordChange(ctx, chg); err != nil {
		t.Fatalf("RecordChange: %v", err)
	}
	chgs, err := st.ListChanges(ctx, inc.EntityID, now.Add(-time.Hour), 10)
	if err != nil || len(chgs) != 1 {
		t.Fatalf("ListChanges: len=%d err=%v", len(chgs), err)
	}

	// 3. Action idempotency + recent action count
	req := core.ActionRequest{
		IdempotencyKey: "key-" + prefix,
		IncidentID:     incID,
		ActionID:       "k8s.deployment.rollback",
		TargetEntity:   inc.EntityID,
		Params:         map[string]any{"scope": inc.Scope},
	}
	actRes := core.ActionResult{IdempotencyKey: req.IdempotencyKey, Succeeded: true, Summary: "ok", ExecutedAt: now}
	if err := st.SaveActionResult(ctx, req, actRes); err != nil {
		t.Fatalf("SaveActionResult: %v", err)
	}
	gotRes, err := st.GetActionResult(ctx, req.IdempotencyKey)
	if err != nil || !gotRes.Succeeded {
		t.Fatalf("GetActionResult: %+v err=%v", gotRes, err)
	}
	cnt, err := st.CountRecentActions(ctx, inc.Scope, now.Add(-time.Hour))
	if err != nil || cnt != 1 {
		t.Fatalf("CountRecentActions: cnt=%d err=%v", cnt, err)
	}

	// 4. Baselines
	b := store.BaselineBucket{
		EntityID:  inc.EntityID,
		SignalKey: "err_rate",
		HourOfDay: 14,
		Alpha:     12.5,
		Beta:      6.0,
		Count:     5,
		FirstSeen: now.Add(-24 * time.Hour),
		UpdatedAt: now,
	}
	if err := st.UpsertBaseline(ctx, b); err != nil {
		t.Fatalf("UpsertBaseline: %v", err)
	}
	gotB, err := st.GetBaseline(ctx, inc.EntityID, "err_rate", 14)
	if err != nil || gotB.Alpha != 12.5 || gotB.Count != 5 {
		t.Fatalf("GetBaseline: %+v err=%v", gotB, err)
	}

	// 5. Long-horizon watches
	w := store.LongHorizonWatch{
		ID:         "watch-" + prefix,
		IncidentID: incID,
		EntityID:   inc.EntityID,
		ActionID:   "k8s.deployment.rollback",
		StartedAt:  now,
		ExpiresAt:  now.Add(24 * time.Hour),
		LastCheck:  now,
		Status:     "active",
	}
	if err := st.SaveWatch(ctx, w); err != nil {
		t.Fatalf("SaveWatch: %v", err)
	}
	active, err := st.ListActiveWatches(ctx)
	if err != nil || len(active) == 0 {
		t.Fatalf("ListActiveWatches: len=%d err=%v", len(active), err)
	}

	// 6. Concurrent hash-chained ledger appends + chain verification
	led := ledger.New(st)
	var wg sync.WaitGroup
	errs := make(chan error, 12)
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			if _, err := led.Record(ctx, incID, "test-worker", "concurrent_event", map[string]int{"n": n}); err != nil {
				errs <- err
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent ledger append error: %v", err)
	}
	n, err := led.VerifyChain(ctx)
	if err != nil || n < 12 {
		t.Fatalf("VerifyChain after concurrent appends: n=%d err=%v", n, err)
	}
}

func TestSQLiteStoreContract(t *testing.T) {
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	runStoreContractSuite(t, st)
}

func TestPostgresStoreContract(t *testing.T) {
	dsn := os.Getenv("SENTINEL_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("SENTINEL_TEST_POSTGRES_DSN not set")
	}
	st, err := store.OpenPostgres(context.Background(), dsn)
	if err != nil {
		t.Fatalf("OpenPostgres: %v", err)
	}
	defer func() { _ = st.Close() }()
	runStoreContractSuite(t, st)
}
