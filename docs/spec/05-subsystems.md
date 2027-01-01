# Sentinel v3 — Subsystem Design & Rationale

Each subsystem below is grounded in the empirical findings documented in `/workspace/sentinel-notes/v3-research.md`.

---

## 1. Watcher & Tiered Telemetry
- **Tier 0 (Default, zero dependencies):** Kubernetes `client-go` informers on Pods, Events, Deployments, ReplicaSets, StatefulSets, Services, ConfigMaps, and Secrets (storing SHA-256 hashes of Secret data only, **never values**), plus `pods/log` streaming and a built-in synthetic HTTP/TCP prober.
- **Tier 1 (Auto-discovered / configured):** Pluggable `TelemetryProvider` for Prometheus, OpenTelemetry Collector, or Alertmanager webhooks.
- **Tier 2 (Enabled by default in Helm, disableable via `--set ebpf.enabled=false`):** Bundled non-privileged OpenTelemetry eBPF Instrumentation (OBI `v1.0.1`, Apache-2.0) DaemonSet exposing local Prometheus HTTP/gRPC duration histograms (no Prometheus server or OTel Collector required). Captures status code, method, route template, and latency only — never bodies, headers, or query strings. Minimal capabilities (`BPF`, `PERFMON`, `NET_RAW`, `CHECKPOINT_RESTORE`, `DAC_READ_SEARCH`, `DAC_OVERRIDE`, `SYS_PTRACE`, `SYS_RESOURCE`, `SYS_ADMIN`, `hostPID: true`, `readOnlyRootFilesystem: true`, `drop: [ALL]`; no `privileged: true`, no `CAP_NET_ADMIN`) with host mounts `/sys/fs/cgroup`, `/sys/kernel/tracing`, `/sys/fs/bpf`, and `emptyDir` `/var/run/obi`. Excludes workload-declared PodSpec probe paths (`readinessProbe`/`livenessProbe`/`startupProbe`, `prometheus.io/path`) and Sentinel's own synthetic prober traffic so health checks never masquerade as user RPS. Degrades honestly (`HTTP signal unavailable: <reason>` in plugin `Health()` and `/healthz`) where eBPF is unavailable (e.g. GKE Autopilot, restricted PodSecurity Admission, missing kernel BTF) without failing install. Feeds `plugins/ebpf` baseline-learned error-rate/latency anomaly detection (`golden_signal_anomaly`) and enriches `Verifier` snapshots with real measured traffic RPS.
- **Ownership discovery:** Generic traversal of `ownerReferences` + standard labels/annotations matched against declarative `IntegrationAdapter` YAML specs (no `if argocd / elif flux`).

## 2. Detection — Deterministic Go Statistics (NOT the LLM)
- **Zero-cold-start hard signals (minute 1):** `CrashLoopBackOff`, `OOMKilled`, `ImagePullBackOff`, unready replica ratio exceeding threshold, stalled rollout, failed synthetic probe, or incoming alert webhook.
- **Adaptive statistical baselines (in Go, persisted in `StateStore`):**
  - Per-entity rolling baselines bucketed by hour-of-day (seasonal awareness) with configurable warmup (default 24h) and minimum event floor to prevent false positives on low-traffic services.
  - Gamma-Poisson conjugate posterior predictive p-value / z-score spike detection over Drain log templates (`internal/logs`) and restart/error counts.
  - Novel log template detection immediately following a `Change` event.
- All thresholds and warmup windows are user-configurable; built-in statistical detection can be disabled if relying solely on external alert webhooks.

## 3. Blame & Investigation — Trigger vs. Latent Defect
- **Why not pure rules?** Benchmarks (RCAgent, SWE-agent, Cleric) show fixed pipelines fail on multi-hop and latent bugs—e.g. a bug introduced in `v1` that lay dormant until a `v2` config/flag enabled that code path.
- **Two-part split:**
  1. **Fast-Path Reflex (deterministic):** Only when a single workload just rolled out within the recency window, failures occur *exclusively* on new-revision pods, and policy permits auto-mitigation, Sentinel immediately proposes a rollback without waiting for a deep LLM investigation.
  2. **Multi-Turn LLM Investigation Agent:** Given a compact, redacted incident bundle (triggering signals, candidate changes from the `ChangeJournal`, topology neighbors from `EntityGraph`) and read-only tools (logs, events, change history, git log/diff, MCP tools), the agent tests hypotheses and outputs a structured `InvestigationResult` that explicitly separates:
     - **`TriggerChange`**: what turned the failure on (mitigate this immediately, e.g. rollback `v2` flag/rollout).
     - **`RootCauseDefect`**: the underlying code defect (e.g. `v1` null dereference) that the Fix Agent should patch.

## 4. Policy Engine — Deterministic CEL Gate
- **Safe-by-default:** Installs in `observe` mode. Zero cluster mutations until the user opts in via `SentinelPolicy` CRD or YAML config.
- **No hardcoded magic numbers:** Rate limits, cooldowns, blast-radius caps, protected scopes, and allowed risk tiers live in user-editable policy. Starter presets (`conservative`, `balanced`, `autonomous`) are provided as documented YAML templates.
- **Engine:** Embedded `google/cel-go` evaluating expressions over generic `action`, `entity`, `incident`, `preview`, and `stats` variables (e.g., `entity.scope != "db" && preview.blast_radius <= 5 && stats.actions_last_hour < 3`). Behind a `PolicyEngine` interface so OPA/Rego or webhook evaluators can be swapped in.
- **3-point ActionGate:** Evaluated at (1) proposal time, (2) human approval time, and (3) immediately before `Action.Execute()`. The LLM can never modify or bypass policy.

## 5. Actor — Typed Action Catalog
- Every write operation is a registered, typed `ActionPlugin` implementing `Preview`, `Execute(idempotencyKey)`, `Verify`, and `Undo`, with a declared `RiskTier`.
- No raw shell or arbitrary `kubectl patch` strings.
- Idempotency keys are persisted in `StateStore` so retries or controller restarts never double-rollback.
- Before rolling back a GitOps-managed workload, the Actor consults the matched `IntegrationAdapter` YAML to pause/suspend sync first (saving the undo token so resume is clean).

## 6. Verification — Fixed vs. Silenced vs. Time Bomb
- **Never trust "error rate dropped to 0" alone** (Google SRE Four Golden Signals: errors drop to 0 when traffic drops to 0).
- **Multi-signal verification:**
  1. **Traffic & Liveness Gate:** Requires ready endpoints AND either positive observed traffic OR passing synthetic probes from `plugins/prober`.
  2. **Statistical Regression Check:** Non-parametric **Mann-Whitney U test** + rate comparison between post-action window and pre-incident baseline across error rate, restarts, and resource saturation (catches rising memory leaks).
  3. **Two-Horizon Watch:**
     - **Short horizon (configurable, default 5–15 min):** Confirms immediate mitigation; escalates or triggers `Undo` if failed.
     - **Long horizon (configurable, default 24h–7d):** Persisted watch jobs checking for recurrence, slow OOM/leak ramp-up, or human override of Sentinel's action.

## 7. Fix Agent & Image→Commit Resolver
- **5-Step Image→Commit Resolver Chain:**
  1. OCI image annotations (`org.opencontainers.image.revision`, `org.opencontainers.image.source`)
  2. Build attestations / provenance metadata (Cosign/SLSA annotations if present)
  3. GitOps controller revision (e.g. Argo/Flux `revisionPath` from `IntegrationAdapter`)
  4. Image tag / CI heuristics (full/short git SHA in tag, `v1.2.3-<sha>`)
  5. Explicit user `ServiceRepoMap` config (or escalate to human asking for repo mapping)
- **Fix Agent (ReAct loop):**
  - Provider-agnostic LLM client (OpenAI-compatible + Anthropic) with exponential backoff on HTTP 429/5xx, strict per-incident token/dollar/step budgets, stuck-loop detector, and context condensation.
  - **Zero cluster-write tools.** Built-in local tools: `list_files`, `read_file` (with 1-indexed line numbers), `edit_file`, `replace_lines`, `git_diff`, `run_tests`, `submit_repro_test`, and `submit_fix`.
  - **Model-Independent Two-Phase Feedback Harness (`internal/fixagent`, `internal/engine/fix_pipeline.go`):**
    - **Pre-discovery & Evidence Context (`internal/fixagent/context.go`):** Before the agent runs, `Judge.DiscoverRecipe` freezes the repository test recipe and existing test file hashes on BASE. A generic, language-agnostic context builder extracts stack-frame/location hints from the incident logs, surfaces the implicated source files with 1-indexed line numbers, shows read-only existing test conventions, and lists the discovered frozen test command.
    - **Phase 1 — Repro-First Loop:** The agent has no edit tools for existing files. `submit_repro_test` writes a brand-new test file, refuses overwriting existing/frozen files or skip directives, and immediately runs the frozen recipe on unpatched BASE in the egress-sealed sandbox. Compile errors, "PASSED on base", and signature mismatches are fed back verbatim until a repro compiles and fails on BASE with the incident signature; the repro is then **frozen**. When change tracking identifies a last known good revision, the reproduction must also pass on that revision; a test that expects the incident error is rejected with that feedback. The agent context includes the last-deploy diff when that revision can be resolved.
    - **Phase 2 — Fix Loop:** Runs against a workspace containing the frozen repro test. `edit_file` and `replace_lines` structurally refuse modifying any frozen existing test file or the frozen repro test, return numbered file content on edit failure, and `submit_fix` verifies the frozen test suite + baseline test count inside the sandbox (feeding back exact failure output + current modified file contents on failure) before handing off to the Independent Judge.
  - All logs and external inputs are redacted (`internal/redact`) and wrapped in untrusted-data framing to mitigate prompt injection.

## 8. Sandbox & Independent Anti-Gaming Judge
- **Core invariant:** The Fix Agent is NEVER the judge of its own patch.
- **Anti-gaming protocol (`internal/judge`):**
  1. **Independent checkout:** Judge clones/copies the repository at `baseCommit` in a fresh directory the Fix Agent cannot write to.
  2. **Frozen existing tests:** Existing test files are snapshotted/hashed before applying any patch. If the agent's diff modifies, deletes, or skips (`t.Skip`, `@pytest.mark.skip`, `.skip(`, `assert true`) existing tests, the **Diff Critic** rejects it.
  3. **Differential reproduction (Level 1 BRT):**
     - Apply ONLY the agent's new reproduction test to `baseCommit` → MUST **fail**, and its failure output MUST match the incident's error signature (stack frame / exception type / error template).
     - Apply BOTH the code fix and the reproduction test → MUST **pass**.
     - Run the frozen existing repository test suite → MUST **pass**.
  4. **Egress-sealed execution:** Runs inside a `SandboxPlugin` with `NetworkEgress: false` by default (in-cluster NetworkPolicy-sealed pod, or local isolated runner for dev/CI).
- **Honest Verification Tiers (stamped on every PR):**
  - **Tier A (Sealed Differential Proof):** Base fails with matching incident signature, patched passes, frozen repo tests pass, diff critic clean, egress-sealed sandbox.
  - **Tier B (External CI / Traffic Replay Proof):** Tier A + external `SandboxPlugin` (e.g. GitHub Actions CI or traffic replay / ephemeral env) passed.
  - **Tier C (Draft / Unverified):** Reproduction could not be sealed or test suite unavailable — opened only as a **Draft PR** clearly labeled unverified.

## 9. Storage, Ledger & Swappability
- **`StateStore` & `LedgerStore`** interfaces with two real drivers:
  - **SQLite (`modernc.org/sqlite`, pure Go, `CGO_ENABLED=0`):** Zero-dependency default on a small PVC.
  - **PostgreSQL (`pgx/v5`):** Production/HA/RDS upgrade path via a single `storage.dsn` setting.
- **Hash-Chained Audit Ledger (`internal/ledger`):** Every entry hashes `prev_hash || seq || timestamp || incident_id || actor || kind || payload_json` with SHA-256. `sentinel ledger-verify` verifies chain integrity end-to-end.
