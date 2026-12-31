# Sentinel v3 — Build Status

> Updated honestly on 2026-12-31 (Africa/Cairo) after the true black-box E2E & coverage hardening pass. Verified in GitHub Actions ([run #53041273748](https://github.com/karimzakzouk/sentinel/actions/runs/53041273748)) with 4 green jobs: Unit/Race/Lint/Fuzz, Live PostgreSQL 16 Integration, Component Integration E2E, and **True Black-Box E2E (kind + Calico + Real Flux Controllers + Single Helm Install)**.

## Milestone Matrix

| Milestone | Status | Verification & Notes |
|---|---|---|
| M0: Specification & Proto | **Done** | Full spec in `docs/spec/01-overview.md`–`07-milestones-and-testing.md`, `proto/sentinel/plugin/v1/plugin.proto`, `Makefile` (`proto`, `build`, `test`, `lint`, `fuzz`) |
| M1: Core, Store, Ledger, Config, Plugin Registry & gRPC Host | **Done** | `pkg/core` (100% cov, zero `k8s.io` imports), `pkg/plugin` (77.3% cov: Registry, YAML adapter loader, MCP allowlist client, generated gRPC stubs `pkg/plugin/proto/v1`, out-of-process gRPC host `DialGRPC` + `examples/grpc-plugin`), `internal/redact` (100% cov + fuzz), `internal/store` (SQLite + live Postgres 16/17), `internal/ledger` (84.2% cov, SHA-256 chain) |
| M2: Kubernetes Plugin, EntityGraph, ChangeJournal, Drain Logs | **Done** | `internal/graph` (76.7% cov, `RootOwner`), `internal/logs` (92.5% cov + Drain fuzz), `plugins/kubernetes` (75.3% cov: informers, typed `rollout`/`resource_change`/`config_rollout`/`config_hash`/`secret_hash`, `uses_config` relations, `SentinelPolicy` CR dynamic watcher, rollback/scale/restart/undo) |
| M3: Detection & Statistical Baselines | **Done** | `internal/detect` (76.5% cov: zero-cold-start hard/probe signals + 3-hop neighborhood change correlation + seasonal Gamma-Poisson baselines) |
| M4: CEL Policy Engine, Actor, Generic GitOps YAML Adapters | **Done** | `internal/policy` (79.6% cov + CEL fuzz: `HotEngine` supporting live namespace-scoped `SentinelPolicy` CRs while base `deny` rules always win), `plugins/gitops` (embedded Argo CD, Flux, Helm YAML adapters + live `DynamicPatchClient` wired into `cmd/sentinel`), `internal/actor` (76.4% cov) |
| M5: Multi-Signal Verification & Synthetic Prober | **Done** | `plugins/prober` (82.1% cov: continuous background probe loop, real measured user RPS from `/stats` excluding Sentinel's own probes, live `CollectSnapshot`), `internal/verify` (88.0% cov: readiness gate, strict real-traffic gate rejecting stopped loadgen / zero traffic, Mann-Whitney U, saturation leak detection) |
| M6: LLM Client & Investigation Agent | **Done** | `internal/llm` (67.6% cov), `internal/investigate` (83.0% cov: fast-path reflex blaming exact correlated deployment/config/resource change + multi-turn read-only LLM agent) |
| M7: Fix Agent, Image→Commit Resolver, Forge & MCP Bridge | **Done** | `internal/resolver` (87.8% cov), `pkg/plugin/mcp.go` (fail-closed allowlist), `internal/forge` (77.6% cov), `internal/fixagent` (82.1% cov) |
| M8: Sandbox & Independent Anti-Gaming Judge | **Done** | `plugins/sandbox` (75.0% cov: scrubbed-env local runner + **live-verified in-cluster K8s pod + Calico default-deny egress `NetworkPolicy`**), `internal/judge` (77.7% cov) |
| M9: Notifier, API/UI & Full CLI Wiring | **Done** | `internal/notify` (78.0% cov, live webhook-verified), `internal/engine` (81.2% cov, zero `k8s.io` imports, deduplication, autonomous short-horizon verification loop, undo), `internal/api` (87.5% cov, `/incidents`, `/changes`, `/ledger/verify`, `/approve`, `/undo`), `cmd/sentinel` |
| M10: Helm Chart, Dockerfile & CI | **Done** | `Dockerfile`, `charts/sentinel` (live one-command `helm install` verified in `kind`), `.github/workflows/ci-v3.yml` |

## True Black-Box E2E Suite (`test/blackbox`, GitHub Actions `kind` + Calico + Real Flux)

Verified in [CI run #53041273748](https://github.com/karimzakzouk/sentinel/actions/runs/53041273748) (job `164241093722`, 134.95s, 0 failures, 0 skips).
Sentinel is built into a container image, `kind load`ed, and installed with a **single `helm install` command** (default `observe` mode globally; `auto` mode enabled per namespace via `SentinelPolicy` CRs; standard Helm values for `probes`, `verification`, `notify.webhookURL`). The test suite never imports or wires Sentinel internals — it only deploys/breaks workloads, runs real in-cluster traffic load generators, pushes real Git commits to an in-cluster Git Smart HTTP server reconciled by real Flux `source-controller` + `kustomize-controller`, and asserts strictly via Sentinel's REST API, Kubernetes state, and an in-cluster webhook receiver:

1. **`TestBlackBox_1_CrashLoopAutoRollbackAndBlameVsDecoy`** — **PASS (16.37s):** Auto-detects CrashLoopBackOff, blames `web-crash` rollout (ignoring nearby decoy Deployment & decoy ConfigMap changes), rolls back Deployment to healthy rev 1, verifies with real traffic, verifies SHA-256 ledger chain, and delivers webhook notification.
2. **`TestBlackBox_2_ReadyButErrorsUnderTraffic`** — **PASS (18.55s):** Workload passes `/healthz` readiness while returning HTTP 500 on `/checkout` under ~10 RPS loadgen; Prober detects error rate autonomously, rolls back, and verifies with real measured traffic.
3. **`TestBlackBox_3_ConfigMapChangeBlamed`** — **PASS (10.09s):** ConfigMap edit + rollout restart breaks pods; Sentinel's ChangeJournal blames exact `config_hash` on `web-cfg-cm` (not decoy ConfigMap).
4. **`TestBlackBox_4_OOMKilledAutoRollback`** — **PASS (8.09s):** Lowered memory limit (`16Mi`) triggers real kernel cgroup `OOMKilled`; Sentinel blames `resource_change`, rolls back to `128Mi` rev 1, and verifies.
5. **`TestBlackBox_5_ObserveModeNoAction`** — **PASS (8.54s):** Namespace without `SentinelPolicy` CR stays in `observe`; Sentinel records incident (`decision=observe`) and does NOT mutate Deployment.
6. **`TestBlackBox_6_ProtectedNamespaceDeny`** — **PASS (9.54s):** Even with a `SentinelPolicy` CR attempting `defaultMode: auto` in `db`, base `deny-protected-namespaces` wins (`decision=deny`) and Deployment is untouched.
7. **`TestBlackBox_7_ZeroTrafficSilencedFailsVerification`** — **PASS (25.16s):** Without a load generator (real user RPS = 0.0, excluding Sentinel's own probes), Sentinel rolls back the Deployment but **verification genuinely FAILS** (`state=escalated`, `verification.passed=false`).
8. **`TestBlackBox_8_RealFluxGitOpsSuspendRollbackAndUndo`** — **PASS (27.60s):** Real Flux `source-controller` + `kustomize-controller` reconcile a real Git commit (`MODE=crash`) from an in-cluster Git Smart HTTP server; Sentinel suspends Flux `Kustomization` (`spec.suspend=true`) before rollback so Flux does not revert it across its 10s reconciliation loop, and `POST /api/v1/incidents/{id}/undo` resumes Flux (`spec.suspend=false`).
9. **`TestBlackBox_9_LiveInClusterSandboxWithCalicoNetworkPolicy`** — **PASS (11.00s):** Runs `plugins/sandbox.K8sSandbox` live inside `kind` with Calico CNI; local command succeeds (`exit 0`) and outbound HTTP egress to in-cluster `webhook-sink` is **actually blocked by Calico** enforcing the `deny-all-egress` `NetworkPolicy`.

## Component Integration Tests (`test/e2e`)
- `test/e2e/e2e_test.go` (7 tests covering scenarios a–i, including Fix Agent + anti-gaming Judge with a test-double LLM) is retained as a **component integration test suite** running against a real `kind` cluster (also PASS in [run #53041273748](https://github.com/karimzakzouk/sentinel/actions/runs/53041273748)).

## Real Production Bugs Caught & Fixed by Black-Box Testing
1. **`defaultMode: observe` bypassed base `deny` rules and scoped `SentinelPolicy` CRs** (`internal/policy/policy.go`) — fixed so `deny` rules always evaluate first and namespace-scoped `SentinelPolicy` CRs override global `observe` only for their namespace.
2. **Sentinel's own synthetic probes inflated measured user traffic RPS** (`plugins/prober/prober.go`) — fixed by tracking `probesSinceScrape` and subtracting Sentinel's own probe count from `/stats` request deltas.
3. **Pre-deployment probe DNS errors polluted the initial live error-rate window** (`plugins/prober/prober.go`) — fixed by resetting `st.samples` on the first healthy response and requiring the current probe to fail before emitting `SignalProbeFailure`.
4. **Short `dt` scrapes in `CollectSnapshot` clobbered `tickTarget`'s 2s RPS measurement** (`plugins/prober/prober.go`) — fixed by enforcing a minimum scrape window (`min(1s, interval/2)`).
5. **K8s sandbox pod `RunAsNonRoot: true` lacked explicit `RunAsUser`** (`plugins/sandbox/k8s.go`) — added `RunAsUser: 10001` and `ImagePullPolicy: PullIfNotPresent` so standard non-USER-specified images run cleanly in real Kubernetes.

## Code, Test & Coverage Metrics
- **Production Go LOC (excl. generated proto & test helpers):** 8,312 (+ 2,655 generated proto LOC)
- **Test Go LOC:** 4,791
- **Tests:** 54 unit/integration tests + 7 component integration tests (`test/e2e`) + 9 true black-box E2E tests (`test/blackbox`) + 3 fuzz targets
- **Per-Package Statement Coverage (`go test -race -count=1 -cover ./...`, with live Postgres):**
  - `pkg/core`: 100.0% | `internal/redact`: 100.0% | `internal/logs`: 92.5% | `internal/verify`: 88.0% | `internal/resolver`: 87.8% | `internal/api`: 87.5% | `internal/ledger`: 84.2% | `internal/investigate`: 83.0% | `internal/fixagent`: 82.1% | `plugins/prober`: 82.1% | `internal/engine`: 81.2% | `internal/policy`: 79.6% | `internal/notify`: 78.0% | `internal/judge`: 77.7% | `internal/forge`: 77.6% | `pkg/plugin`: 77.3% | `internal/graph`: 76.7% | `internal/detect`: 76.5% | `internal/actor`: 76.4% | `plugins/kubernetes`: 75.3% | `plugins/sandbox`: 75.0% | `internal/llm`: 67.6% | `internal/store`: 65.1% | `plugins/gitops`: 62.8% | `internal/config`: 62.5%

## Honest Remaining Items
1. **Local box container runtime:** This Linux sandbox lacks kernel/cgroup privileges for Docker/kind, so real-cluster E2E runs in GitHub Actions (`ubuntu-latest` + `kind` + Calico).
2. **Argo CD live controller E2E:** Real Flux controllers (`source-controller` + `kustomize-controller`) are live-tested end-to-end; Argo CD's YAML adapter is unit-tested against `PatchClient` and not yet live-installed in CI.
3. **Live paid cloud LLM & Forge PR E2E:** Fix Agent + anti-gaming Judge is tested in `test/e2e` with an explicit test-double LLM; live OpenAI/Anthropic + live GitHub PR creation require deploy-time API credentials.
