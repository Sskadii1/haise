# HAISE V9 Project Memory & Milestone Log

## Current Status Summary
- **Active Branch:** `feat/haise-p3-elastic-workers` (Checkpoint 3 `c2b2f996d03f4d20f1be90334263d8f429130c9d`, Checkpoint 4 Docs `8ac38a101e24acbddd2bdc88cc0b8ff4283c7181`, stacked on `feat/haise-p25-execution-hardening` @ `3a9c2d72b1562326be8cca70c46bfc1f09295d71`; Draft PRs #1–#3 + Stacked Draft PR #4 [`https://github.com/Sskadii1/haise/pull/4`] open and unmerged; `main` untouched at `c7e84a2270080e8663cc4269876d90dc160f27ab`)
- **Completed Phases:** **P0** (Upstream & Environment Audit), **P1** (Minimal Working Runtime MVP + Hardening), **P2** (`P2_RECOVERED_REMOTE_VERIFIED` / `P2_CONDITIONAL_PASS`), **P2.5** (`P25_CONDITIONAL_PASS`), **P3** (**`P3_CONDITIONAL_PASS`**: `P3_MOCK_VALIDATED` + `P3_SANDBOX_VALIDATED` [`linux-ns`]; `docker` `SANDBOX_BLOCKER`; live external CLIs `P3_BLOCKED` / `CONFIG_BLOCKER` on `devbox`)
- **Next Recommended Phase:** **P4** (Distributed Execution over Tailscale) + Live-CLI / Docker Container Validation on Node B / Node C

---

## Milestone Record — Phase P3 Resource-Aware Elastic Worker Pool (`2026-12-05`)

### 1. What Was Implemented
- **Schema v4 & Durable Child Task Graph (`internal/domain/p3_types.go`, `internal/store/{migrations,sqlite,sqlite_p3}.go`):** Added `child_tasks`, `child_task_dependencies`, `child_attempts`, `integration_queue`, and `integration_checkpoints`; `ChildTaskState` machine (`ValidateChildTransition`); monotonic `lease_token` fencing across all child & queue mutations; idempotent `MaterializeChildGraph`, `PromoteReadyChildTasks`, `PropagateDependencyFailure`, `recoverP3InFlightScoped` (syncing queue lease tokens and preserving completed children), and `GetValidatedSynthesizedPlanByHash` for plan reuse across crash/pause recovery.
- **Resource Governor & Bounded Adaptive Pool (`internal/controlplane/{governor,worker_pool}.go`):** `LinuxSystemResourcesProvider` samples `/proc/meminfo`, `runtime.NumCPU()`, `/proc/<pid>/stat` trees, and cgroup v2 (`memory.*`, `cpu.max`, `pids.*`). `ResourceGovernor.TryAdmit` reserves capacity atomically with OS headroom (`max(2048 MiB, 20%)`), clamps CPU (`cpu=2` on 2-vCPU `devbox`) vs I/O (`io=4`) workload concurrency independently, fails safe (`0` capacity) on unknown host specs, caps unknown-quota external providers (`1`), prevents child starvation, and feeds back historical peak memory. `WorkerPool` manages 4 bounded slots (`worker_1..4`) with dynamic role assignment (`DetermineWorkerRole`).
- **Workspace Lineage & Serialized Integrator (`internal/controlplane/{workspace_lineage,integrator,engine_p3}.go`):** Private per-parent candidate clones leaving user `proj.RepoPath` and `main` untouched; transitive dependency base commits (`refs/haise/depbase/<hash16>`); symlink/traversal/authorized-scope & read-only enforcement; SHA-256 immutable patch extraction; serialized 3-way apply + sibling overlap detection (`CONFLICT`) + fail-closed `execsec` child/parent verification (`VERIFICATION_FAILED` + rollback preserving `CandidateCommit`) + bound approval invalidation; plus `engine.go` cached-plan `ANALYZING -> PLANNING -> EXECUTING` recovery transition fix.
- **MAST P3 Guards (`internal/mast/detector.go`):** Added `FM-1.1` duplicate plan tasks (`DetectDuplicatePlanTasks`), `FM-1.4` deadlock (`DetectDependencyDeadlock`), `FM-3.4` scope violation, `FM-3.5` rework budget exhaustion, and `FM-3.6` test tampering (`DetectTestTampering`).
- **Observability API, UI & CLI (`internal/api/`, `internal/ui/`, `cmd/haise/` `0.3.0-p3`):** `GET /api/v1/pool`, `GET /api/v1/tasks/{id}/children`, `GET /api/v1/tasks/{id}/integration`, enriched `/api/v1/health`, CLI `haise pool`, `haise task graph`, `--workers` `[1..4]`, `haise doctor` cgroup/pool/`aggregate_limits_enforced` reporting, and dashboard Worker Pool + Children & Integration live SSE views.

### 2. Observed P3 Verification (`2026-12-05` on `devbox`)
- **`go vet ./... && go test -v -race -timeout 300s -count=1 ./...`:** **PASS** (**114/114 runnable top-level tests passed** across **10 testable packages**, `1` skipped [`TestP3ControlledBenchmarkSuite` gated by `HAISE_RUN_BENCHMARKS=1`], `0` failures, `0` races; includes **`38/38` P3 tests `TestP3_01`..`TestP3_38`** in `internal/controlplane`).
- **Sequential E2E Verification (`./scripts/verify_p*_e2e.sh` & `verify_p25_security.sh`):**
  - `verify_p1_e2e.sh`: **PASS** (Idle `16,592 KiB`, Active `20,944 KiB`).
  - `verify_p2_e2e.sh`: **PASS** (Idle `16,496 KiB`, Active `20,808 KiB`).
  - `verify_p25_security.sh`: **PASS** (Idle `16,664 KiB`, Active `19,812 KiB`, PeakTreeRSS `20,584 KiB`).
  - `verify_p3_e2e.sh`: **PASS** (Idle `16,464 KiB`, Active Peak `21,140 KiB`, PeakTreeRSS `50,944 KiB`, `--workers 4`, `pool_capacity` `cpu=2/io=4`, 4-child Diamond DAG `T1->T2,T3->T4`, `peak_workers=2`, `eff_cap=2`, `backend=linux-ns`, user `main` untouched, bound approval -> `COMPLETED`).
- **Controlled Benchmarks (`HAISE_RUN_BENCHMARKS=1`, `TestP3ControlledBenchmarkSuite`, `183.701s`):**
  - Workload A (I/O, `DelayMs=300`): queue wait `8,758 ms -> 5,580 ms -> 445 ms` (`peak_workers` `1 -> 2 -> 4`), wall median `8,222 -> 7,736 -> 7,342 ms`, CP RSS `18.70–19.49 MiB`.
  - Workload B (CPU `linux-ns` `go test`): `effective_cpu_cap=2` throttled `w=4` to `peak_workers=2`, wall median `7,326 -> 7,040 -> 6,951 ms`, CP RSS `19.43–19.70 MiB`.
- **Explicit Classifications:** **`P3_MOCK_VALIDATED`** + **`P3_SANDBOX_VALIDATED`** (`linux-ns`, `aggregate_limits_enforced=false` per-process `prlimit`) + **`SANDBOX_BLOCKER`** (`docker` image unset) + **`P3_BLOCKED`** (`CONFIG_BLOCKER` live CLIs absent on `devbox`) -> **`P3_CONDITIONAL_PASS`**.

---

## Milestone Record — Phase P2.5 Execution Security Hardening (`2026-12-05`)

### 1. What Was Hardened & Implemented
- **Execution Policy & Sandbox Package (`internal/execsec/`, contract `haise.exec.v1`):** Allowlisted versioned operations (`go.test`, `go.vet`, `go.build`, `python.pytest`, `rust.cargo_test`, `node.test`, `fs.file_exists`, fixture-only `fixture.exec`), banned dangerous toolchain flags, metacharacter-rejecting legacy parser (`ParseLegacyVerificationCommand`), canonical `SpecSHA256`, symlink-aware workspace path/subpath traversal checks (`ValidateWorkspacePath`/`ValidateWorkspaceSubpath`), secret-free `BuildSanitizedEnv`, and per-provider credential scoping (`BuildProviderEnv`).
- **Fail-Closed Sandbox Backends (`internal/execsec/`):**
  - `LinuxNamespaceBackend` (`linux-ns`): Compile-time static `linuxSandboxBootstrap` receiving dynamic values via positional `argv`, `unshare --mount --uts --ipc --net --pid --fork --map-root-user`, read-only toolchain mounts (excluding `/opt/antigravity`, `/home`, `/etc/passwd`, `/var/run/docker.sock`), `pivot_root`, `tmpfs` `/tmp`, nested `uid=65534` + `setpriv --no-new-privs` + `prlimit`, user-private `0700` Go stdlib cache (`~/.cache/haise/go-stdcache-v2-<hash>`) with cross-process `syscall.Flock` + `overlayfs` `/tmp/gocache`, live `Probe()`, and `-pgid` `SIGKILL` cleanup.
  - `DockerSandboxBackend` (`docker`): Fail-closed `SANDBOX_BLOCKER` when `HAISE_SANDBOX_DOCKER_IMAGE` is unset or image missing locally.
  - `AutoSelectBackend`: Selects `docker` -> `linux-ns` -> fail-closed `UnavailableBackend` (`ErrSandboxBlocker`), never falling back to unsandboxed host execution.
- **Execution Surface Eliminations (`internal/provider/`, `internal/debate/`, `internal/controlplane/`, `cmd/haise/`):** Eliminated all `sh -lc` execution paths (`local_compute.go`, `cli_intelligence.go`, `debate/coordinator.go`, `controlplane/engine.go`), migrated `cli_intelligence.go` to direct `exec.Command` argv (`RunProviderProcess`), added `NewHardenedGitCmd` across internal `git` calls, prevented symlink escapes in `MockIntelligenceProvider`, added `EXEC_POLICY_DENIED` early submission rejection, surfaced sandboxes in `haise doctor` (`0.2.5-p25`), and fixed a pre-existing P1/P2 data race in `runWorkerTask` heartbeat closure (`task.ID`/`task.LeaseToken` passed by value).
- **Schema v3 Evidence Integrity (`internal/domain/`, `internal/store/`):** `migrateV3` adds `attempt`, `lease_token`, `plan_hash`, `operation_id`, `spec_sha256`, `execution_backend`, and `blocked`; `SaveEvidenceFenced` rejects `Blocked && Verified` (`ErrInvalidEvidence`); `ApproveTaskBound` enforces `blocked = 0 AND verified = 1` + `plan_hash` match on latest evidence.

### 2. Observed P2.5 Verification (`2026-12-05`)
- **Cold-Cache `go vet ./... && go test -v -race -timeout 300s -count=1 ./...`:** **PASS** (`0` warnings, **69 top-level test functions** across **10 testable packages**, `0` failures, `0` skipped, `0` races — including `14` in `internal/execsec` and `6` `TestP25*` scenarios in `internal/controlplane`).
- **`./scripts/verify_p1_e2e.sh`:** **PASS** (`bin/haise` `18M`, Idle `14,464 KiB` / `14.19 MB`, Active `20,320 KiB` / `19.86 MB`, `AWAITING_APPROVAL` in `24,141 ms` [first cold `go1.24.3` cache warm], `verify` `647 ms`, SSE & restart `COMPLETED`).
- **`./scripts/verify_p2_e2e.sh`:** **PASS** (Idle `14,372 KiB`, Active `18,540 KiB`, `SKIPPED_TRIVIAL`, complex debate `AWAITING_APPROVAL` in `2,377 ms`, `calls=4`, `verifications=1`, bound approval `COMPLETED`).
- **`./scripts/verify_p25_security.sh`:** **PASS** (Idle `14,384 KiB`, Active `17,532 KiB`, PeakTreeRSS `18,172 KiB`, `linux-ns=READY`, `docker=SANDBOX_BLOCKER`, unsafe `verify_command` -> `FAILED` + `EXEC_POLICY_DENIED`, malicious debate `VerificationRequest` -> `policy_denied`, safe `go test` -> `linux-ns` `verified=true`, bound approval -> `COMPLETED`).
- **Explicit Classifications:** `P25_SECURITY_MOCK_VALIDATED` + `P25_SANDBOX_VALIDATED` (`linux-ns`) + `SANDBOX_BLOCKER` (`docker` unconfigured) + `P25_BLOCKED` (live CLIs `CONFIG_BLOCKER` on `devbox`) -> **`P25_CONDITIONAL_PASS`**.

---

## Milestone Record — Phase P2 & P1 Hardening (Implemented 2026-12-04; Remote Checkpoint Verified 2026-12-05)

### 1. What Was Hardened & Implemented (`2f140fb561aeac442864659f2a351ccacb9e7afe`)
- **Mandatory App-Layer Auth & 0600 Token Provisioning (`internal/policy`, `internal/api`, `cmd/haise`):** `ValidateServerBind` requires non-empty `authToken` on all bind addresses including loopback; `withAuth` fails closed (`401`) if empty; `haise serve` auto-generates `<dataDir>/auth.token` (`0600`) without printing secrets; CLI client commands auto-load `--data-dir` token and parse flags before or after `<task-id>` (`parseTaskIDAndFlags`).
- **Bound Human Approval & Atomic Gate Persistence (`internal/store/sqlite_p2.go`, `internal/controlplane/engine.go`, `internal/api/server.go`):** `AcceptVerificationAndGateFenced` atomically saves ledgers, binds `ApprovalRecord` (`BaselineCommit`, `ArtifactHash`, `PlanHash`, `LeaseToken`), and transitions state; `ApproveTaskBound` rejects mismatched commit/artifact hashes (`ErrApprovalMismatch` -> HTTP `409`).
- **Expanded Secret Redaction (`internal/redact/redact.go`):** Scrubs 8 credential env keys plus `Bearer ...`, `sk-...`, `gh[pousr]_...`, `github_pat_...`, and `AIza...` across HTTP errors, SSE events, and persisted command/failure excerpts.
- **Schema v2 & Immutable Blinded Submissions (`internal/store/migrations.go`, `sqlite_p2.go`):** Added `sublead_submissions`, `debate_rounds`, `synthesized_plans`, and `debate_telemetry`; write-once canonical SHA-256 commits (`ErrImmutableSubmission`, `ErrInvalidCommitment`); atomic `RevealRoundFenced` (`ErrBlindedRevealBlocked`); metadata-only `hypothesis.committed` events.
- **Dual-Sublead Debate & Evidence Grounding (`internal/debate/`):** Versioned `haise.p2.v1` contracts, peer `sublead_a` (`cli-codex` default) vs `sublead_b` (`cli-antigravity` default) in separate read-only detached Git worktrees, deterministic commit/file/symbol/SHA-256 provenance validator (`Provenance != Semantic Proof`), `VerificationRequest` execution at `BaselineCommit`, adaptive `PolicyForTask` (`trivial`, `standard`, `complex`, `high_uncertainty`), anti-false-consensus & DAG cycle-rejecting plan synthesis, and `DebateTelemetry` (`ObservableTokenUsage: "UNKNOWN"` when unavailable).
- **Dashboard & API Extensions:** `GET /api/v1/tasks/{id}/debate`, `haise task debate`, `--sublead-a-provider`, `--sublead-b-provider`, `--expected-commit`, `--expected-artifact-hash`, and P2 `Subleads` tab UI rendering.

### 2. P2-R Recovery, Re-Validation & Remote Persistence (`2026-12-05`)
- **Recovery & Remote Sync:** Original P2 commit `2f140fb561aeac442864659f2a351ccacb9e7afe` was verified intact on `devbox`, pushed cleanly to `origin/feat/haise-p2-dual-sublead` (confirmed via `git ls-remote origin`), and stacked Draft PR #2 (`https://github.com/Sskadii1/haise/pull/2`) was opened against `feat/haise-p0-p1-mvp`.
- **`go vet ./... && go test -v -race -timeout 120s -count=1 ./...`:** **PASS** (**48 top-level test functions** across **9 testable packages**, `0` failures, `0` skipped: `api` `5.003s`, `controlplane` `23.725s`, `debate` `8.427s`, `domain` `1.019s`, `mast` `1.029s`, `policy` `1.026s`, `provider` `1.453s`, `redact` `1.025s`, `store` `2.751s`).
- **`./scripts/verify_p1_e2e.sh`:** **PASS** — `auth.token` `600`, unauth `401`, Idle `VmRSS` `14,444 KiB` (`14.23 MB`), Active `VmRSS` `17,448 KiB` (`17.07 MB`), `AWAITING_APPROVAL` in `1,490 ms` (`verify` `1,204 ms`), SSE replay & restart persistence verified.
- **`./scripts/verify_p2_e2e.sh`:** **PASS** — `auth.token` `600`, unauth `401`, Idle `VmRSS` `14,272 KiB`, Trivial fast-path (`SKIPPED_TRIVIAL`, `provider_calls=0`), Complex Dual-Sublead (`AWAITING_APPROVAL` in `1,168 ms`, 1 `VerificationRequest` settlement, `rounds=1`, `calls=4`, `tokens=UNKNOWN`, Active `VmRSS` `18,136 KiB`), mismatched commit approval `409` rejection + exact bound approval -> `COMPLETED`, SSE replay & restart persistence verified.
- **Residual P2->P3 Precondition:** `runTargetedVerifications` currently delegates `VerificationRequest.Command` to `ComputeProvider.RunCommand` (`sh -lc` in `internal/provider/local_compute.go`); before enabling untrusted live model providers or P3 concurrency, restrict this path to structured no-shell allowlisted executables/args inside a sandboxed environment.
- **Explicit Classification:** **`P2_RECOVERED_REMOTE_VERIFIED`** (`P2_MOCK_VALIDATED`; live `cli-codex` and `cli-antigravity` execution remains `CONFIG_BLOCKER` on `devbox` because `codex`/`agy` binaries are missing).

---

## Milestone Record — Phase P0 & Phase P1 (Completed 2026-12-04)

### 1. What Was Implemented
- **Core Domain & State Machine (`internal/domain`):** 18-state deterministic task lifecycle (`SUBMITTED` -> `VALIDATING` -> `QUEUED` -> [`ANALYZING` -> `DEBATING` -> `PLANNING` ->] `EXECUTING` -> `VERIFYING` -> `REVIEWING` -> [`AWAITING_APPROVAL` ->] `COMPLETED`), trivial fast-path vs complex path, separated `AgentIdentity`, `ProviderConfig`, `AccountBinding`, and `NodeInfo`, Magentic-One `TaskLedger`/`ProgressLedger`, blinded `HypothesisRecord`, `EvidenceRecord`, `ApprovalRecord`, `Checkpoint`, and `Event`.
- **Durable Control-Plane Store (`internal/store`):** Embedded pure-Go SQLite (`modernc.org/sqlite v1.64.0`) in WAL mode with `foreign_keys=1`, `synchronous=FULL`, `SetMaxOpenConns(1)`, idempotent `SubmitTask`, DAG dependencies with DFS cycle detection, monotonic `meta.lease_counter` fencing (`AcquireTaskLease`, `RenewTaskLease`, `SaveEvidenceFenced`, `TransitionTaskFenced`), blinded commit-reveal hypothesis storage, SHA-256 node authentication tokens, provider quota tracking, ordered event journal, and crash recovery (`RecoverInFlightTasks`).
- **Policy & MAST Safety Guards (`internal/policy`, `internal/mast`):** Loopback/Tailscale-with-bearer bind validation (`ValidateServerBind`), `client_only` & `ephemeral_colab` daemon bans, anti-account-rotation checks (`ValidateProviderAccounts`), security-lab scope checks, mandatory approval non-bypassability (`EvaluateCompletionGate`), and MAST failure taxonomy guards (`FM-1.1`, `FM-1.3`, `FM-3.1`, `FM-3.2`).
- **Orthogonal Provider Abstractions (`internal/provider`):** `IntelligenceProvider` (`mock` deterministic file-edit provider + `cli-codex`, `cli-antigravity`, `cli-copilot` CLI adapters/probes) and `ComputeProvider` (`local-compute` with Linux hardware/RAM/RSS/GPU discovery, detached git worktrees, `Setpgid` process-group `SIGTERM`/`SIGKILL` cleanup, and SHA-256 diff artifacts), plus `RunDoctor`.
- **Control-Plane Scheduler (`internal/controlplane`):** Bounded worker pool (`--workers 2`), lease heartbeat renewals, complex blinded Sublead commit-reveal hook, verification & artifact persistence, Shadow-Mode deterministic supervisor event logging, operator controls (`Approve`, `Reject`, `RequestRework`, `Pause`, `Resume`, `Cancel`), and live `/proc/self/status` + `MemStats` RSS telemetry.
- **HTTP + Reconnectable SSE API & Mobile UI (`internal/api`, `internal/ui`):** REST endpoints under `/api/v1/*`, constant-time bearer auth, secret redaction, reconnectable SSE (`/api/v1/events` with `Last-Event-ID` replay), and responsive embedded dark-themed dashboard (`360px+` mobile layout).
- **Unified CLI (`cmd/haise`):** `version`, `doctor`, `serve`, `status`, `project add|list`, `task submit|list|show|diff|evidence|approve|reject|rework|pause|resume|cancel`, and `node list`.

### 2. What Was Reused (and P0 Adoption Decision)
- **Evaluated & Rejected Direct Runtime Embedding (`NO-GO`):** `gastownhall/gascity` (`7d17f8fc`) was rejected as the embedded control-plane runtime because its core packages live under Go `internal/` (requiring a fork), `go.mod` targets `go 1.27.4` (host has `go1.24.3`), it pulls `k8s.io/client-go` + cloud SDKs + mandates `dolt >= 2.6.0` + `bd >= 1.3.0` + `tmux`, and its architecture prohibits Go-side deterministic judgment (`"Judgment out of Go"`).
- **Selectively Reused Concepts & Conventions (`GO`):**
  - Gas City `api-control-plane.md` dual CLI + HTTP/SSE projection model and `internal/worker/builtin/profiles.go` CLI invocation metadata (`codex`, `agy`, `copilot`).
  - OpenAI Symphony `SPEC.md` (`be10a1b7`) single authoritative state + per-task isolated workspace lifecycle.
  - Research foundations from `SWE-Debate` (`arXiv:2507.23348`), `BOAD` (`arXiv:2512.23631`), `SWE-Gym` (`PMLR 267`), `MAST` (`arXiv:2503.13657`), `Should We Be Going MAD?` (`PMLR 235`), and `Magentic-One` (`arXiv:2411.04468`).
  - Excluded `AgentsMesh/AgentsMesh` (verified `HTTP 404`), and isolated `n8n` strictly to external API calls (non-OSI Sustainable Use License 1.0 + proprietary `.ee.` license).

### 3. What Was Tested & Exact Observed Results
- `go vet ./...`: Passed with 0 issues.
- `go test -v -race -timeout 60s -count=1 ./...`: **23/23 tests passed** across all 7 testable packages (`internal/domain` 4, `internal/store` 4, `internal/policy` 4, `internal/mast` 3, `internal/provider` 3, `internal/controlplane` 3, `internal/api` 2).
- `./scripts/verify_p1_e2e.sh` (live daemon + sample Go repo + `mock` + `go test -v ./...`):
  - Dashboard `GET /`: `HTTP 200`
  - Complex task reached `AWAITING_APPROVAL` in `10,268 ms` (`go test -v ./...` duration `10,068 ms`)
  - Evidence SHA-256: `32c971c2cfcfb93da67b4ac02fdfc24f7fdfea53ea98ed73caa8544e3dd0abae`, `exit_code=0`, `verified=true`
  - `approve` -> `COMPLETED`; SSE `Last-Event-ID: 1` replayed from `id: 2`; `COMPLETED` state persisted across `SIGTERM` shutdown & restart.

### 4. Resource Consumption (Observed on 7.8 GiB `devbox`)
- Binary size (`bin/haise`): **`17 MB`**
- Idle `VmRSS`: **`13.47 MB`** (`13,732 KiB` `/proc`, `14,127,104 B` `/api/v1/health`, heap `474,448 B`) — well below `< 150 MB` target.
- Active `VmRSS`: **`16.83 MB`** (`17,144 KiB` `/proc`, `17,645,568 B` `/api/v1/health`, heap `2,914,216 B`) — well below `< 300 MB` target.

### 5. Classified Blockers & Known Limitations
- **`CONFIG_BLOCKER` (Absent External CLIs on `devbox`):** `codex`, `agy`, `copilot`, `colab`, `tailscale`, `llama-cli`, `n8n`, `gc`, `bd`, `dolt` are not installed on `devbox`; live execution of those adapters cannot be verified here without installation & authentication.
- **`UNKNOWN` (Target Physical Nodes):** Exact CPU/GPU on Node A (ThinkBook) and actual RAM on Node C (Desktop) plus Node B/C live `haise doctor` runs remain unverified until deployed on those physical hosts.
- **Scope Limitations in P1:** `runComplexAnalysisPhase` uses deterministic stub Sublead commits rather than invoking distinct live Sublead A (`codex`) and Sublead B (`agy`) reasoning turns; multi-node remote worker placement, Colab CLI jobs, and local LLM Supervision are planned in P2–P6.

### 6. Remaining Work & Recommended Next Phase
- **Remaining:** P2 (Dual-Sublead live debate), P3 (Elastic Worker Pool 1–4 + Docker/sandbox runner), P4 (Distributed Tailscale Node B<->Node C execution), P5 (`google-colab-cli` adapter), P6 (`llama.cpp` Supervisor & benchmark harness), P7 (Mobile notifications/PWA), P8 (Maintenance, ARTEX/Shannon, n8n workflows), P9 (Controlled 7-config scientific ablation).
- **Recommended Next Phase:** **P2 — Dual-Sublead Loop** (connect `IntelligenceProvider` sessions to Sublead A and Sublead B blinded hypotheses, structured cross-critique rounds bounded by `MaxDebateRounds`, and evidence-grounded conflict resolution).
