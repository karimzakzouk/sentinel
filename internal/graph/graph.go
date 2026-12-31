package graph

import (
	"context"
	"sync"
	"time"

	"github.com/karimzakzouk/sentinel/internal/store"
	"github.com/karimzakzouk/sentinel/pkg/core"
)

// SignalHandler receives normalized signals emitted by any SourcePlugin.
type SignalHandler func(ctx context.Context, s core.Signal)

// ChangeHandler receives normalized changes recorded by any SourcePlugin.
type ChangeHandler func(ctx context.Context, c core.Change)

// Graph is the generic EntityGraph + ChangeJournal implementing plugin.EventSink.
type Graph struct {
	mu             sync.RWMutex
	entities       map[core.EntityID]core.Entity
	outEdges       map[core.EntityID][]core.Relation
	inEdges        map[core.EntityID][]core.Relation
	store          store.StateStore
	signalHandlers []SignalHandler
	changeHandlers []ChangeHandler
}

func New(st store.StateStore) *Graph {
	return &Graph{
		entities: make(map[core.EntityID]core.Entity),
		outEdges: make(map[core.EntityID][]core.Relation),
		inEdges:  make(map[core.EntityID][]core.Relation),
		store:    st,
	}
}

func (g *Graph) OnSignal(h SignalHandler) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.signalHandlers = append(g.signalHandlers, h)
}

func (g *Graph) OnChange(h ChangeHandler) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.changeHandlers = append(g.changeHandlers, h)
}

func (g *Graph) UpsertEntity(_ context.Context, e core.Entity) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.entities[e.ID] = e
	return nil
}

func (g *Graph) DeleteEntity(_ context.Context, id core.EntityID) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	delete(g.entities, id)
	delete(g.outEdges, id)
	delete(g.inEdges, id)
	return nil
}

func (g *Graph) UpsertRelation(_ context.Context, r core.Relation) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, existing := range g.outEdges[r.From] {
		if existing == r {
			return nil
		}
	}
	g.outEdges[r.From] = append(g.outEdges[r.From], r)
	g.inEdges[r.To] = append(g.inEdges[r.To], r)
	return nil
}

func (g *Graph) RecordChange(ctx context.Context, c core.Change) error {
	if g.store != nil {
		if err := g.store.RecordChange(ctx, c); err != nil {
			return err
		}
	}
	g.mu.RLock()
	handlers := append([]ChangeHandler(nil), g.changeHandlers...)
	g.mu.RUnlock()
	for _, h := range handlers {
		h(ctx, c)
	}
	return nil
}

func (g *Graph) EmitSignal(ctx context.Context, s core.Signal) error {
	g.mu.RLock()
	handlers := append([]SignalHandler(nil), g.signalHandlers...)
	g.mu.RUnlock()
	for _, h := range handlers {
		h(ctx, s)
	}
	return nil
}

func (g *Graph) GetEntity(id core.EntityID) (core.Entity, bool) {
	g.mu.RLock()
	defer g.mu.RUnlock()
	e, ok := g.entities[id]
	return e, ok
}

func (g *Graph) ListEntities() []core.Entity {
	g.mu.RLock()
	defer g.mu.RUnlock()
	out := make([]core.Entity, 0, len(g.entities))
	for _, e := range g.entities {
		out = append(out, e)
	}
	return out
}

// Neighbors returns all entities reachable within maxDepth hops (both incoming and outgoing).
func (g *Graph) Neighbors(start core.EntityID, maxDepth int) []core.Entity {
	g.mu.RLock()
	defer g.mu.RUnlock()
	type item struct {
		id    core.EntityID
		depth int
	}
	visited := map[core.EntityID]bool{start: true}
	queue := []item{{id: start, depth: 0}}
	var out []core.Entity
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		if cur.depth >= maxDepth {
			continue
		}
		for _, r := range g.outEdges[cur.id] {
			if !visited[r.To] {
				visited[r.To] = true
				if e, ok := g.entities[r.To]; ok {
					out = append(out, e)
				}
				queue = append(queue, item{id: r.To, depth: cur.depth + 1})
			}
		}
		for _, r := range g.inEdges[cur.id] {
			if !visited[r.From] {
				visited[r.From] = true
				if e, ok := g.entities[r.From]; ok {
					out = append(out, e)
				}
				queue = append(queue, item{id: r.From, depth: cur.depth + 1})
			}
		}
	}
	return out
}

// RecentChangesForNeighborhood returns changes on entityID and all entities within hops.
func (g *Graph) RecentChangesForNeighborhood(ctx context.Context, entityID core.EntityID, hops int, since time.Time, limit int) ([]core.Change, error) {
	if g.store == nil {
		return nil, nil
	}
	ids := map[core.EntityID]bool{entityID: true}
	for _, n := range g.Neighbors(entityID, hops) {
		ids[n.ID] = true
	}
	all, err := g.store.ListChanges(ctx, "", since, limit*4)
	if err != nil {
		return nil, err
	}
	var filtered []core.Change
	for _, c := range all {
		if ids[c.EntityID] {
			filtered = append(filtered, c)
			if limit > 0 && len(filtered) >= limit {
				break
			}
		}
	}
	return filtered, nil
}

// RootOwner walks incoming "owns" relations upward to find the top-level workload entity
// (e.g. pod -> replicaset -> deployment). Returns id itself if it has no owner.
func (g *Graph) RootOwner(id core.EntityID) core.EntityID {
	g.mu.RLock()
	defer g.mu.RUnlock()
	cur := id
	visited := map[core.EntityID]bool{cur: true}
	for {
		var parent core.EntityID
		for _, r := range g.inEdges[cur] {
			if r.Kind == "owns" && !visited[r.From] {
				parent = r.From
				break
			}
		}
		if parent == "" {
			return cur
		}
		visited[parent] = true
		cur = parent
	}
}
