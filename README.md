# Sentinel v3

**An always-on AI engineer that fixes production incidents.**

Sentinel lives inside your infrastructure as a single self-hosted Go binary, installed with one Helm command and zero external dependencies. It starts in **observe (watch-only)** mode.

When something breaks:
**Notice → Think → Ask Permission (CEL Policy) → Act (Typed + Undo) → Prove (Multi-Signal + 2 Horizons) → Fix Cause (Sealed Anti-Gaming Sandbox → PR) → Record (Hash-Chained Ledger).**

## Install

One command, on any cluster your `kubectl` can reach (needs `helm` 3.8+ and `kubectl`):

```sh
helm install sentinel oci://ghcr.io/karimzakzouk/charts/sentinel -n sentinel --create-namespace
```

That is all. No values file, no image loading, no database, no keys. Sentinel starts in **observe (watch-only)** mode, watches every namespace, stores its state in embedded SQLite on a small PVC, and opens incidents for crashes and failures it sees. Nothing else has to be configured for detection to work.

Or the wrapper script, which runs the same command (and upgrades an existing install):

```sh
curl -fsSL https://raw.githubusercontent.com/karimzakzouk/sentinel/v3/scripts/install.sh | sh
```

See what it found:

```sh
kubectl -n sentinel rollout status deploy/sentinel-sentinel
kubectl -n sentinel port-forward svc/sentinel-sentinel 8080:8080
# dashboard  http://localhost:8080/
# incidents  http://localhost:8080/api/v1/incidents
# features   http://localhost:8080/api/v1/status
kubectl -n sentinel exec deploy/sentinel-sentinel -- sentinel incidents
```

### What is off until you add it

Detection works with nothing configured. `kubectl -n sentinel logs deploy/sentinel-sentinel | grep feature` (and `GET /api/v1/status`) lists each optional feature, whether it is on, and how to turn it on:

| Feature | Needs | How to enable |
|---|---|---|
| Detection | nothing | on by default |
| LLM investigation and fix writing | an LLM API key | `kubectl -n sentinel create secret generic sentinel-secrets --from-literal=OPENAI_API_KEY=...` then `helm upgrade sentinel oci://ghcr.io/karimzakzouk/charts/sentinel -n sentinel --reuse-values --set secrets.envFrom={sentinel-secrets}` |
| Fix pull requests | the LLM key plus a git token | add `--from-literal=GITHUB_TOKEN=...` to the same Secret |
| Notifications | a webhook or Slack webhook | `--set notify.webhookURL=...` |
| Rollbacks / GitOps writes | opt-in RBAC | `--set rbac.enableMitigationWrites=true --set rbac.targetNamespaces={ns}` (still observe mode until policy allows actions) |

### What gets installed from where

- Chart: `oci://ghcr.io/karimzakzouk/charts/sentinel` (public). With no `--version`, Helm installs the newest non-pre-release chart; v3 charts are versioned `3.0.<n>`, above the old `0.1.0` chart of the previous architecture.
- Image: `ghcr.io/karimzakzouk/sentinel`, linux/amd64 and linux/arm64, tagged `3.0.0-alpha` and `sha-<commit>`. Each published chart pins the image to the `sha-<commit>` it was built with.
- Both are published by `.github/workflows/publish-v3.yml` on every push to `v3`, which then runs the **Fresh install (published artifacts only)** job: a brand-new kind cluster, the exact command above with no overrides, and an injected crash that must be detected.

## Architecture

- **General Core, Specific Plugins:** The core understands only six generic concepts (`Entity`, `Signal`, `Change`, `Action`, `Check`, `Sandbox`). Kubernetes, Argo CD, Flux, Helm, SQLite, Slack, and GitHub are plugins over one open contract (Go interfaces, gRPC, MCP, and declarative YAML adapters).
- **Clear Split of Roles:** Statistics & rules handle fast detection and reflexes; the LLM handles investigation and fixes; deterministic CEL policy permits actions; independent verification & anti-gaming Judge prove results.
- **100% Swappable:** Embedded SQLite → Postgres/RDS via DSN; K8s API + logs → Prometheus/OTel/eBPF; OpenAI/Anthropic/local models; in-cluster sandbox → CI runner.

## Specification

- [01 — Overview](docs/spec/01-overview.md)
- [02 — Architecture](docs/spec/02-architecture.md)
- [03 — Core Types](docs/spec/03-core-types.md)
- [04 — Plugin Contract](docs/spec/04-plugin-contract.md)
- [05 — Subsystems](docs/spec/05-subsystems.md)
- [06 — Configuration & Security](docs/spec/06-config-and-security.md)
- [07 — Milestones & Testing](docs/spec/07-milestones-and-testing.md)
- [Build Status](docs/spec/STATUS.md)
