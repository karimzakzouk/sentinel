# Sentinel v3 — Product & Architecture Overview

## What Sentinel Is

**Sentinel is an always-on AI engineer that fixes production incidents.**

It lives inside your infrastructure as a single self-hosted Go binary, installed with one Helm command and zero external dependencies. It starts in **observe (watch-only)** mode so teams can trust what it sees before granting it write permissions.

When something breaks in production, Sentinel runs a closed, auditable loop:

1. **Notice** — Continuously watches entities, changes, and signals across the environment.
2. **Think** — Investigates the incident using an LLM agent (or a deterministic fast-path reflex for obvious fresh-rollout crashes), explicitly separating the **triggering change** (what turned the failure on) from the **latent root-cause defect** (what code actually needs to be fixed).
3. **Ask Permission** — Evaluates every proposed write action through a deterministic policy engine (CEL) at proposal, approval, and execution time. Policy never thinks; the LLM never bypasses policy.
4. **Act** — Executes a safe, typed action from a catalog with preview/dry-run, idempotency key, verification hook, and undo (e.g., pause GitOps + rollback ReplicaSet, scale, flip a flag).
5. **Prove** — Independently verifies that the service is actually healthy—not silenced or starved of traffic—using real traffic or built-in synthetic probes, statistical comparison against baseline, and two watch horizons (short 5–15 min + long 1–7 days).
6. **Fix the Cause** — Clones the offending repository at the exact running commit, writes a minimal fix and reproduction test, and submits it to an **independent anti-gaming Judge** inside a sealed sandbox. Opens a PR labeled with its exact verification tier.
7. **Record** — Appends every observation, decision, policy verdict, action, verification result, and agent tool call to a tamper-evident, hash-chained audit ledger.

## Guiding Principles

- **Sell Specific, Build General.** v1 ships with a turnkey Kubernetes-first plugin bundle (Kubernetes, pod logs with Drain templating, Argo CD / Flux / Helm declarative adapters, Git/GitHub forge, Slack notifier, SQLite store, in-cluster sandbox, synthetic prober). Under the hood, the core knows nothing about Kubernetes—it operates strictly on six generic concepts (`Entity`, `Signal`, `Change`, `Action`, `Check`, `Sandbox`).
- **Clear Split of Roles.**
  - **Statistics & Rules** = fast detection and reflexes (milliseconds, zero LLM cost).
  - **LLM** = reasoning, root-cause investigation, action proposals, and code fixes.
  - **Policy** = deterministic permission gate (CEL / optional OPA).
  - **Verification & Judge** = independent proof, never controlled by the agent that proposed the change.
- **Zero-Dependency Default, 100% Swappable.** Every subsystem sits behind a narrow Go interface with a zero-dependency default (e.g., embedded SQLite → Postgres/RDS via DSN; K8s API + logs → Prometheus/OTel/eBPF; built-in in-cluster sandbox → CI runner or ephemeral env; built-in CEL → OPA).
- **No Hardcoded Integrations.** Ownership is discovered generically via Kubernetes `ownerReferences` and standard labels. Delivery tools (Argo CD, Flux, Helm, custom CD) are data-driven YAML adapters—never `if argocd / elif flux`. External tools plug in via gRPC plugins or MCP servers.
- **Honest Verification.** Every PR carries an explicit verification tier (Tier A/B/C) rather than pretending a unit test equals full production traffic replay.

## Free vs. Paid Architectural Seam

Sentinel v3 maintains a clean package boundary between the core open-source engine and team/enterprise capabilities (no licensing enforcement code is required in v3-alpha, just a clean interface seam):

- **Open-Source Core:** Continuous watching, entity graph, change journal, statistical + hard-signal detection, LLM investigation & explanation, CEL policy engine, typed rollback/mitigation actions, two-horizon verification, audit ledger.
- **Enterprise / Paid Seam:** Automated code-fix agent with sealed anti-gaming sandbox & PR creation, interactive Slack/Teams approval workflows, multi-cluster federation, SSO/RBAC, and historical incident analytics dashboard.

## Non-Goals

- Not a replacement for Prometheus, Datadog, or Grafana dashboards.
- Not an unconstrained "LLM with `kubectl`" shell wrapper.
- Not trying to clone stateful production databases in v1 sandboxes.
