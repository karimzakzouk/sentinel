# Sentinel v3

**An always-on AI engineer that fixes production incidents.**

Sentinel lives inside your infrastructure as a single self-hosted Go binary, installed with one Helm command and zero external dependencies. It starts in **observe (watch-only)** mode.

When something breaks:
**Notice → Think → Ask Permission (CEL Policy) → Act (Typed + Undo) → Prove (Multi-Signal + 2 Horizons) → Fix Cause (Sealed Anti-Gaming Sandbox → PR) → Record (Hash-Chained Ledger).**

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
