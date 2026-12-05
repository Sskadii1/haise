# HAISE V9 Test & Verification Evidence

All measurements below were collected directly on `devbox` (`Linux devbox 6.18.65 x86_64`, `2` vCPUs Intel(R) Xeon(R) CPU @ 2.30GHz, `7,958 MB` RAM, cgroup v2 `memory.max = 7,446 MiB`) on branch `feat/haise-p3-elastic-workers` (`2026-12-05`).

---

## 1. Static Analysis & Race-Enabled Test Suite

**Command:**
```bash
go vet ./... && go test -v -race -timeout 300s -count=1 ./...
```

**Observed Result:** **PASS** (0 warnings, **114/114 runnable top-level test functions** passed across **10 testable packages**, **`1` skipped** [`TestP3ControlledBenchmarkSuite`, gated by `HAISE_RUN_BENCHMARKS=1`], `0` failures, `0` data races; `cmd/haise` & `internal/ui` have no test files):

| Package | Passed | Skipped | Elapsed | Verified Invariants |
|---|---:|---:|---:|---|
| `internal/api` | 5 | 0 | `14.122s` | Fail-closed bearer auth + dashboard `200`, SSE replay, `GET /debate` + `409` mismatch + bound approval, secret redaction, `GET /api/v1/pool`, `/tasks/{id}/children`, `/tasks/{id}/integration` |
| `internal/controlplane` | 56 | 1 | `207.820s` | 3 P1 lifecycle tests, 9 P2 tests, 6 P2.5 security tests, and **38/38 P3 scenario tests (`TestP3_01`..`TestP3_38`)**; `TestP3ControlledBenchmarkSuite` skipped cleanly without `HAISE_RUN_BENCHMARKS=1` |
| `internal/debate` | 13 (incl. 4 subtests in `TestP2_16`) | 0 | `10.771s` | `TestP2_01`..`TestP2_16`: blind commit-reveal, provenance checks, `VerificationRequest` settlement in `linux-ns`, anti-false-consensus, early halt, round caps, DAG synthesis |
| `internal/domain` | 5 | 0 | `1.052s` | Parent fast-path, complex loop, rework/retry/cancel transitions, and `TestChildStateMachineTransitions` (Schema v4 child graph lifecycle) |
| `internal/execsec` | 15 | 0 | `7.151s` | Metacharacter guard, operation allowlist, banned flags, symlink/traversal checks, `BuildSanitizedEnv`, `BuildProviderEnv`, fail-closed `docker`, real `linux-ns`, and `TestLinuxNamespaceProbeReportsPerProcessLimitScopeAndSymlinkCacheRejected` |
| `internal/mast` | 4 | 0 | `1.030s` | `FM-1.1` spec/duplicate plan tasks, `FM-1.3` loop halt, `FM-1.4` dependency deadlock, `FM-3.1` premature completion, `FM-3.6` test tampering (`TestP3MASTDetectors`) |
| `internal/policy` | 4 | 0 | `1.031s` | Loopback/Tailscale bearer bind enforcement, anti-account-rotation rules, authorization, mandatory human approval non-bypassability |
| `internal/provider` | 5 | 0 | `1.401s` | Git worktree isolation + SHA-256 diff (`NewHardenedGitCmd`), child-tree `Setpgid` kill, mock path traversal block, `TestCLIProviderFailsClosedWithoutContainment` |
| `internal/redact` | 1 | 0 | `1.027s` | Literal env secret, `Bearer`, `sk-`, `gh[pousr]_`, `github_pat_`, and `AIza` pattern scrubbing |
| `internal/store` | 6 | 0 | `5.318s` | SQLite WAL + Schema v4 migrations + `foreign_keys=1`, idempotent submission, DAG cycles, `lease_token` fencing, blinded commit-reveal, and P3 child graph + integration queue crash recovery (`TestSchemaV4*`) |

*(Note: After tightening subtest engine cleanup inside `p3_benchmark_test.go`, `go vet ./...` and `go test -v -race -timeout 30s -count=1 ./internal/controlplane -run TestP3ControlledBenchmarkSuite` verified clean race-enabled compilation/skip alongside the `TestP3ControlledBenchmarkSuite` benchmark run.)*

---

## 2. Live Toolchain, Cgroup, Pool & Provider Probe (`go run ./cmd/haise doctor`)

**Observed Output (`2026-12-05`):**
- **Hardware:** `devbox (linux/amd64) | 2 CPUs (Intel(R) Xeon(R) CPU @ 2.30GHz) | RAM: 7284 MB avail / 7958 MB total | GPU: none detected`
- **Cgroup v2 (`/cmdlauncher.slice`):** `mem=7446 MiB (cur=832 MiB, peak=2468 MiB) | cpu=max | pids=max`
- **Worker Pool Effective Capacity (requested up to 4):** `cpu-bound=2 | io-bound=4`
- **Sandbox Isolation Backends:**
  - `docker`: **`SANDBOX_BLOCKER`** (`docker engine 29.10.0 reachable but no local OCI sandbox image configured (HAISE_SANDBOX_DOCKER_IMAGE unset)`, `aggregate_limits_enforced=false`)
  - `linux-ns`: **`READY`** (`unshare(user,mount,uts,ipc,net,pid) + pivot_root + ro rootfs + non-root uid=65534 + no-new-privs + prlimit`, `aggregate_limits_enforced=false`; `limit_scope: per-process prlimit (RLIMIT_DATA/CPU/FSIZE/NOFILE); aggregate tree memory/PID caps require cgroup v2 delegation or Docker`)
- **Local Toolchains (`READY`):** `git 2.56.1`, `go` (`go1.26.0`), `rustc 1.100.0`, `cargo 1.100.0`, `python3 3.12.16`, `node v22.23.5`, `docker 29.10.0`, `gh 2.103.3`, `tmux`, `jq 1.7`, `sqlite3 3.50.6`
- **External / Upstream CLIs (`CONFIG_BLOCKER` — not installed on `devbox`):** `gc`, `bd`, `dolt`, `colab`, `tailscale`, `llama-cli`, `n8n`, `codex`, `agy`, `copilot`
- **Intelligence Providers:** `mock` (`READY`), `cli-codex` (`CONFIG_BLOCKER`), `cli-antigravity` (`CONFIG_BLOCKER`), `cli-copilot` (`CONFIG_BLOCKER`)

---

## 3. Sequential End-to-End Verification Scripts (`P1`, `P2`, `P2.5`, `P3`)

1. **`./scripts/verify_p1_e2e.sh` — PASS:** Auto-generated `auth.token` (`600`), unauth `GET /api/v1/health` -> `401`, Dashboard `200`; Idle `/proc` `VmRSS = 16,592 KiB` (`16.28125 MB` JSON), Active `VmRSS = 20,944 KiB` (`20.45703125 MB` JSON); complex task `task-a9b2a280` -> `AWAITING_APPROVAL` in `3,130 ms` (`verify` `1,438 ms`) -> `COMPLETED`; SSE `Last-Event-ID` replay & restart persistence verified.
2. **`./scripts/verify_p2_e2e.sh` — PASS:** Idle `VmRSS = 16,496 KiB`, Active `VmRSS = 20,808 KiB`; `SKIPPED_TRIVIAL` (`provider_calls=0`); complex task `task-aed25a60` -> `AWAITING_APPROVAL` in `5,957 ms` (`outcome=ACCEPTED, rounds=1, calls=4, verifications=1, tokens="UNKNOWN"`); commit mismatch rejected, bound approval -> `COMPLETED`; SSE replay & restart persistence verified.
3. **`./scripts/verify_p25_security.sh` — PASS:** Idle `VmRSS = 16,664 KiB`, Active `VmRSS = 19,812 KiB`, `PeakTreeRSS = 20,584 KiB`; `linux-ns=READY`, `docker=SANDBOX_BLOCKER`; unsafe `verify_command` blocked (`EXEC_POLICY_DENIED`); malicious debate `VerificationRequest` blocked while safe verification ran in `linux-ns` (`ESCALATED`); safe task `task-78cc36ef` (`linux-ns`) -> `COMPLETED`.
4. **`./scripts/verify_p3_e2e.sh` — PASS:** Idle `VmRSS = 16,464 KiB`, Active Peak `VmRSS = 21,140 KiB`, **`Peak TreeRSS = 50,944 KiB`**; `haise serve --workers 4` (`pool_capacity`: `cpu=2`, `io=4`); `haise pool` (`requested=4, slots=4, eff_cap=2`); 4-child Diamond DAG (`T1 -> T2, T3 -> T4`, `task-310c285a`) executed across isolated worktrees & transitive dependency base; `haise task graph` confirmed `children=4, completed=4, integration=4 ACCEPTED, peak_workers=2, eff_cap=2, backend="linux-ns"`; user demo `main` untouched (`POST_HEAD == BASELINE_SHA`); bound approval -> `COMPLETED`.

---

## 4. Controlled P3 Concurrency Benchmark (`HAISE_RUN_BENCHMARKS=1`)

`HAISE_RUN_BENCHMARKS=1 go test -v -timeout 600s -count=1 ./internal/controlplane -run TestP3ControlledBenchmarkSuite` — **PASS (`183.701s`)**:
- **Workload A (I/O, `DelayMs=300`):** Queue wait fell `8,758 ms -> 5,580 ms -> 445 ms` (`peak_workers` `1 -> 2 -> 4`), wall median `8,222 -> 7,736 -> 7,342 ms`, CP RSS `18.70–19.49 MiB`.
- **Workload B (CPU `linux-ns` `go test`):** `eff_cap=2` governed `w=4` to `peak_workers=2` without oversubscription, wall median `7,326 -> 7,040 -> 6,951 ms`, CP RSS `19.43–19.70 MiB`. Full tables in [P3_BENCHMARK_RESULTS.md](P3_BENCHMARK_RESULTS.md).

---

## 5. Acceptance Target & Classification Summary

| Verification Dimension | Measured Result | Status |
|---|---|---|
| Idle RSS `< 150 MB` | `16,464 KiB` (P3) / `16,592` (P1) / `16,496` (P2) / `16,664` (P2.5) | **PASS** |
| Active RSS `< 300 MB` | `21,140 KiB` CP (`50,944 KiB` PeakTreeRSS in P3 E2E; `18.70–19.70 MiB` CP in benchmarks) | **PASS** |
| All 114 Runnable `-race` Tests + 4 E2E Scripts + Benchmark Suite | `114/114` passed (`TestP3ControlledBenchmarkSuite` ran separately & passed) + all 4 E2E PASS | **PASS (`P3_MOCK_VALIDATED`)** |
| `linux-ns` OS Sandbox Isolation (`unshare`+`pivot_root`+`prlimit`) | Verified across unit, debate, P2.5 E2E, P3 E2E, and Workload B CPU benchmarks (`aggregate_limits_enforced=false`) | **`P3_SANDBOX_VALIDATED`** |
| `docker` Container Sandbox | Docker 29.10.0 reachable, `HAISE_SANDBOX_DOCKER_IMAGE` unset, fails closed | **`SANDBOX_BLOCKER`** |
| Live External Coding CLIs (`cli-codex`, `cli-antigravity`, `cli-copilot`) | Binaries missing on `devbox` (`CONFIG_BLOCKER`) | **`P3_BLOCKED`** |
| **Overall Phase P3 Gate** | Controlled pool, governor, lineage, integrator, `linux-ns`, and E2E verified on `devbox` | **`P3_CONDITIONAL_PASS`** |
