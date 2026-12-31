package plugin

import (
	"context"

	"github.com/karimzakzouk/sentinel/pkg/core"
)

// PluginInfo describes a registered plugin.
type PluginInfo struct {
	Name         string   `json:"name"`
	Version      string   `json:"version"`
	Capabilities []string `json:"capabilities"`
}

// Plugin is the base interface implemented by all Sentinel plugins.
type Plugin interface {
	Info() PluginInfo
	Health(ctx context.Context) error
	Close() error
}

// EventSink receives normalized events from SourcePlugins into the generic core.
type EventSink interface {
	UpsertEntity(ctx context.Context, e core.Entity) error
	DeleteEntity(ctx context.Context, id core.EntityID) error
	UpsertRelation(ctx context.Context, r core.Relation) error
	RecordChange(ctx context.Context, c core.Change) error
	EmitSignal(ctx context.Context, s core.Signal) error
}

// SourcePlugin streams entities, relations, changes, and signals into Sentinel.
type SourcePlugin interface {
	Plugin
	Start(ctx context.Context, sink EventSink) error
}

// ActionPlugin exposes typed, reversible actions with Preview/Execute/Verify/Undo.
type ActionPlugin interface {
	Plugin
	Actions() []core.ActionSpec
	Preview(ctx context.Context, req core.ActionRequest) (core.ActionPreview, error)
	Execute(ctx context.Context, req core.ActionRequest) (core.ActionResult, error)
	Verify(ctx context.Context, req core.ActionRequest, res core.ActionResult) (core.CheckResult, error)
	Undo(ctx context.Context, req core.ActionRequest, res core.ActionResult) (core.ActionResult, error)
}

// CheckPlugin runs health verification checks.
type CheckPlugin interface {
	Plugin
	CheckKinds() []core.CheckKind
	RunCheck(ctx context.Context, entity core.Entity, params map[string]any) (core.CheckResult, error)
}

// SandboxPlugin runs isolated commands/tests/builds for the Fix Agent and Judge.
type SandboxPlugin interface {
	Plugin
	Run(ctx context.Context, req core.SandboxRunRequest) (core.SandboxRunResult, error)
}
