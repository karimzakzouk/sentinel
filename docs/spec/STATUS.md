# Sentinel v3 — Build Status

> Updated honestly on 2027-01-01 (Africa/Cairo) after completing the live Groq LLM + Anti-Gaming Judge + Real GitHub PR E2E pass and adding the live Argo CD core scenario to the true black-box E2E suite. All 5 CI jobs run on pushes to `v3`: Unit/Race/Lint/Fuzz, Live PostgreSQL 16 Integration, Component Integration E2E, **True Black-Box E2E (kind + Calico + Real Flux + Real Argo CD + Single Helm Install)**, and **Live Groq LLM Fix Agent + Anti-Gaming Judge + Real PR E2E** (gated to pushes on `v3`, never on forked PRs).

## Milestone Matrix

| Milestone | Status | Verification & Notes |
|---|---|---|
| M0: Specification & Proto | **Done** | Full spec in `docs/spec/01-overview.md`–`07-milestones-and-testing.md`, `proto/sentinel/plugin/v1/plugin.proto`, `Makefile` (`proto`, `build`, `test`, `lint`, `fuzz`) |
| M1: Core, Store, Ledger, Config, Plugin Registry & gRPC Host | **Done** | `pkg/core` (100% cov, zero `k8s.io` imports), `pkg/plugin` (77.3% cov: Registry, YAML adapter loader, MCP allowlist client, generated gRPC stubs `pkg/plugin/proto/v1`, out-of-process gRPC host `DialGRPC` + `examples/grpc-plugin`), `internal/redact` (100% cov + fuzz), `internal/store` (SQLite + live Postgres 16/17), `internal/ledger` (84.2% cov, SHA-256 chain) |
| M2: Kubernetes Plugin, EntityGraph, ChangeJournal, Drain Logs | **Done** | `internal/graph` (76.7% cov, `RootOwner`), `internal/logs` (92.5% cov + Drain fuzz), `plugins/kubernetes` (75.3% cov: informers, typed `rollout`/`resource_change`/`config_rollout`/`config_hash`/`secret_hash`, `uses_config` relations, `SentinelPolicy` CR dynamic watcher, pod log capture for fix pipeline, rollback/scale/restart/undo) |
| M3: Detection & Statistical Baselines | **Done** | `internal/detect` (76.5% cov: zero-cold-start hard/probe signals + 3-hop neighborhood change correlation + seasonal Gamma-Poisson baselines) |
| M4: CEL Policy Engine, Actor, Generic GitOps YAML Adapters | **Done** | `internal/policy` (79.6% cov + CEL fuzz: `HotEngine` supporting live namespace-scoped `SentinelPolicy` CRs while base `deny` rules always win), `plugins/gitops` (embedded Argo CD, Flux, Helm YAML adapters + generic `OwnerLookupClient` supporting multi-label, `nameSplitBefore`, `ObjectExists` anti-collision, and `statusResourcesPath` fallback — zero hardcoded `if argocd` in Go; live-verified against real Flux and real Argo CD), `internal/actor` (76.4% cov) |
| M5: Multi-Signal Verification & Synthetic Prober | **Done** | `plugins/prober` (82.1% cov: continuous background probe loop, real measured user RPS from `/stats` excluding Sentinel's own probes, live `CollectSnapshot`), `internal/verify` (88.0% cov: readiness gate, strict real-traffic gate rejecting stopped loadgen / zero traffic, Mann-Whitney U, saturation leak detection) |
| M6: LLM Client & Investigation Agent | **Done** | `internal/llm` (OpenAI-compatible client with 429 exponential backoff + token/USD budget tracking; configurable `baseURL` and `model`, live-verified against Groq `https://api.groq.com/openai/v1` + `openai/gpt-oss-120b`), `internal/investigate` (83.0% cov: fast-path reflex blaming exact correlated deployment/config/resource change + multi-turn read-only LLM agent) |
| M7: Fix Agent, Image→Commit Resolver, Forge & MCP Bridge | **Done** | `internal/resolver` (87.8% cov, OCI revision label + repo map), `pkg/plugin/mcp.go` (fail-closed allowlist), `internal/forge` (77.6% cov, live GitHub PR creation + verification tier labeling), `internal/fixagent` (82.1% cov, live-verified end-to-end with real Groq LLM) |
| M8: Sandbox & Independent Anti-Gaming Judge | **Done** | `plugins/sandbox` (75.0% cov: scrubbed-env local runner + **live-verified in-cluster K8s pod + Calico default-deny egress `NetworkPolicy`**), `internal/judge` (77.7% cov: differential base-fails/patch-passes + frozen existing tests + diff critic; deterministic anti-tampering negative unit tests + live-verified against real LLM patches) |
| M9: Notifier, API/UI & Full CLI Wiring | **Done** | `internal/notify` (78.0% cov, live webhook-verified), `internal/engine` (81.2% cov, zero `k8s.io` imports, deduplication, autonomous short-horizon verification loop, post-verification Fix Pipeline, undo), `internal/api` (87.5% cov, `/incidents`, `/changes`, `/ledger/verify`, `/approve`, `/undo`), `cmd/sentinel` |
| M10: Helm Chart, Dockerfile & CI | **Done** | `Dockerfile` (Go 1.24 + git runtime for in-cluster sandboxed test runs), `charts/sentinel` (live one-command `helm install` verified in `kind`, including configurable `llm.*`, `forge.*`, `serviceRepoMap`), `.github/workflows/ci-v3.yml` |

## Live Groq LLM Fix Agent + Anti-Gaming Judge + Real GitHub PR E2E (`test/livefix`)

- **Fixture repo:** [`karimzakzouk/sentinel-fixture`](https://github.com/karimzakzouk/sentinel-fixture) — small Go checkout microservice with OCI `org.opencontainers.image.source` and `org.opencontainers.image.revision` labels, healthy tag `v1` (`f991081`), and buggy tag `v2` (`77b2cb1`) with a real latent nil-pointer dereference in `checkout.ApplyDiscount` when `LookupCoupon(code)` returns `nil` on an unknown coupon (`/healthz` stays 200 and existing unit tests pass on `v2`, while `/checkout?coupon=UNKNOWN` panics with HTTP 500).
- **Real LLM:** Groq OpenAI-compatible API (`https://api.groq.com/openai/v1`), model `openai/gpt-oss-120b` (configured via Helm values, never hardcoded).
- **CI Secrets Note:** Encrypted GitHub Actions repository secrets configured on `karimzakzouk/sentinel`:
  - `GROQ_API_KEY`: Groq API key for the live LLM fix job.
  - `SENTINEL_FORGE_TOKEN`: GitHub token (stored from `$GITHUB_SENTINEL_TOKEN`) used solely by the gated `live-groq-fix-pr` job (runs **only** on `push` to `refs/heads/v3`, never on forked PRs) so Sentinel can push a fix branch and open a real PR on `karimzakzouk/sentinel-fixture`.
- **Verified Real End-to-End Runs (no test-double):**
  - First green live run: [CI run #53052770635](https://github.com/karimzakzouk/sentinel/actions/runs/53052770635) → Real PR [`karimzakzouk/sentinel-fixture#1`](https://github.com/karimzakzouk/sentinel-fixture/pull/1) (`tier_a_sealed_differential`, **1 attempt**, `15,585` tokens, est. `$0.0569`).
  - Subsequent live runs also verified the honest multi-attempt Judge rejection → feedback → retry loop (e.g. [`sentinel-fixture#2`](https://github.com/karimzakzouk/sentinel-fixture/pull/2) in 3 attempts, [`sentinel-fixture#3`](https://github.com/karimzakzouk/sentinel-fixture/pull/3) in 1 attempt, [`sentinel-fixture#4`](https://github.com/karimzakzouk/sentinel-fixture/pull/4) in 2 attempts).
  - **Outside assertions verified on every run:** PR exists and is labeled `tier_a_sealed_differential`; PR diff modifies `checkout/checkout.go` (adds nil guard) and adds a new differential repro test (`checkout/checkout_unknown_test.go`), and does **not** touch existing frozen `checkout/checkout_test.go`; SHA-256 Ledger records `judgment_approved` with full base-panic output (matching incident signature) and patched-pass output plus token/cost totals.
  - **Negative anti-tampering check:** Deterministic unit test `TestJudgeAntiGamingAndGenuineTierAProof` in `internal/judge` continues to verify the Judge rejects fake passing tests and tampered test files.

## True Black-Box E2E Suite (`test/blackbox`, GitHub Actions `kind` + Calico + Real Flux + Real Argo CD)

Sentinel is built into a container image, `kind load`ed, and installed with a **single `helm install` command** (default `observe` mode globally; `auto` mode enabled per namespace via `SentinelPolicy` CRs). All **10** black-box scenarios run against real controllers, real traffic loadgens, and real in-cluster Git commits (verified in [CI run #53057951932](https://github.com/karimzakzouk/sentinel/actions/runs/53057951932), 153.45s, 0 failures, 0 skips):

1. **`TestBlackBox_1_CrashLoopAutoRollbackAndBlameVsDecoy`** — Auto-detects CrashLoopBackOff, blames exact rollout over decoy Deployment & ConfigMap, rolls back, verifies with real traffic, verifies SHA-256 ledger chain, delivers webhook.
2. **`TestBlackBox_2_ReadyButErrorsUnderTraffic`** — Passes `/healthz` readiness while returning HTTP 500 on `/checkout` under ~10 RPS loadgen; Prober detects error rate, rolls back, verifies.
3. **`TestBlackBox_3_ConfigMapChangeBlamed`** — ConfigMap edit + rollout restart breaks pods; ChangeJournal blames exact `config_hash` on `web-cfg-cm` (not decoy).
4. **`TestBlackBox_4_OOMKilledAutoRollback`** — Lowered memory limit (`16Mi`) triggers real kernel cgroup `OOMKilled`; Sentinel blames `resource_change`, rolls back to `128Mi`, verifies.
5. **`TestBlackBox_5_ObserveModeNoAction`** — Namespace without `SentinelPolicy` CR stays in `observe`; incident recorded, Deployment untouched.
6. **`TestBlackBox_6_ProtectedNamespaceDeny`** — Base `deny-protected-namespaces` wins even if a `SentinelPolicy` CR attempts `defaultMode: auto` in `db`.
7. **`TestBlackBox_7_ZeroTrafficSilencedFailsVerification`** — Without loadgen (real user RPS = 0.0, excluding Sentinel's own probes), verification genuinely FAILS (`state=escalated`, `verification.passed=false`).
8. **`TestBlackBox_8_RealFluxGitOpsSuspendRollbackAndUndo`** — Real Flux `source-controller` + `kustomize-controller` reconcile a real broken Git commit; Sentinel suspends Flux `Kustomization` (`spec.suspend=true`) before rollback, Deployment stays healthy across Flux's 10s sync loop, and `POST /undo` resumes Flux (`spec.suspend=false`).
9. **`TestBlackBox_9_LiveInClusterSandboxWithCalicoNetworkPolicy`** — Runs `plugins/sandbox.K8sSandbox` live inside `kind` with Calico CNI; local command succeeds and outbound HTTP egress is **actually blocked by Calico** enforcing `deny-all-egress`.
10. **`TestBlackBox_10_RealArgoCDAutoSyncPauseRollbackAndUndo`** — Real Argo CD core (`argocd-application-controller` + `argocd-repo-server`, unmodified default Argo CD 2.x label tracking `app.kubernetes.io/instance`) reconciles a real broken Git commit from the in-cluster Git server; Sentinel pauses Argo CD auto-sync (`spec.syncPolicy.automated: null`) before rollback, Deployment stays healthy across Argo CD's 10s reconciliation interval (Argo CD does NOT self-heal it back), and `POST /undo` resumes auto-sync (`prune: true, selfHeal: true`). Unit tests additionally cover Argo CD 3.x annotation tracking (`argocd.argoproj.io/tracking-id`), `status.resources` fallback, and Helm `app.kubernetes.io/instance` non-collision.

## Component Integration Tests (`test/e2e`)
- `test/e2e/e2e_test.go` (7 tests covering scenarios a–i, including Fix Agent + anti-gaming Judge with a deterministic test-double LLM) is retained as a fast component integration test suite against `kind`.

## Real Production Bugs Caught & Fixed by Black-Box & Live Testing
1. **`defaultMode: observe` bypassed base `deny` rules and scoped `SentinelPolicy` CRs** (`internal/policy/policy.go`).
2. **Sentinel's own synthetic probes inflated measured user traffic RPS** (`plugins/prober/prober.go`).
3. **Pre-deployment probe DNS errors polluted the initial live error-rate window** (`plugins/prober/prober.go`).
4. **Short `dt` scrapes in `CollectSnapshot` clobbered `tickTarget`'s 2s RPS measurement** (`plugins/prober/prober.go`).
5. **K8s sandbox pod `RunAsNonRoot: true` lacked explicit `RunAsUser`** (`plugins/sandbox/k8s.go`).
6. **Argo CD 2.x default `app.kubernetes.io/instance` label vs 3.x `argocd.argoproj.io/tracking-id` annotation** (`pkg/plugin/adapter.go`, `plugins/gitops/adapters.go`, `plugins/gitops/k8s_patcher.go`, `plugins/gitops/adapters/argocd.yaml`) — solved generically via data-driven YAML `nameFromLabels`, `nameSplitBefore`, `ObjectExists` verification (preventing Helm collisions), and `statusResourcesPath` fallback.
7. **Judge `copyDir` flaked on transient `.git/objects/maintenance.lock` files** (`internal/judge/judge.go`) — fixed by ignoring `os.IsNotExist` during directory walk/open.

## Honest Remaining Items
1. **Local box container runtime:** This Linux sandbox lacks kernel/cgroup privileges for Docker/kind, so real-cluster E2E runs in GitHub Actions (`ubuntu-latest` + `kind` + Calico).
2. **Live Argo CD annotation-tracking dual-Application test:** Live E2E runs vanilla Argo CD 2.x default label tracking (`app.kubernetes.io/instance`); annotation tracking (`argocd.argoproj.io/tracking-id`) and `status.resources` fallback are unit-tested against `DynamicPatchClient`.
3. **Multi-provider live LLM matrix:** Live CI proves Groq OpenAI-compatible (`openai/gpt-oss-120b`); Anthropic native and other OpenAI-compatible providers are covered by unit tests in `internal/llm`.
