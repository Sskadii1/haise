# HAISE Phase P2.5 Completion Report — Execution Security Hardening

**Milestone:** Phase P2.5 — Execution Security Hardening (`haise.exec.v1`)  
**Overall Classification:** **`P25_CONDITIONAL_PASS`**  
**Sub-Classifications:**
- **Security Controls & Integration Suite:** **`P25_SECURITY_MOCK_VALIDATED`**
- **`linux-ns` Sandbox Backend:** **`P25_SANDBOX_VALIDATED`**
- **`docker` Sandbox Backend:** **`SANDBOX_BLOCKER`** (`docker engine 29.10.0` reachable, `HAISE_SANDBOX_DOCKER_IMAGE` unset — fails closed)
- **Live External CLI Providers (`cli-codex`, `cli-antigravity`, `cli-copilot`):** **`P25_BLOCKED`** (`CONFIG_BLOCKER` — binaries missing on `devbox`)

---

## 1. Environment & Branch Lineage

- **Execution Environment:** `Linux devbox 6.18.65 #1-NixOS SMP PREEMPT_DYNAMIC @1795419406 x86_64 x86_64 x86_64 GNU/Linux`
- **Hardware Probe:** `devbox (linux/amd64) | 2 CPUs (Intel(R) Xeon(R) CPU @ 2.30GHz) | RAM: 7259 MB avail / 7958 MB total | GPU: none detected`
- **Repository Root:** `/home/antigravity/Sskadii1/haise`
- **Active Branch:** `feat/haise-p25-execution-hardening`
- **Verified Ancestor Lineage:**
  - Protected baseline `main`: `c7e84a2270080e8663cc4269876d90dc160f27ab` (untouched; PR #1 and PR #2 remain open/unmerged Draft PRs)
  - P1 checkpoint (`feat/haise-p0-p1-mvp`): `6bcfbb49ba4d5bd6f7b57eadb242ba5f923bc9b4`
  - P2 recovered implementation: `2f140fb561aeac442864659f2a351ccacb9e7afe`
  - P2 remote doc checkpoint (`feat/haise-p2-dual-sublead`, base for P2.5): `f56dbb1cb61572977f2db867c64ea2aa3cf5b7b4`
- **Implementation Commit SHA:** `0dd5b51a591dda80af508b60497226ea452dfa82`
- **Stacked Draft PR #3:** Open/Unmerged targeting `feat/haise-p2-dual-sublead` (`https://github.com/Sskadii1/haise/pull/3`)

---

## 2. Remediated Execution Surfaces & Architecture Changes

All execution surfaces audited in [`docs/P25_EXECUTION_SURFACE_AUDIT.md`](P25_EXECUTION_SURFACE_AUDIT.md) and specified in [`docs/P25_EXECUTION_SECURITY_SPEC.md`](P25_EXECUTION_SECURITY_SPEC.md) were hardened prior to Phase P3 concurrent workers:

1. **Versioned Execution Policy & Sandbox Boundary (`internal/execsec/`):**
   - `contract.go` (`haise.exec.v1`): `TrustClass` (`untrusted_model`, `untrusted_repo`, `trusted_internal`, `synthetic_fixture`), `NetworkPolicy` (`none`, `restricted`), `BackendKind` (`docker`, `linux-ns`, `fixture`), `ExecutionRequest`, `ResolvedExecution`, `ExecutionResult`, `BackendStatus`, and fail-closed sentinels (`ErrPolicyDenied`, `ErrSandboxBlocker`, `ErrExecTimeout`, `ErrPathTraversal`, `ErrLegacyUnsupported`).
   - `registry.go`: Strict allowlist (`go.test`, `go.vet`, `go.build`, `python.pytest`, `rust.cargo_test`, `node.test`, `fs.file_exists`, fixture-only `fixture.exec`), banned dangerous toolchain flags (`-exec`, `-toolexec`, `-vettool`, `-modfile`, `-overlay`, `--manifest-path`, `-e`, etc.), and `ParseLegacyVerificationCommand` blocking shell metacharacters.
   - `policy.go`: Symlink-aware `ValidateWorkspacePath` and `ValidateWorkspaceSubpath` (blocks symlink/directory-symlink/dangling-symlink escapes via `os.Lstat` + `filepath.EvalSymlinks`), `BuildSanitizedEnv` (`GOTOOLCHAIN=local`, `GOFLAGS=-buildvcs=false`, `GOPROXY=off`, zero host secrets), `BuildProviderEnv` (per-provider token scoping, stripping `HAISE_AUTH_TOKEN` and sibling provider tokens), and canonical `SpecSHA256`.
   - `sandbox_linux.go` (`LinuxNamespaceBackend`): Compile-time static `linuxSandboxBootstrap` receiving dynamic inputs strictly as positional `argv` (`$1..$10 + "$@"`); `unshare --mount --uts --ipc --net --pid --fork --map-root-user`; read-only curated toolchain mounts (excluding `/opt/antigravity`, `/home`, `/etc/passwd`, `/var/run/docker.sock`); `pivot_root`; private `proc` & ephemeral `128m` `/tmp` `tmpfs`; nested privilege drop (`unshare --user --map-user=65534 --map-group=65534 -- setpriv --no-new-privs --inh-caps -all --ambient-caps -all -- prlimit`); Go binary-hashed read-only stdlib cache stored under a verified `0o700` user-private directory (`~/.cache/haise/go-stdcache-v2-<hash>`, synchronized cross-process via `syscall.Flock`) mounted beneath per-run `overlayfs` `/tmp/gocache`; live `Probe()`; and `-pgid` `SIGKILL` process-group reaping.
   - `sandbox_docker.go` (`DockerSandboxBackend`): Live `docker info` + `docker image inspect` probe against `HAISE_SANDBOX_DOCKER_IMAGE`, failing closed with `SANDBOX_BLOCKER` when unconfigured or missing.
   - `sandbox_fixture.go`: `TrustedFixtureBackend` rejecting non-`synthetic_fixture` requests, `UnavailableBackend` failing closed (`ErrSandboxBlocker`), `AutoSelectBackend` (`docker` -> `linux-ns` -> `UnavailableBackend`, zero host fallback).
2. **Coordinator, Engine, Provider & Mock Containment:**
   - `internal/provider/local_compute.go`: Eliminated `sh -lc` completely; restricted `RunCommand` to `ParseLegacyVerificationCommand` -> `RunSandboxed`; added `RunProviderProcess` and `NewHardenedGitCmd` (`-c core.fsmonitor=false -c core.hooksPath=/dev/null -c protocol.ext.allow=never` + clean git env).
   - `internal/provider/cli_intelligence.go`: Replaced quoted `sh -lc` command strings with direct `RunProviderProcess` argv execution and `BuildProviderEnv`.
   - `internal/provider/mock_intelligence.go`: Enforced `execsec.ValidateWorkspacePath` + `ValidateWorkspaceSubpath` against workspace symlink escapes.
   - `internal/debate/coordinator.go` & `validator.go`: Routed `runTargetedVerifications` through `RunSandboxed` (`TrustUntrustedModel`, `NetworkNone`, `ReadOnlyWorkspace: true`); persisted `Blocked: true, Verified: false` evidence + `"execution.blocked"` events; marked blocked claims `INCONCLUSIVE` (`verification_blocked:<id>`); hardened all internal `git` invocations.
   - `internal/controlplane/engine.go`: Early `validateSubmitted` rejection (`EXEC_POLICY_DENIED` + `"execution.policy_denied"`); defense-in-depth `runWorkerTask` `RunSandboxed` verification (`TrustUntrustedRepo`, `NetworkNone`, `ReadOnlyWorkspace: true`); fail-closed handling on `SANDBOX_BLOCKER`; **fixed pre-existing P1/P2 data race in `runWorkerTask` heartbeat goroutine by passing `task.ID` and `task.LeaseToken` by value**.
   - `cmd/haise/main.go` & `internal/provider/toolchain_probe.go`: Version `0.2.5-p25`; surfaced `Sandboxes []execsec.BackendStatus` in `haise doctor`.
3. **Store Schema v3 Evidence Audit Integrity (`internal/domain`, `internal/store`):**
   - Added `Attempt`, `LeaseToken`, `PlanHash`, `OperationID`, `SpecSHA256`, `ExecutionBackend`, and `Blocked` to `EvidenceRecord` (`migrateV3`, `schema_version = '3'`).
   - `SaveEvidenceFenced` enforces `Attempt` defaults, rejects `Blocked && Verified` (`ErrInvalidEvidence`), and persists full execution audit metadata; `ApproveTaskBound` selects the latest evidence (`ORDER BY created_at DESC, rowid DESC LIMIT 1`) and requires `blocked = 0 AND verified = 1` + `plan_hash` match.

---

## 3. Exact Observed Verification Results

### A. Static Analysis & Race-Enabled Test Suite (Cold-Cache Run)

Executed strictly cleanly after clearing `~/.cache/haise/go-stdcache-v2-*` (`rm -rf ~/.cache/haise/go-stdcache-v2-* && go vet ./... && go test -v -race -timeout 300s -count=1 ./...`):

- **`go vet ./...`:** `PASS` (`0` warnings)
- **`go test -v -race -timeout 300s -count=1 ./...`:** **`PASS`** — **`69` top-level test functions** (including `4` subtests in `TestP2_16` and `2` subtests in `TestP2_14`) passed across **`10` testable packages** (`0` failures, `0` skipped, `0` data races; `cmd/haise` & `internal/ui` have no test files):

| Package | Top-Level Tests | Elapsed | Notes |
|---|---|---|---|
| `internal/api` | 4 | `8.525s` | Auth, SSE replay, bound approval `409`, redaction |
| `internal/controlplane` | 18 | `78.548s` | 3 P1 tests (incl. `40.09s` cold stdcache warm in `TestEndToEndApprovalAndReworkLifecycle`), 6 P2.5 security scenarios, 9 P2 tests |
| `internal/debate` | 13 | `32.589s` | `TestP2_01`..`TestP2_16` (incl. `VerificationRequest` settlement under `linux-ns` and 4 DAG subtests) |
| `internal/domain` | 4 | `1.023s` | 18-state lifecycle & fast-path transitions |
| `internal/execsec` | 14 | `6.913s` | Policy allowlist, flag bans, symlink traversal, env scoping, fail-closed `docker`, real `linux-ns` isolation & timeout cleanup |
| `internal/mast` | 3 | `1.029s` | `FM-1.1`, `FM-1.3`, `FM-3.1` failure guards |
| `internal/policy` | 4 | `1.026s` | Bind auth, anti-rotation, lab scopes, approval non-bypassability |
| `internal/provider` | 4 | `1.458s` | Worktrees, `OpFixtureExec` helper tree, `Setpgid` cancel, path traversal guard |
| `internal/redact` | 1 | `1.044s` | Env vars & token regex redaction |
| `internal/store` | 4 | `3.224s` | SQLite WAL, DAG cycles, `lease_token` fencing, commit-reveal |

### B. Sequential E2E & Doctor Verifications

1. **`./scripts/verify_p1_e2e.sh` — PASS (`bin/haise` size: `18M`)**
   - `auth.token` `600`; unauth `GET /api/v1/health` -> `401`; Dashboard `GET /` -> `200`
   - Idle `/proc` `VmRSS`: `14,464 KiB` (`process_rss_bytes = 14,880,768`, `14.19 MB`, `heap = 581,024 B`, `goroutines = 8`)
   - Active `/proc` `VmRSS`: `20,320 KiB` (`process_rss_bytes = 20,824,064`, `19.86 MB`, `heap = 1,807,072 B`, `goroutines = 8`)
   - Complex task reached `AWAITING_APPROVAL` in `24,141 ms` (first-time cold `go1.24.3` stdlib cache warmup; evidence `duration_ms = 647`, `artifact_hash = "32c971c2cfcfb93da67b4ac02fdfc24f7fdfea53ea98ed73caa8544e3dd0abae"`, `exit_code = 0`, `verified = true`), `approve` -> `COMPLETED`, SSE `Last-Event-ID: 1` replay & restart persistence verified.
2. **`./scripts/verify_p2_e2e.sh` — PASS**
   - `auth.token` `600`; unauth `401`; Idle `/proc` `VmRSS`: `14,372 KiB`
   - Trivial fast-path: `outcome=SKIPPED_TRIVIAL provider_calls=0`
   - Complex Dual-Sublead debate reached `AWAITING_APPROVAL` in `2,377 ms` (Active `/proc` `VmRSS`: `18,540 KiB`), `telemetry = {"outcome":"ACCEPTED","rounds":1,"calls":4,"verifications":1,"tokens":"UNKNOWN"}`
   - Rejected mismatched commit approval -> bound approval `COMPLETED`, SSE replay & restart persistence verified.
3. **`./scripts/verify_p25_security.sh` — PASS (`Backend=linux-ns`)**
   - `haise doctor --json`: `linux-ns=READY`, `docker=SANDBOX_BLOCKER`
   - Idle `VmRSS = 14,384 KiB`, Active `VmRSS = 17,532 KiB`, `PeakTreeRSS = 18,172 KiB`
   - Unsafe shell `verify_command` rejected at submission (`FAILED` + `EXEC_POLICY_DENIED`; canary file absent)
   - Complex debate malicious `VerificationRequest` (`sh -c ...`) blocked (`blocked=true`, `verified=false`, `execution_backend="policy_denied"`) while peer safe `go test -v ./...` ran cleanly inside `linux-ns` (`operation_id="go.test"`, `verified=true`)
   - Safe task (`task-8f5ced34`) verified inside `linux-ns` (`operation_id="go.test"`, 64-hex `spec_sha256`, `verified=true`) and completed via bound approval -> `COMPLETED`.
4. **`go run ./cmd/haise doctor`:**
   - **Sandboxes:** `docker SANDBOX_BLOCKER` (daemon 29.10.0 reachable, `HAISE_SANDBOX_DOCKER_IMAGE` unset), `linux-ns READY` (`unshare(user,mount,uts,ipc,net,pid) + pivot_root + ro rootfs + non-root uid=65534 + no-new-privs + prlimit`)
   - **Local Toolchains (`READY`):** `git 2.56.1`, `go`, `rustc 1.100.0`, `cargo 1.100.0`, `python3 3.12.16`, `node v22.23.5`, `docker 29.10.0`, `gh 2.103.3`, `tmux`, `jq 1.7`, `sqlite3 3.50.6`
   - **External CLIs & Providers:** `mock` (`READY`); `cli-codex`, `cli-antigravity`, `cli-copilot` (`CONFIG_BLOCKER` — binaries missing on `devbox`); `gc`, `bd`, `dolt`, `colab`, `tailscale`, `llama-cli`, `n8n` (`CONFIG_BLOCKER`)

---

## 4. Known Blockers & Next Gate

- **Live External CLIs (`P25_BLOCKED` on `devbox`):** `codex`, `agy`, and `copilot` binaries are absent on `devbox`, so live external provider turn execution under direct argv + `BuildProviderEnv` remains to be exercised on Node B / Node C.
- **Docker Sandbox Image (`SANDBOX_BLOCKER`):** Configuring `HAISE_SANDBOX_DOCKER_IMAGE` to a pre-built local image unlocks `DockerSandboxBackend` automatically ahead of `LinuxNamespaceBackend`.
- **Ready Next Milestone:** **Phase P3** — Resource-Aware Elastic Worker Pool (1–4 concurrent workers over `SynthesizedEngineeringPlan.ImplementationTasks`), now backed by `haise.exec.v1` fail-closed sandboxing and Schema v3 evidence auditing.
