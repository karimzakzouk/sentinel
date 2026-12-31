package core_test

import (
	"testing"
	"time"

	"github.com/karimzakzouk/sentinel/pkg/core"
)

func TestLedgerEntryComputeHashDeterministicAndSensitive(t *testing.T) {
	ts := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)
	base := core.LedgerEntry{
		Seq:         1,
		Timestamp:   ts,
		IncidentID:  "inc-1",
		Actor:       "policy",
		Kind:        "verdict",
		PayloadJSON: `{"decision":"allow"}`,
		PrevHash:    "GENESIS",
	}
	h1 := base.ComputeHash()
	h2 := base.ComputeHash()
	if h1 == "" || h1 != h2 {
		t.Fatalf("hash not deterministic: %q vs %q", h1, h2)
	}
	tampered := base
	tampered.PayloadJSON = `{"decision":"deny"}`
	if tampered.ComputeHash() == h1 {
		t.Fatal("hash did not change on payload tamper")
	}
}

func TestMustJSON(t *testing.T) {
	if got := core.MustJSON(nil); got != "{}" {
		t.Fatalf("nil MustJSON = %q", got)
	}
	if got := core.MustJSON(map[string]int{"a": 1}); got != `{"a":1}` {
		t.Fatalf("map MustJSON = %q", got)
	}
	if got := core.MustJSON(make(chan int)); got != "{}" {
		t.Fatalf("unmarshalable MustJSON = %q", got)
	}
}
