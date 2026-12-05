# HAISE V9 — Hybrid Adaptive Intelligence & Software Engineering Infrastructure

HAISE is a lightweight, distributed, provider-agnostic, mobile-first AI engineering control plane designed to run durably within an **8GB RAM** control-plane envelope (Node B Lenovo Legion 5) while isolating agent execution and verifying changes with deterministic evidence.

> **Current Implementation Status:** **Phase P0**, **Phase P1 (+ Hardening)**, **Phase P2 (`P2_CONDITIONAL_PASS`)**, and **Phase P2.5 Execution Security Hardening (`P25_CONDITIONAL_PASS`: `P25_SECURITY_MOCK_VALIDATED` + `P25_SANDBOX_VALIDATED` [`linux-ns`]; `docker` `SANDBOX_BLOCKER`; live CLIs `P25_BLOCKED` on `devbox`)** are complete (`69` top-level `-race` tests across `10` packages + `verify_p1_e2e.sh` + `verify_p2_e2e.sh` + `verify_p25_security.sh` passing). Phases **P3–P9** remain planned.

---

## Core Architecture & Measured Footprint

- **Control Plane Binary (`cmd/haise`):** Single `18 MB` Go binary (`haise 0.2.5-p25`) embedding the mobile-first web dashboard (`internal/ui`) and pure-Go SQLite WAL persistence (`modernc.org/sqlite v1.64.0`) — zero external DB daemons (`dolt`, `postgres`, `redis`) required.
- **Measured Memory on 7.8 GiB Linux Host (`devbox`):**
  - **Idle `VmRSS`:** `14.19 MB` (`14,464 KiB` `/proc` in P1 E2E; `14,372 KiB` in P2 E2E; `14,384 KiB` in P2.5 E2E; target `< 150 MB`)
  - **Active `VmRSS`:** `19.86 MB` (`20,320 KiB` `/proc` in P1 E2E; `18,540 KiB` in P2 E2E; `17,532 KiB` / `18,172 KiB` PeakTreeRSS in P2.5 E2E; target `< 300 MB`)
- **Orthogonal Abstractions & Fail-Closed Execution Security (`internal/provider`, `internal/execsec`):**
  - `IntelligenceProvider`: `mock` (symlink-safe edits), plus direct-argv (no-shell) per-provider credential-scoped CLI adapters & probes for `cli-codex` (`codex`), `cli-antigravity` (`agy`), and `cli-copilot` (`copilot`).
  - `ComputeProvider` + `execsec` (`haise.exec.v1`): Zero `sh -lc` execution; allowlisted operation IDs & banned toolchain flags; symlink-safe workspace containment; fail-closed `docker` / `linux-ns` (`unshare` + `pivot_root` + ro rootfs + `CLONE_NEWNET` + `uid=65534` + `setpriv` + `prlimit`) isolation; hardened Git invocations (`NewHardenedGitCmd`); SHA-256 diff artifacts.
- **Evidence-Grounded Dual-Sublead & Deterministic Governance (`internal/debate`, `internal/domain`, `internal/policy`, `internal/mast`, `internal/store`, `internal/redact`):**
  - Peer Dual-Sublead blind commit-reveal (`sublead_a` / `sublead_b`, canonical SHA-256 commitments, metadata-only blind events, atomic reveal).
  - `haise.p2.v1` structured debate, baseline commit provenance checks (`Provenance != Semantic Proof`), sandboxed `VerificationRequest` settlement (`TrustUntrustedModel`, `NetworkNone`, `ReadOnlyWorkspace`), anti-false-consensus & DAG cycle-rejecting plan synthesis.
  - Mandatory bearer auth across all binds (`<dataDir>/auth.token` mode `0600`), SQLite Schema v3 evidence integrity (`operation_id`, `spec_sha256`, `execution_backend`, `blocked`), bound human approval (`BaselineCommit`, `ArtifactHash`, `PlanHash`, `LeaseToken`, `blocked = 0`), expanded secret redaction, monotonic `lease_token` fencing, and MAST failure guards.

---

## Quickstart

```bash
# Build and inspect local hardware, toolchains, and provider blockers
go build -o bin/haise ./cmd/haise
./bin/haise doctor

# Run all race-enabled unit and integration tests
go test -v -race -count=1 ./...

# Start the single-node control plane + mobile dashboard on loopback (auto-generates ~/.haise/auth.token mode 0600)
./bin/haise serve --listen 127.0.0.1:8372 --data-dir ~/.haise --workers 2

# Register a repository, submit a task, inspect debate/diff/evidence, and approve with bindings
./bin/haise project add --name demo --repo /abs/path/to/repo --verify-cmd "go test ./..." --require-approval
./bin/haise task submit --project demo --title "Add feature" --complexity complex --provider mock --sublead-a-provider mock --sublead-b-provider mock --require-approval
./bin/haise task debate <task-id>
./bin/haise task diff <task-id>
./bin/haise task evidence <task-id>
./bin/haise task approve <task-id> --expected-commit <sha> --expected-artifact-hash <sha256> --reason "Verified"
```

Open `http://127.0.0.1:8372/` in a desktop or mobile browser (enter token from `~/.haise/auth.token`) for live SSE status, Task/Progress ledgers, Dual-Sublead debate rounds/telemetry, colorized Git diffs, verification hashes, and approval controls.

---

## Documentation Index

- [PROJECT_MEMORY.md](PROJECT_MEMORY.md) — Milestone progress, exact measurements, blockers, and next phase
- [docs/P25_EXECUTION_SURFACE_AUDIT.md](docs/P25_EXECUTION_SURFACE_AUDIT.md) — P2.5 audit and remediation matrix across all execution surfaces
- [docs/P25_EXECUTION_SECURITY_SPEC.md](docs/P25_EXECUTION_SECURITY_SPEC.md) — `haise.exec.v1` contract, allowlist/banned flags, sandbox backends, and Schema v3 spec
- [docs/P25_COMPLETION_REPORT.md](docs/P25_COMPLETION_REPORT.md) — Full P2.5 hardening verification results and separate `P25_*` classifications
- [docs/P2_DUAL_SUBLEAD_SPEC.md](docs/P2_DUAL_SUBLEAD_SPEC.md) — Peer Dual-Sublead design, commit-reveal, bounded policy, DAG synthesis, and research epistemic boundaries
- [docs/P2_EVIDENCE_PROTOCOL.md](docs/P2_EVIDENCE_PROTOCOL.md) — `haise.p2.v1` contracts, provenance validation vs semantic proof, claim lifecycle, and `VerificationRequest` settlement
- [docs/P2_FAILURE_MODEL.md](docs/P2_FAILURE_MODEL.md) — Blind-leak prevention, falsification checks, loop halts, lease fencing, approval bindings, and auth hardening
- [docs/P2_LIVE_PROVIDER_SETUP.md](docs/P2_LIVE_PROVIDER_SETUP.md) — `codex`/`agy`/`copilot` CLI profiles, ToS-compliant account isolation, and Node B/C validation guide
- [docs/P2_COMPLETION_REPORT.md](docs/P2_COMPLETION_REPORT.md) — Full P1 hardening + P2 verification results and `P2_CONDITIONAL_PASS` classification
- [docs/UPSTREAM_AUDIT.md](docs/UPSTREAM_AUDIT.md) — P0 evaluation of Gas City, 10 reference repos, 6 research papers, and GO/NO-GO decision
- [docs/UPSTREAM_MANIFEST.md](docs/UPSTREAM_MANIFEST.md) — Pinned upstream commit SHAs, dates, licenses, and Go dependencies
- [docs/CAPABILITY_MATRIX.md](docs/CAPABILITY_MATRIX.md) — Verified capability classification matrix
- [docs/ARCHITECTURE.md](docs/ARCHITECTURE.md) — Component boundaries, state machine, fencing, `execsec` sandbox boundary, and commit-reveal design
- [docs/THREAT_MODEL.md](docs/THREAT_MODEL.md) — Security controls, execution sandboxing, network bind policy, redaction, and residual P3–P8 risks
- [docs/HARDWARE_INVENTORY.md](docs/HARDWARE_INVENTORY.md) — Verified `devbox` specs and personal/Colab node roles
- [docs/RESOURCE_POLICY.md](docs/RESOURCE_POLICY.md) — Memory, concurrency, loop, quota, and Colab CU policies
- [docs/IMPLEMENTATION_ROADMAP.md](docs/IMPLEMENTATION_ROADMAP.md) — Phase P0–P9 roadmap and completion gates
- [docs/BENCHMARK_PROTOCOL.md](docs/BENCHMARK_PROTOCOL.md) — P6 Supervisor harness and P9 controlled 7-config ablation plan
- [docs/TEST_EVIDENCE.md](docs/TEST_EVIDENCE.md) — Exact `-race` test results, `doctor` probe, and E2E RSS verification
- [docs/DEPLOYMENT.md](docs/DEPLOYMENT.md) — Local loopback and Tailscale deployment instructions

---

## Unresolved Limitations & Blockers (Current Environment)

1. **External CLIs (`CONFIG_BLOCKER` / `P25_BLOCKED` on `devbox`):** `codex`, `agy`, `copilot`, `colab`, `tailscale`, `llama-cli`, and `n8n` are not installed on `devbox`, so `haise doctor` accurately reports them unavailable and live external CLI execution awaits Node B / Node C deployment.
2. **Docker Sandbox Image (`SANDBOX_BLOCKER` on `devbox`):** `docker engine 29.10.0` is reachable, but `HAISE_SANDBOX_DOCKER_IMAGE` is unset; `DockerSandboxBackend` fails closed while `LinuxNamespaceBackend` (`linux-ns`) provides `READY` (`P25_SANDBOX_VALIDATED`) OS isolation.
3. **Phases P3–P9 Pending:** Elastic multi-worker pool & role credit metrics (P3), cross-node Tailscale execution (P4), Colab CLI integration (P5), `llama.cpp` Supervisor benchmarks (P6), mobile notifications (P7), security/MMO workflows (P8), and controlled ablation benchmarks (P9) remain to be implemented.
4. **No Premature Performance Claims:** Published results from `SWE-Debate`, `BOAD`, and `SWE-Gym` motivate HAISE's design only and are not claimed for HAISE prior to Phase P9 controlled evaluation; token usage telemetry reports `UNKNOWN` unless reported by providers.