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
