# HAISE V9 Test & Verification Evidence

All measurements below were collected directly on `devbox` (Linux x86_64, 2 vCPUs Intel(R) Xeon(R) CPU @ 2.30GHz, `7,958 MB` RAM) on branch `feat/haise-p2-dual-sublead` (`2026-12-04`).

---

## 1. Static Analysis & Race-Enabled Test Suite

**Command:**
```bash
go vet ./... && go test -v -race -timeout 90s -count=1 ./...
```

**Observed Result:** **PASS** (0 warnings, **48 top-level test functions** passed across **9 testable packages**, `0` failures, `0` skipped; `cmd/haise` & `internal/ui` have no test files):

| Package | Tests Passed | Elapsed | Verified Invariants |
|---|---|---|---|
| `internal/api` | 4 | `4.128s` | Fail-closed bearer auth + dashboard `200`, authenticated REST/SSE `Last-Event-ID` replay, `GET /debate` structure + `409` commit/artifact mismatch rejection + exact bound approval, secret pattern redaction |
| `internal/controlplane` | 12 | `19.155s` | 3 P1 lifecycle/MAST/cancel tests + `TestP2_12` transient Sublead recovery, `TestP2_14` Round-0 replay & `DEBATING` crash recovery, `TestP2_15` stale lease rejection across P2 boundaries, `TestP2_17` non-bypassable human approval, `TestP2_18` trivial skip (`0` calls), `TestP2_19` unresolved disagreement escalation, `TestP2_20` concurrent submissions, `TestHardening_ApprovalBoundToCommitAndArtifactHash`, `TestHardening_CrossProviderIdentityIsolation` |
| `internal/debate` | 13 (incl. 4 subtests in `TestP2_16`) | `7.070s` | `TestP2_01` read-only isolated worktree checks, `TestP2_02` premature reveal blocked, `TestP2_03` wrong digest/baseline/immutable rejection, `TestP2_04` zero blind leak in events, `TestP2_05` deterministic baseline provenance validation, `TestP2_06` fabricated ref rejection, `TestP2_07` stale commit rejection, `TestP2_08` anti-false-consensus rejection, `TestP2_09` `VerificationRequest` conflict settlement, `TestP2_10` repeated-argument early halt, `TestP2_11` round/call caps, `TestP2_13` idempotent resubmission, `TestP2_16` DAG cycle/unknown-dep/missing-test/ownership conflict rejection |
| `internal/domain` | 4 | `1.049s` | Trivial fast-path, complex/standard/high_uncertainty Dual-Sublead transitions, rework/retry/pause/cancel transitions, illegal/terminal transition rejection |
| `internal/mast` | 3 | `1.023s` | `FM-1.1` spec/git validation, `FM-1.3` repeated-failure loop halting, `FM-3.1` premature completion detection |
| `internal/policy` | 4 | `1.024s` | Loopback & Tailscale mandatory `--auth-token` bind enforcement, `0.0.0.0`/LAN/`client_only`/`ephemeral_colab` rejections, anti-account-rotation rules, security lab scope enforcement, mandatory human approval gate non-bypassability |
| `internal/provider` | 3 | `1.364s` | Detached Git worktree isolation + SHA-256 diff hashing, `Setpgid` process-group `SIGTERM`/`SIGKILL` child-tree cleanup, path-traversal edit blocking |
| `internal/redact` | 1 | `1.018s` | Literal env secret, `Bearer`, `sk-`, `gh[pousr]_`, `github_pat_`, and `AIza` pattern scrubbing |
| `internal/store` | 4 | `2.108s` | SQLite WAL + `foreign_keys=1`, idempotent submission, DAG dependency readiness & cycle rejection, monotonic `lease_token` fencing rejecting stale evidence/transitions (`ErrStaleLease`), blinded commit-reveal & crash recovery |

---

## 2. Live Toolchain & Provider Probe (`./bin/haise doctor`)

**Observed Output (`2026-12-04`):**
- **Hardware:** `devbox (linux/amd64) | 2 CPUs (Intel(R) Xeon(R) CPU @ 2.30GHz) | RAM: 7297 MB avail / 7958 MB total | GPU: none detected`
- **Local Toolchains (`READY`):** `git 2.56.1`, `go`, `rustc 1.100.0`, `cargo 1.100.0`, `python3 3.12.16`, `node v22.23.5`, `docker 29.10.0`, `gh 2.103.3`, `tmux`, `jq 1.7`, `sqlite3 3.50.6`
- **External / Upstream CLIs (`CONFIG_BLOCKER` — not installed on `devbox`):** `gc`, `bd`, `dolt`, `colab`, `tailscale`, `llama-cli`, `n8n`, `codex`, `agy`, `copilot`
- **Intelligence Providers:** `mock` (`READY`), `cli-codex` (`CONFIG_BLOCKER`), `cli-antigravity` (`CONFIG_BLOCKER`), `cli-copilot` (`CONFIG_BLOCKER`)

---

## 3. End-to-End P1 & P2 Verification Scripts

### A. `./scripts/verify_p1_e2e.sh` — **PASS**
- **Compiled Binary (`bin/haise` `0.2.0-p2`):** `17M`
- **Security Checks:** Auto-generated `auth.token` permissions `600`; unauthenticated `GET /api/v1/health` -> `HTTP 401`; Dashboard `GET /` -> `HTTP 200`
- **Idle Control-Plane Memory:** `/proc/<pid>/status` `VmRSS = 14,200 KiB`; `/api/v1/health` `process_rss_bytes = 14,614,528` (**`13.94 MB`**), `heap_alloc_bytes = 533,584`, `num_goroutine = 8`
- **Active Control-Plane Memory:** `/proc/<pid>/status` `VmRSS = 17,064 KiB`; `/api/v1/health` `process_rss_bytes = 17,571,840` (**`16.76 MB`**), `heap_alloc_bytes = 2,817,120`, `num_goroutine = 8`
- **Complex Task (`Implement Multiply`):** Reached `AWAITING_APPROVAL` in `664 ms`; Evidence `exit_code=0`, `verified=true`, `duration_ms=371`, `artifact_hash="32c971c2cfcfb93da67b4ac02fdfc24f7fdfea53ea98ed73caa8544e3dd0abae"`; `approve` -> `COMPLETED`; SSE `Last-Event-ID: 1` replay & restart persistence verified.

### B. `./scripts/verify_p2_e2e.sh` — **PASS** (`P2_MOCK_VALIDATED`)
- **Security Checks:** `auth.token` mode `600`, unauthenticated `GET /api/v1/health` -> `HTTP 401`
- **Memory:** Idle `/proc` `VmRSS = 14,180 KiB` (`< 153,600 KiB`); Active `/proc` `VmRSS = 18,056 KiB` (`< 307,200 KiB`)
- **Trivial Fast-Path:** Completed cleanly with `plan_acceptance_outcome = "SKIPPED_TRIVIAL"`, `provider_calls = 0`, `submissions = []`
- **Complex Dual-Sublead Debate & Verification Settlement:** Conflicting Round 0 claims settled by `VerificationRequest` (`go test ./...`), reached `AWAITING_APPROVAL` in `1,193 ms`; `/api/v1/tasks/{id}/debate` verified `outcome = "ACCEPTED"`, `rounds = 1`, `calls = 4`, `verifications = 1`, `tokens = "UNKNOWN"`, `validated = true`, and all submissions revealed with valid 64-hex SHA-256 commitments
- **Bound Approval Gate:** Wrong `--expected-commit deadbeef000000` rejected (`409` -> remained `AWAITING_APPROVAL`); exact `--expected-commit` + `--expected-artifact-hash` accepted -> `COMPLETED`; SSE replay & restart persistence verified.

---

## 4. Acceptance Target & Classification Summary

| Verification Dimension | Measured Result | Classification / Status |
|---|---|---|
| Idle RSS `< 150 MB` | `13.94 MB` (`14,200 KiB`) / `14,180 KiB` | **PASS** |
| Active RSS `< 300 MB` | `16.76 MB` (`17,064 KiB`) / `18,056 KiB` | **PASS** |
| All 20 P2 scenarios + P1 hardening + existing P1 tests (`-race`) | `48/48` top-level tests across `9` packages | **PASS (`P2_MOCK_VALIDATED`)** |
| Live `cli-codex` + `cli-antigravity` execution on `devbox` | Binaries `codex` and `agy` not installed (`CONFIG_BLOCKER`) | **`P2_BLOCKED`** |
| **Overall P2 Gate** | Control plane & mock/test validation complete; live CLIs pending Node B/C | **`P2_CONDITIONAL_PASS`** |
