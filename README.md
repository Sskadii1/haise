# HAISE V9 — Hybrid Adaptive Intelligence & Software Engineering Infrastructure

HAISE is a lightweight, distributed, provider-agnostic, mobile-first AI engineering control plane designed to run durably within an **8GB RAM** control-plane envelope (Node B Lenovo Legion 5) while isolating agent execution and verifying changes with deterministic evidence.

> **Current Implementation Status:** **Phase P0**, **Phase P1 (+ Hardening)**, **Phase P2 (`P2_CONDITIONAL_PASS`)**, **Phase P2.5 Execution Security Hardening (`P25_CONDITIONAL_PASS`)**, and **Phase P3 Resource-Aware Elastic Worker Pool (`P3_CONDITIONAL_PASS`: `P3_MOCK_VALIDATED` + `P3_SANDBOX_VALIDATED` [`linux-ns`]; `docker` `SANDBOX_BLOCKER`; live CLIs `P3_BLOCKED` on `devbox`)** are complete (`114/114` runnable `-race` tests across `10` packages + `verify_p1_e2e.sh` + `verify_p2_e2e.sh` + `verify_p25_security.sh` + `verify_p3_e2e.sh` + `TestP3ControlledBenchmarkSuite` passing). Phases **P4–P9** remain planned.

---

## Core Architecture & Measured Footprint

- **Control Plane Binary (`cmd/haise`):** Single self-contained Go binary (`haise 0.3.0-p3`) embedding the mobile-first web dashboard (`internal/ui`) and pure-Go SQLite WAL persistence (`modernc.org/sqlite v1.64.0`) — zero external DB daemons (`dolt`, `postgres`, `redis`) required.
- **Measured Memory on 7.8 GiB Linux Host (`devbox`):**
  - **Idle `VmRSS`:** `16,464 KiB` `/proc` in P3 E2E (`16,592 KiB` P1 / `16,496 KiB` P2 / `16,664 KiB` P2.5; target `< 150 MB`)
  - **Active `VmRSS`:** `21,140 KiB` `/proc` in P3 E2E (`50,944 KiB` PeakTreeRSS during 4-child Diamond DAG `linux-ns` `go test`; `18.70–19.70 MiB` CP Peak RSS in controlled benchmarks; target `< 300 MB`)
- **Resource-Aware Elastic Worker Pool & Serialized Integration (`internal/controlplane/{governor,worker_pool,workspace_lineage,integrator,engine_p3}.go`, Schema v4):**
  - Materializes validated `SynthesizedEngineeringPlan.ImplementationTasks` into a durable SQLite DAG (`child_tasks`, `child_task_dependencies`, `child_attempts`, `integration_queue`, `integration_checkpoints`).
  - `ResourceGovernor` inspects live `/proc/meminfo`, host CPUs, process trees, and cgroup v2 (`memory.*`, `cpu.max`, `pids.*`), clamping CPU vs I/O concurrency independently (`cpu=2`, `io=4` on 2-vCPU `devbox`), reserving OS headroom, and preventing starvation.
  - Per-parent private candidate clones + transitive dependency bases (`refs/haise/depbase/...`), authorized-scope & symlink-safe patch extraction, serialized 3-way integration with sandboxed verification & automatic rollback, and crash/plan-reuse recovery.
- **Orthogonal Abstractions & Fail-Closed Execution Security (`internal/provider`, `internal/execsec`):**
  - `IntelligenceProvider`: `mock` (symlink-safe edits), plus direct-argv (no-shell) per-provider credential-scoped CLI adapters & probes for `cli-codex` (`codex`), `cli-antigravity` (`agy`), and `cli-copilot` (`copilot`).
  - `ComputeProvider` + `execsec` (`haise.exec.v1`): Zero `sh -lc` execution; allowlisted operation IDs & banned toolchain flags; symlink-safe workspace containment; fail-closed `docker` / `linux-ns` (`unshare` + `pivot_root` + ro rootfs + `CLONE_NEWNET` + `uid=65534` + `setpriv` + `prlimit`) isolation; hardened Git invocations (`NewHardenedGitCmd`); SHA-256 diff artifacts.
- **Evidence-Grounded Dual-Sublead & Deterministic Governance (`internal/debate`, `internal/domain`, `internal/policy`, `internal/mast`, `internal/store`, `internal/redact`):**
  - Peer Dual-Sublead blind commit-reveal (`sublead_a` / `sublead_b`, canonical SHA-256 commitments, metadata-only blind events, atomic reveal).
  - `haise.p2.v1` structured debate, baseline commit provenance checks (`Provenance != Semantic Proof`), sandboxed `VerificationRequest` settlement (`TrustUntrustedModel`, `NetworkNone`, `ReadOnlyWorkspace`), anti-false-consensus & DAG cycle-rejecting plan synthesis.
  - Mandatory bearer auth across all binds (`<dataDir>/auth.token` mode `0600`), SQLite Schema v3/v4 evidence integrity (`operation_id`, `spec_sha256`, `execution_backend`, `blocked`), bound human approval (`BaselineCommit`, `ArtifactHash`, `PlanHash`, `LeaseToken`, `blocked = 0`), expanded secret redaction, monotonic `lease_token` fencing, and MAST failure guards (`FM-1.1`..`FM-3.6`).

---

## Quickstart

```bash
# Build and inspect local hardware, toolchains, and provider blockers
go build -o bin/haise ./cmd/haise
./bin/haise doctor

# Run all race-enabled unit and integration tests
go test -v -race -count=1 ./...

# Start the single-node control plane + mobile dashboard on loopback (auto-generates ~/.haise/auth.token mode 0600)
./bin/haise serve --listen 127.0.0.1:8372 --data-dir ~/.haise --workers 4

# Register a repository, submit a complex DAG task, inspect pool/graph/debate/diff/evidence, and approve with bindings
./bin/haise project add --name demo --repo /abs/path/to/repo --verify-cmd "go test ./..." --require-approval
./bin/haise task submit --project demo --title "Add feature" --complexity complex --provider mock --sublead-a-provider mock --sublead-b-provider mock --require-approval
./bin/haise pool
./bin/haise task graph <task-id>
./bin/haise task debate <task-id>
./bin/haise task diff <task-id>
./bin/haise task evidence <task-id>
./bin/haise task approve <task-id> --expected-commit <sha> --expected-artifact-hash <sha256> --reason "Verified"
```

Open `http://127.0.0.1:8372/` in a desktop or mobile browser (enter token from `~/.haise/auth.token`) for live SSE status, **Adaptive Worker Pool & Resource Governor** telemetry, **Children & Integration** graph, Task/Progress ledgers, Dual-Sublead debate rounds, colorized Git diffs, verification hashes, and approval controls.

---

## Documentation Index

- [PROJECT_MEMORY.md](PROJECT_MEMORY.md) — Milestone progress, exact measurements, blockers, and next phase
- [docs/P3_WORKER_POOL_SPEC.md](docs/P3_WORKER_POOL_SPEC.md) — P3 bounded 1–4 worker pool, dynamic roles, Schema v4, and observability API/UI/CLI
- [docs/P3_RESOURCE_GOVERNOR.md](docs/P3_RESOURCE_GOVERNOR.md) — Live host + cgroup v2 inspection, headroom, CPU/I/O caps, starvation, and quota fairness
- [docs/P3_DEPENDENCY_EXECUTION.md](docs/P3_DEPENDENCY_EXECUTION.md) — Plan-to-graph materialization, transitive dependency base, and failure propagation
- [docs/P3_WORKSPACE_ISOLATION.md](docs/P3_WORKSPACE_ISOLATION.md) — Private candidate clones preserving user `main`, authorized scope, symlink safety, and test-tampering guards
- [docs/P3_INTEGRATION_PROTOCOL.md](docs/P3_INTEGRATION_PROTOCOL.md) — Serialized integration queue, sibling overlap detection, sandboxed verification, and rollback
- [docs/P3_FAILURE_RECOVERY.md](docs/P3_FAILURE_RECOVERY.md) — Crash/restart recovery, queue token synchronization, plan reuse, lease fencing, and P3 MAST detectors
- [docs/P3_BENCHMARK_RESULTS.md](docs/P3_BENCHMARK_RESULTS.md) — Controlled 1 vs 2 vs 4 worker benchmark results on `devbox` (`Workload A` & `Workload B`)
- [docs/P3_COMPLETION_REPORT.md](docs/P3_COMPLETION_REPORT.md) — Full Phase P3 verification results and `P3_CONDITIONAL_PASS` classification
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
- [docs/THREAT_MODEL.md](docs/THREAT_MODEL.md) — Security controls, execution sandboxing, network bind policy, redaction, and residual P4–P8 risks
- [docs/HARDWARE_INVENTORY.md](docs/HARDWARE_INVENTORY.md) — Verified `devbox` specs and personal/Colab node roles
- [docs/RESOURCE_POLICY.md](docs/RESOURCE_POLICY.md) — Memory, concurrency, cgroup headroom, loop, quota, and Colab CU policies
- [docs/IMPLEMENTATION_ROADMAP.md](docs/IMPLEMENTATION_ROADMAP.md) — Phase P0–P9 roadmap and completion gates
- [docs/BENCHMARK_PROTOCOL.md](docs/BENCHMARK_PROTOCOL.md) — P3 concurrency scaling, P6 Supervisor harness, and P9 controlled 7-config ablation plan
- [docs/TEST_EVIDENCE.md](docs/TEST_EVIDENCE.md) — Exact `-race` test results, `doctor` probe, and E2E RSS verification
- [docs/DEPLOYMENT.md](docs/DEPLOYMENT.md) — Local loopback and Tailscale deployment instructions

---

## Unresolved Limitations & Blockers (Current Environment)

1. **External CLIs (`CONFIG_BLOCKER` / `P3_BLOCKED` on `devbox`):** `codex`, `agy`, `copilot`, `colab`, `tailscale`, `llama-cli`, and `n8n` are not installed on `devbox`, so `haise doctor` accurately reports them unavailable and live external CLI execution awaits Node B / Node C deployment.
2. **Docker Sandbox Image (`SANDBOX_BLOCKER` on `devbox`):** `docker engine 29.10.0` is reachable, but `HAISE_SANDBOX_DOCKER_IMAGE` is unset; `DockerSandboxBackend` fails closed while `LinuxNamespaceBackend` (`linux-ns`) provides `READY` (`P3_SANDBOX_VALIDATED`) per-process `prlimit` OS isolation (`AggregateLimitsEnforced = false`).
3. **Phases P4–P9 Pending:** Cross-node Tailscale execution (P4), Colab CLI integration (P5), `llama.cpp` Supervisor benchmarks (P6), mobile notifications (P7), security/MMO workflows (P8), and controlled ablation benchmarks (P9) remain to be implemented.
4. **No Premature Performance Claims:** Published gains from `SWE-Debate`, `BOAD`, and `SWE-Gym` motivate HAISE's design only; Phase P3 scaling is reported strictly from `TestP3ControlledBenchmarkSuite` runs (`mock` worker turns + live `linux-ns` verification), and token usage telemetry reports `UNKNOWN` unless returned by providers.