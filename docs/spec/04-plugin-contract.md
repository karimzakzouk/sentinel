# Sentinel v3 — Open Plugin Contract (`pkg/plugin`)

Everything environment-specific is a plugin speaking one open contract. Plugins can be integrated in four ways, all normalizing to the same in-process registry:

1. **Built-in Go Plugins** (compiled into the single binary, zero overhead: Kubernetes, Logs/Drain, Prober, GitOps YAML engine, In-Cluster Sandbox).
2. **Out-of-Process gRPC Plugins** (language-agnostic binaries speaking `proto/sentinel/plugin/v1/plugin.proto`, similar to Terraform providers / Argo Rollouts plugins).
3. **Declarative YAML Adapters (`IntegrationAdapter`)** (zero-code adapters for GitOps/delivery controllers like Argo CD, Flux, Helm, or custom CRDs—defining ownership matchers and JSON-patch pause/rollback/resume operations).
4. **MCP Servers** (Model Context Protocol servers exposing read/investigation tools to the Investigation & Fix agents under admin allowlist policy).

## 1. Go Interfaces (`pkg/plugin`)

```go
type PluginInfo struct {
    Name         string   `json:"name"`
    Version      string   `json:"version"`
    Capabilities []string `json:"capabilities"` // "source", "action", "check", "sandbox", "tool"
}

type Plugin interface {
    Info() PluginInfo
    Health(ctx context.Context) error
    Close() error
}

// SourcePlugin streams entities, relations, signals, and changes into the generic core.
type SourcePlugin interface {
    Plugin
    Start(ctx context.Context, sink EventSink) error
}

type EventSink interface {
    UpsertEntity(ctx context.Context, e core.Entity) error
    DeleteEntity(ctx context.Context, id core.EntityID) error
    UpsertRelation(ctx context.Context, r core.Relation) error
    RecordChange(ctx context.Context, c core.Change) error
    EmitSignal(ctx context.Context, s core.Signal) error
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

// CheckPlugin proves health (readiness, traffic, synthetic probes, metric regression).
type CheckPlugin interface {
    Plugin
    CheckKinds() []core.CheckKind
    RunCheck(ctx context.Context, entity core.Entity, params map[string]any) (core.CheckResult, error)
}

// SandboxPlugin runs isolated commands/tests/builds with egress sealed by default.
type SandboxPlugin interface {
    Plugin
    Run(ctx context.Context, req core.SandboxRunRequest) (core.SandboxRunResult, error)
}
```

## 2. Out-of-Process gRPC Contract

Defined in `proto/sentinel/plugin/v1/plugin.proto`. Every method mirrors the Go interfaces above:
- `PluginService.Info`, `Health`
- `SourceService.StreamEvents` (server-streaming `PluginEvent` oneof `EntityUpsert | EntityDelete | RelationUpsert | ChangeRecord | SignalEmit`)
- `ActionService.ListActions`, `Preview`, `Execute`, `Verify`, `Undo`
- `CheckService.RunCheck`
- `SandboxService.Run`

## 3. Declarative YAML `IntegrationAdapter` (Zero `if argocd / elif flux`)

Instead of hardcoding delivery tools in Go, Sentinel ships a generic `DeliveryAdapterEngine` that loads YAML adapter specs (built-in defaults + user CRDs/files). Example for Argo CD:

```yaml
apiVersion: sentinel.io/v1alpha1
kind: IntegrationAdapter
metadata:
  name: argocd
spec:
  priority: 100
  match:
    anyAnnotations:
      - key: argocd.argoproj.io/tracking-id
    anyLabels:
      - key: argocd.argoproj.io/instance
  ownerRef:
    apiVersion: argoproj.io/v1alpha1
    kind: Application
    nameFromLabel: argocd.argoproj.io/instance
    namespaceDefault: argocd
  pause:
    patchType: merge
    patch:
      spec:
        syncPolicy:
          automated: null
  resume:
    patchType: merge
    patch:
      spec:
        syncPolicy:
          automated:
            prune: true
            selfHeal: true
  revisionPath: status.sync.revision
```

Flux (`kustomize.toolkit.fluxcd.io/name` → patch `spec.suspend: true`) and Helm (`app.kubernetes.io/managed-by: Helm`) use the exact same YAML schema. Adding a custom internal CD tool requires only a YAML file.

## 4. MCP Bridge

External MCP servers configured in `sentinel.yaml` (stdio or HTTP/SSE) are discovered via `tools/list` and wrapped as read-only investigation/fix tools, filtered by an explicit admin allowlist so untrusted MCP tools cannot execute arbitrary mutations.
