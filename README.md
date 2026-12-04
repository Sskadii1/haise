# HAISE V9 — Hybrid Adaptive Intelligence & Software Engineering Infrastructure

HAISE is a lightweight, distributed, provider-agnostic, mobile-first AI engineering control plane designed to run durably within an **8GB RAM** control-plane envelope (Node B Lenovo Legion 5) while isolating agent execution and verifying changes with deterministic evidence.

> **Current Implementation Status:** **Phase P0 (Upstream & Environment Audit)** and **Phase P1 (Minimal Working Runtime MVP)** are complete and verified (`23/23` `-race` tests + live E2E smoke test passing). Phases **P2–P9** are planned.

---

## Core Architecture & Measured Footprint

- **Control Plane Binary (`cmd/haise`):** Single `17 MB` Go binary embedding the mobile-first web dashboard (`internal/ui`) and pure-Go SQLite WAL persistence (`modernc.org/sqlite v1.64.0`) — zero external DB daemons (`dolt`, `postgres`, `redis`) required.
- **Measured Memory on 7.8 GiB Linux Host (`devbox`):**
  - **Idle `VmRSS`:** `13.47 MB` (`13,732 KiB`, target `< 150 MB`)
  - **Active `VmRSS`:** `16.83 MB` (`17,144 KiB`, target `< 300 MB`)
- **Orthogonal Abstractions (`internal/provider`):**
  - `IntelligenceProvider`: `mock` (deterministic tests/smoke), plus external CLI adapters & readiness probes for `cli-codex` (`codex`), `cli-antigravity` (`agy`), and `cli-copilot` (`copilot`).
  - `ComputeProvider`: `local-compute` (Linux CPU/RAM/RSS/GPU discovery, detached `git worktree` isolation, `Setpgid` process-group cleanup, SHA-256 patch artifact hashing).
- **Deterministic Governance (`internal/domain`, `internal/policy`, `internal/mast`, `internal/store`):**
  - 18-state task lifecycle with trivial fast-path & complex Dual-Sublead commit-reveal states.
  - Monotonic `lease_token` fencing rejecting stale worker evidence or transitions (`ErrStaleLease`).
  - MAST failure detectors (`FM-1.1`, `FM-1.3` loop halting, `FM-3.1` premature completion, `FM-3.2`).
  - Policy enforcement blocking `0.0.0.0`/public binds, `client_only` persistent servers, automatic account rotation, and Supervisor bypass of mandatory human approval gates.

---

## Quickstart

```bash
# Build and inspect local hardware, toolchains, and provider blockers
go build -o bin/haise ./cmd/haise
./bin/haise doctor

# Run all race-enabled unit and integration tests
go test -v -race -count=1 ./...

# Start the single-node control plane + mobile dashboard on loopback
./bin/haise serve --listen 127.0.0.1:8372 --data-dir ~/.haise --workers 2

# Register a repository, submit a task, inspect diff/evidence, and approve
./bin/haise project add --name demo --repo /abs/path/to/repo --verify-cmd "go test ./..." --require-approval
./bin/haise task submit --project demo --title "Add feature" --complexity complex --provider mock --require-approval
./bin/haise task diff <task-id>
./bin/haise task evidence <task-id>
./bin/haise task approve <task-id> --reason "Verified"
```

Open `http://127.0.0.1:8372/` in a desktop or mobile browser for live SSE status, Task/Progress ledgers, Sublead commitments, colorized Git diffs, verification hashes, and approval controls.

---

## Documentation Index

- [PROJECT_MEMORY.md](PROJECT_MEMORY.md) — Milestone progress, exact measurements, blockers, and next phase
- [docs/UPSTREAM_AUDIT.md](docs/UPSTREAM_AUDIT.md) — P0 evaluation of Gas City, 10 reference repos, 6 research papers, and GO/NO-GO decision
- [docs/UPSTREAM_MANIFEST.md](docs/UPSTREAM_MANIFEST.md) — Pinned upstream commit SHAs, dates, licenses, and Go dependencies
- [docs/CAPABILITY_MATRIX.md](docs/CAPABILITY_MATRIX.md) — Verified capability classification matrix
- [docs/ARCHITECTURE.md](docs/ARCHITECTURE.md) — Component boundaries, state machine, fencing, and commit-reveal design
- [docs/THREAT_MODEL.md](docs/THREAT_MODEL.md) — Security controls, network bind policy, redaction, and residual P3–P8 risks
- [docs/HARDWARE_INVENTORY.md](docs/HARDWARE_INVENTORY.md) — Verified `devbox` specs and personal/Colab node roles
- [docs/RESOURCE_POLICY.md](docs/RESOURCE_POLICY.md) — Memory, concurrency, loop, quota, and Colab CU policies
- [docs/IMPLEMENTATION_ROADMAP.md](docs/IMPLEMENTATION_ROADMAP.md) — Phase P0–P9 roadmap and completion gates
- [docs/BENCHMARK_PROTOCOL.md](docs/BENCHMARK_PROTOCOL.md) — P6 Supervisor harness and P9 controlled 7-config ablation plan
- [docs/TEST_EVIDENCE.md](docs/TEST_EVIDENCE.md) — Exact `-race` test results, `doctor` probe, and E2E RSS verification
- [docs/DEPLOYMENT.md](docs/DEPLOYMENT.md) — Local loopback and Tailscale deployment instructions

---

## Unresolved Limitations & Blockers (Current Environment)

1. **External CLIs (`CONFIG_BLOCKER` on `devbox`):** `codex`, `agy`, `copilot`, `colab`, `tailscale`, `llama-cli`, and `n8n` are not installed on `devbox`, so `haise doctor` accurately reports them unavailable rather than simulating execution.
2. **Phases P2–P9 Pending:** Live cross-provider Sublead debate (P2), elastic multi-worker pool & container sandboxes (P3), cross-node Tailscale execution (P4), Colab CLI integration (P5), `llama.cpp` Supervisor benchmarks (P6), mobile notifications (P7), security/MMO workflows (P8), and controlled ablation benchmarks (P9) remain to be implemented.
3. **No Performance Claims Yet:** Published results from `SWE-Debate`, `BOAD`, and `SWE-Gym` are not claimed for HAISE prior to Phase P9 controlled evaluation.