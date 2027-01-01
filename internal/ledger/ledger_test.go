package ledger_test

import (
	"context"
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/karimzakzouk/sentinel/internal/ledger"
	"github.com/karimzakzouk/sentinel/internal/store"
	"github.com/karimzakzouk/sentinel/pkg/core"
	_ "modernc.org/sqlite"
)

func TestSQLiteStoreRoundTripAndLedgerTamperDetection(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "sentinel.db")
	st, err := store.OpenSQLite(dbPath)
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer func() { _ = st.Close() }()

	now := time.Now().UTC().Truncate(time.Millisecond)
	inc := core.Incident{
		ID:        "inc-1",
		EntityID:  "k8s://prod/deployment/checkout",
		Scope:     "prod",
		State:     core.IncidentOpen,
		Severity:  core.SeverityCritical,
		Title:     "CrashLoopBackOff on checkout",
		OpenedAt:  now,
		UpdatedAt: now,
	}
	if err := st.SaveIncident(ctx, inc); err != nil {
		t.Fatalf("save incident: %v", err)
	}
	gotInc, err := st.GetIncident(ctx, "inc-1")
	if err != nil || gotInc.Title != inc.Title {
		t.Fatalf("get incident: %v %+v", err, gotInc)
	}

	if err := st.RecordChange(ctx, core.Change{
		ID:         "chg-1",
		EntityID:   inc.EntityID,
		Kind:       "rollout",
		Summary:    "v2.13 -> v2.14",
		OccurredAt: now,
	}); err != nil {
		t.Fatalf("record change: %v", err)
	}
	chgs, err := st.ListChanges(ctx, inc.EntityID, now.Add(-time.Hour), 10)
	if err != nil || len(chgs) != 1 {
		t.Fatalf("list changes: %v len=%d", err, len(chgs))
	}

	// Test hash-chained ledger + secret redaction + tamper detection.
	led := ledger.New(st)
	e1, err := led.Record(ctx, "inc-1", "detector", "signal", map[string]string{"msg": "Authorization: Bearer secret12345678"})
	if err != nil {
		t.Fatalf("append 1: %v", err)
	}
	if strings.Contains(e1.PayloadJSON, "secret12345678") {
		t.Fatalf("ledger failed to redact secret: %s", e1.PayloadJSON)
	}
	if _, err := led.Record(ctx, "inc-1", "policy", "verdict", map[string]string{"decision": "allow"}); err != nil {
		t.Fatalf("append 2: %v", err)
	}
	n, err := led.VerifyChain(ctx)
	if err != nil || n != 2 {
		t.Fatalf("verify chain: n=%d err=%v", n, err)
	}

	// Tamper directly with SQLite row 1 and verify chain detects it.
	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rawDB.Close() }()
	if _, err := rawDB.Exec(`UPDATE ledger SET payload_json = '{"msg":"tampered"}' WHERE seq = 1`); err != nil {
		t.Fatal(err)
	}
	if _, err := led.VerifyChain(ctx); err == nil {
		t.Fatal("expected VerifyChain to detect tampered ledger entry")
	}
}
