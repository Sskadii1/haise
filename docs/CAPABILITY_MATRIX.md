# HAISE Capability Matrix

Classification taxonomy strictly follows Phase P0 directive:
- `VERIFIED_IN_CODE`: Inspected directly in source code (`haise` or upstream repository).
- `VERIFIED_BY_TEST`: Executed and verified via `go test -race` or E2E verification scripts.
- `DOCUMENTED_ONLY`: Documented in upstream README/spec or planned design; not locally executed yet.
- `REQUIRES_EXTENSION`: Requires implementation in a scheduled upcoming phase (P2–P9).
- `NOT_SUPPORTED`: Intentionally unsupported or incompatible with constraints.
- `UNKNOWN`: Hardware/environment specifics not yet discovered on target physical machines.

| Capability / Component | Status | Evidence / Notes |
|---|---|---|
| Deterministic Task State Machine (`SUBMITTED`..`COMPLETED`/`ESCALATED`) | `VERIFIED_BY_TEST` | `internal/domain/statemachine.go` + `statemachine_test.go` |
| SQLite WAL Store (`synchronous=FULL`, `foreign_keys=1`) | `VERIFIED_BY_TEST` | `internal/store/sqlite.go` (`TestWALPragmasAndIdempotentSubmission`) |
| Idempotent Task Submission (`idempotency_key`) | `VERIFIED_BY_TEST` | `internal/store/sqlite.go` (`SubmitTask`) |
| DAG Dependency Scheduling & DFS Cycle Rejection | `VERIFIED_BY_TEST` | `internal/store/sqlite.go` (`TestDAGDependenciesAndCycleDetection`) |
| Monotonic Lease & Stale-Worker Fencing (`ErrStaleLease`) | `VERIFIED_BY_TEST` | `internal/store/sqlite.go` (`TestMonotonicLeaseFencingRejectsStaleResults`) |
| Blinded Sublead Hypothesis Commit-Reveal Gate | `VERIFIED_BY_TEST` | `internal/store/sqlite.go` (`TestBlindedHypothesisCommitRevealAndCrashRecovery`) |
| TaskLedger & ProgressLedger Persistence (Magentic-One) | `VERIFIED_BY_TEST` | `internal/store/sqlite.go`, `internal/controlplane/engine.go` |
| Crash & Restart Task Recovery + Checkpoints | `VERIFIED_BY_TEST` | `RecoverInFlightTasks` + `scripts/verify_p1_e2e.sh` |
| Policy Engine: Loopback/Tailscale Bind & Node A Daemon Block | `VERIFIED_BY_TEST` | `internal/policy/policy.go` (`TestValidateServerBind`) |
| Policy Engine: Anti-Account-Rotation Enforcement | `VERIFIED_BY_TEST` | `internal/policy/policy.go` (`TestValidateProviderAccountsBlocksRotation`) |
| Policy Engine: Mandatory Human Gate & Scope Manifests | `VERIFIED_BY_TEST` | `internal/policy/policy.go` (`TestEvaluateCompletionGateCannotOverrideMandatoryApproval`) |
| MAST Failure Detectors (`FM-1.1`, `FM-1.3`, `FM-3.1`, `FM-3.2`) | `VERIFIED_BY_TEST` | `internal/mast/detector.go` + `engine_test.go` |
| Isolated Git Worktree Execution + SHA-256 Diff Artifacts | `VERIFIED_BY_TEST` | `internal/provider/local_compute.go` (`TestWorktreeIsolationAndDiffHashing`) |
| Process-Group (`Setpgid`) Cancellation & Cleanup | `VERIFIED_BY_TEST` | `internal/provider/local_compute.go` (`TestProcessGroupCancellationKillsChildTree`) |
| Deterministic `mock` IntelligenceProvider | `VERIFIED_BY_TEST` | `internal/provider/mock_intelligence.go` |
| External CLI Adapters (`cli-codex`, `cli-antigravity`, `cli-copilot`) | `VERIFIED_IN_CODE` | `internal/provider/cli_intelligence.go`; live runtime blocked on missing binaries (`CONFIG_BLOCKER` on devbox) |
| HTTP Control-Plane API + Bearer Token Auth + Secret Redaction | `VERIFIED_BY_TEST` | `internal/api/server.go` (`TestAPIAuthAndDashboardServing`) |
| Reconnectable SSE (`Last-Event-ID` Replay & Deduplication) | `VERIFIED_BY_TEST` | `internal/api/sse.go` (`TestSSEReconnectReplayAndTaskWorkflow`) |
| Embedded Mobile-First Dashboard UI (`360px+` responsive) | `VERIFIED_BY_TEST` | `internal/ui/` served at `/` (`HTTP 200` verified) |
| `haise doctor` Live Toolchain & Blocker Probe | `VERIFIED_IN_CODE` | `internal/provider/toolchain_probe.go` |
| Multi-Round Cross-Provider Sublead Debate (Codex vs Antigravity) | `REQUIRES_EXTENSION` | Scheduled for **P2** (P1 has commit-reveal + complex flow foundation) |
| Elastic Worker Pool (Workers 1–4) & Role Credit Scoring | `REQUIRES_EXTENSION` | Scheduled for **P3** |
| Multi-Node Tailscale Execution & Remote Worker Placement | `REQUIRES_EXTENSION` | Node auth/heartbeat store ready; remote worker runner scheduled for **P4** |
| Google Colab Ephemeral Compute Provider (`google-colab-cli`) | `DOCUMENTED_ONLY` | Upstream `google-colab-cli` audited (Linux/macOS only); Go wrapper scheduled for **P5** |
| Local LLM Supervisor & Shadow-Mode Benchmark Harness (`llama.cpp`) | `REQUIRES_EXTENSION` | Deterministic shadow stub in P1; local LLM integration scheduled for **P6** |
| Security (ARTEX/Shannon) & MMO (`n8n`) Workflows | `REQUIRES_EXTENSION` | Policy gates present; domain adapters scheduled for **P8** |
| Gas City (`gc` + `bd` + `dolt`) Direct Embedding | `NOT_SUPPORTED` | Rejected in P0 (`internal/` boundary, Go 1.27.4 vs 1.24, Dolt/8GB footprint) |
| Windows Native `google-colab-cli` Execution | `NOT_SUPPORTED` | Verified unsupported in `googlecolab/google-colab-cli` README & Issue #83 |
| Automatic Provider Account Rotation | `NOT_SUPPORTED` | Explicitly prohibited by Section 4 & `policy.ValidateProviderAccounts` |
| ThinkBook (Node A) exact CPU/GPU & Desktop (Node C) actual RAM | `UNKNOWN` | Pending local hardware discovery on those physical machines |
