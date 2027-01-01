package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/karimzakzouk/sentinel/pkg/core"
	_ "modernc.org/sqlite"
)

const sqliteSchema = `
CREATE TABLE IF NOT EXISTS incidents (
	id TEXT PRIMARY KEY,
	entity_id TEXT NOT NULL,
	scope TEXT NOT NULL,
	state TEXT NOT NULL,
	opened_at TEXT NOT NULL,
	updated_at TEXT NOT NULL,
	payload_json TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_incidents_updated ON incidents(updated_at DESC);

CREATE TABLE IF NOT EXISTS changes (
	id TEXT PRIMARY KEY,
	entity_id TEXT NOT NULL,
	kind TEXT NOT NULL,
	occurred_at TEXT NOT NULL,
	payload_json TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_changes_entity_time ON changes(entity_id, occurred_at DESC);

CREATE TABLE IF NOT EXISTS action_results (
	idempotency_key TEXT PRIMARY KEY,
	incident_id TEXT NOT NULL,
	scope TEXT NOT NULL,
	action_id TEXT NOT NULL,
	executed_at TEXT NOT NULL,
	result_json TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_actions_scope_time ON action_results(scope, executed_at DESC);

CREATE TABLE IF NOT EXISTS baselines (
	entity_id TEXT NOT NULL,
	signal_key TEXT NOT NULL,
	hour_of_day INTEGER NOT NULL,
	alpha REAL NOT NULL,
	beta REAL NOT NULL,
	count INTEGER NOT NULL,
	first_seen TEXT NOT NULL,
	updated_at TEXT NOT NULL,
	PRIMARY KEY (entity_id, signal_key, hour_of_day)
);

CREATE TABLE IF NOT EXISTS watches (
	id TEXT PRIMARY KEY,
	incident_id TEXT NOT NULL,
	entity_id TEXT NOT NULL,
	action_id TEXT NOT NULL,
	started_at TEXT NOT NULL,
	expires_at TEXT NOT NULL,
	last_check TEXT NOT NULL,
	status TEXT NOT NULL,
	notes TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_watches_status ON watches(status);

CREATE TABLE IF NOT EXISTS ledger (
	seq INTEGER PRIMARY KEY AUTOINCREMENT,
	timestamp TEXT NOT NULL,
	incident_id TEXT NOT NULL,
	actor TEXT NOT NULL,
	kind TEXT NOT NULL,
	payload_json TEXT NOT NULL,
	prev_hash TEXT NOT NULL,
	hash TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_ledger_incident ON ledger(incident_id, seq);

CREATE TABLE IF NOT EXISTS llm_spend (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	spent_at TEXT NOT NULL,
	tokens INTEGER NOT NULL,
	usd REAL NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_llm_spend_time ON llm_spend(spent_at);
CREATE TABLE IF NOT EXISTS deferred_fixes (
	incident_id TEXT PRIMARY KEY,
	payload_json TEXT NOT NULL
);
`

// SQLiteStore is the zero-dependency embedded SQLite Store implementation.
type SQLiteStore struct {
	db       *sql.DB
	ledgerMu sync.Mutex
}

func OpenSQLite(dsn string) (*SQLiteStore, error) {
	if dsn == "" {
		dsn = ":memory:"
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open sqlite %q: %w", dsn, err)
	}
	db.SetMaxOpenConns(1) // SQLite single-writer safety
	if _, err := db.Exec(`PRAGMA journal_mode=WAL; PRAGMA busy_timeout=5000; PRAGMA foreign_keys=ON;`); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("configure sqlite pragmas: %w", err)
	}
	if _, err := db.Exec(sqliteSchema); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("migrate sqlite schema: %w", err)
	}
	return &SQLiteStore{db: db}, nil
}

func (s *SQLiteStore) Close() error { return s.db.Close() }

func (s *SQLiteStore) SaveIncident(ctx context.Context, inc core.Incident) error {
	b, err := json.Marshal(inc)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx,
		`INSERT INTO incidents (id, entity_id, scope, state, opened_at, updated_at, payload_json) VALUES (?, ?, ?, ?, ?, ?, ?) ON CONFLICT(id) DO UPDATE SET entity_id=excluded.entity_id, scope=excluded.scope, state=excluded.state, updated_at=excluded.updated_at, payload_json=excluded.payload_json`,
		inc.ID, string(inc.EntityID), inc.Scope, string(inc.State),
		inc.OpenedAt.UTC().Format(time.RFC3339Nano),
		inc.UpdatedAt.UTC().Format(time.RFC3339Nano),
		string(b),
	)
	return err
}

func (s *SQLiteStore) GetIncident(ctx context.Context, id string) (core.Incident, error) {
	var raw string
	err := s.db.QueryRowContext(ctx, `SELECT payload_json FROM incidents WHERE id = ?`, id).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return core.Incident{}, ErrNotFound
	}
	if err != nil {
		return core.Incident{}, err
	}
	var inc core.Incident
	if err := json.Unmarshal([]byte(raw), &inc); err != nil {
		return core.Incident{}, err
	}
	return inc, nil
}

func (s *SQLiteStore) ListIncidents(ctx context.Context, limit int) ([]core.Incident, error) {
	if limit <= 0 {
		limit = 50
	}
	rows, err := s.db.QueryContext(ctx, `SELECT payload_json FROM incidents ORDER BY updated_at DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []core.Incident
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		var inc core.Incident
		if err := json.Unmarshal([]byte(raw), &inc); err != nil {
			return nil, err
		}
		out = append(out, inc)
	}
	return out, rows.Err()
}

func (s *SQLiteStore) RecordChange(ctx context.Context, c core.Change) error {
	b, err := json.Marshal(c)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx,
		`INSERT OR REPLACE INTO changes (id, entity_id, kind, occurred_at, payload_json) VALUES (?, ?, ?, ?, ?)`,
		c.ID, string(c.EntityID), c.Kind, c.OccurredAt.UTC().Format(time.RFC3339Nano), string(b),
	)
	return err
}

func (s *SQLiteStore) ListChanges(ctx context.Context, entityID core.EntityID, since time.Time, limit int) ([]core.Change, error) {
	if limit <= 0 {
		limit = 100
	}
	var (
		rows *sql.Rows
		err  error
	)
	sinceStr := since.UTC().Format(time.RFC3339Nano)
	if entityID == "" {
		rows, err = s.db.QueryContext(ctx, `SELECT payload_json FROM changes WHERE occurred_at >= ? ORDER BY occurred_at DESC LIMIT ?`, sinceStr, limit)
	} else {
		rows, err = s.db.QueryContext(ctx, `SELECT payload_json FROM changes WHERE entity_id = ? AND occurred_at >= ? ORDER BY occurred_at DESC LIMIT ?`, string(entityID), sinceStr, limit)
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []core.Change
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		var c core.Change
		if err := json.Unmarshal([]byte(raw), &c); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

func (s *SQLiteStore) SaveActionResult(ctx context.Context, req core.ActionRequest, res core.ActionResult) error {
	b, err := json.Marshal(res)
	if err != nil {
		return err
	}
	scope, _ := req.Params["scope"].(string)
	_, err = s.db.ExecContext(ctx,
		`INSERT OR REPLACE INTO action_results (idempotency_key, incident_id, scope, action_id, executed_at, result_json) VALUES (?, ?, ?, ?, ?, ?)`,
		req.IdempotencyKey, req.IncidentID, scope, req.ActionID, res.ExecutedAt.UTC().Format(time.RFC3339Nano), string(b),
	)
	return err
}

func (s *SQLiteStore) GetActionResult(ctx context.Context, idempotencyKey string) (core.ActionResult, error) {
	var raw string
	err := s.db.QueryRowContext(ctx, `SELECT result_json FROM action_results WHERE idempotency_key = ?`, idempotencyKey).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return core.ActionResult{}, ErrNotFound
	}
	if err != nil {
		return core.ActionResult{}, err
	}
	var res core.ActionResult
	if err := json.Unmarshal([]byte(raw), &res); err != nil {
		return core.ActionResult{}, err
	}
	return res, nil
}

func (s *SQLiteStore) CountRecentActions(ctx context.Context, scope string, since time.Time) (int, error) {
	var count int
	sinceStr := since.UTC().Format(time.RFC3339Nano)
	var err error
	if scope == "" {
		err = s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM action_results WHERE executed_at >= ?`, sinceStr).Scan(&count)
	} else {
		err = s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM action_results WHERE scope = ? AND executed_at >= ?`, scope, sinceStr).Scan(&count)
	}
	return count, err
}

func (s *SQLiteStore) UpsertBaseline(ctx context.Context, b BaselineBucket) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO baselines (entity_id, signal_key, hour_of_day, alpha, beta, count, first_seen, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?) ON CONFLICT(entity_id, signal_key, hour_of_day) DO UPDATE SET alpha=excluded.alpha, beta=excluded.beta, count=excluded.count, updated_at=excluded.updated_at`,
		string(b.EntityID), b.SignalKey, b.HourOfDay, b.Alpha, b.Beta, b.Count,
		b.FirstSeen.UTC().Format(time.RFC3339Nano),
		b.UpdatedAt.UTC().Format(time.RFC3339Nano),
	)
	return err
}

func (s *SQLiteStore) GetBaseline(ctx context.Context, entityID core.EntityID, signalKey string, hourOfDay int) (BaselineBucket, error) {
	var b BaselineBucket
	var eid, firstStr, updStr string
	err := s.db.QueryRowContext(ctx,
		`SELECT entity_id, signal_key, hour_of_day, alpha, beta, count, first_seen, updated_at FROM baselines WHERE entity_id = ? AND signal_key = ? AND hour_of_day = ?`,
		string(entityID), signalKey, hourOfDay,
	).Scan(&eid, &b.SignalKey, &b.HourOfDay, &b.Alpha, &b.Beta, &b.Count, &firstStr, &updStr)
	if errors.Is(err, sql.ErrNoRows) {
		return BaselineBucket{}, ErrNotFound
	}
	if err != nil {
		return BaselineBucket{}, err
	}
	b.EntityID = core.EntityID(eid)
	b.FirstSeen, _ = time.Parse(time.RFC3339Nano, firstStr)
	b.UpdatedAt, _ = time.Parse(time.RFC3339Nano, updStr)
	return b, nil
}

func (s *SQLiteStore) SaveWatch(ctx context.Context, w LongHorizonWatch) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO watches (id, incident_id, entity_id, action_id, started_at, expires_at, last_check, status, notes) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?) ON CONFLICT(id) DO UPDATE SET last_check=excluded.last_check, status=excluded.status, notes=excluded.notes`,
		w.ID, w.IncidentID, string(w.EntityID), w.ActionID,
		w.StartedAt.UTC().Format(time.RFC3339Nano),
		w.ExpiresAt.UTC().Format(time.RFC3339Nano),
		w.LastCheck.UTC().Format(time.RFC3339Nano),
		w.Status, w.Notes,
	)
	return err
}

func (s *SQLiteStore) ListActiveWatches(ctx context.Context) ([]LongHorizonWatch, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, incident_id, entity_id, action_id, started_at, expires_at, last_check, status, notes FROM watches WHERE status = 'active' ORDER BY expires_at ASC`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []LongHorizonWatch
	for rows.Next() {
		var w LongHorizonWatch
		var eid, startStr, expStr, lastStr string
		if err := rows.Scan(&w.ID, &w.IncidentID, &eid, &w.ActionID, &startStr, &expStr, &lastStr, &w.Status, &w.Notes); err != nil {
			return nil, err
		}
		w.EntityID = core.EntityID(eid)
		w.StartedAt, _ = time.Parse(time.RFC3339Nano, startStr)
		w.ExpiresAt, _ = time.Parse(time.RFC3339Nano, expStr)
		w.LastCheck, _ = time.Parse(time.RFC3339Nano, lastStr)
		out = append(out, w)
	}
	return out, rows.Err()
}

func (s *SQLiteStore) AppendLedger(ctx context.Context, incidentID, actor, kind, payloadJSON string, ts time.Time) (core.LedgerEntry, error) {
	s.ledgerMu.Lock()
	defer s.ledgerMu.Unlock()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return core.LedgerEntry{}, err
	}
	defer func() { _ = tx.Rollback() }()

	var prevSeq int64
	var prevHash string
	err = tx.QueryRowContext(ctx, `SELECT seq, hash FROM ledger ORDER BY seq DESC LIMIT 1`).Scan(&prevSeq, &prevHash)
	if errors.Is(err, sql.ErrNoRows) {
		prevSeq = 0
		prevHash = "GENESIS"
	} else if err != nil {
		return core.LedgerEntry{}, err
	}

	entry := core.LedgerEntry{
		Seq:         prevSeq + 1,
		Timestamp:   ts.UTC(),
		IncidentID:  incidentID,
		Actor:       actor,
		Kind:        kind,
		PayloadJSON: payloadJSON,
		PrevHash:    prevHash,
	}
	entry.Hash = entry.ComputeHash()

	_, err = tx.ExecContext(ctx,
		`INSERT INTO ledger (seq, timestamp, incident_id, actor, kind, payload_json, prev_hash, hash) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		entry.Seq, entry.Timestamp.Format(time.RFC3339Nano), entry.IncidentID, entry.Actor, entry.Kind, entry.PayloadJSON, entry.PrevHash, entry.Hash,
	)
	if err != nil {
		return core.LedgerEntry{}, err
	}
	if err := tx.Commit(); err != nil {
		return core.LedgerEntry{}, err
	}
	return entry, nil
}

func (s *SQLiteStore) ListLedger(ctx context.Context, incidentID string, limit int) ([]core.LedgerEntry, error) {
	if limit <= 0 {
		limit = 200
	}
	var (
		rows *sql.Rows
		err  error
	)
	if incidentID == "" {
		rows, err = s.db.QueryContext(ctx, `SELECT seq, timestamp, incident_id, actor, kind, payload_json, prev_hash, hash FROM ledger ORDER BY seq DESC LIMIT ?`, limit)
	} else {
		rows, err = s.db.QueryContext(ctx, `SELECT seq, timestamp, incident_id, actor, kind, payload_json, prev_hash, hash FROM ledger WHERE incident_id = ? ORDER BY seq ASC LIMIT ?`, incidentID, limit)
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	return scanLedgerRows(rows)
}

func (s *SQLiteStore) AllLedgerEntries(ctx context.Context) ([]core.LedgerEntry, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT seq, timestamp, incident_id, actor, kind, payload_json, prev_hash, hash FROM ledger ORDER BY seq ASC`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	return scanLedgerRows(rows)
}

func scanLedgerRows(rows *sql.Rows) ([]core.LedgerEntry, error) {
	var out []core.LedgerEntry
	for rows.Next() {
		var e core.LedgerEntry
		var tsStr string
		if err := rows.Scan(&e.Seq, &tsStr, &e.IncidentID, &e.Actor, &e.Kind, &e.PayloadJSON, &e.PrevHash, &e.Hash); err != nil {
			return nil, err
		}
		e.Timestamp, _ = time.Parse(time.RFC3339Nano, tsStr)
		out = append(out, e)
	}
	return out, rows.Err()
}
