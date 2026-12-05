# HAISE V9 Test & Verification Evidence

All measurements below were collected directly on `devbox` (`Linux devbox 6.18.65 x86_64`, `2` vCPUs Intel(R) Xeon(R) CPU @ 2.30GHz, `7,958 MB` RAM, cgroup v2 `memory.max = 7,446 MiB`) on branch `feat/haise-p4-distributed-cluster` (`2026-12-05`).

---

## 1. Static Analysis & Race-Enabled Test Suite

**Command:**
```bash
go vet ./... && go test -v -race -timeout 480s -count=1 ./...
```

**Observed Result:** **PASS** (0 warnings, **`160` runnable top-level test functions passed** + **`18` subtests passed** across **`13` testable packages**, **`2` skipped** [`TestP3ControlledBenchmarkSuite` and `TestP4ControlledBenchmarkSuite`, gated by `HAISE_RUN_BENCHMARKS=1`], `0` failures, `0` data races; `cmd/haise` and `internal/ui` have `[no test files]`):

| Package | Top-Level Passed | Subtests Passed | Skipped | Elapsed | Verified Invariants |
|---|---:|---:|---:|---:|---|
| `internal/api` | 19 | 0 | 0 | `30.893s` | Bearer auth, SSE replay, bound approval `409`, P3 pool/graph routes, **14/14 P4 wire/auth/TLS/PKI tests (`TestP4_01`..`TestP4_14`)** |
| `internal/controlplane` | 76 | 0 | 1 | `365.434s` | P1/P2/P2.5 tests, 38 P3 tests, **20/20 P4 distributed tests (`TestP4_15`..`TestP4_34`)**; P3 benchmark skipped |
| `internal/debate` | 13 | 4 | 0 | `17.912s` | Blind commit-reveal, provenance checks, `linux-ns` `VerificationRequest`s, anti-false-consensus, DAG synthesis |
| `internal/domain` | 5 | 0 | 0 | `1.046s` | Parent state machine, child DAG transitions, Schema v5 P4 enums & validations |
| `internal/execsec` | 18 | 0 | 0 | `7.520s` | Policy parser/sanitizer, `linux-ns`, `docker` fail-closed, **3 `CgroupV2DelegatedEnforcer` tests** |
| `internal/mast` | 4 | 0 | 0 | `1.031s` | `FM-1.1`, `FM-1.3`, `FM-1.4`, `FM-3.1`, `FM-3.6` detectors |
| `internal/nodeproto` | 2 | 8 | 0 | `1.105s` | Protocol version/ID/SHA-256 validators + safe `tar.gz` extraction rejecting traversal/symlinks/hardlinks/`.git`/bombs |
| `internal/policy` | 4 | 0 | 0 | `1.047s` | Loopback/Tailscale bearer auth bind, anti-rotation, mandatory approval gate |
| `internal/provider` | 5 | 2 | 0 | `1.381s` | Git worktree + `repoLocks`, `Setpgid` cleanup, mock path traversal block, direct-argv CLI containment |
| `internal/redact` | 1 | 0 | 0 | `1.025s` | Secret literals, `Bearer`, `sk-`, `gh*`, `AIza`, `enr_`, `nd_` pattern scrubbing |
| `internal/runner` | 4 | 0 | 1 | `97.998s` | **4/4 real multi-process HTTPS tests (`TestP4_35`..`TestP4_38`)**; P4 benchmark skipped |
| `internal/store` | 8 | 4 | 0 | `11.915s` | WAL + Schema v4/v5 migrations, idempotency, DAG cycles, `lease_token` fencing, P4 assignment recovery (`TestSchemaV5*`, `TestDistributedAssignment*`) |
| `internal/transport` | 1 | 0 | 0 | `1.118s` | `TestTLS13AndMTLSValidationAndFailClosed` (TLS 1.3 pin, `InsecureSkipVerify: false`, mTLS cert/CA checks) |

*(Dedicated P4 subset run `go vet ./... && go test -v -race -timeout 360s -count=1 ./internal/api ./internal/controlplane ./internal/runner -run TestP4` passed all **`38/38` `TestP4_01`..`TestP4_38`** tests in `13.252s + 124.334s + 93.600s`.)*

---

## 2. Live Toolchain, Cgroup, Pool & Provider Probe (`go run ./cmd/haise doctor`)

**Observed Output (`2026-12-05`):**
- **Hardware:** `devbox (linux/amd64) | 2 CPUs (Intel(R) Xeon(R) CPU @ 2.30GHz) | RAM: 7229 MB avail / 7958 MB total | GPU: none detected`
- **Cgroup v2 (`/cmdlauncher.slice`):** `mem=7446 MiB (cur=1051 MiB, peak=2468 MiB) | cpu=max | pids=max`
- **Worker Pool Effective Capacity (requested up to 4):** `cpu-bound=2 | io-bound=4`
- **Sandbox Isolation Backends:**
  - `docker`: **`SANDBOX_BLOCKER`** (`docker engine 29.10.0 reachable but no local OCI sandbox image configured (HAISE_SANDBOX_DOCKER_IMAGE unset)`, `aggregate_limits_enforced=false`)
  - `linux-ns`: **`READY`** (`unshare(user,mount,uts,ipc,net,pid) + pivot_root + ro rootfs + non-root uid=65534 + no-new-privs + prlimit`, `aggregate_limits_enforced=false`)
- **Local Toolchains (`READY`):** `git 2.56.1`, `go` (`go1.26.0`), `rustc 1.100.0`, `cargo 1.100.0`, `python3 3.12.16`, `node v22.23.5`, `docker 29.10.0`, `gh 2.103.3`, `tmux`, `jq 1.7`, `sqlite3 3.50.6`
- **External / Upstream CLIs (`CONFIG_BLOCKER`):** `gc`, `bd`, `dolt`, `colab`, `tailscale`, `llama-cli`, `n8n`, `codex`, `agy`, `copilot`
- **Intelligence Providers:** `mock` (`READY`), `cli-codex` / `cli-antigravity` / `cli-copilot` (`CONFIG_BLOCKER`)

---

## 3. Sequential End-to-End Verification Scripts (`P1` through `P4A`)

1. **`./scripts/verify_p1_e2e.sh` — PASS:** Idle `18,368 KiB`, Active `21,912 KiB`, `AWAITING_APPROVAL` in `2,397 ms` (`verify` `692 ms`) -> `COMPLETED`, SSE replay & restart verified.
2. **`./scripts/verify_p2_e2e.sh` — PASS:** Idle `18,232 KiB`, Active `22,156 KiB`, `SKIPPED_TRIVIAL`, Complex `AWAITING_APPROVAL` in `6,228 ms` (`rounds=1, calls=4, verifications=1, tokens="UNKNOWN"`), mismatch rejected + bound approval -> `COMPLETED`.
3. **`./scripts/verify_p25_security.sh` — PASS:** Idle `18,392 KiB`, Active `21,156 KiB`, `PeakTreeRSS=21,860 KiB`, `linux-ns=READY`, `docker=SANDBOX_BLOCKER`, unsafe `verify_command` -> `EXEC_POLICY_DENIED`, malicious debate request blocked, safe task -> `COMPLETED`.
4. **`./scripts/verify_p3_e2e.sh` — PASS:** Idle `18,340 KiB`, Active Peak `22,552 KiB`, `PeakTreeRSS=43,300 KiB`, Diamond DAG (`children=4, completed=4, peak_workers=2, eff_cap=2, backend="linux-ns"`), user `main` untouched, bound approval -> `COMPLETED`.
5. **`./scripts/verify_p4a_e2e.sh` — PASS:** Ephemeral TLS 1.3 PKI, HTTPS CP (`--local-workers 0 --workers 4`), Idle CP `19,508 KiB`, Idle runners `10,700 KiB` + `10,712 KiB`, Active CP `23,608 KiB`, Active runners `17,332 KiB` + `17,424 KiB`; Diamond DAG clean repo + bound approval, CP mid-flight restart reconnect, `SIGKILL` failover + stale HTTP `400` reject, `drain` fallback + `resume` + SSE replay; metrics `assignments_created=8, assignments_expired=1, assignments_reassigned=1, source_bytes_transferred=5226, artifact_bytes_transferred=2300`.

---

## 4. Controlled P4A Loopback Benchmarks (`HAISE_RUN_BENCHMARKS=1`)

`HAISE_RUN_BENCHMARKS=1 go test -v -timeout 360s -count=1 ./internal/runner -run TestP4ControlledBenchmarkSuite` — **PASS (`241.352s`)**:
- `LocalOnly_2Workers`: Workload A median `2,909 ms`, Workload B median `7,318 ms`, CP RSS `18,416 -> 23,932 KiB`.
- `Remote_1Runner_2Slots`: Workload A median `5,322 ms`, Workload B median `13,097 ms`, CP RSS `18,160 -> 24,724 KiB`, Runner RSS `9,364 -> 17,984 KiB`.
- `Remote_2Runners_4Slots` (2-vCPU loopback contention): Workload A median `5,527 ms`, Workload B median `21,636 ms`, CP RSS `18,464 -> 24,776 KiB`, Runners RSS sum `12,456 -> 35,436 KiB`.
- `Failover_SIGKILL_RecoveryLatency`: `11,021 ms` end-to-end (`store_recovery_duration_ms = 10.29 ms`). Full tables in [P4_BENCHMARK_RESULTS.md](P4_BENCHMARK_RESULTS.md).

---

## 5. Acceptance & Classification Summary

| Verification Dimension | Measured Result | Status |
|---|---|---|
| Wire Protocol (`haise.node.v1`), Auth Separation & PKI/TLS 1.3 | `TestP4_01`..`TestP4_14` passed (`-race`) | **`P4A_PROTOCOL_VALIDATED`** |
| Multi-Process HTTPS Runners, Failover, Restart & Loopback E2E | `TestP4_35`..`TestP4_38` + `verify_p4a_e2e.sh` + `TestP4ControlledBenchmarkSuite` | **`P4A_MULTI_PROCESS_VALIDATED`** |
| Delegated Cgroup v2 (`devbox`), Docker Image, External CLIs | `aggregate_limits_enforced=false` (fail-closed gate tested), `docker` `SANDBOX_BLOCKER`, CLIs `CONFIG_BLOCKER` | **Disclosed Blockers** |
| **Overall P4A Gate** | `160/160` runnable `-race` tests + P1–P4A E2E scripts pass | **`P4A_CONDITIONAL_PASS`** |
| Physical Multi-Machine Deployment (Node B + Node C + ThinkBook) | Runbook & `p4b_*` scripts ready; requires real physical hosts | **`P4B_PHYSICAL_VALIDATION_PENDING`** |
| Live External Provider CLIs (`codex`, `agy`, `copilot`) | Requires installation & auth on physical nodes | **`P4C_LIVE_PROVIDER_VALIDATION_PENDING`** |
