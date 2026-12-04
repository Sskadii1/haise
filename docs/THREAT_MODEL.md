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
| **Process-Group & Node Auth Guards** | `RunCommand` uses `Setpgid: true` killing `-pgid` (`SIGTERM -> SIGKILL`); node tokens stored as SHA-256 `token_hash`. | `internal/provider/local_compute.go`, `internal/store/sqlite.go` |

---

## 3. Residual Risks & Planned Controls (P3–P8)

- **Multi-Node TLS / mTLS (P4):** Remote worker communication over Tailscale relies on WireGuard encryption + bearer token; TLS client auth can be layered if bridging non-Tailscale links.
- **Container / OS Sandbox Isolation (P3/P8):** P1/P2 rely on Git worktree isolation, read-only CLI flags, and path checks; real third-party CLI agents (`codex`, `agy`) and security tools (ARTEX/Shannon) in P3/P8 should additionally run inside dedicated Docker/bubblewrap containers on Node C Desktop so shell commands executed by an LLM cannot touch `~/.ssh` or unrelated host directories.
- **Colab Data Classification (P5):** Enforce pre-flight manifest check before uploading code to Colab to prevent transferring private corporate code or credentials.
