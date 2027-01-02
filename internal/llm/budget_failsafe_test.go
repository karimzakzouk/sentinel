package llm

import (
	"context"
	"errors"
	"testing"
	"time"
)

type timeoutSpendStore struct {
	failLookup bool
}

func (t *timeoutSpendStore) RecordLLMSpend(_ context.Context, _ time.Time, _ int, _ float64) error {
	return nil
}
func (t *timeoutSpendStore) LLMSpendSince(_ context.Context, _ time.Time) (int, float64, error) {
	if t.failLookup {
		return 0, 0, context.DeadlineExceeded
	}
	return 0, 0, nil
}

func TestDailyCap_FailsSafeOnStoreTimeoutAndEnforcesLocally(t *testing.T) {
	st := &timeoutSpendStore{failLookup: true}
	cap := NewDailyCap(st, 100, 1.0)
	if err := cap.Check(context.Background()); err != nil {
		t.Fatalf("expected fail-safe allow under cap on store timeout, got %v", err)
	}
	_ = cap.Record(context.Background(), Usage{PromptTokens: 60, CompletionTokens: 50, EstimatedUSD: 0.01})
	if err := cap.Check(context.Background()); !errors.Is(err, ErrBudgetExceeded) {
		t.Fatalf("expected local cap enforcement ErrBudgetExceeded, got %v", err)
	}
}
