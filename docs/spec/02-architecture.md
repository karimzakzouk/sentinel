# Sentinel v3 — System Architecture

## High-Level Data Flow

```mermaid
flowchart LR
    subgraph Plugins["Plugins (In-Process Go, gRPC, MCP, Declarative YAML)"]
        P_SRC["Sources: K8s, Logs/Drain, Prom/OTel, Webhooks"]
        P_ACT["Actions: K8s Rollback/Scale, Argo/Flux/Helm YAML Adapters, MCP"]
        P_CHK["Checks: Synthetic Prober, K8s Readiness, Metric SLO"]
        P_SBX["Sandboxes: In-Cluster Pod, CI Runner, External"]
    end

    P_SRC -->|"Entity, Signal, Change"| CORE["Generic Core Engine"]
    subgraph CORE["Generic Core Engine (Zero K8s imports)"]
        GRAPH["Entity Graph & Change Journal"]
        DET["Detector (Hard Signals + Go Stats Baselines)"]
        INV["Reasoner (Fast-Path Reflex + LLM Investigation Agent)"]
        POL{"Policy Gate (CEL)"}
        ACT["Actor (Typed Action Runner + Undo)"]
        VER["Verifier (Traffic Gate + Stats + Short/Long Horizons)"]
        FIX["Fix Agent (Zero Cluster-Write Tools)"]
        JDG["Independent Anti-Gaming Judge"]
        LED[("Hash-Chained Audit Ledger (SQLite / Postgres)")]
    end

    GRAPH --> DET
    DET --> INV
    GRAPH --> INV
    INV -->|"ActionProposal"| POL
    POL -->|"Allow / Approved"| ACT
    ACT --> P_ACT
    ACT --> VER
    VER --> P_CHK
    VER -->|"Mitigated + Root Cause Defect"| FIX
    FIX --> JDG
    JDG --> P_SBX
    JDG -->|"Verified Patch + Tier"| PR["Forge (GitHub / GitLab / Gitea PR)"]
    DET & INV & POL & ACT & VER & FIX & JDG --> LED
```

## Strict Boundary Rules

1. **`pkg/core` and `internal/engine` NEVER import `k8s.io/*`.** All Kubernetes specifics live under `plugins/kubernetes`, `plugins/gitops`, and `plugins/sandbox/k8s`.
2. **The Fix Agent NEVER receives any ActionPlugin or cluster-write tool.** Its tool registry is strictly read-only code/git/incident tools plus local file edits inside an isolated workspace.
3. **The Anti-Gaming Judge NEVER shares a writable filesystem with the Fix Agent.** The Judge clones the base repo independently, freezes the repository's existing test suite outside the agent's reach, applies only the agent's code diff + reproduction test separately, and evaluates differential pass/fail.
4. **Policy is evaluated deterministically in Go (CEL) at three points:**
   - Before proposing an auto-action or requesting human approval.
   - When a human approves an action (re-checked against current cluster state).
   - Immediately before `Action.Execute()` inside the Actor.

## Repository Layout

```text
cmd/sentinel/                # Single binary entrypoint (serve, version, policy-check, ledger-verify)
pkg/core/                    # Six generic concepts: Entity, Signal, Change, Action, Check, Sandbox + Incident/Ledger
pkg/plugin/                  # Open plugin contract (Go interfaces, Registry, gRPC bridge, MCP client, YAML adapter loader)
proto/sentinel/plugin/v1/    # Protobuf schema for out-of-process gRPC plugins
internal/
  config/                    # Static plumbing config (YAML/env) + hot-reloaded operational policy config
  store/                     # StateStore & LedgerStore interfaces + SQLite (default) + Postgres/RDS (pgx)
  ledger/                    # Hash-chained tamper-evident audit ledger + Merkle/chain verification
  graph/                     # Generic in-memory + persisted EntityGraph & ChangeJournal
  detect/                    # Hard-signal detector + Go statistical baseline engine (seasonal buckets, Gamma-Poisson)
  logs/                      # Drain log template miner + stack-trace assembler
  policy/                    # CEL policy engine (cel-go), starter presets, 3-point ActionGate
  actor/                     # Typed action catalog, idempotent executor, preview/execute/verify/undo runner
  verify/                    # Multi-signal Verifier (traffic/liveness gate, Mann-Whitney U, short + long watch horizons)
  llm/                       # Provider-agnostic LLM client (OpenAI-compatible, Anthropic), 429/5xx retry, token/cost budget
  redact/                    # Secret & PII redactor + untrusted-data framing for logs/external content
  investigate/               # Fast-path reflex router + multi-turn LLM Investigation Agent (trigger vs latent defect)
  resolver/                  # 5-step Image -> Git Commit resolver chain
  fixagent/                  # Code-fix ReAct agent (zero cluster-write tools, MCP-extensible, stuck detector)
  judge/                     # Independent anti-gaming Judge (frozen tests, differential check, diff critic, tier labeller)
  forge/                     # Git forge clients (GitHub, GitLab, Gitea)
  notify/                    # Notifier interface + Slack + Webhook + UI-only default
  api/                       # HTTP/JSON API + embedded minimal web UI
plugins/
  kubernetes/                # K8s SourcePlugin (informers, pods/log, ownerReferences) + ActionPlugin (rollback, scale, restart)
  gitops/                    # Data-driven YAML DeliveryAdapters (Argo CD, Flux, Helm) + generic JSON-patch executor
  prober/                    # Built-in HTTP/TCP synthetic prober (CheckPlugin)
  sandbox/                   # SandboxPlugin implementations: local subprocess (for tests/CI) + in-cluster K8s pod
charts/sentinel/             # One-command Helm chart (Deployment, PVC, narrow RBAC, SentinelPolicy CRD, optional OTel/eBPF)
docs/spec/                   # Full v3 design specification & live STATUS.md
```
