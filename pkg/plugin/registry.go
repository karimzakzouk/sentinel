package plugin

import (
	"context"
	"fmt"
	"sort"
	"sync"

	"github.com/karimzakzouk/sentinel/pkg/core"
)

// Registry holds all active plugins indexed by name and capability.
type Registry struct {
	mu          sync.RWMutex
	plugins     map[string]Plugin
	sources     map[string]SourcePlugin
	actions     map[string]ActionPlugin
	actionSpecs map[string]core.ActionSpec
	checks      map[core.CheckKind][]CheckPlugin
	sandboxes   map[string]SandboxPlugin
}

func NewRegistry() *Registry {
	return &Registry{
		plugins:     make(map[string]Plugin),
		sources:     make(map[string]SourcePlugin),
		actions:     make(map[string]ActionPlugin),
		actionSpecs: make(map[string]core.ActionSpec),
		checks:      make(map[core.CheckKind][]CheckPlugin),
		sandboxes:   make(map[string]SandboxPlugin),
	}
}

// Register adds a plugin and indexes every capability interface it implements.
func (r *Registry) Register(p Plugin) error {
	if p == nil {
		return fmt.Errorf("cannot register nil plugin")
	}
	info := p.Info()
	if info.Name == "" {
		return fmt.Errorf("plugin name must not be empty")
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	if _, exists := r.plugins[info.Name]; exists {
		return fmt.Errorf("plugin %q already registered", info.Name)
	}
	r.plugins[info.Name] = p

	if sp, ok := p.(SourcePlugin); ok {
		r.sources[info.Name] = sp
	}
	if ap, ok := p.(ActionPlugin); ok {
		for _, spec := range ap.Actions() {
			if spec.ID == "" {
				return fmt.Errorf("plugin %q declared action with empty ID", info.Name)
			}
			if existing, dup := r.actionSpecs[spec.ID]; dup {
				return fmt.Errorf("action %q already registered by plugin %q", spec.ID, existing.Plugin)
			}
			if spec.Plugin == "" {
				spec.Plugin = info.Name
			}
			r.actions[spec.ID] = ap
			r.actionSpecs[spec.ID] = spec
		}
	}
	if cp, ok := p.(CheckPlugin); ok {
		for _, kind := range cp.CheckKinds() {
			r.checks[kind] = append(r.checks[kind], cp)
		}
	}
	if sb, ok := p.(SandboxPlugin); ok {
		r.sandboxes[info.Name] = sb
	}
	return nil
}

func (r *Registry) Sources() []SourcePlugin {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]SourcePlugin, 0, len(r.sources))
	for _, s := range r.sources {
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Info().Name < out[j].Info().Name })
	return out
}

func (r *Registry) ActionFor(actionID string) (ActionPlugin, core.ActionSpec, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	ap, ok := r.actions[actionID]
	if !ok {
		return nil, core.ActionSpec{}, false
	}
	return ap, r.actionSpecs[actionID], true
}

func (r *Registry) ListActions() []core.ActionSpec {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]core.ActionSpec, 0, len(r.actionSpecs))
	for _, spec := range r.actionSpecs {
		out = append(out, spec)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

func (r *Registry) ChecksFor(kind core.CheckKind) []CheckPlugin {
	r.mu.RLock()
	defer r.mu.RUnlock()
	list := r.checks[kind]
	out := make([]CheckPlugin, len(list))
	copy(out, list)
	return out
}

func (r *Registry) Sandbox(name string) (SandboxPlugin, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	sb, ok := r.sandboxes[name]
	return sb, ok
}

func (r *Registry) HealthAll(ctx context.Context) map[string]error {
	r.mu.RLock()
	snapshot := make(map[string]Plugin, len(r.plugins))
	for k, v := range r.plugins {
		snapshot[k] = v
	}
	r.mu.RUnlock()

	results := make(map[string]error, len(snapshot))
	for name, p := range snapshot {
		results[name] = p.Health(ctx)
	}
	return results
}

func (r *Registry) CloseAll() error {
	r.mu.RLock()
	snapshot := make([]Plugin, 0, len(r.plugins))
	for _, p := range r.plugins {
		snapshot = append(snapshot, p)
	}
	r.mu.RUnlock()

	var firstErr error
	for _, p := range snapshot {
		if err := p.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}
