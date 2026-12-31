package ledger

import (
	"context"
	"fmt"
	"time"

	"github.com/karimzakzouk/sentinel/internal/redact"
	"github.com/karimzakzouk/sentinel/internal/store"
	"github.com/karimzakzouk/sentinel/pkg/core"
)

// Ledger wraps a LedgerStore with automatic secret redaction and chain verification.
type Ledger struct {
	store store.LedgerStore
	now   func() time.Time
}

func New(s store.LedgerStore) *Ledger {
	return &Ledger{store: s, now: func() time.Time { return time.Now().UTC() }}
}

// Record redacts payload JSON and appends a hash-chained entry.
func (l *Ledger) Record(ctx context.Context, incidentID, actor, kind string, payload any) (core.LedgerEntry, error) {
	raw := redact.Text(core.MustJSON(payload))
	return l.store.AppendLedger(ctx, incidentID, actor, kind, raw, l.now())
}

// VerifyChain validates sequence continuity, prev_hash links, and SHA-256 hashes across all entries.
func (l *Ledger) VerifyChain(ctx context.Context) (int, error) {
	entries, err := l.store.AllLedgerEntries(ctx)
	if err != nil {
		return 0, err
	}
	prevHash := "GENESIS"
	for i, e := range entries {
		wantSeq := int64(i + 1)
		if e.Seq != wantSeq {
			return i, fmt.Errorf("ledger seq gap at index %d: got %d, want %d", i, e.Seq, wantSeq)
		}
		if e.PrevHash != prevHash {
			return i, fmt.Errorf("ledger broken prev_hash at seq %d: got %s, want %s", e.Seq, e.PrevHash, prevHash)
		}
		wantHash := e.ComputeHash()
		if e.Hash != wantHash {
			return i, fmt.Errorf("ledger tampered hash at seq %d: got %s, want %s", e.Seq, e.Hash, wantHash)
		}
		prevHash = e.Hash
	}
	return len(entries), nil
}
