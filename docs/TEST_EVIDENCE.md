# HAISE V9 Test & Verification Evidence

All measurements below were collected directly on `devbox` (Linux `6.18.65` x86_64, 2 vCPUs @ 2.30 GHz, `7.8 GiB` RAM) on branch `feat/haise-p0-p1-mvp`.

---

## 1. Static Analysis & Race-Enabled Test Suite

**Command:**
```bash
go vet ./... && go test -v -race -timeout 60s -count=1 ./...
```

**Observed Result:** **PASS** (0 warnings, **23 tests** passed across **7 testable packages**, `cmd/haise` & `internal/ui` have no test files):

| Package | Tests Passed | Elapsed | Verified Invariants |
|---|---|---|---|
| `internal/domain` | 4 | `1.079s` | Trivial fast-path, complex loop, rework/retry/pause/cancel transitions, illegal/terminal transition rejection |
| `internal/store` | 4 | `2.225s` | SQLite WAL + `foreign_keys=1`, idempotent submission, DAG dependency readiness & cycle rejection, monotonic `lease_token` fencing rejecting stale evidence/transitions (`ErrStaleLease`), blinded Sublead commit-reveal & crash recovery (`RecoverInFlightTasks`) |
| `internal/policy` | 4 | `1.028s` | Loopback/Tailscale-with-token bind enforcement, `0.0.0.0`/LAN/`client_only`/`ephemeral_colab` rejections, anti-account-rotation rules, security lab scope enforcement, mandatory human approval gate non-bypassability |
| `internal/mast` | 3 | `1.028s` | `FM-1.1` spec/git validation, `FM-1.3` repeated-failure loop halting, `FM-3.1` premature completion detection |
| `internal/provider` | 3 | `1.392s` | Detached Git worktree isolation (main repo untouched) + SHA-256 diff hashing, `Setpgid` process-group `SIGTERM`/`SIGKILL` child-tree cleanup, path-traversal edit blocking |
| `internal/controlplane` | 3 | `7.094s` | End-to-end complex workflow (`ANALYZING -> DEBATING -> PLANNING -> EXECUTING -> VERIFYING -> REVIEWING -> AWAITING_APPROVAL -> REWORK -> COMPLETED`), `FM-1.3` loop halt escalation, active task `CancelTask` worktree cleanup & `PauseTask`/`ResumeTask` recovery |
| `internal/api` | 2 | `2.716s` | Bearer constant-time auth + embedded dashboard `200 OK`, project/task REST lifecycle + SSE `Last-Event-ID: 1` replay & deduplication |

---

## 2. Live Toolchain & Provider Probe (`./bin/haise doctor`)

**Observed Output (`2026-12-04`):**
- **Hardware:** `devbox (linux/amd64) | 2 CPUs (Intel(R) Xeon(R) CPU @ 2.30GHz) | RAM: 7132 MB avail / 7958 MB total | GPU: none detected`
- **Local Toolchains (`READY`):** `git 2.56.1`, `go`, `rustc 1.100.0`, `cargo 1.100.0`, `python3 3.12.16`, `node v22.23.5`, `docker 29.10.0`, `gh 2.103.3`, `tmux`, `jq 1.7`, `sqlite3 3.50.6`
- **External / Upstream CLIs (`CONFIG_BLOCKER` — not installed on `devbox`):** `gc`, `bd`, `dolt`, `colab`, `tailscale`, `llama-cli`, `n8n`, `codex`, `agy`, `copilot`
- **Intelligence Providers:** `mock` (`READY`), `cli-codex` (`CONFIG_BLOCKER`), `cli-antigravity` (`CONFIG_BLOCKER`), `cli-copilot` (`CONFIG_BLOCKER`)

---

## 3. End-to-End P1 Runtime Smoke & Memory Verification (`./scripts/verify_p1_e2e.sh`)

**Command:**
```bash
go build -o bin/haise ./cmd/haise && ls -lh bin/haise && ./scripts/verify_p1_e2e.sh
```

**Observed Measurements:**
- **Compiled Binary Size (`bin/haise`):** `17 MB` (`17M`)
- **Idle Control-Plane Memory:**
  - `/proc/<pid>/status` `VmRSS`: `13,732 KiB`
  - `/api/v1/health`: `process_rss_bytes = 14,127,104` (**`13.47 MB`**), `heap_alloc_bytes = 474,448`, `go_sys_bytes = 8,083,720`, `num_goroutine = 10`
- **Active Control-Plane Memory (after complex task verification):**
  - `/proc/<pid>/status` `VmRSS`: `17,144 KiB`
  - `/api/v1/health`: `process_rss_bytes = 17,645,568` (**`16.83 MB`**), `heap_alloc_bytes = 2,914,216`, `go_sys_bytes = 12,540,168`, `num_goroutine = 8`
- **Dashboard Serving (`GET /`):** `HTTP 200`
- **Complex Task Lifecycle (`Implement Multiply` via `mock` + `go test -v ./...`):**
  - Baseline Commit SHA: `7b6d0f6bcaf55617964ac2f7f28a2340628a4edc`
  - Reached `AWAITING_APPROVAL`: `10,268 ms` (of which `go test -v ./...` took `10,068 ms`)
  - Evidence Recorded: `step="verify"`, `exit_code=0`, `verified=true`, `artifact_hash="32c971c2cfcfb93da67b4ac02fdfc24f7fdfea53ea98ed73caa8544e3dd0abae"`
  - Operator Approve -> `COMPLETED`
- **SSE Replay (`Last-Event-ID: 1`):** Skipped `id: 1`, replayed from `id: 2`.
- **Daemon Restart Persistence:** Clean `SIGTERM` shutdown + restart on same `--data-dir` retained task state `COMPLETED`.

---

## 4. Section 18 Acceptance Target Mapping

| Acceptance Target | Measured Result | Status |
|---|---|---|
| Idle RSS `< 150 MB` | **`13.47 MB`** (`13,732 KiB` `/proc` `VmRSS`) | **PASS** |
| Active custom control-plane RSS `< 300 MB` | **`16.83 MB`** (`17,144 KiB` `/proc` `VmRSS`) | **PASS** |
| Bounded memory & CPU | `--workers 2` semaphore, capped `32 KiB` output buffers, `SetMaxOpenConns(1)` | **PASS** |
| No unbounded agent loops | `TestEngineMASTHaltsRepeatedVerificationFailures` (`FM-1.3` halts on repeat 2) | **PASS** |
| No acceptance of stale execution results | `TestMonotonicLeaseFencingRejectsStaleResults` (`ErrStaleLease`) | **PASS** |
| No unauthorized execution | `TestValidateServerBind`, `TestValidateProviderAccountsBlocksRotation`, `TestAuthorizeTaskExecution`, `TestEvaluateCompletionGateCannotOverrideMandatoryApproval` | **PASS** |
| No loss of committed task state | `TestBlindedHypothesisCommitRevealAndCrashRecovery` + E2E restart persistence | **PASS** |
| Correct cancellation & cleanup | `TestProcessGroupCancellationKillsChildTree` + `TestEnginePauseResumeAndCancelActiveTask` | **PASS** |
| Successful restart recovery | `RecoverInFlightTasks` recovers crashed tasks cleanly with bumped lease token | **PASS** |
