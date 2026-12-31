package graph_test

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/karimzakzouk/sentinel/internal/graph"
	"github.com/karimzakzouk/sentinel/internal/store"
	"github.com/karimzakzouk/sentinel/pkg/core"
)

func TestGraphTraversalChangesAndConcurrency(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	g := graph.New(st)
	var sigCount, chgCount int
	var mu sync.Mutex
	g.OnSignal(func(context.Context, core.Signal) { mu.Lock(); sigCount++; mu.Unlock() })
	g.OnChange(func(context.Context, core.Change) { mu.Lock(); chgCount++; mu.Unlock() })

	eDep := core.Entity{ID: "k8s://prod/deployment/app", Kind: "deployment", Name: "app", Scope: "prod"}
	eRS := core.Entity{ID: "k8s://prod/replicaset/app-1", Kind: "replicaset", Name: "app-1", Scope: "prod"}
	ePod := core.Entity{ID: "k8s://prod/pod/app-1-xyz", Kind: "pod", Name: "app-1-xyz", Scope: "prod"}
	_ = g.UpsertEntity(ctx, eDep)
	_ = g.UpsertEntity(ctx, eRS)
	_ = g.UpsertEntity(ctx, ePod)
	_ = g.UpsertRelation(ctx, core.Relation{From: eDep.ID, To: eRS.ID, Kind: "owns"})
	_ = g.UpsertRelation(ctx, core.Relation{From: eDep.ID, To: eRS.ID, Kind: "owns"}) // dedup
	_ = g.UpsertRelation(ctx, core.Relation{From: eRS.ID, To: ePod.ID, Kind: "owns"})

	if n1 := g.Neighbors(eDep.ID, 1); len(n1) != 1 || n1[0].ID != eRS.ID {
		t.Fatalf("depth 1 neighbors = %+v", n1)
	}
	if n2 := g.Neighbors(ePod.ID, 2); len(n2) != 2 {
		t.Fatalf("reverse depth 2 neighbors = %+v", n2)
	}

	now := time.Now().UTC()
	_ = g.RecordChange(ctx, core.Change{ID: "c1", EntityID: eDep.ID, Kind: "rollout", OccurredAt: now})
	_ = g.EmitSignal(ctx, core.Signal{ID: "s1", EntityID: ePod.ID, Kind: core.SignalHardFailure, Name: "CrashLoopBackOff"})

	chgs, err := g.RecentChangesForNeighborhood(ctx, ePod.ID, 2, now.Add(-time.Hour), 10)
	if err != nil || len(chgs) != 1 || chgs[0].ID != "c1" {
		t.Fatalf("neighborhood changes = %+v err=%v", chgs, err)
	}
	if sigCount != 1 || chgCount != 1 {
		t.Fatalf("handlers sig=%d chg=%d", sigCount, chgCount)
	}

	_ = g.DeleteEntity(ctx, ePod.ID)
	if _, ok := g.GetEntity(ePod.ID); ok {
		t.Fatal("expected deleted entity to be gone")
	}
}
