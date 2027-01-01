package store

import (
	"context"
	"time"
)

// LLMSpendStore persists LLM token/cost spend for the global rolling daily cap.
type LLMSpendStore interface {
	RecordLLMSpend(ctx context.Context, at time.Time, tokens int, usd float64) error
	LLMSpendSince(ctx context.Context, since time.Time) (tokens int, usd float64, err error)
}

func (s *SQLiteStore) RecordLLMSpend(ctx context.Context, at time.Time, tokens int, usd float64) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO llm_spend (spent_at, tokens, usd) VALUES (?, ?, ?)`,
		at.UTC().Format("2006-01-02T15:04:05.000000000Z07:00"), tokens, usd)
	return err
}

func (s *SQLiteStore) LLMSpendSince(ctx context.Context, since time.Time) (int, float64, error) {
	var tokens int
	var usd float64
	err := s.db.QueryRowContext(ctx, `SELECT COALESCE(SUM(tokens), 0), COALESCE(SUM(usd), 0) FROM llm_spend WHERE spent_at >= ?`,
		since.UTC().Format("2006-01-02T15:04:05.000000000Z07:00")).Scan(&tokens, &usd)
	return tokens, usd, err
}

func (s *PostgresStore) RecordLLMSpend(ctx context.Context, at time.Time, tokens int, usd float64) error {
	_, err := s.pool.Exec(ctx, `INSERT INTO llm_spend (spent_at, tokens, usd) VALUES ($1, $2, $3)`, at.UTC(), tokens, usd)
	return err
}

func (s *PostgresStore) LLMSpendSince(ctx context.Context, since time.Time) (int, float64, error) {
	var tokens int64
	var usd float64
	err := s.pool.QueryRow(ctx, `SELECT COALESCE(SUM(tokens), 0), COALESCE(SUM(usd), 0) FROM llm_spend WHERE spent_at >= $1`, since.UTC()).Scan(&tokens, &usd)
	return int(tokens), usd, err
}
