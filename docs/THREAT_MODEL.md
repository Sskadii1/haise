# HAISE Threat Model & Security Controls

## 1. Threat Actors & Assets

- **Assets Protected:** Host repositories, local SSH/Git credentials (`GH_TOKEN`, provider API keys), SQLite task/evidence database, personal node integrity (Node A ThinkBook, Node B Legion, Node C Desktop), Colab compute units.
- **Primary Threats:**
  1. Unauthorized public exposure of control plane, terminals, or Docker sockets.
  2. Employer laptop contamination or unauthorized persistent services on Node A (ThinkBook).
  3. Path traversal / arbitrary host file modification by AI coding agents.
  4. Prompt injection or Supervisor/agent bypass of mandatory human approval or verification gates.
  5. Credential leakage in SSE logs, API responses, or security-research tools.
  6. Orphaned runaway subprocesses or unbounded agent retry loops exhausting RAM/quotas.
  7. Terms-of-Service violations (account rotation, offensive tools on Colab, automated spam).

---

## 2. Implemented Controls (`VERIFIED_IN_CODE` / `VERIFIED_BY_TEST`)

| Control | Mechanism | Code Location |
|---|---|---|
| **Network & Mandatory App Auth** | Rejects `0.0.0.0`, `::`, and non-loopback non-Tailscale (`100.64.0.0/10`) binds; requires bearer `--auth-token` (auto-generated `0600` `<dataDir>/auth.token` if unset, never echoed to logs) on **all** bind addresses including loopback; `withAuth` fails closed (`401`) if empty. | `internal/policy/policy.go` (`ValidateServerBind`), `internal/api/server.go`, `cmd/haise/main.go` |
| **Node A / Colab Persistence Block** | Refuses `haise serve` on `client_only` or `ephemeral_colab` node roles; blocks worker execution on `client_only`. | `internal/policy/policy.go` (`ValidateServerBind`, `AuthorizeTaskExecution`) |
| **Expanded Secret Redaction** | Strips 8 env secret keys plus `Bearer ...`, `sk-...`, `gh[pousr]_...`, `github_pat_...`, and `AIza...` across HTTP errors, SSE events, and persisted command/failure excerpts. | `internal/redact/redact.go`, `internal/api/server.go`, `internal/controlplane/engine.go`, `internal/debate/coordinator.go` |
| **Workspace Containment & Read-Only Analysis** | Detached Git worktrees (`<dataDir>/workspaces/...`); Sublead analysis/debate runs with `ReadOnly: true` (`codex --sandbox read-only`, `agy --mode plan`) and fails cleanly if any file is modified (`DiffWorkspace`). | `internal/provider/local_compute.go`, `cli_intelligence.go`, `internal/debate/coordinator.go` |
| **Blind-Phase & Immutability Fence** | Write-once canonical SHA-256 `sublead_submissions`; rejects wrong digests (`ErrInvalidCommitment`), overwrites (`ErrImmutableSubmission`), and premature reveal (`ErrBlindedRevealBlocked`); pre-reveal events emit hashes only. | `internal/store/sqlite_p2.go`, `internal/debate/debate_test.go` |
| **Anti-False-Consensus & DAG Gates** | Rejects peer agreement with zero supported claims (`ESCALATED_INSUFFICIENT_EVIDENCE`), DAG cycles, missing `AcceptanceTests`, and fabricated/stale commit citations (`REFUTED`). | `internal/debate/validator.go`, `internal/debate/plan.go` |
| **Commit/Artifact-Bound Human Approval** | `AcceptVerificationAndGateFenced` atomically binds `ApprovalRecord` (`BaselineCommit`, `ArtifactHash`, `PlanHash`, `LeaseToken`); `ApproveTaskBound` rejects mismatched commit/artifact hashes (`ErrApprovalMismatch` -> `409`). | `internal/store/sqlite_p2.go`, `internal/controlplane/engine.go` |
| **Security Research Isolation** | `security_research` tasks require `project.SecurityLabScope == true` and non-empty `ScopeManifestPath`, and are forbidden on `ephemeral_colab`. | `internal/policy/policy.go` |
| **Anti-Circumvention** | `ValidateProviderAccounts` blocks `auto_account_rotation` and `backup_accounts` failover; distinct account bindings (`SubleadAAccountID`/`SubleadBAccountID`) remain explicit and isolated. | `internal/policy/policy.go` |
| **No-Shell Allowlist Execution & Path Security (`haise.exec.v1`)** | Zero `sh -lc` calls; strict `OperationID` allowlist & banned toolchain flags (`ParseLegacyVerificationCommand`); symlink-safe workspace path & subpath validation (`ValidateWorkspacePath`/`ValidateWorkspaceSubpath`); hardened `git` invocations (`NewHardenedGitCmd`). | `internal/execsec/{contract,registry,policy}.go`, `internal/provider/{local_compute,mock_intelligence}.go`, `internal/controlplane/engine.go`, `internal/debate/coordinator.go` |
| **Fail-Closed Sandbox Isolation & Credential Scoping** | `AutoSelectBackend` selects `docker` (local OCI image required) or `linux-ns` (`unshare` + `pivot_root` + ro rootfs + `CLONE_NEWNET` + `uid=65534` + `no-new-privs` + `prlimit`), failing closed (`SANDBOX_BLOCKER`) with zero host fallback. Untrusted sandboxes receive minimal secret-free env (`BuildSanitizedEnv`); CLI providers run direct argv (`RunProviderProcess`) with `BuildProviderEnv`. | `internal/execsec/sandbox_{linux,docker,fixture}.go`, `internal/provider/cli_intelligence.go`, `internal/execsec/execsec_test.go` |
| **Schema v3 Evidence Audit Integrity** | Ties verification rows to `(attempt, lease_token, plan_hash, operation_id, spec_sha256, execution_backend, blocked)`; `SaveEvidenceFenced` rejects `Blocked && Verified`; `ApproveTaskBound` requires `blocked = 0 AND verified = 1`. | `internal/store/{migrations,sqlite,sqlite_p2}.go`, `internal/controlplane/p25_security_test.go` |
| **Process-Group & Node Auth Guards** | `runBoundedProcess` uses `Setpgid: true` killing `-pid` (`SIGKILL`) on timeout/cancel; node tokens stored as SHA-256 `token_hash`. | `internal/execsec/sandbox_fixture.go`, `internal/store/sqlite.go` |
| **P3 Private Candidate Clones & Scope Containment** | Isolates per-parent clones in `<dataDir>/candidates`, rejects out-of-scope edits, `ReadOnly` writes, path traversal, and symlink patches before integration; enforces monotonic child `lease_token` fencing and invalidates stale pending approvals on candidate updates. | `internal/controlplane/{workspace_lineage,integrator}.go`, `internal/store/sqlite_p3.go`, `TestP3_14..20,29,30,36..38` |
| **P3 Test-Tampering & Resource Exhaustion Guards** | Escalates diffs injecting test skips or removing tests (`FM-3.6_TEST_TAMPERING`); enforces host/cgroup v2 memory & PID headroom with per-process `prlimit` and explicit `AggregateLimitsEnforced` disclosure. | `internal/mast/detector.go`, `internal/controlplane/governor.go`, `internal/execsec/sandbox_linux.go` |
| **P4A Strict TLS 1.3 / Optional mTLS & Node Auth Separation** | Pins `tls.VersionTLS13` + `InsecureSkipVerify: false` cleanly; optional `--tls-client-ca` mutual TLS; single-use `enr_...` node/role-bound tokens (`0600` credentials); operator tokens rejected on `/api/v1/node/v1/*` and node `nd_...` tokens rejected on `/api/v1/cluster/*`; `enr_`/`nd_` tokens scrubbed by `internal/redact`. | `internal/transport/tls.go`, `internal/api/node_handlers.go`, `internal/store/sqlite_p4.go`, `internal/redact/redact.go`, `TestP4_01..09,12` |
| **P4A Untrusted Bundle/Artifact/Patch & Delegated Cgroup Guards** | Enforces `1 MiB` JSON control caps (`MaxBytesReader`), safe `tar.gz` extraction (`ExtractSafeTarGz` blocking `..`/symlinks/hardlinks/`.git`/bombs), server-side `ValidatePatchBytesForChild` + `ArtifactManifest` SHA-256 verification, and fail-closed `CgroupV2DelegatedEnforcer` (`ErrAggregateLimitsRequired` when `AggregateLimitsEnforced=false`). | `internal/nodeproto/archive.go`, `internal/controlplane/{cluster_scheduler,workspace_lineage}.go`, `internal/execsec/cgroup_v2.go`, `TestP4_10,11,13,15,19,20,29..31` |

---

## 3. Residual Risks & Planned Controls (P4B–P8)

- **Physical Multi-Machine Validation (`P4B_PHYSICAL_VALIDATION_PENDING`) & Live CLIs (`P4C`):** All P4A TLS 1.3 multi-process and failover tests ran on `devbox` loopback using `mock` intelligence; cross-host Tailscale runs across Node B/C/ThinkBook and live CLI providers remain pending deployment ([P4B_PHYSICAL_DEPLOYMENT.md](P4B_PHYSICAL_DEPLOYMENT.md), [P4C_LIVE_PROVIDER_VALIDATION.md](P4C_LIVE_PROVIDER_VALIDATION.md)).
- **Container Image & Aggregate Tree Limits (P4B/P8):** `linux-ns` enforces per-process `prlimit` (`RLIMIT_DATA/CPU/FSIZE/NOFILE`) on unprivileged hosts like `devbox` (`AggregateLimitsEnforced = false`); tree-wide aggregate memory/PID caps require systemd cgroup v2 `Delegate=yes` or pre-built OCI container images (`HAISE_SANDBOX_DOCKER_IMAGE`) before live multi-worker untrusted CLI writes and P8 security tooling (ARTEX/Shannon).
- **Colab Data Classification (P5):** Enforce pre-flight manifest check before uploading code to Colab to prevent transferring private corporate code or credentials.
