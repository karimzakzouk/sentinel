# Sentinel v3 — Build Status

> Updated honestly after M0–M10. Every completed item is implemented in Go, verified with `go vet ./...`, and passing `go test -race -count=1 ./...`.

| Milestone | Status | Verification & Notes |
|---|---|---|
| M0: Specification & Proto | **Done** | Full spec in `docs/spec/01-overview.md`–`07-milestones-and-testing.md`, `proto/sentinel/plugin/v1/plugin.proto`, `README.md` |
| M1: Core, Store, Ledger, Config, Plugin Registry | **Done** | `pkg/core` (6 generic concepts, zero `k8s.io` imports), `pkg/plugin` (Go interfaces, Registry, declarative YAML adapter loader), `internal/redact`, `internal/config`, `internal/store` (SQLite default + Postgres/RDS `pgx/v5`), `internal/ledger` (SHA-256 chain + tamper detection test) |
| M2: Kubernetes Plugin, EntityGraph, ChangeJournal, Drain Logs | **Done** | `internal/graph`, `internal/logs` (Drain template miner + error signature extractor), `plugins/kubernetes` (client-go informers, `ownerReferences`, secret-hash-only storage, `pods/log`, rollback/scale/restart with Preview/Execute/Verify/Undo) |
| M3: Detection & Statistical Baselines | **Done** | `internal/detect` (zero-cold-start hard signals + seasonal Gamma-Poisson baselines in Go + novel post-change template detection) |
| M4: CEL Policy Engine, Actor, Generic GitOps YAML Adapters | **Done** | `internal/policy` (`cel.dev/cel-go`, observe-by-default, presets), `plugins/gitops` (embedded Argo CD, Flux, Helm YAML adapters — zero hardcoded `if argocd / elif flux`), `internal/actor` (idempotency, GitOps pause/resume, undo, ledger) |
| M5: Multi-Signal Verification & Synthetic Prober | **Done** | `plugins/prober` (HTTP/TCP synthetic prober), `internal/verify` (traffic/liveness gate rejecting zero-traffic silenced services, Mann-Whitney U regression test, monotonic saturation leak detection, persisted long-horizon watches) |
| M6: LLM Client & Investigation Agent | **Done** | `internal/llm` (OpenAI-compatible + Anthropic HTTP client, 429/5xx exponential backoff, token/USD budget tracker), `internal/investigate` (fast-path reflex + multi-turn read-only LLM agent separating trigger change from latent defect) |
| M7: Fix Agent, Image→Commit Resolver, Forge & MCP Bridge | **Done** | `internal/resolver` (5-step chain), `pkg/plugin/mcp.go` (JSON-RPC 2.0 MCP client with fail-closed admin allowlist), `internal/forge` (GitHub/GitLab/Gitea PR client forcing Tier C to Draft), `internal/fixagent` (ReAct loop, zero cluster-write tools, path-traversal guard, stuck detector) |
| M8: Sandbox & Independent Anti-Gaming Judge | **Done** | `plugins/sandbox` (scrubbed-env local runner + in-cluster K8s default-deny egress `NetworkPolicy` pod runner), `internal/judge` (fresh checkout, frozen existing test hashes, differential base-fails/patch-passes with signature match, diff critic rejecting skips/tampering, Tier A/B/C labelling) |
| M9: Notifier, API/UI & Full CLI Wiring | **Done** | `internal/notify` (UI-only/Slack/Webhook), `internal/engine` (generic closed loop, zero `k8s.io` imports), `internal/api` (REST API + embedded dashboard), `cmd/sentinel` (`serve`, `ledger-verify`, `policy-check`, `version`; `CGO_ENABLED=0` static build verified) |
| M10: Helm Chart & Dockerfile | **Done (chart + build)** | `Dockerfile`, `charts/sentinel` (Deployment, PVC, split observe/mitigate RBAC, `SentinelPolicy` & `IntegrationAdapter` CRDs) — passed `helm lint charts/sentinel` |

## Honest Remaining / Not Run in This Environment
1. **Live Kubernetes cluster E2E (Docker/kind/k3d):** Not run because Docker/containerd is not installed on this VM box. Kubernetes plugin informers, rollback/undo, and closed-loop approval flow were verified against `k8s.io/client-go/kubernetes/fake`.
2. **Generated gRPC stubs for out-of-process plugins:** `proto/sentinel/plugin/v1/plugin.proto` is complete, but `protoc` is not installed on this box; run `protoc --go_out=. --go-grpc_out=. proto/sentinel/plugin/v1/plugin.proto` when building external gRPC plugins.
3. **Kubernetes dynamic client wiring for live GitOps CRD patching:** `plugins/gitops.Engine` and all YAML adapters are implemented and tested with `PatchClient`; wiring `k8s.io/client-go/dynamic` into `cmd/sentinel` for live in-cluster Argo/Flux CRD patches is a small follow-up when testing on a live cluster.
4. **Live Postgres integration test:** `internal/store/postgres.go` compiles cleanly against `pgx/v5`, and SQLite is integration-tested; running `postgres.go` against a live Postgres/RDS instance is pending a Postgres test instance.
5. **Pushing `v3` branch to GitHub:** `archive/v2` was created on GitHub at `a8af7e78`. Local `v3` commits are in `/workspace/sentinel-v3` ready to push once a valid GitHub token or `gh auth login` is configured (`GITHUB_ADB_TOKEN` returned HTTP 401).
