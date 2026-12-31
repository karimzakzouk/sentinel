# Sentinel v3 — Core Domain Types (`pkg/core`)

The Sentinel core operates exclusively on six generic concepts plus incident/audit records. Every plugin translates its native domain (Kubernetes, AWS, LaunchDarkly, Postgres, GitHub Actions) into these types.

## The Six Generic Concepts

### 1. `Entity` — Anything That Can Break
```go
type EntityID string // Canonical URI, e.g. "k8s://prod/deployment/checkout"

type Entity struct {
    ID          EntityID          `json:"id"`
    Kind        string            `json:"kind"`        // e.g. "deployment", "pod", "service", "database", "lambda"
    Name        string            `json:"name"`
    Scope       string            `json:"scope"`       // e.g. namespace, AWS account/region, environment
    Provider    string            `json:"provider"`    // plugin name, e.g. "kubernetes"
    Labels      map[string]string `json:"labels,omitempty"`
    Annotations map[string]string `json:"annotations,omitempty"`
    Attributes  map[string]any    `json:"attributes,omitempty"` // provider-specific structured metadata (never secret values)
    ObservedAt  time.Time         `json:"observed_at"`
}

type Relation struct {
    From EntityID `json:"from"`
    To   EntityID `json:"to"`
    Kind string   `json:"kind"` // "owns", "selects", "depends_on", "managed_by", "uses_config"
}
```

### 2. `Signal` — Anything Saying Something Is Wrong (or Normal Telemetry)
```go
type SignalSeverity string // "info", "warning", "critical"
type SignalKind string     // "hard_failure", "log_error", "metric_sample", "alert_webhook", "probe_failure"

type Signal struct {
    ID         string            `json:"id"`
    EntityID   EntityID          `json:"entity_id"`
    Kind       SignalKind        `json:"kind"`
    Name       string            `json:"name"`       // e.g. "CrashLoopBackOff", "OOMKilled", "error_log_rate", "http_5xx"
    Severity   SignalSeverity    `json:"severity"`
    Value      float64           `json:"value"`
    Unit       string            `json:"unit,omitempty"`
    Message    string            `json:"message,omitempty"`
    TemplateID string            `json:"template_id,omitempty"` // Drain log template ID when Kind == log_error
    Labels     map[string]string `json:"labels,omitempty"`
    ObservedAt time.Time         `json:"observed_at"`
}
```

### 3. `Change` — Anything That Changed
```go
type Change struct {
    ID          string            `json:"id"`
    EntityID    EntityID          `json:"entity_id"`
    Kind        string            `json:"kind"`       // "rollout", "config_hash", "secret_hash", "gitops_sync", "scale", "flag_flip"
    Actor       string            `json:"actor,omitempty"`
    Summary     string            `json:"summary"`
    Before      map[string]any    `json:"before,omitempty"` // hashed/redacted values only
    After       map[string]any    `json:"after,omitempty"`
    Revision    string            `json:"revision,omitempty"` // git SHA, ReplicaSet revision, Helm release version
    Labels      map[string]string `json:"labels,omitempty"`
    OccurredAt  time.Time         `json:"occurred_at"`
}
```

### 4. `Action` — Anything That Can Be Done
```go
type RiskTier string // "read", "reversible_low", "reversible_med", "destructive"

type ActionSpec struct {
    ID             string         `json:"id"`              // e.g. "k8s.deployment.rollback"
    Plugin         string         `json:"plugin"`
    Description    string         `json:"description"`
    RiskTier       RiskTier       `json:"risk_tier"`
    RequiredParams []string       `json:"required_params"`
    SupportsUndo   bool           `json:"supports_undo"`
}

type ActionRequest struct {
    IdempotencyKey string         `json:"idempotency_key"`
    IncidentID     string         `json:"incident_id"`
    ActionID       string         `json:"action_id"`
    TargetEntity   EntityID       `json:"target_entity"`
    Params         map[string]any `json:"params"`
    Reason         string         `json:"reason"`
}

type ActionPreview struct {
    Allowed     bool           `json:"allowed"`
    Summary     string         `json:"summary"`
    BlastRadius int            `json:"blast_radius"` // affected replicas/entities
    Diff        map[string]any `json:"diff,omitempty"`
    Warnings    []string       `json:"warnings,omitempty"`
}

type ActionResult struct {
    IdempotencyKey string         `json:"idempotency_key"`
    Succeeded      bool           `json:"succeeded"`
    Summary        string         `json:"summary"`
    UndoToken      map[string]any `json:"undo_token,omitempty"` // opaque state needed by Undo()
    ExecutedAt     time.Time      `json:"executed_at"`
    Error          string         `json:"error,omitempty"`
}
```

### 5. `Check` — Anything Proving Health
```go
type CheckKind string // "readiness", "traffic", "synthetic_probe", "metric_regression", "slo"

type CheckResult struct {
    CheckID    string            `json:"check_id"`
    EntityID   EntityID          `json:"entity_id"`
    Kind       CheckKind         `json:"kind"`
    Passed     bool              `json:"passed"`
    Value      float64           `json:"value"`
    Baseline   float64           `json:"baseline,omitempty"`
    SampleSize int               `json:"sample_size"`
    Detail     string            `json:"detail"`
    CheckedAt  time.Time         `json:"checked_at"`
}
```

### 6. `Sandbox` — Anywhere a Fix Can Be Tried
```go
type SandboxRunRequest struct {
    RunID        string            `json:"run_id"`
    RepoDir      string            `json:"repo_dir"`
    Image        string            `json:"image,omitempty"`
    Command      []string          `json:"command"`
    Env          map[string]string `json:"env,omitempty"`
    Timeout      time.Duration     `json:"timeout"`
    NetworkEgress bool             `json:"network_egress"` // MUST default to false (sealed)
}

type SandboxRunResult struct {
    RunID      string        `json:"run_id"`
    ExitCode   int           `json:"exit_code"`
    Stdout     string        `json:"stdout"`
    Stderr     string        `json:"stderr"`
    Duration   time.Duration `json:"duration"`
    TimedOut   bool          `json:"timed_out"`
}
```

## Supporting Core Records

- **`Incident`**: Tracks lifecycle (`open` → `investigating` → `mitigating` → `verifying_short` → `verifying_long` → `resolved` | `escalated` | `regressed`), triggering `Signal`s, candidate `Change`s, `InvestigationResult` (separating `TriggerChange` from `RootCauseDefect`), executed `ActionResult`s, `VerificationReport`s, and linked PR URL + `VerificationTier`.
- **`LedgerEntry`**: Append-only audit record with `Seq`, `Timestamp`, `IncidentID`, `Actor`, `Kind`, `PayloadJSON`, `PrevHash`, `Hash` (SHA-256 chain).
