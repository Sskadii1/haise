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
| **Network Least-Privilege Bind** | Rejects `0.0.0.0`, `::`, and non-loopback non-Tailscale (`100.64.0.0/10`) binds; requires `--auth-token` when listening on Tailscale IP. | `internal/policy/policy.go` (`ValidateServerBind`) |
| **Node A / Colab Persistence Block** | Refuses `haise serve` on `client_only` or `ephemeral_colab` node roles; blocks worker execution on `client_only`. | `internal/policy/policy.go` (`ValidateServerBind`, `AuthorizeTaskExecution`) |
| **Bearer Token Constant-Time Auth** | API & SSE endpoints enforce `subtle.ConstantTimeCompare` against `--auth-token` when configured. | `internal/api/server.go` (`withAuth`) |
| **Secret Redaction** | Strips known token values (`GH_TOKEN`, `GITHUB_TOKEN`, `OPENAI_API_KEY`, `ANTHROPIC_API_KEY`, `GEMINI_API_KEY`, `authToken`) from HTTP errors and SSE payloads. | `internal/api/server.go` (`redact`), `internal/api/sse.go` |
| **Workspace Containment** | Tasks run inside detached Git worktrees (`<dataDir>/workspaces/<task>-lease<N>`); `MockIntelligenceProvider` rejects `..` or absolute paths escaping workspace. | `internal/provider/local_compute.go`, `mock_intelligence.go` |
| **Mandatory Gate Non-Bypass** | `EvaluateCompletionGate` forbids completion when verification fails or `RequireApproval` / `external_publish` / `security_research` requires human sign-off, regardless of Supervisor recommendation. | `internal/policy/policy.go` |
| **Security Research Isolation** | `security_research` tasks require `project.SecurityLabScope == true` and non-empty `ScopeManifestPath`, and are forbidden on `ephemeral_colab`. | `internal/policy/policy.go` |
| **Anti-Circumvention** | `ValidateProviderAccounts` blocks `auto_account_rotation` and `backup_accounts` failover. | `internal/policy/policy.go` |
| **Process-Group Termination** | `RunCommand` uses `Setpgid: true` and kills `-pgid` (`SIGTERM` -> `SIGKILL`) on timeout or cancellation. | `internal/provider/local_compute.go` |
| **Node Auth Hashing** | Node registration tokens are stored as SHA-256 digests (`token_hash`), never plaintext. | `internal/store/sqlite.go` |

---

## 3. Residual Risks & Planned Controls (P4–P8)

- **Multi-Node TLS / mTLS (P4):** Remote worker communication over Tailscale relies on WireGuard encryption + bearer token; TLS client auth can be layered if bridging non-Tailscale links.
- **Container / OS Sandbox Isolation (P3/P8):** P1 relies on Git worktree isolation and path checks; real third-party CLI agents (`codex`, `agy`) and security tools (ARTEX/Shannon) in P3/P8 should additionally run inside dedicated Docker/bubblewrap containers on Node C Desktop so shell commands executed by an LLM cannot touch `~/.ssh` or unrelated host directories.
- **Colab Data Classification (P5):** Enforce pre-flight manifest check before uploading code to Colab to prevent transferring private corporate code or credentials.
