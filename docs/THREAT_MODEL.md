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

---

## 3. Residual Risks & Planned Controls (P3–P8)

- **Multi-Node TLS / mTLS (P4):** Remote worker communication over Tailscale relies on WireGuard encryption + bearer token; TLS client auth can be layered if bridging non-Tailscale links.
- **Container Image & P3 Concurrent Worker Containment (P3/P8):** P2.5 closes untrusted `verify_command`, model `VerificationRequest`, and CLI `sh -lc` execution paths inside `linux-ns` / fail-closed `docker`; external LLM coding CLI invocations during multi-worker P3 writes and security tools (ARTEX/Shannon) in P8 should run inside pre-built OCI images (`HAISE_SANDBOX_DOCKER_IMAGE`) on Node B/C to add seccomp/AppArmor/container-level isolation when multiple concurrent workers share a host.
- **Colab Data Classification (P5):** Enforce pre-flight manifest check before uploading code to Colab to prevent transferring private corporate code or credentials.
