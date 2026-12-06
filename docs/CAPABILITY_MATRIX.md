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
| Process-Group (`Setpgid`) Cancellation & Cleanup | `VERIFIED_BY_TEST` | `internal/execsec/sandbox_fixture.go` (`TestLinuxNamespaceTimeoutKillsChildTree`, `TestProcessGroupCancellationKillsChildTree`, `TestHelperChildTreeProcessGroup`) |
| Deterministic `mock` IntelligenceProvider (Symlink-Safe Edits) | `VERIFIED_BY_TEST` | `internal/provider/mock_intelligence.go` (`ValidateWorkspacePath` + `ValidateWorkspaceSubpath`, `TestP25MockProviderBlocksSymlinkEscape`) |
| External CLI Adapters (`cli-codex`, `cli-antigravity`, `cli-copilot`) via Direct Argv + Scoped Credentials | `VERIFIED_IN_CODE` | `internal/provider/cli_intelligence.go` (`RunProviderProcess` + `BuildProviderEnv`; `TestP25CLIProviderDirectArgvAndScopedCredentials`); live runtime `P25_BLOCKED` on `devbox` (`CONFIG_BLOCKER`) |
| P2.5 Execution Policy (`haise.exec.v1`): Allowlist, Flag Bans, Zero `sh -lc`, Symlink Guard, Env Scoping | `VERIFIED_BY_TEST` | `internal/execsec/{contract,registry,policy}.go` + `execsec_test.go` + `p25_security_test.go` (`P25_SECURITY_MOCK_VALIDATED`) |
| P2.5 `linux-ns` Sandbox Backend (`unshare`+`pivot_root`+ro+netns+`uid=65534`+`prlimit`+`0700`+`flock` stdcache) | `VERIFIED_BY_TEST` | `internal/execsec/sandbox_linux.go` (`TestLinuxNamespaceSandboxRealIsolation`, `verify_p25_security.sh`, `P25_SANDBOX_VALIDATED`) |
| P2.5 `docker` Sandbox Backend (Local OCI Image Fail-Closed) | `VERIFIED_BY_TEST` | `internal/execsec/sandbox_docker.go` (`TestDockerSandboxBackendFailClosedWhenImageMissing`); live `SANDBOX_BLOCKER` on `devbox` (`HAISE_SANDBOX_DOCKER_IMAGE` unset) |
| Store Schema v3 Evidence Integrity & Blocked-Claim Reconciliation | `VERIFIED_BY_TEST` | `internal/store/{migrations,sqlite,sqlite_p2}.go`, `internal/debate/validator.go` (`TestP25StoreSchemaV3EvidenceIntegrityAndBoundApproval`) |
| Hardened Internal Git Commands (`NewHardenedGitCmd`) | `VERIFIED_BY_TEST` | `internal/provider/local_compute.go`, `debate/{coordinator,validator}.go` (`fsmonitor=false`, `hooksPath=/dev/null`, `protocol.ext.allow=never`) |
| HTTP Control-Plane API + Fail-Closed Bearer Auth + Auto `0600` Token | `VERIFIED_BY_TEST` | `internal/api/server.go`, `internal/policy/policy.go`, `cmd/haise/main.go` (`TestAPIAuthAndDashboardServing`, `TestAPIFailClosedAuthAndSecretRedaction`) |
| Expanded Secret Redaction (`internal/redact`) | `VERIFIED_BY_TEST` | Scrubs 8 env keys + `Bearer`/`sk-`/`gh*`/`github_pat_`/`AIza` across HTTP, SSE, and DB excerpts (`TestRedactorScrubsPatternsAndLiterals`) |
| Reconnectable SSE (`Last-Event-ID` Replay & Deduplication) | `VERIFIED_BY_TEST` | `internal/api/sse.go` (`TestSSEReconnectReplayAndTaskWorkflow`) |
| Embedded Mobile-First Dashboard UI (`360px+` + P2 Debate View) | `VERIFIED_BY_TEST` | `internal/ui/` served at `/` (`HTTP 200` verified) |
| `haise doctor` Live Toolchain, Sandbox & Blocker Probe | `VERIFIED_BY_TEST` | `internal/provider/toolchain_probe.go` (`docker=SANDBOX_BLOCKER`, `linux-ns=READY`) |
| Evidence-Grounded Dual-Sublead Debate & DAG Synthesis (`mock` / Test Providers) | `VERIFIED_BY_TEST` | `internal/debate/` + `internal/controlplane/p2_test.go` + `scripts/verify_p2_e2e.sh` (`P2_MOCK_VALIDATED`) |
| Live Cross-Provider Sublead Debate (`cli-codex` vs `cli-antigravity`) | `REQUIRES_EXTENSION` | Control plane & direct-argv CLI args ready; live execution `P25_BLOCKED` on `devbox` (`codex`/`agy` absent) until Node B/C test |
| Commit/Artifact-Bound Human Approval Gate (`ApproveTaskBound`, `blocked=0`) | `VERIFIED_BY_TEST` | `internal/store/sqlite_p2.go`, `internal/api/server.go` (`TestHardening_ApprovalBoundToCommitAndArtifactHash`, HTTP `409` mismatch test) |
| Elastic Worker Pool (Workers 1–4), Dynamic Role Assignment & DAG Scheduler | `VERIFIED_BY_TEST` | `internal/controlplane/{worker_pool,engine_p3}.go` (`TestP3_01..13,32,33,35`, `verify_p3_e2e.sh`, `P3_MOCK_VALIDATED`) |
| `ResourceGovernor` (Host/Cgroup v2 Headroom, CPU/I/O Caps, Starvation & Quota Fairness) | `VERIFIED_BY_TEST` | `internal/controlplane/governor.go` (`TestP3_07..12,35`, `TestP3ControlledBenchmarkSuite`) |
| Schema v4 Durable Child Graph, Transitive Dependency Base & Serialized 3-Way `Integrator` | `VERIFIED_BY_TEST` | `internal/store/sqlite_p3.go`, `internal/controlplane/{workspace_lineage,integrator}.go` (`TestP3_14..34`) |
| P3 MAST Guards (`FM-1.1` duplicates, `FM-1.4` deadlock, `FM-3.4..3.6`) | `VERIFIED_BY_TEST` | `internal/mast/detector.go` (`TestP3MASTDetectors`, `TestP3_15,18,19,34`) |
| `linux-ns` Per-Process Limit Scope Disclosure (`AggregateLimitsEnforced=false`) | `VERIFIED_BY_TEST` | `internal/execsec/sandbox_linux.go`, `cmd/haise/main.go` (`TestP3_38`, `haise doctor`) |
| Multi-Worker P3 APIs, Dashboard Panels & CLI (`haise pool`, `haise task graph`) | `VERIFIED_BY_TEST` | `internal/api/server.go`, `internal/ui/`, `cmd/haise/main.go` (`TestAPIP3PoolAndChildGraphEndpoints`, `verify_p3_e2e.sh`) |
| P4A `haise.node.v1` Protocol, TLS 1.3/mTLS PKI & Strict Auth Separation | `VERIFIED_BY_TEST` | `internal/{nodeproto,transport,api/node_handlers}.go` (`TestP4_01..14`, `P4A_PROTOCOL_VALIDATED`) |
| P4A Schema v5 (`node_assignments`, `node_enrollment_tokens`, `p4_metrics`) & Fenced Failover | `VERIFIED_BY_TEST` | `internal/store/sqlite_p4.go` (`TestSchemaV5*`, `TestDistributedAssignment*`, `TestP4_21..28,36`) |
| P4A Remote Node Runner (`haise node run`) & Pull Placement w/ Policy Ceilings | `VERIFIED_BY_TEST` | `internal/{runner,controlplane/cluster_scheduler}.go` (`TestP4_15..20,35..38`, `verify_p4a_e2e.sh`, `P4A_MULTI_PROCESS_VALIDATED`) |
| P4A Private Candidate Git Bundles & Resumable Chunked Patch/Archive Validation | `VERIFIED_BY_TEST` | `internal/controlplane/{workspace_lineage,cluster_scheduler}.go`, `nodeproto/archive.go` (`TestP4_10,11,29..34`) |
| P4A Delegated Cgroup v2 Enforcer (`CgroupV2DelegatedEnforcer`, Fail-Closed Gate) | `VERIFIED_BY_TEST` | `internal/execsec/cgroup_v2.go` (`TestCgroupV2*`, `TestP4_13,19`; `aggregate_limits_enforced=false` disclosed on undelegated `devbox`) |
| Physical Multi-Machine Cross-Host Execution (`P4B`: Node B + Node C + ThinkBook) | `DOCUMENTED_ONLY` | Runbook & discovery/smoke scripts delivered ([P4B_PHYSICAL_DEPLOYMENT.md](P4B_PHYSICAL_DEPLOYMENT.md)); `P4B_PHYSICAL_VALIDATION_PENDING` |
| Live Multi-Node External CLI Debate/Execution (`P4C`: `codex`/`agy`/`copilot`) | `REQUIRES_EXTENSION` | `CONFIG_BLOCKER` on `devbox` (`P4C_LIVE_PROVIDER_VALIDATION_PENDING`, [P4C_LIVE_PROVIDER_VALIDATION.md](P4C_LIVE_PROVIDER_VALIDATION.md)) |
| Google Colab Ephemeral Compute Provider (`google-colab-cli`) | `DOCUMENTED_ONLY` | Upstream `google-colab-cli` audited (Linux/macOS only); Go wrapper scheduled for **P5** |
| Local LLM Supervisor & Shadow-Mode Benchmark Harness (`llama.cpp`) | `REQUIRES_EXTENSION` | Deterministic shadow stub in P1; local LLM integration scheduled for **P6** |
| Security (ARTEX/Shannon) & MMO (`n8n`) Workflows | `REQUIRES_EXTENSION` | Policy gates present; domain adapters scheduled for **P8** |
| Gas City (`gc` + `bd` + `dolt`) Direct Embedding | `NOT_SUPPORTED` | Rejected in P0 (`internal/` boundary, Go 1.27.4 vs 1.24, Dolt/8GB footprint) |
| Windows Native `google-colab-cli` Execution | `NOT_SUPPORTED` | Verified unsupported in `googlecolab/google-colab-cli` README & Issue #83 |
| Automatic Provider Account Rotation | `NOT_SUPPORTED` | Explicitly prohibited by Section 4 & `policy.ValidateProviderAccounts` |
| ThinkBook (Node A) exact CPU/GPU & Desktop (Node C) actual RAM | `UNKNOWN` | Pending running `scripts/p4b_discover_node.sh` directly on those physical hosts |
