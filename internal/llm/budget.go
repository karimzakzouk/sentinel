package llm

import (
	"context"
	"fmt"
	"sync"
	"time"
)

// Budget policy
//
// Sentinel enforces two independent LLM spend limits:
//
//  1. Per-incident budget (llm.max_tokens_per_run, llm.max_budget_usd). FixPipeline.Run
//     creates a fresh BudgetTracker for every incident and attaches it to the context of
//     that incident's LLM calls. One incident exhausting its budget never affects another,
//     and a long-running process never "runs out" globally because of earlier incidents.
//  2. Optional global rolling daily cap (llm.daily_max_tokens, llm.daily_max_usd; 0 = disabled).
//     Every successful LLM response (investigation and fix) is persisted to the store, and the
//     cap is evaluated over the trailing 24 hours, so it survives process restarts.
//
// Both limits return errors wrapping ErrBudgetExceeded, which FixPipeline treats as terminal
// for that incident: it records FixStatus, writes a ledger entry, and notifies.

type budgetCtxKey struct{}

// WithBudget attaches a per-incident budget tracker to ctx.
func WithBudget(ctx context.Context, b *BudgetTracker) context.Context {
	if b == nil {
		return ctx
	}
	return context.WithValue(ctx, budgetCtxKey{}, b)
}

// BudgetFromContext returns the per-incident tracker attached to ctx, or nil.
func BudgetFromContext(ctx context.Context) *BudgetTracker {
	b, _ := ctx.Value(budgetCtxKey{}).(*BudgetTracker)
	return b
}

// SpendStore persists LLM spend so the rolling daily cap survives restarts.
type SpendStore interface {
	RecordLLMSpend(ctx context.Context, at time.Time, tokens int, usd float64) error
	LLMSpendSince(ctx context.Context, since time.Time) (tokens int, usd float64, err error)
}

// DailyCap enforces an optional global rolling 24h cap backed by a SpendStore.
type DailyCap struct {
	mu        sync.Mutex
	store     SpendStore
	maxTokens int
	maxUSD    float64
	window    time.Duration
	nowFn     func() time.Time
}

func NewDailyCap(st SpendStore, maxTokens int, maxUSD float64) *DailyCap {
	return &DailyCap{store: st, maxTokens: maxTokens, maxUSD: maxUSD, window: 24 * time.Hour, nowFn: time.Now}
}

func (d *DailyCap) Enabled() bool {
	return d != nil && d.store != nil && (d.maxTokens > 0 || d.maxUSD > 0)
}

// Check fails closed: a store read error blocks the call rather than silently allowing spend.
func (d *DailyCap) Check(ctx context.Context) error {
	if !d.Enabled() {
		return nil
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	tokens, usd, err := d.store.LLMSpendSince(ctx, d.nowFn().UTC().Add(-d.window))
	if err != nil {
		return fmt.Errorf("%w: daily spend lookup failed: %w", ErrBudgetExceeded, err)
	}
	if d.maxTokens > 0 && tokens >= d.maxTokens {
		return fmt.Errorf("%w: global rolling daily cap tokens (%d/%d)", ErrBudgetExceeded, tokens, d.maxTokens)
	}
	if d.maxUSD > 0 && usd >= d.maxUSD {
		return fmt.Errorf("%w: global rolling daily cap cost ($%.4f/$%.4f)", ErrBudgetExceeded, usd, d.maxUSD)
	}
	return nil
}

func (d *DailyCap) Record(ctx context.Context, u Usage) error {
	if d == nil || d.store == nil {
		return nil
	}
	tokens := u.PromptTokens + u.CompletionTokens
	if tokens == 0 && u.EstimatedUSD == 0 {
		return nil
	}
	return d.store.RecordLLMSpend(context.WithoutCancel(ctx), d.nowFn().UTC(), tokens, u.EstimatedUSD)
}

// Limits returns the configured per-tracker caps.
func (b *BudgetTracker) Limits() (maxTokens int, maxUSD float64) {
	if b == nil {
		return 0, 0
	}
	return b.maxTokens, b.maxUSD
}
