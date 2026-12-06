# HAISE P4 Node Security Architecture & Fail-Closed Controls

## 1. Transport Security (`internal/transport/tls.go`)
- **Strict TLS 1.3 Minimum:** Both server (`BuildServerTLSConfig`) and client/runner (`BuildClientTLSConfig`) pin `MinVersion: tls.VersionTLS13` and `InsecureSkipVerify: false` unconditionally (`TestP4_04`, `TestTLS13AndMTLSValidationAndFailClosed`).
- **Optional Mutual TLS (mTLS):** Passing `--tls-client-ca` on `haise serve` configures `tls.RequireAndVerifyClientCert`; untrusted CAs or missing client certs fail at the TLS handshake layer.
- **Ephemeral/Local PKI Helper:** `haise pki generate` (`GenerateTestPKI`) generates ECDSA P-256 CA, SAN-bound server certs, and optional client mTLS certs for P4A/P4B deployments.

---

## 2. Authentication, Token Hygiene & Redaction
- **Strict Identity Isolation (`TestP4_05`):**
  - Enrollment tokens (`enr_...`) are single-use, bound to `node_name` + `allowed_role`, short-lived, and rejected on replay or mismatch (`TestP4_01`..`TestP4_03`).
  - Operator tokens (`auth.token`, `0600`) are rejected on all `/api/v1/node/v1/*` node routes; node tokens (`nd_...`, `credentials.json` `0600`) are rejected (`401`) on all operator `/api/v1/{health,cluster,projects,tasks,...}` routes.
  - Token rotation (`POST /api/v1/cluster/nodes/{id}/rotate-token`) immediately invalidates prior tokens (`TestP4_08`); revocation (`.../revoke`) blocks subsequent auth (`403`) and cancels active leases (`TestP4_09`, `TestP4_28`).
- **Secret Redaction (`internal/redact/redact.go`):** Thread-safe literal secret registration (`AddSecret`) plus regex scrubbers strip `enr_[A-Za-z0-9_-]+`, `nd_[A-Za-z0-9_-]+`, `Bearer ...`, `sk-...`, GitHub/Google API tokens from logs, SSE events, and HTTP error responses (`TestP4_12`).

---

## 3. Execution Containment & Delegated Cgroup v2 Disclosure (`internal/execsec/cgroup_v2.go`)
- **Runner Workspace Isolation:** Each remote assignment unpacks its verified git bundle inside an isolated temp runner workspace (`<runnerDataDir>/work/<assignmentID>`); source bundle and archive extraction run via `ExtractSafeTarGz`, rejecting `..` traversal, symlinks, hardlinks, `.git` entries, size bombs, and file-count limits (`TestP4_10`).
- **Server-Side Patch Validation (`ValidatePatchBytesForChild`, `AcceptRemoteResult`):** Recomputes artifact SHA-256 and `DiffHash` on the control plane, verifies `ArtifactManifest` bindings (`ProducingNodeID`, `AssignmentID`, `ChildTaskID`, `ParentTaskID`, `AttemptNumber`, `LeaseToken`, `PlanHash`, `BaselineCommit`, `DependencyCandidateHash`), rejects binary patches (`GIT binary patch`), symlink modes (`120000`), `.git/` paths, traversal, read-only mutations, test-tampering skips (`FM-3.6`), and unauthorized paths outside `ChildTask.AuthorizedScope` (`TestP4_11`, `TestP4_29`, `TestP4_30`).
- **Fail-Closed Delegated Cgroup v2 (`CgroupV2DelegatedEnforcer`):**
  - Inspects `/proc/self/cgroup` + `/sys/fs/cgroup` writability for `memory.max`, `cpu.max`, `pids.max` and tree-wide `cgroup.kill` teardown (`TestCgroupV2DelegatedEnforcerSimulatedDelegateLifecycle`).
  - **Honest `devbox` Disclosure:** `devbox` runs under root-owned `/sys/fs/cgroup/cmdlauncher.slice` with no unprivileged D-Bus systemd user session, so **`AggregateLimitsEnforced = false`** (per-process `prlimit` via `linux-ns` only). Setting CP `--require-aggregate-limits` or child `require_aggregate_limits: true` cleanly **fails closed** (`ErrAggregateLimitsRequired` / `AGGREGATE_LIMITS_REQUIRED`, `TestP4_13`, `TestP4_19`) rather than misreporting host-wide guarantees.
