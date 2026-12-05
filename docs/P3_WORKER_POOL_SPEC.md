# HAISE V9 — Phase P3 Elastic Worker Pool Specification

## 1. Objective & Design Principles

Phase P3 transforms validated `SynthesizedEngineeringPlan.ImplementationTasks` produced by Phase P2 Dual-Sublead synthesis into a bounded, dependency-driven, resource-governed execution graph supporting **1 to 4 concurrent coding workers**.

Key invariants preserved from P0–P2.5:
- **Single Authoritative Control Plane:** Only `controlplane.Engine` (`executeP3Workflow`) schedules child work, manages resource reservations, and updates `SQLiteStore`.
- **Execution Security Unchanged:** All child verification and final parent verification run through P2.5 `execsec` (`haise.exec.v1`) with fail-closed sandboxing (`docker` or `linux-ns`) — zero `sh -lc` host shells.
- **Monotonic Lease Fencing Everywhere:** Every child state mutation, attempt completion, integration enqueue, and integration item update enforces `lease_token`.

---

## 2. Bounded Pool Architecture (`internal/controlplane/worker_pool.go`)

- **`WorkerPool` (`NewWorkerPool(nodeID string)`):** Manages 4 static slot IDs (`worker_1`..`worker_4` in `domain.AgentRole`).
- **Configured vs Effective Concurrency:**
  - CLI (`haise serve --workers N`) and `controlplane.Config` accept requested concurrency in `[1..4]`.
  - Actual concurrent execution never exceeds `ResourceGovernor.EffectiveMaxConcurrency(snap, workloadClass)`, bounded by live host hardware, cgroup v2 limits, headroom, and provider/account caps.
- **Idle Footprint:** Worker goroutines are spawned only when a ready child passes admission; zero idle polling goroutines sit permanently parked per worker slot (`haise serve` idle `VmRSS = 16,464 KiB` with `--workers 4`).

---

## 3. Dynamic Logical Worker Role Assignment

`DetermineWorkerRole(child domain.ChildTask)` assigns logical roles dynamically per ready task (slots are never statically locked to fixed roles):
1. `WorkerRoleTestEngineering` (`test_engineering`): tests/specs/benchmarks or `*_test.*` scope without implementation edits.
2. `WorkerRoleDebugging` (`debugging`): rework cycles (`child.ReworkCount > 0`) or debug/fix titles.
3. `WorkerRoleExploration` (`exploration`): read-only exploration children (`child.ExecutionPermissions.ReadOnly == true`).
4. `WorkerRoleIndependentReview` (`independent_review`): title/scope indicating audit or review.
5. `WorkerRoleIntegrationSupport` (`integration_support`): merge/integration helper tasks.
6. `WorkerRoleImplementation` (`implementation`): default production code implementation role.

Each role binds explicitly to `WorkerSlotStatus.ActiveRole` and `ChildAttempt.WorkerRole`. Role-weighted credit tracking remains lightweight (`WorkerSlotStatus` + `ChildAttempt` telemetry); automated BOAD credit scheduling tuning is deferred to P9 research evaluation.

---

## 4. Schema v4 & Child State Machine (`internal/domain/p3_types.go`, `internal/store/migrations.go`)

Schema v4 adds four normalized tables alongside Schema v1–v3:
1. `child_tasks` — `UNIQUE(parent_task_id, parent_attempt, plan_task_id)`, dependency base SHA, resource request, execution permissions, role/slot assignment, retry/rework counters, monotonic `lease_token`, artifact hashes, `result_json` (`WorkerResultContract`), and conflict reports.
2. `child_task_dependencies` — normalized edge table (`child_task_id -> depends_on_child_id`).
3. `child_attempts` — per-attempt execution telemetry (`observed_mem_bytes`, `queue_wait_ms`, `duration_ms`, `result_json`).
4. `integration_queue` & `integration_checkpoints` — serialized patch integration FIFO state machine (`QUEUED` -> `INTEGRATING` -> `ACCEPTED` | `CONFLICT` | `VERIFICATION_FAILED` | `ROLLED_BACK` | `SUPERSEDED`) and parent candidate checkpoint lineage.

Child states (`domain.ChildTaskState`) enforce explicit transition validation via `ValidateChildTransition`:
`PENDING -> READY -> QUEUED -> RUNNING -> VERIFYING -> AWAITING_INTEGRATION -> INTEGRATING -> COMPLETED`
plus bounded failure/rework recovery states: `RETRYING`, `REWORK_REQUIRED`, `BLOCKED_DEPENDENCY`, `FAILED`, `CANCELLED`, `ESCALATED`.

---

## 5. Observability API, CLI & Web UI (`0.3.0-p3`)

- **HTTP Endpoints (`internal/api/server.go`):**
  - `GET /api/v1/pool`: Live `PoolSnapshot` (`requested_concurrency`, `effective_max_admitted`, `active_workers`, `available_ram_mb`, `cgroup_limits`, `slots[4]`, `recent_decisions`).
  - `GET /api/v1/tasks/{id}/children`: Child tasks, per-child `ChildAttempt` history, and `P3Telemetry`.
  - `GET /api/v1/tasks/{id}/integration`: `IntegrationCheckpoint` and ordered `IntegrationItem` queue.
  - `GET /api/v1/health`: Enriched with live `pool` summary and `sandbox_backends`.
- **CLI Commands (`cmd/haise/main.go`):**
  - `haise pool`: Renders JSON `PoolSnapshot`.
  - `haise task graph <task-id>`: Displays combined children, attempts, integration queue, and `P3Telemetry`.
  - `haise doctor`: Reports cgroup v2 limits, CPU/I/O effective worker capacity, and sandbox `AggregateLimitsEnforced` / `LimitScopeNote`.
- **Embedded Dashboard (`internal/ui/static/`):** Topbar `#poolBadge`, **Adaptive Worker Pool & Resource Governor** card, and **Children & Integration** task tab with live P3 SSE events (`p3.child_admitted`, `p3.child_deferred`, `p3.integration_accepted`, `p3.integration_conflict`, `p3.integration_failed`, `p3.dependency_blocked`, etc.).
