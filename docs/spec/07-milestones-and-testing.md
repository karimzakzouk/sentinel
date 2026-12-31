# Sentinel v3 — Milestone Build Plan & Testing Strategy

## Milestones

| Milestone | Scope | Verification Gate |
|---|---|---|
| **M0: Spec** | Full v3 design specification (`docs/spec/*`), gRPC proto, README, `STATUS.md` | Reviewed, committed on `v3` |
| **M1: Core + Store + Ledger + Config + Plugin Registry** | `pkg/core`, `pkg/plugin` (Go interfaces + Registry + YAML adapter loader), `internal/config`, `internal/store` (SQLite + Postgres driver), `internal/ledger` (SHA-256 chain + verifier), `internal/redact` | Unit + race tests, `go vet`, SQLite round-trip & ledger tamper tests |
| **M2: Kubernetes Plugin + EntityGraph + ChangeJournal + Logs/Drain** | `internal/graph`, `internal/logs` (Drain + stack trace assembler), `plugins/kubernetes` (client-go informers, ownerReferences, secret hashing, pods/log) | Unit + race tests against `k8s.io/client-go/kubernetes/fake` |
| **M3: Detection + Fast-Path Rules** | `internal/detect` (hard signals + Go seasonal Gamma-Poisson baseline + novel template detector) | Unit + race tests (cold-start, warmup, spike, seasonal, low-traffic floor) |
| **M4: Policy (CEL) + Actor + Generic GitOps Adapters** | `internal/policy` (`cel-go` + starter presets + 3-point ActionGate), `internal/actor` (catalog, idempotency, preview/execute/verify/undo), `plugins/gitops` (Argo CD, Flux, Helm YAML adapters + generic JSON-patch runner) | Unit + race tests for CEL expressions, presets, idempotency, pause-then-rollback-then-undo |
| **M5: Multi-Signal Verification + Prober** | `plugins/prober` (HTTP/TCP synthetic prober), `internal/verify` (traffic/liveness gate, Mann-Whitney U test, short + long horizon scheduler) | Unit + race tests (zero-traffic silenced failure caught, memory leak caught, clean recovery passes) |
| **M6: LLM Layer + Investigation Agent** | `internal/llm` (OpenAI-compatible + Anthropic, 429/5xx exponential backoff, token/cost budget), `internal/investigate` (fast-path reflex + multi-turn LLM investigation separating trigger vs latent defect) | Unit + race tests with mock HTTP LLM server (429 retry, budget cap, v1-bug-triggered-by-v2 scenario) |
| **M7: Fix Agent + Image→Commit Resolver + Forge** | `internal/resolver` (5-step chain), `internal/fixagent` (ReAct loop, zero cluster-write tools, MCP bridge, stuck detector), `internal/forge` (GitHub/GitLab/Gitea PR client) | Unit + race tests (resolver fallback chain, fix agent editing real temp git repo, mock forge PR) |
| **M8: Sandbox + Independent Anti-Gaming Judge** | `plugins/sandbox` (local sealed runner + in-cluster K8s pod runner), `internal/judge` (frozen repo tests, differential base-fails/patch-passes with signature match, diff critic for test tampering, Tier A/B/C labelling) | Unit + race tests including adversarial reward-hacking tests (skipped test, modified existing test, unrelated failure rejected; real fix passes Tier A) |
| **M9: Notifier + API/UI + Full Orchestrator CLI** | `internal/notify` (Slack, Webhook, UI-only), `internal/api` (REST API + embedded minimal dashboard), `cmd/sentinel` wiring full closed loop | Unit + race + HTTP API integration tests |
| **M10: Helm Chart + Real Cluster E2E** | `charts/sentinel` (Deployment, PVC, narrow RBAC, `SentinelPolicy` CRD, `IntegrationAdapter` CRD, optional OTel/eBPF values), Dockerfile, real cluster e2e (kind/k3s/envtest) | `helm template`/lint, real cluster e2e with broken workload → detect → policy → rollback → verify |

## Testing Strategy
- Every package has thorough unit tests run with `go test -race ./...` and `go vet ./...`.
- No stubs pretending to be features; no skipped tests; no production code paths depending on mocks.
- Adversarial tests specifically target: ledger tampering, CEL policy bypass attempts, zero-traffic "silenced" false verification, prompt injection in logs, and Fix Agent reward-hacking (test deletion/skipping/weakening).
