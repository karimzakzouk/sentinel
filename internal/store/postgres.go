package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/karimzakzouk/sentinel/pkg/core"
)

const postgresSchema = `
CREATE TABLE IF NOT EXISTS incidents (
	id TEXT PRIMARY KEY,
	entity_id TEXT NOT NULL,
	scope TEXT NOT NULL,
	state TEXT NOT NULL,
	opened_at TIMESTAMPTZ NOT NULL,
	updated_at TIMESTAMPTZ NOT NULL,
	payload_json JSONB NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_incidents_updated ON incidents(updated_at DESC);

CREATE TABLE IF NOT EXISTS changes (
	id TEXT PRIMARY KEY,
	entity_id TEXT NOT NULL,
	kind TEXT NOT NULL,
	occurred_at TIMESTAMPTZ NOT NULL,
	payload_json JSONB NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_changes_entity_time ON changes(entity_id, occurred_at DESC);

CREATE TABLE IF NOT EXISTS action_results (
	idempotency_key TEXT PRIMARY KEY,
	incident_id TEXT NOT NULL,
	scope TEXT NOT NULL,
	action_id TEXT NOT NULL,
	executed_at TIMESTAMPTZ NOT NULL,
	result_json JSONB NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_actions_scope_time ON action_results(scope, executed_at DESC);

CREATE TABLE IF NOT EXISTS baselines (
	entity_id TEXT NOT NULL,
	signal_key TEXT NOT NULL,
	hour_of_day INTEGER NOT NULL,
	alpha DOUBLE PRECISION NOT NULL,
	beta DOUBLE PRECISION NOT NULL,
	count BIGINT NOT NULL,
	first_seen TIMESTAMPTZ NOT NULL,
	updated_at TIMESTAMPTZ NOT NULL,
	PRIMARY KEY (entity_id, signal_key, hour_of_day)
);

CREATE TABLE IF NOT EXISTS watches (
	id TEXT PRIMARY KEY,
	incident_id TEXT NOT NULL,
	entity_id TEXT NOT NULL,
	action_id TEXT NOT NULL,
	started_at TIMESTAMPTZ NOT NULL,
	expires_at TIMESTAMPTZ NOT NULL,
	last_check TIMESTAMPTZ NOT NULL,
	status TEXT NOT NULL,
	notes TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_watches_status ON watches(status);

CREATE TABLE IF NOT EXISTS ledger (
	seq BIGINT PRIMARY KEY,
	timestamp TIMESTAMPTZ NOT NULL,
	incident_id TEXT NOT NULL,
	actor TEXT NOT NULL,
	kind TEXT NOT NULL,
	payload_json TEXT NOT NULL,
	prev_hash TEXT NOT NULL,
	hash TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_ledger_incident ON ledger(incident_id, seq);

CREATE TABLE IF NOT EXISTS llm_spend (
	id BIGSERIAL PRIMARY KEY,
	spent_at TIMESTAMPTZ NOT NULL,
	tokens BIGINT NOT NULL,
	usd DOUBLE PRECISION NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_llm_spend_time ON llm_spend(spent_at);
CREATE TABLE IF NOT EXISTS deferred_fixes (
	incident_id TEXT PRIMARY KEY,
	payload_json TEXT NOT NULL
);
`

// PostgresStore implements Store over PostgreSQL / Amazon RDS / Cloud SQL.
type PostgresStore struct {
	pool *pgxpool.Pool
}

func OpenPostgres(ctx context.Context, dsn string) (*PostgresStore, error) {
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		return nil, fmt.Errorf("connect postgres: %w", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("ping postgres: %w", err)
	}
	if _, err := pool.Exec(ctx, postgresSchema); err != nil {
		pool.Close()
		return nil, fmt.Errorf("migrate postgres schema: %w", err)
	}
	return &PostgresStore{pool: pool}, nil
}

func (s *PostgresStore) Close() error {
	s.pool.Close()
	return nil
}

func (s *PostgresStore) SaveIncident(ctx context.Context, inc core.Incident) error {
	b, err := json.Marshal(inc)
	if err != nil {
		return err
	}
	_, err = s.pool.Exec(ctx,
		`INSERT INTO incidents (id, entity_id, scope, state, opened_at, updated_at, payload_json) VALUES ($1, $2, $3, $4, $5, $6, $7) ON CONFLICT (id) DO UPDATE SET entity_id=EXCLUDED.entity_id, scope=EXCLUDED.scope, state=EXCLUDED.state, updated_at=EXCLUDED.updated_at, payload_json=EXCLUDED.payload_json`,
		inc.ID, string(inc.EntityID), inc.Scope, string(inc.State), inc.OpenedAt.UTC(), inc.UpdatedAt.UTC(), b,
	)
	return err
}

func (s *PostgresStore) GetIncident(ctx context.Context, id string) (core.Incident, error) {
	var raw []byte
	err := s.pool.QueryRow(ctx, `SELECT payload_json FROM incidents WHERE id = $1`, id).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return core.Incident{}, ErrNotFound
	}
	if err != nil {
		return core.Incident{}, err
	}
	var inc core.Incident
	return inc, json.Unmarshal(raw, &inc)
}

func (s *PostgresStore) ListIncidents(ctx context.Context, limit int) ([]core.Incident, error) {
	if limit <= 0 {
		limit = 50
	}
	rows, err := s.pool.Query(ctx, `SELECT payload_json FROM incidents ORDER BY updated_at DESC LIMIT $1`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []core.Incident
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		var inc core.Incident
		if err := json.Unmarshal(raw, &inc); err != nil {
			return nil, err
		}
		out = append(out, inc)
	}
	return out, rows.Err()
}

func (s *PostgresStore) RecordChange(ctx context.Context, c core.Change) error {
	b, err := json.Marshal(c)
	if err != nil {
		return err
	}
	_, err = s.pool.Exec(ctx,
		`INSERT INTO changes (id, entity_id, kind, occurred_at, payload_json) VALUES ($1, $2, $3, $4, $5) ON CONFLICT (id) DO UPDATE SET payload_json=EXCLUDED.payload_json`,
		c.ID, string(c.EntityID), c.Kind, c.OccurredAt.UTC(), b,
	)
	return err
}

func (s *PostgresStore) ListChanges(ctx context.Context, entityID core.EntityID, since time.Time, limit int) ([]core.Change, error) {
	if limit <= 0 {
		limit = 100
	}
	var (
		rows pgx.Rows
		err  error
	)
	if entityID == "" {
		rows, err = s.pool.Query(ctx, `SELECT payload_json FROM changes WHERE occurred_at >= $1 ORDER BY occurred_at DESC LIMIT $2`, since.UTC(), limit)
	} else {
		rows, err = s.pool.Query(ctx, `SELECT payload_json FROM changes WHERE entity_id = $1 AND occurred_at >= $2 ORDER BY occurred_at DESC LIMIT $3`, string(entityID), since.UTC(), limit)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []core.Change
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		var c core.Change
		if err := json.Unmarshal(raw, &c); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

func (s *PostgresStore) SaveActionResult(ctx context.Context, req core.ActionRequest, res core.ActionResult) error {
	b, err := json.Marshal(res)
	if err != nil {
		return err
	}
	scope, _ := req.Params["scope"].(string)
	_, err = s.pool.Exec(ctx,
		`INSERT INTO action_results (idempotency_key, incident_id, scope, action_id, executed_at, result_json) VALUES ($1, $2, $3, $4, $5, $6) ON CONFLICT (idempotency_key) DO UPDATE SET result_json=EXCLUDED.result_json`,
		req.IdempotencyKey, req.IncidentID, scope, req.ActionID, res.ExecutedAt.UTC(), b,
	)
	return err
}

func (s *PostgresStore) GetActionResult(ctx context.Context, idempotencyKey string) (core.ActionResult, error) {
	var raw []byte
	err := s.pool.QueryRow(ctx, `SELECT result_json FROM action_results WHERE idempotency_key = $1`, idempotencyKey).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return core.ActionResult{}, ErrNotFound
	}
	if err != nil {
		return core.ActionResult{}, err
	}
	var res core.ActionResult
	return res, json.Unmarshal(raw, &res)
}

func (s *PostgresStore) CountRecentActions(ctx context.Context, scope string, since time.Time) (int, error) {
	var count int
	var err error
	if scope == "" {
		err = s.pool.QueryRow(ctx, `SELECT COUNT(*) FROM action_results WHERE executed_at >= $1`, since.UTC()).Scan(&count)
	} else {
		err = s.pool.QueryRow(ctx, `SELECT COUNT(*) FROM action_results WHERE scope = $1 AND executed_at >= $2`, scope, since.UTC()).Scan(&count)
	}
	return count, err
}

func (s *PostgresStore) UpsertBaseline(ctx context.Context, b BaselineBucket) error {
	_, err := s.pool.Exec(ctx,
		`INSERT INTO baselines (entity_id, signal_key, hour_of_day, alpha, beta, count, first_seen, updated_at) VALUES ($1, $2, $3, $4, $5, $6, $7, $8) ON CONFLICT (entity_id, signal_key, hour_of_day) DO UPDATE SET alpha=EXCLUDED.alpha, beta=EXCLUDED.beta, count=EXCLUDED.count, updated_at=EXCLUDED.updated_at`,
		string(b.EntityID), b.SignalKey, b.HourOfDay, b.Alpha, b.Beta, b.Count, b.FirstSeen.UTC(), b.UpdatedAt.UTC(),
	)
	return err
}

func (s *PostgresStore) GetBaseline(ctx context.Context, entityID core.EntityID, signalKey string, hourOfDay int) (BaselineBucket, error) {
	var b BaselineBucket
	var eid string
	err := s.pool.QueryRow(ctx,
		`SELECT entity_id, signal_key, hour_of_day, alpha, beta, count, first_seen, updated_at FROM baselines WHERE entity_id = $1 AND signal_key = $2 AND hour_of_day = $3`,
		string(entityID), signalKey, hourOfDay,
	).Scan(&eid, &b.SignalKey, &b.HourOfDay, &b.Alpha, &b.Beta, &b.Count, &b.FirstSeen, &b.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return BaselineBucket{}, ErrNotFound
	}
	b.EntityID = core.EntityID(eid)
	return b, err
}

func (s *PostgresStore) SaveWatch(ctx context.Context, w LongHorizonWatch) error {
	_, err := s.pool.Exec(ctx,
		`INSERT INTO watches (id, incident_id, entity_id, action_id, started_at, expires_at, last_check, status, notes) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9) ON CONFLICT (id) DO UPDATE SET last_check=EXCLUDED.last_check, status=EXCLUDED.status, notes=EXCLUDED.notes`,
		w.ID, w.IncidentID, string(w.EntityID), w.ActionID, w.StartedAt.UTC(), w.ExpiresAt.UTC(), w.LastCheck.UTC(), w.Status, w.Notes,
	)
	return err
}

func (s *PostgresStore) ListActiveWatches(ctx context.Context) ([]LongHorizonWatch, error) {
	rows, err := s.pool.Query(ctx, `SELECT id, incident_id, entity_id, action_id, started_at, expires_at, last_check, status, notes FROM watches WHERE status = 'active' ORDER BY expires_at ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []LongHorizonWatch
	for rows.Next() {
		var w LongHorizonWatch
		var eid string
		if err := rows.Scan(&w.ID, &w.IncidentID, &eid, &w.ActionID, &w.StartedAt, &w.ExpiresAt, &w.LastCheck, &w.Status, &w.Notes); err != nil {
			return nil, err
		}
		w.EntityID = core.EntityID(eid)
		out = append(out, w)
	}
	return out, rows.Err()
}

func (s *PostgresStore) AppendLedger(ctx context.Context, incidentID, actor, kind, payloadJSON string, ts time.Time) (core.LedgerEntry, error) {
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return core.LedgerEntry{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// Serialize ledger appends across HA replicas via advisory transaction lock.
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(83684635)`); err != nil {
		return core.LedgerEntry{}, err
	}

	var prevSeq int64
	var prevHash string
	err = tx.QueryRow(ctx, `SELECT seq, hash FROM ledger ORDER BY seq DESC LIMIT 1`).Scan(&prevSeq, &prevHash)
	if errors.Is(err, pgx.ErrNoRows) {
		prevSeq = 0
		prevHash = "GENESIS"
	} else if err != nil {
		return core.LedgerEntry{}, err
	}

	entry := core.LedgerEntry{
		Seq:         prevSeq + 1,
		Timestamp:   ts.UTC().Truncate(time.Microsecond), // Postgres TIMESTAMPTZ microsecond precision
		IncidentID:  incidentID,
		Actor:       actor,
		Kind:        kind,
		PayloadJSON: payloadJSON,
		PrevHash:    prevHash,
	}
	entry.Hash = entry.ComputeHash()

	_, err = tx.Exec(ctx,
		`INSERT INTO ledger (seq, timestamp, incident_id, actor, kind, payload_json, prev_hash, hash) VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`,
		entry.Seq, entry.Timestamp, entry.IncidentID, entry.Actor, entry.Kind, entry.PayloadJSON, entry.PrevHash, entry.Hash,
	)
	if err != nil {
		return core.LedgerEntry{}, err
	}
	return entry, tx.Commit(ctx)
}

func (s *PostgresStore) ListLedger(ctx context.Context, incidentID string, limit int) ([]core.LedgerEntry, error) {
	if limit <= 0 {
		limit = 200
	}
	var (
		rows pgx.Rows
		err  error
	)
	if incidentID == "" {
		rows, err = s.pool.Query(ctx, `SELECT seq, timestamp, incident_id, actor, kind, payload_json, prev_hash, hash FROM ledger ORDER BY seq DESC LIMIT $1`, limit)
	} else {
		rows, err = s.pool.Query(ctx, `SELECT seq, timestamp, incident_id, actor, kind, payload_json, prev_hash, hash FROM ledger WHERE incident_id = $1 ORDER BY seq ASC LIMIT $2`, incidentID, limit)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanPgLedgerRows(rows)
}

func (s *PostgresStore) AllLedgerEntries(ctx context.Context) ([]core.LedgerEntry, error) {
	rows, err := s.pool.Query(ctx, `SELECT seq, timestamp, incident_id, actor, kind, payload_json, prev_hash, hash FROM ledger ORDER BY seq ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanPgLedgerRows(rows)
}

func scanPgLedgerRows(rows pgx.Rows) ([]core.LedgerEntry, error) {
	var out []core.LedgerEntry
	for rows.Next() {
		var e core.LedgerEntry
		if err := rows.Scan(&e.Seq, &e.Timestamp, &e.IncidentID, &e.Actor, &e.Kind, &e.PayloadJSON, &e.PrevHash, &e.Hash); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}
