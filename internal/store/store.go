package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/karimzakzouk/sentinel/internal/config"
	"github.com/karimzakzouk/sentinel/pkg/core"
)

var ErrNotFound = errors.New("not found")

// LongHorizonWatch tracks a persisted post-mitigation verification job (1-7 days).
type LongHorizonWatch struct {
	ID         string        `json:"id"`
	IncidentID string        `json:"incident_id"`
	EntityID   core.EntityID `json:"entity_id"`
	ActionID   string        `json:"action_id"`
	StartedAt  time.Time     `json:"started_at"`
	ExpiresAt  time.Time     `json:"expires_at"`
	LastCheck  time.Time     `json:"last_check"`
	Status     string        `json:"status"` // "active", "passed", "regressed", "overridden"
	Notes      string        `json:"notes,omitempty"`
}

// BaselineBucket stores a compact seasonal statistical summary per entity/signal/hour.
type BaselineBucket struct {
	EntityID  core.EntityID `json:"entity_id"`
	SignalKey string        `json:"signal_key"`
	HourOfDay int           `json:"hour_of_day"` // 0..23
	Alpha     float64       `json:"alpha"`       // Gamma shape (prior + sum of counts)
	Beta      float64       `json:"beta"`        // Gamma rate (prior + observations)
	Count     int64         `json:"count"`
	FirstSeen time.Time     `json:"first_seen"`
	UpdatedAt time.Time     `json:"updated_at"`
}

// StateStore persists operational state behind a swappable interface (SQLite default, Postgres/RDS).
type StateStore interface {
	SaveIncident(ctx context.Context, inc core.Incident) error
	GetIncident(ctx context.Context, id string) (core.Incident, error)
	ListIncidents(ctx context.Context, limit int) ([]core.Incident, error)

	RecordChange(ctx context.Context, c core.Change) error
	ListChanges(ctx context.Context, entityID core.EntityID, since time.Time, limit int) ([]core.Change, error)

	SaveActionResult(ctx context.Context, req core.ActionRequest, res core.ActionResult) error
	GetActionResult(ctx context.Context, idempotencyKey string) (core.ActionResult, error)
	CountRecentActions(ctx context.Context, scope string, since time.Time) (int, error)

	UpsertBaseline(ctx context.Context, b BaselineBucket) error
	GetBaseline(ctx context.Context, entityID core.EntityID, signalKey string, hourOfDay int) (BaselineBucket, error)

	SaveWatch(ctx context.Context, w LongHorizonWatch) error
	ListActiveWatches(ctx context.Context) ([]LongHorizonWatch, error)

	Close() error
}

// LedgerStore persists the append-only, hash-chained audit ledger.
type LedgerStore interface {
	AppendLedger(ctx context.Context, incidentID, actor, kind, payloadJSON string, ts time.Time) (core.LedgerEntry, error)
	ListLedger(ctx context.Context, incidentID string, limit int) ([]core.LedgerEntry, error)
	AllLedgerEntries(ctx context.Context) ([]core.LedgerEntry, error)
}

// Store combines StateStore and LedgerStore.
type Store interface {
	StateStore
	LedgerStore
}

// Open constructs the configured storage driver (sqlite or postgres).
func Open(ctx context.Context, cfg config.StorageConfig) (Store, error) {
	switch cfg.Driver {
	case "", "sqlite":
		return OpenSQLite(cfg.DSN)
	case "postgres":
		return OpenPostgres(ctx, cfg.DSN)
	default:
		return nil, fmt.Errorf("unknown storage driver %q", cfg.Driver)
	}
}
