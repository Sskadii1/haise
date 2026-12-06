# HAISE V9 — Hybrid Adaptive Intelligence & Software Engineering Infrastructure

HAISE is a lightweight, distributed, provider-agnostic, mobile-first AI engineering control plane designed to run durably within an **8GB RAM** control-plane envelope (Node B Lenovo Legion 5) while isolating agent execution and verifying changes with deterministic evidence.

> **Current Implementation Status:** **Phase P0**, **Phase P1 (+ Hardening)**, **Phase P2 (`P2_CONDITIONAL_PASS`)**, **Phase P2.5 Execution Security Hardening (`P25_CONDITIONAL_PASS`)**, **Phase P3 (`P3_CONDITIONAL_PASS`)**, and **Phase P4A Distributed Personal Compute Cluster (`P4A_CONDITIONAL_PASS`: `P4A_PROTOCOL_VALIDATED` + `P4A_MULTI_PROCESS_VALIDATED` [`devbox` loopback TLS 1.3]; `P4B_PHYSICAL_VALIDATION_PENDING`; `P4C_LIVE_PROVIDER_VALIDATION_PENDING`; `aggregate_limits_enforced=false` on `devbox`; `docker` `SANDBOX_BLOCKER`; external CLIs `CONFIG_BLOCKER`)** are complete (`160/160` runnable `-race` tests across `13` packages + P1/P2/P2.5/P3/P4A E2E scripts + `TestP4ControlledBenchmarkSuite` passing). Phases **P4B/P4C–P9** remain pending.

---

## Core Architecture & Measured Footprint

- **Control Plane Binary (`cmd/haise`):** Single self-contained Go binary (`haise 0.4.0-p4a`) embedding the mobile-first web dashboard (`internal/ui`), pure-Go SQLite WAL persistence (`modernc.org/sqlite v1.64.0`), TLS 1.3/mTLS transport (`internal/transport`), and remote worker daemon (`haise node run`) — zero external DB daemons required.
- **Measured Memory on 7.8 GiB Linux Host (`devbox`):**
  - **Idle `VmRSS`:** `18,340 KiB` P3 / `19,508 KiB` HTTPS CP (`10,700–10,712 KiB` per idle runner process; `18,368 KiB` P1 / `18,232 KiB` P2 / `18,392 KiB` P2.5; target `< 150 MB`)
  - **Active `VmRSS`:** `23,608 KiB` HTTPS CP (`17,332–17,424 KiB` per active runner in `verify_p4a_e2e.sh`; `22,552 KiB` CP / `43,300 KiB` PeakTreeRSS in P3 E2E; `24,776 KiB` peak CP in P4 benchmarks; target `< 300 MB`)
- **P4A Distributed Cluster & Fenced Leases (`internal/{runner,nodeproto,transport}`, `cluster_scheduler.go`, `node_handlers.go`, Schema v5):**
  - Outbound pull-based `haise.node.v1` scheduling over strict TLS 1.3 (`InsecureSkipVerify: false`, optional `--tls-client-ca` mTLS), single-use enrollment (`enr_...`) and constant-time SHA-256 node bearer auth (`nd_...`) strictly isolated from operator endpoints.
  - Hard operator `NodeOperatorPolicy` ceilings override self-reported telemetry, enforcing global cluster worker cap `<= 4`, target node pinning, private candidate git bundle distribution (`SourceBundleHash`), chunked resumable uploads, patch scope/symlink/tampering verification, monotonic `lease_token` fencing, `recoverP4InFlight` restart preservation, and heartbeat/`SIGKILL` failover.
- **Resource-Aware Elastic Worker Pool & Serialized Integration (`internal/controlplane/{governor,worker_pool,workspace_lineage,integrator,engine_p3}.go`, Schema v4/v5):**
  - Materializes validated `SynthesizedEngineeringPlan.ImplementationTasks` into a durable SQLite DAG (`child_tasks`, `child_task_dependencies`, `child_attempts`, `integration_queue`, `integration_checkpoints`).
  - `ResourceGovernor` inspects live `/proc/meminfo`, host CPUs, process trees, and cgroup v2 (`memory.*`, `cpu.max`, `pids.*`), clamping CPU vs I/O concurrency independently (`cpu=2`, `io=4` on 2-vCPU `devbox`), reserving OS headroom, and preventing starvation.
  - Per-parent private candidate clones + transitive dependency bases (`refs/haise/depbase/...`), authorized-scope & symlink-safe patch extraction, serialized 3-way integration with sandboxed verification & automatic rollback, and crash/plan-reuse recovery.
- **Orthogonal Abstractions & Fail-Closed Execution Security (`internal/provider`, `internal/execsec`):**
  - `IntelligenceProvider`: `mock` (symlink-safe edits), plus direct-argv (no-shell) per-provider credential-scoped CLI adapters & probes for `cli-codex` (`codex`), `cli-antigravity` (`agy`), and `cli-copilot` (`copilot`).
  - `ComputeProvider` + `execsec` (`haise.exec.v1`): Zero `sh -lc` execution; allowlisted operation IDs & banned toolchain flags; symlink-safe workspace containment; fail-closed `docker` / `linux-ns` isolation + `CgroupV2DelegatedEnforcer` (fail-closed `ErrAggregateLimitsRequired` when undelegated); hardened Git invocations (`NewHardenedGitCmd`); SHA-256 diff artifacts.
- **Evidence-Grounded Dual-Sublead & Deterministic Governance (`internal/debate`, `internal/domain`, `internal/policy`, `internal/mast`, `internal/store`, `internal/redact`):**
  - Peer Dual-Sublead blind commit-reveal (`sublead_a` / `sublead_b`), `haise.p2.v1` structured debate, baseline commit provenance checks, sandboxed `VerificationRequest` settlement, bound human approval (`BaselineCommit`, `ArtifactHash`, `PlanHash`, `LeaseToken`, `blocked = 0`), expanded secret redaction (incl. `enr_`/`nd_`), monotonic `lease_token` fencing, and MAST failure guards (`FM-1.1`..`FM-3.6`).

---

## Quickstart

```bash
# Build and inspect local hardware, toolchains, and provider blockers
go build -o bin/haise ./cmd/haise
./bin/haise doctor

# Run all race-enabled unit, integration, and multi-process HTTPS tests
go test -v -race -count=1 ./...

# Generate ephemeral TLS 1.3 PKI and start remote-only control plane
./bin/haise pki generate --dir ~/.haise/pki --hosts 127.0.0.1,localhost
./bin/haise serve --listen 127.0.0.1:8443 --data-dir ~/.haise --workers 4 --local-workers 0 --tls-cert ~/.haise/pki/server.crt --tls-key ~/.haise/pki/server.key

# Enroll and launch a worker runner process
./bin/haise node enroll-token --api https://127.0.0.1:8443 --data-dir ~/.haise --ca-cert ~/.haise/pki/ca.crt --name runner-a --max-workers 2
./bin/haise node enroll --control-plane https://127.0.0.1:8443 --enrollment-token <enr_tok> --name runner-a --data-dir ~/.haise-runner --credentials ~/.haise-runner/credentials.json --ca-cert ~/.haise/pki/ca.crt
./bin/haise node run --data-dir ~/.haise-runner --credentials ~/.haise-runner/credentials.json --workers 2
```

Open `https://127.0.0.1:8443/` (or `http://127.0.0.1:8372/` in loopback HTTP mode) and enter `<dataDir>/auth.token` for live SSE status, **Cluster & Remote Nodes**, **Adaptive Worker Pool & Resource Governor**, **Children & Integration** graph, Task/Progress ledgers, Dual-Sublead debate rounds, colorized Git diffs, verification hashes, and approval controls.

---

## Documentation Index

- [PROJECT_MEMORY.md](PROJECT_MEMORY.md) — Milestone progress, exact measurements, blockers, and next phase
- [docs/P4_NODE_PROTOCOL.md](docs/P4_NODE_PROTOCOL.md) — `haise.node.v1` contract, auth separation, and wire payloads
- [docs/P4_DISTRIBUTED_SCHEDULING.md](docs/P4_DISTRIBUTED_SCHEDULING.md) — Pull scheduler, operator ceilings (`<= 4`), pinning, and aggregate-limit gating
- [docs/P4_LEASE_AND_FENCING.md](docs/P4_LEASE_AND_FENCING.md) — Schema v5, idempotent polls, renewal, sweep expiry, and `ErrStaleLease`
- [docs/P4_NODE_SECURITY.md](docs/P4_NODE_SECURITY.md) — TLS 1.3/mTLS, token rotation/revocation, patch safety, and cgroup v2 fail-closed disclosure
- [docs/P4_ARTIFACT_TRANSPORT.md](docs/P4_ARTIFACT_TRANSPORT.md) — Private candidate git bundles, lineage tracking, and chunked resumable uploads
- [docs/P4_FAILURE_RECOVERY.md](docs/P4_FAILURE_RECOVERY.md) — CP restart preservation, `SIGKILL` failover, drain/resume fallback
- [docs/P4_BENCHMARK_RESULTS.md](docs/P4_BENCHMARK_RESULTS.md) — `devbox` loopback multi-process TLS 1.3 benchmark tables & failover latency
- [docs/P4A_COMPLETION_REPORT.md](docs/P4A_COMPLETION_REPORT.md) — Full Phase P4A verification report & `P4A_CONDITIONAL_PASS` classification
- [docs/P4B1_BROWSER_AUTH_TLS_ANALYSIS.md](docs/P4B1_BROWSER_AUTH_TLS_ANALYSIS.md) — P4B.1 browser auth loop root cause, header-only SSE, and Windows Schannel TLS analysis (`P4B1_HOTFIX_CANDIDATE_PHYSICAL_VALIDATION_PENDING`)
- [docs/P4B_OPERATOR_QUICKSTART.md](docs/P4B_OPERATOR_QUICKSTART.md) — Step-by-step physical operator runbook (`P4B_PHYSICAL_VALIDATION_PENDING`, OS matrix, discovery/acceptance/launcher scripts, reproducible build, troubleshooting)
- [docs/P4B_PHYSICAL_DEPLOYMENT.md](docs/P4B_PHYSICAL_DEPLOYMENT.md) — Physical multi-machine runbook overview (`P4B_PHYSICAL_VALIDATION_PENDING`)
- [docs/P4C_LIVE_PROVIDER_VALIDATION.md](docs/P4C_LIVE_PROVIDER_VALIDATION.md) — Physical live CLI provider runbook (`P4C_LIVE_PROVIDER_VALIDATION_PENDING`)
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
- [docs/THREAT_MODEL.md](docs/THREAT_MODEL.md) — Security controls, execution sandboxing, network bind policy, redaction, and residual P4B–P8 risks
- [docs/HARDWARE_INVENTORY.md](docs/HARDWARE_INVENTORY.md) — Verified `devbox` specs and personal/Colab node roles
- [docs/RESOURCE_POLICY.md](docs/RESOURCE_POLICY.md) — Memory, concurrency, cgroup headroom, loop, quota, and Colab CU policies
- [docs/IMPLEMENTATION_ROADMAP.md](docs/IMPLEMENTATION_ROADMAP.md) — Phase P0–P9 roadmap and completion gates
- [docs/BENCHMARK_PROTOCOL.md](docs/BENCHMARK_PROTOCOL.md) — P3/P4A scaling, P6 Supervisor harness, and P9 controlled 7-config ablation plan
- [docs/TEST_EVIDENCE.md](docs/TEST_EVIDENCE.md) — Exact `-race` test results, `doctor` probe, and E2E RSS verification
- [docs/DEPLOYMENT.md](docs/DEPLOYMENT.md) — Local loopback and Tailscale deployment instructions

---

## Unresolved Limitations & Blockers (Current Environment)

1. **Physical Cross-Machine Deployment (`P4B_PHYSICAL_VALIDATION_PENDING`):** Multi-process HTTPS runners were verified over `devbox` loopback TLS 1.3 (`127.0.0.1`); real cross-host Tailscale runs across Node B/C/ThinkBook await physical deployment via [P4B_OPERATOR_QUICKSTART.md](docs/P4B_OPERATOR_QUICKSTART.md) (and [P4B_PHYSICAL_DEPLOYMENT.md](docs/P4B_PHYSICAL_DEPLOYMENT.md)), using `scripts/p4b_discover_node.{sh,ps1}`, `scripts/p4b_smoke_check.sh`, and `scripts/p4b_physical_acceptance.sh`.
2. **External CLIs (`CONFIG_BLOCKER` / `P4C_LIVE_PROVIDER_VALIDATION_PENDING` on `devbox`):** `codex`, `agy`, `copilot`, `colab`, `tailscale`, `llama-cli`, and `n8n` are not installed on `devbox`, so live external CLI runs await Node B/C validation ([P4C_LIVE_PROVIDER_VALIDATION.md](docs/P4C_LIVE_PROVIDER_VALIDATION.md)).
3. **Delegated Cgroup v2 & Docker Image (`AggregateLimitsEnforced = false`, `SANDBOX_BLOCKER` on `devbox`):** `devbox` runs inside `/sys/fs/cgroup/cmdlauncher.slice` without user delegation (`AggregateLimitsEnforced = false`, `linux-ns` per-process `prlimit` only; `--require-aggregate-limits` fails closed), and `HAISE_SANDBOX_DOCKER_IMAGE` is unset.
4. **Phases P5–P9 Pending:** Colab CLI integration (P5), `llama.cpp` Supervisor benchmarks (P6), mobile notifications (P7), security/MMO workflows (P8), and controlled ablation benchmarks (P9) remain planned.
5. **No Premature Performance Claims:** Loopback `TestP4ControlledBenchmarkSuite` numbers explicitly show single-host 2-vCPU serialization/contention overhead on `devbox` and are not extrapolated to multi-machine scaling.