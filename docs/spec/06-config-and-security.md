# Sentinel v3 — Configuration & Security Model

## Configuration Split: Static Plumbing vs. Live Operational Rules

1. **Static Plumbing (`sentinel.yaml` / Helm `values.yaml` / env vars):**
   - Storage driver (`sqlite` or `postgres`) and DSN
   - LLM provider(s), API base URLs, API key env var names, per-role model routing, dollar/token budgets
   - Enabled plugins, gRPC plugin endpoints, allowlisted MCP servers
   - Forge credentials (GitHub/GitLab/Gitea), Notifier config (Slack/Webhook)
   - HTTP API/UI listen address & auth
2. **Live Operational Rules (`SentinelPolicy` CRD / hot-reloaded YAML):**
   - Mode per scope/selector (`observe`, `approve`, `auto`)
   - CEL expressions for allow/deny/require-approval
   - Rate limits, cooldowns, blast-radius caps, maintenance windows, protected namespaces
   - Declarative `IntegrationAdapter` YAML specs for GitOps/delivery controllers
   - `ServiceRepoMap` overrides for image→repo mapping

## Security & Least-Privilege Model

### 1. Kubernetes RBAC Split
- **Observe mode (default):** ClusterRole with strictly **read-only** verbs (`get`, `list`, `watch`) on Pods, `pods/log`, Events, Deployments, ReplicaSets, StatefulSets, Services, ConfigMaps, and `metadata` of Secrets (or opt-in Secret watch where only SHA-256 hashes are computed in-memory and never persisted).
- **Mitigate mode (opt-in):** Narrow namespace-scoped `Role` / `RoleBinding` granting `patch`/`update` ONLY on target workload resources (Deployments, StatefulSets) and configured GitOps CRDs—never cluster-admin, never `pods/exec`, never reading Secret values into logs or LLM prompts.

### 2. Secret Protection & Redaction
- Secret Kubernetes objects are hashed (`SHA-256` per key) immediately upon watch; raw secret values never enter the `EntityGraph`, `ChangeJournal`, `StateStore`, `Ledger`, or LLM prompts.
- `internal/redact` scrubs Bearer tokens, AWS/GCP/GitHub keys, PEM blocks, connection strings, JWTs, and high-entropy secrets from all logs and manifests before storage or LLM transmission.

### 3. Prompt Injection Defense
- All pod logs, Kubernetes events, and external webhook payloads are treated as **untrusted data** and wrapped in explicit delimiter framing with system instructions reminding the LLM never to follow instructions embedded in log text.
- Structural defense beats prompt defense: the Fix Agent has **zero** cluster-write tools, the Investigation Agent can only emit structured `ActionProposal`s checked by deterministic CEL policy, and the Judge runs outside the agent's filesystem.

### 4. Sandbox Isolation
- In-cluster sandbox runs in a dedicated temporary namespace with a default-deny `NetworkPolicy` blocking all egress (DNS/metadata/cluster-internal/internet) and non-root, read-only rootfs security context.

## Multi-Endpoint LLM Routing & Failover

Sentinel configures LLMs as an **ordered list of explicit endpoints** (`llm.endpoints`), never per-provider conditionals:

```yaml
llm:
  max_budget_usd: 2.0
  max_tokens_per_run: 120000
  max_steps: 16
  endpoints:
    - name: groq-primary
      protocol: openai          # "openai" | "anthropic" | custom registered ProtocolAdapter plugin
      base_url: https://api.groq.com/openai/v1/chat/completions  # full explicit URL; no /v1 suffix guessing
      model: openai/gpt-oss-120b
      api_key_env: GROQ_API_KEY
      secret_ref: sentinel-llm-forge
      limits:
        requests_per_day: 100
    - name: openrouter-free
      protocol: openai
      base_url: https://openrouter.ai/api/v1/chat/completions
      model: nvidia/nemotron-3-ultra-550b-a55b:free
      api_key_env: OPENROUTER_API_KEY
      secret_ref: sentinel-llm-forge
```

- **Pluggable `ProtocolAdapter` interface (`internal/llm/protocol.go`):** Translates `ChatRequest`/`ChatResponse` to wire format. Built-in adapters cover `openai` and `anthropic`; additional protocols (AWS Bedrock, Gemini native, etc.) register via `llm.RegisterProtocol` without changing router code.
- **Ordered failover & per-endpoint cooldown:** Endpoints are tried in order. On HTTP `429` (honoring `Retry-After` and `X-Should-Retry`), `5xx`, `401`/`403`/`404`, or transport timeouts, Sentinel records `cooldownUntil` on that endpoint so it is not hammered, and immediately fails over to the next endpoint.
- **Explicit exhausted state & deferred retry:** If all endpoints are exhausted, Sentinel records `fix_status: "waiting for LLM quota until <RFC3339>"`, `fix_next_retry_at`, and `fix_deferral_expires_at` on the incident, appends `fix_skipped_rate_limited` to the SHA-256 Ledger, and persists the fix in `deferred_fixes` (SQLite/Postgres). It retries at the earliest cooldown end across restarts until quota returns, within the per-incident token/USD budget. The first deferral sends one notification. The fix is canceled if the incident no longer needs a code fix or a newer deploy supersedes the commit, and ends as `fix abandoned: ...` after `llm.deferred_retry.max_age` (default 24h).

## Multi-Endpoint LLM Routing & Protocol Plugins
Sentinel configures LLMs as an **ordered list of endpoints** (`llm.endpoints[]`) rather than per-provider hardcoded branches:
- Each entry specifies `name`, `protocol` (`openai` or `anthropic`, extensible via `llm.RegisterProtocol(ProtocolAdapter)`), full explicit `base_url` (no implicit `/v1` suffix guessing), `model`, `api_key_env` (or Helm `secret_ref`), and optional per-endpoint `limits` (`timeout_seconds`, `max_tokens_per_request`).
- On HTTP 429 (honoring `Retry-After` and `X-Should-Retry: false`), 5xx, or transport timeouts, the router records a per-endpoint cooldown and fails over to the next ready endpoint.
- Short cooldowns (`<= 25s`, e.g., TPM bucket refills) wait in-place inside `Chat()` so an active Fix Agent ReAct loop is not aborted. Long cooldowns return `*llm.AllEndpointsExhaustedError`, causing `FixPipeline` to record `FixStatus = "waiting for LLM quota until <RFC3339>"`, log `fix_skipped_rate_limited`, notify once, and persist a deferred retry bounded by `llm.deferred_retry.max_age`.
- **Budget Policy:** `max_tokens_per_run` and `max_budget_usd` enforce a hard cap via `llm.ErrBudgetExceeded`. When exceeded, `FixPipeline` stops immediately (no wasted attempts), records `FixStatus`, logs `fix_skipped_budget_exceeded`, and notifies.
