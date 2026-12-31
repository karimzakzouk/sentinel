# Sentinel v3 — Build Status

> Updated honestly after the hardening pass on 2026-12-31 (Africa/Cairo). Verified with `golangci-lint run ./...`, `go test -race -count=1 -cover ./...`, fuzz tests, live PostgreSQL 16/17 integration tests, and real Kubernetes (`kind`) + Helm + Flux CRD end-to-end tests in GitHub Actions ([run #53032028880](https://github.com/karimzakzouk/sentinel/actions/runs/53032028880)).

## Milestone Matrix

| Milestone | Status | Verification & Notes |
|---|---|---|
| M0: Specification & Proto | **Done** | Full spec in `docs/spec/01-overview.md`–`07-milestones-and-testing.md`, `proto/sentinel/plugin/v1/plugin.proto`, `Makefile` (`proto`, `build`, `test`, `lint`, `fuzz`) |
| M1: Core, Store, Ledger, Config, Plugin Registry & gRPC Host | **Done** | `pkg/core` (100% cov, zero `k8s.io` imports), `pkg/plugin` (Go interfaces, Registry, declarative YAML loader, **generated gRPC stubs** `pkg/plugin/proto/v1`, **out-of-process gRPC plugin host** `DialGRPC` + working `examples/grpc-plugin` + loopback test), `internal/redact` (100% cov + fuzz), `internal/store` (SQLite + **live Postgres 16/17** contract & 12-writer concurrency tests), `internal/ledger` (84.2% cov, SHA-256 chain) |
| M2: Kubernetes Plugin, EntityGraph, ChangeJournal, Drain Logs | **Done** | `internal/graph` (88.8% cov), `internal/logs` (92.5% cov + Drain fuzz), `plugins/kubernetes` (client-go informers, `ownerReferences`, secret-hash-only storage, `pods/log`, rollback/scale/restart with Preview/Execute/Verify/Undo — live-verified in `kind`) |
| M3: Detection & Statistical Baselines | **Done** | `internal/detect` (76.5% cov: zero-cold-start hard signals + seasonal Gamma-Poisson baselines + novel post-change template detection) |
| M4: CEL Policy Engine, Actor, Generic GitOps YAML Adapters | **Done** | `internal/policy` (72.2% cov + CEL fuzz), `plugins/gitops` (embedded Argo CD, Flux, Helm YAML adapters + **live `k8s.io/client-go/dynamic` `DynamicPatchClient` wired into `cmd/sentinel`**), `internal/actor` (76.4% cov: idempotency, GitOps pause/resume, undo, ledger) |
| M5: Multi-Signal Verification & Synthetic Prober | **Done** | `plugins/prober` (75.8% cov), `internal/verify` (88.8% cov: traffic/liveness gate rejecting zero-traffic silenced services, Mann-Whitney U regression test, monotonic saturation leak detection, persisted long-horizon watches) |
| M6: LLM Client & Investigation Agent | **Done** | `internal/llm` (67.6% cov: OpenAI-compatible + Anthropic HTTP client, 429/5xx backoff, token/USD budget), `internal/investigate` (65.9% cov) |
| M7: Fix Agent, Image→Commit Resolver, Forge & MCP Bridge | **Done** | `internal/resolver` (87.8% cov), `pkg/plugin/mcp.go` (JSON-RPC 2.0 MCP client with fail-closed allowlist), `internal/forge` (77.6% cov), `internal/fixagent` (61.1% cov) |
| M8: Sandbox & Independent Anti-Gaming Judge | **Done** | `plugins/sandbox` (74.7% cov: scrubbed-env local runner + in-cluster K8s default-deny egress `NetworkPolicy` pod runner), `internal/judge` (77.7% cov: fresh checkout, frozen test hashes, differential base-fails/patch-passes, anti-tamper rejection) |
| M9: Notifier, API/UI & Full CLI Wiring | **Done** | `internal/notify` (78.0% cov), `internal/engine` (40.3% cov, zero `k8s.io` imports), `internal/api` (42.6% cov), `cmd/sentinel` (static `CGO_ENABLED=0` binary) |
| M10: Helm Chart, Dockerfile & CI | **Done** | `Dockerfile`, `charts/sentinel` (passed `helm lint` AND live `helm install` rollout + `/healthz` check in `kind`), `.github/workflows/ci-v3.yml` |

## Real-Cluster E2E Matrix (GitHub Actions `kind`)

All 3 jobs in [CI run #53032028880](https://github.com/karimzakzouk/sentinel/actions/runs/53032028880) passed:
- **Unit Tests, Race, Lint & Fuzz:** PASS (`golangci-lint` 0 issues, `go test -race -count=1 ./...`, 3 fuzz targets)
- **Live PostgreSQL 16 Store Integration:** PASS (`postgres:16-alpine` service container, concurrent ledger chain + full store contract)
- **Real Kubernetes (`kind`) + Flux + Helm E2E:** PASS
  - **Helm one-command install:** `helm install sentinel charts/sentinel` in default `observe` mode → Deployment rolled out cleanly and `/healthz` returned `200 OK`.
  - **(a) CrashLoop auto-rollback & verify:** `TestE2E_A_CrashLoopAutoRollbackAndVerify` — PASS (5.38s)
  - **(b) Passes readiness, errors under traffic → logs + Prober rollback & verify:** `TestE2E_B_ReadyButErrorsUnderTrafficRollbackAndVerify` — PASS (14.06s)
  - **(c) ConfigMap change blamed:** `TestE2E_C_ConfigMapChangeBlamed` — PASS (1.11s)
  - **(d) OOMKilled from lowered memory limit:** `TestE2E_D_OOMKilledDetection` — PASS (1.85s)
  - **(e) Observe mode must NOT act:** `TestE2E_EFG_ObserveProtectedAndSilencedZeroTraffic` — PASS (4.13s)
  - **(f) Protected namespace (`db`) policy deny:** `TestE2E_EFG_ObserveProtectedAndSilencedZeroTraffic` — PASS
  - **(g) Silenced service (scale-to-zero) must NOT count as fixed:** `TestE2E_EFG_ObserveProtectedAndSilencedZeroTraffic` — PASS
  - **(h) Flux `Kustomization` CRD pause before rollback + resume on undo:** `TestE2E_H_FluxGitOpsPauseRollbackAndUndo` — PASS (5.24s)
  - **(i) Fix Agent + Anti-Gaming Judge (deterministic test-double LLM in test harness only):** `TestE2E_I_FixAgentAndAntiGamingJudge` — PASS (0.31s)

## Real Bugs Caught & Fixed During Hardening
1. **Postgres SSI serialization aborts on concurrent ledger appends:** `pgx.Serializable` + `pg_advisory_xact_lock` triggered SQLSTATE `40001` under 12 concurrent writers; fixed to `pgx.ReadCommitted` + `pg_advisory_xact_lock(83684635)`.
2. **Drain log error regex missed CamelCase exceptions:** `\b(exception)\b` missed `NullPointerException`; fixed to `[a-z]+(exception|error)\b`.
3. **Drain bucket key bug:** `string(rune(len(tokens) + 32))` broke for lines with >95 tokens; replaced with `strconv.Itoa(len(tokens))`.
4. **Helm chart PVC permission & observe RBAC gaps (caught by live `kind` install):** Added `securityContext.fsGroup: 10001` so non-root UID 10001 can write SQLite to the PVC, and added `"secrets"` (`get`, `list`, `watch`) to the observe ClusterRole for the secret-hash informer.
5. **22 `golangci-lint` findings:** Fixed unchecked `Close()`, `errors.Is`, and shutdown/cleanup context propagation (`context.WithoutCancel`).

## Code & Test Metrics
- **Production Go LOC (excl. generated proto):** 7,207
- **Generated Proto Go LOC:** 2,655
- **Test Go LOC:** 3,110
- **Test Functions:** 40 unit/integration + 7 E2E (covering scenarios a–i) + 3 fuzz targets
- **Per-Package Statement Coverage (`go test -race -count=1 -cover ./...`, with live Postgres):**
  - `pkg/core`: 100.0% | `internal/redact`: 100.0% | `internal/logs`: 92.5% | `internal/graph`: 88.8% | `internal/verify`: 88.8% | `internal/resolver`: 87.8% | `internal/ledger`: 84.2% | `internal/notify`: 78.0% | `internal/judge`: 77.7% | `internal/forge`: 77.6% | `internal/detect`: 76.5% | `internal/actor`: 76.4% | `plugins/prober`: 75.8% | `plugins/sandbox`: 74.7% | `internal/policy`: 72.2% | `internal/llm`: 67.6% | `internal/investigate`: 65.9% | `internal/store`: 65.1% | `plugins/gitops`: 62.8% | `internal/config`: 62.5% | `internal/fixagent`: 61.1% | `plugins/kubernetes`: 51.8% | `pkg/plugin`: 48.4% | `internal/api`: 42.6% | `internal/engine`: 40.3%

## Honest Remaining Items
1. **Local box container runtime:** This Linux sandbox has no kernel privileges for Docker/containerd/kind (`CAP_SYS_ADMIN` / cgroup nesting unavailable), so real-cluster E2E runs in GitHub Actions (`ubuntu-latest` + `kind`) rather than locally on this box.
2. **Full Flux controller reconciliation loop & Argo CD live cluster test:** E2E scenario (h) installs the real Flux `kustomizations.kustomize.toolkit.fluxcd.io` CRD in `kind` and verifies live `DynamicPatchClient` pause/rollback/undo patching; running full Flux/Argo CD controllers to test Git-repo drift reconciliation is a future staging-cluster test.
3. **In-cluster K8s Sandbox Pod E2E:** `plugins/sandbox` K8s pod + default-deny `NetworkPolicy` runner is unit-tested against fake client-go; live in-cluster pod execution in `kind` is not yet in `test/e2e`.
4. **Live cloud LLM & Forge PR E2E:** Scenario (i) uses an explicit test-double LLM server inside `test/e2e` so CI needs no paid API keys; testing against live OpenAI/Anthropic and live GitHub PR creation requires credentials at deploy time.
