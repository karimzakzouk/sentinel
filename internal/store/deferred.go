package store

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/karimzakzouk/sentinel/pkg/core"
)

// Deployment is the source-relevant state of a deployed entity.
type Deployment struct {
	Images   string `json:"images"`
	Revision string `json:"revision"`
}

// DeferredFix is a durable fix job waiting for LLM quota to return.
type DeferredFix struct {
	IncidentID      string
	Incident        core.Incident
	Entity          core.Entity
	RepoURL         string
	CommitSHA       string
	BaseBranch      string
	BuggyImage      string
	ErrorLogs       string
	StartedAt       time.Time
	FirstDeferredAt time.Time
	NextRetryAt     time.Time
	ExpiresAt       time.Time
	Retries         int
	Notified        bool
	UsedTokens      int
	UsedUSD         float64
	PreviousImages  string
	Baselines       map[core.EntityID]Deployment
}

// DeferredFixStore persists deferred fixes across process restarts.
type DeferredFixStore interface {
	SaveDeferredFix(ctx context.Context, d DeferredFix) error
	ListDeferredFixes(ctx context.Context) ([]DeferredFix, error)
	DeleteDeferredFix(ctx context.Context, incidentID string) error
}

func marshalDeferred(d DeferredFix) (string, error) {
	if d.IncidentID == "" {
		return "", fmt.Errorf("deferred fix requires an incident id")
	}
	b, err := json.Marshal(d)
	return string(b), err
}

func scanDeferred(next func() bool, scan func(...any) error, errs func() error) ([]DeferredFix, error) {
	var out []DeferredFix
	for next() {
		var p string
		if err := scan(&p); err != nil {
			return nil, err
		}
		var d DeferredFix
		if err := json.Unmarshal([]byte(p), &d); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, errs()
}

func (s *SQLiteStore) SaveDeferredFix(ctx context.Context, d DeferredFix) error {
	p, err := marshalDeferred(d)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, "INSERT INTO deferred_fixes (incident_id, payload_json) VALUES (?, ?) ON CONFLICT(incident_id) DO UPDATE SET payload_json=excluded.payload_json", d.IncidentID, p)
	return err
}

func (s *SQLiteStore) ListDeferredFixes(ctx context.Context) ([]DeferredFix, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT payload_json FROM deferred_fixes ORDER BY incident_id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanDeferred(rows.Next, rows.Scan, rows.Err)
}

func (s *SQLiteStore) DeleteDeferredFix(ctx context.Context, incidentID string) error {
	_, err := s.db.ExecContext(ctx, "DELETE FROM deferred_fixes WHERE incident_id=?", incidentID)
	return err
}

func (s *PostgresStore) SaveDeferredFix(ctx context.Context, d DeferredFix) error {
	p, err := marshalDeferred(d)
	if err != nil {
		return err
	}
	_, err = s.pool.Exec(ctx, "INSERT INTO deferred_fixes (incident_id, payload_json) VALUES ($1, $2) ON CONFLICT(incident_id) DO UPDATE SET payload_json=EXCLUDED.payload_json", d.IncidentID, p)
	return err
}

func (s *PostgresStore) ListDeferredFixes(ctx context.Context) ([]DeferredFix, error) {
	rows, err := s.pool.Query(ctx, "SELECT payload_json FROM deferred_fixes ORDER BY incident_id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanDeferred(rows.Next, rows.Scan, rows.Err)
}

func (s *PostgresStore) DeleteDeferredFix(ctx context.Context, incidentID string) error {
	_, err := s.pool.Exec(ctx, "DELETE FROM deferred_fixes WHERE incident_id=$1", incidentID)
	return err
}
