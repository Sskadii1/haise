# HAISE V9 Test & Verification Evidence

All measurements below were collected directly on `devbox` (`Linux devbox 6.18.65 x86_64`, 2 vCPUs Intel(R) Xeon(R) CPU @ 2.30GHz, `7,958 MB` RAM) on branch `feat/haise-p25-execution-hardening` (`2026-12-05`).

---

## 1. Static Analysis & Race-Enabled Test Suite (Cold-Cache Run)

**Command (run cleanly after `rm -rf ~/.cache/haise/go-stdcache-v2-*`):**
```bash
go vet ./... && go test -v -race -timeout 300s -count=1 ./...
```

**Observed Result:** **PASS** (0 warnings, **69 top-level test functions** passed across **10 testable packages**, `0` failures, `0` skipped, `0` races; `cmd/haise` & `internal/ui` have no test files):

| Package | Tests Passed | Elapsed | Verified Invariants |
|---|---|---|---|
| `internal/api` | 4 | `8.525s` | Fail-closed bearer auth + dashboard `200`, authenticated REST/SSE `Last-Event-ID` replay, `GET /debate` structure + `409` commit/artifact mismatch rejection + exact bound approval, secret pattern redaction |
| `internal/controlplane` | 18 | `78.548s` | 3 P1 lifecycle/MAST/cancel tests (incl. `40.09s` cold stdcache build in `TestEndToEndApprovalAndReworkLifecycle`), 6 P2.5 security tests (`TestP25MaliciousDebateVerificationRequestBlocked`, `TestP25UnsafeVerifyCommandRejectedAtSubmission`, `TestP25SandboxBlockerFailsClosedWithoutFallback`, `TestP25StoreSchemaV3EvidenceIntegrityAndBoundApproval`, `TestP25MockProviderBlocksSymlinkEscape`, `TestP25CLIProviderDirectArgvAndScopedCredentials`), and 9 P2 tests |
| `internal/debate` | 13 (incl. 4 subtests in `TestP2_16`) | `32.589s` | `TestP2_01`..`TestP2_16`: blind commit-reveal, baseline commit provenance, `VerificationRequest` settlement inside `linux-ns` (`TestP2_09` `22.20s`), anti-false-consensus, early halt, round caps, DAG synthesis checks |
| `internal/domain` | 4 | `1.023s` | Trivial fast-path, complex/standard/high_uncertainty Dual-Sublead transitions, rework/retry/pause/cancel transitions, illegal/terminal transition rejection |
| `internal/execsec` | 14 | `6.913s` | Shell metacharacter guard, operation allowlist, banned flags, symlink/traversal escape prevention, secret-free `BuildSanitizedEnv`, scoped `BuildProviderEnv`, trust/network boundary, fail-closed `UnavailableBackend` & `docker`, real `linux-ns` isolation/timeout/truncation, canonical `SpecSHA256` |
| `internal/mast` | 3 | `1.029s` | `FM-1.1` spec/git validation, `FM-1.3` repeated-failure loop halting, `FM-3.1` premature completion detection |
| `internal/policy` | 4 | `1.026s` | Loopback & Tailscale mandatory `--auth-token` bind enforcement, `0.0.0.0`/LAN/`client_only`/`ephemeral_colab` rejections, anti-account-rotation rules, security lab scope enforcement, mandatory human approval gate non-bypassability |
| `internal/provider` | 4 | `1.458s` | Detached Git worktree isolation + SHA-256 diff hashing (`NewHardenedGitCmd`), `OpFixtureExec` helper tree, `Setpgid` process-group `SIGTERM`/`SIGKILL` child-tree cleanup, path-traversal edit blocking |
| `internal/redact` | 1 | `1.044s` | Literal env secret, `Bearer`, `sk-`, `gh[pousr]_`, `github_pat_`, and `AIza` pattern scrubbing |
| `internal/store` | 4 | `3.224s` | SQLite WAL + Schema v3 migrations + `foreign_keys=1`, idempotent submission, DAG dependency readiness & cycle rejection, monotonic `lease_token` fencing (`ErrStaleLease`), blinded commit-reveal & crash recovery |

---

## 2. Live Toolchain, Sandbox & Provider Probe (`go run ./cmd/haise doctor`)

**Observed Output (`2026-12-05`):**
- **Hardware:** `devbox (linux/amd64) | 2 CPUs (Intel(R) Xeon(R) CPU @ 2.30GHz) | RAM: 7259 MB avail / 7958 MB total | GPU: none detected`
- **Sandbox Isolation Backends:**
  - `docker`: **`SANDBOX_BLOCKER`** (`docker engine 29.10.0 reachable but no local OCI sandbox image configured (HAISE_SANDBOX_DOCKER_IMAGE unset)`)
  - `linux-ns`: **`READY`** (`unshare(user,mount,uts,ipc,net,pid) + pivot_root + ro rootfs + non-root uid=65534 + no-new-privs + prlimit`)
- **Local Toolchains (`READY`):** `git 2.56.1`, `go`, `rustc 1.100.0`, `cargo 1.100.0`, `python3 3.12.16`, `node v22.23.5`, `docker 29.10.0`, `gh 2.103.3`, `tmux`, `jq 1.7`, `sqlite3 3.50.6`
- **External / Upstream CLIs (`CONFIG_BLOCKER` — not installed on `devbox`):** `gc`, `bd`, `dolt`, `colab`, `tailscale`, `llama-cli`, `n8n`, `codex`, `agy`, `copilot`
- **Intelligence Providers:** `mock` (`READY`), `cli-codex` (`CONFIG_BLOCKER`), `cli-antigravity` (`CONFIG_BLOCKER`), `cli-copilot` (`CONFIG_BLOCKER`)

---

## 3. End-to-End P1, P2 & P2.5 Verification Scripts (Run Sequentially)

### A. `./scripts/verify_p1_e2e.sh` — **PASS**
- **Compiled Binary (`bin/haise` `0.2.5-p25`):** `18M`
- **Security Checks:** Auto-generated `auth.token` permissions `600`; unauthenticated `GET /api/v1/health` -> `HTTP 401`; Dashboard `GET /` -> `HTTP 200`
- **Idle Control-Plane Memory:** `/proc/<pid>/status` `VmRSS = 14,464 KiB`; `/api/v1/health` `process_rss_bytes = 14,880,768` (**`14.19 MB`**), `heap_alloc_bytes = 581,024`, `num_goroutine = 8`
- **Active Control-Plane Memory:** `/proc/<pid>/status` `VmRSS = 20,320 KiB`; `/api/v1/health` `process_rss_bytes = 20,824,064` (**`19.86 MB`**), `heap_alloc_bytes = 1,807,072`, `num_goroutine = 8`
- **Complex Task (`task-1718e203`):** Reached `AWAITING_APPROVAL` in `24,141 ms` (first-time cold `go1.24.3` cache warmup; verify evidence `duration_ms = 647`, `exit_code = 0`, `verified = true`, `artifact_hash = "32c971c2cfcfb93da67b4ac02fdfc24f7fdfea53ea98ed73caa8544e3dd0abae"`); `approve` -> `COMPLETED`; SSE `Last-Event-ID: 1` replay & restart persistence verified.

### B. `./scripts/verify_p2_e2e.sh` — **PASS** (`P2_MOCK_VALIDATED`)
- **Security Checks:** `auth.token` mode `600`, unauthenticated `GET /api/v1/health` -> `HTTP 401`
- **Memory:** Idle `/proc` `VmRSS = 14,372 KiB` (`< 153,600 KiB`); Active `/proc` `VmRSS = 18,540 KiB` (`< 307,200 KiB`)
- **Trivial Fast-Path:** Completed cleanly with `outcome = SKIPPED_TRIVIAL`, `provider_calls = 0`
- **Complex Dual-Sublead Debate & Verification Settlement (`task-4ca3174e`):** Conflicting Round 0 claims settled by `VerificationRequest` (`go test ./...`) in `linux-ns`, reached `AWAITING_APPROVAL` in `2,377 ms`; telemetry `{"outcome":"ACCEPTED","rounds":1,"calls":4,"verifications":1,"tokens":"UNKNOWN"}`
- **Bound Approval Gate:** Wrong `--expected-commit` rejected (remained `AWAITING_APPROVAL`); exact bound approval -> `COMPLETED`; SSE replay & restart persistence verified.

### C. `./scripts/verify_p25_security.sh` — **PASS** (`P25_SECURITY_MOCK_VALIDATED` + `P25_SANDBOX_VALIDATED`)
- **Doctor Probe (`--json`):** Verified `linux-ns = READY`, `docker = SANDBOX_BLOCKER`
- **Memory:** Idle `VmRSS = 14,384 KiB`, Active `VmRSS = 17,532 KiB`, `PeakTreeRSS = 18,172 KiB`
- **Unsafe `verify_command` Blocked at Submission:** Submitted shell `verify_command` transitioned immediately to `FAILED` (`EXEC_POLICY_DENIED`), without executing payload or creating canary file
- **Malicious Debate `VerificationRequest` Blocked:** Complex Dual-Sublead round `VerificationRequest` (`sh -c ...`) recorded `blocked = true, verified = false, execution_backend = "policy_denied"`, never created canary file, while safe peer `go test -v ./...` executed cleanly inside `linux-ns` (`operation_id = "go.test", verified = true`)
- **Safe `linux-ns` Verified Task (`task-8f5ced34`):** Reached `AWAITING_APPROVAL` with `execution_backend = "linux-ns"`, `operation_id = "go.test"`, 64-hex `spec_sha256`, `verified = true`; bound approval -> `COMPLETED`.

---

## 4. Acceptance Target & Classification Summary

| Verification Dimension | Measured Result | Classification / Status |
|---|---|---|
| Idle RSS `< 150 MB` | `14.19 MB` (`14,464 KiB`) / `14,372 KiB` / `14,384 KiB` | **PASS** |
| Active RSS `< 300 MB` | `19.86 MB` (`20,320 KiB`) / `18,540 KiB` / `18,172 KiB` (`PeakTreeRSS`) | **PASS** |
| All 69 `-race` Tests Across 10 Packages + 3 E2E Scripts | `69/69` tests (`0` fails, `0` skipped, `0` races) + P1/P2/P2.5 E2E PASS | **PASS (`P25_SECURITY_MOCK_VALIDATED`)** |
| `linux-ns` OS Sandbox Isolation Backend | Real `unshare` + `pivot_root` + ro + netns + `uid=65534` + `prlimit` verified | **`P25_SANDBOX_VALIDATED`** |
| `docker` Container Sandbox Backend | Docker 29.10.0 reachable, `HAISE_SANDBOX_DOCKER_IMAGE` unset, fails closed | **`SANDBOX_BLOCKER`** |
| Live `cli-codex` + `cli-antigravity` + `cli-copilot` Execution on `devbox` | Binaries missing on `devbox` (`CONFIG_BLOCKER`) | **`P25_BLOCKED`** |
| **Overall P2.5 Gate** | All no-shell/sandbox/schema security gates validated; external CLIs & custom Docker image pending Node B/C | **`P25_CONDITIONAL_PASS`** |
