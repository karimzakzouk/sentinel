package llm

import (
	"context"
	"fmt"
	"log"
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
type localSpendEntry struct {
	at     time.Time
	tokens int
	usd    float64
}

type DailyCap struct {
	mu          sync.Mutex
	store       SpendStore
	maxTokens   int
	maxUSD      float64
	window      time.Duration
	nowFn       func() time.Time
	local       []localSpendEntry
	lastSyncAt  time.Time
	syncedToks  int
	syncedUSD   float64
	hasStoreVal bool
}

func NewDailyCap(st SpendStore, maxTokens int, maxUSD float64) *DailyCap {
	return &DailyCap{store: st, maxTokens: maxTokens, maxUSD: maxUSD, window: 24 * time.Hour, nowFn: time.Now}
}

func (d *DailyCap) Enabled() bool {
	return d != nil && d.store != nil && (d.maxTokens > 0 || d.maxUSD > 0)
}

// Check enforces the rolling daily cap. It queries the store with a short independent
// timeout so a slow/contended DB or near-expired caller context never skips a fix; on
// store lookup failure it falls back to the local rolling in-memory ledger.
func (d *DailyCap) Check(ctx context.Context) error {
	if !d.Enabled() {
		return nil
	}
	now := d.nowFn().UTC()
	cutoff := now.Add(-d.window)

	// Query store outside the mutex with a bounded independent timeout.
	qCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	storeTokens, storeUSD, err := d.store.LLMSpendSince(qCtx, cutoff)
	cancel()

	d.mu.Lock()
	defer d.mu.Unlock()

	// Prune expired local entries.
	kept := d.local[:0]
	var localTokens int
	var localUSD float64
	for _, e := range d.local {
		if !e.at.Before(cutoff) {
			kept = append(kept, e)
			localTokens += e.tokens
			localUSD += e.usd
		}
	}
	d.local = kept

	var tokens int
	var usd float64
	if err == nil {
		d.syncedToks = storeTokens
		d.syncedUSD = storeUSD
		d.lastSyncAt = now
		d.hasStoreVal = true
		tokens = storeTokens
		usd = storeUSD
		if localTokens > tokens {
			tokens = localTokens
		}
		if localUSD > usd {
			usd = localUSD
		}
	} else {
		log.Printf("llm budget: daily spend store lookup failed (%v); enforcing cap locally (local_tokens=%d local_usd=$%.4f)", err, localTokens, localUSD)
		tokens = localTokens
		usd = localUSD
		if d.hasStoreVal && d.syncedToks > tokens {
			tokens = d.syncedToks
		}
		if d.hasStoreVal && d.syncedUSD > usd {
			usd = d.syncedUSD
		}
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
	now := d.nowFn().UTC()
	d.mu.Lock()
	d.local = append(d.local, localSpendEntry{at: now, tokens: tokens, usd: u.EstimatedUSD})
	d.mu.Unlock()

	rCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	return d.store.RecordLLMSpend(rCtx, now, tokens, u.EstimatedUSD)
}

// Limits returns the configured per-tracker caps.
func (b *BudgetTracker) Limits() (maxTokens int, maxUSD float64) {
	if b == nil {
		return 0, 0
	}
	return b.maxTokens, b.maxUSD
}
