# HAISE P4 Node Protocol (`haise.node.v1`)

## 1. Protocol Contract & Version Binding
- **Protocol Version:** `haise.node.v1` (`nodeproto.ProtocolVersion`).
- **Headers Required on Authenticated Node Endpoints:**
  - `Authorization: Bearer <node_token>` (`nd_...`, verified against SHA-256 `token_hash` in SQLite via constant-time comparison).
  - `X-HAISE-Node-ID: <node_id>` (must match authenticated identity and payload `node_id`).
  - `X-HAISE-Protocol-Version: haise.node.v1` (`ErrProtocolVersionMismatch` -> HTTP `400` on mismatch/missing).
- **Control Payload Guard:** Every JSON control endpoint under `/api/v1/node/v1/*` enforces `http.MaxBytesReader` at `1 MiB` (`nodeproto.MaxControlBodyBytes = 1 << 20`, returning HTTP `413 Request Entity Too Large` when exceeded) and strict ID/SHA-256 regex validators (`ValidateSafeID`, `ValidateSHA256`).

---

## 2. Strictly Separated Route Spaces

| Endpoint Group | Prefix | Auth Mechanism | Notes |
|---|---|---|---|
| **Operator API** | `/api/v1/{health,projects,tasks,pool,events,cluster/*}` | Operator bearer token (`withAuth`) | Node bearer tokens strictly rejected with `401`. |
| **Node Registration** | `POST /api/v1/node/v1/register` | Single-use enrollment token (`enr_...`) | Operator tokens rejected; binds `node_name`, `allowed_role`, TTL, and operator-approved `NodeOperatorPolicy`. |
| **Node Wire Protocol** | `POST/GET/PUT /api/v1/node/v1/{heartbeat,poll,assignments/...}` | Node bearer token (`withNodeAuth`) | Operator tokens strictly rejected with `401`. Revoked nodes return `403`. |

---

## 3. Protocol Flows & Payload Schema

1. **Enrollment (`POST /api/v1/node/v1/register`):**
   - Request: `RegisterRequest{ProtocolVersion, EnrollmentToken, NodeName, Role, Capabilities, Telemetry}`.
   - Consumes single-use token atomically in `SQLiteStore.ConsumeEnrollmentTokenAndRegisterNode`, creates `NodeInfo` row + SHA-256 hashed long-lived node token (`24h` default TTL), binds server-side `AuthorizedPolicy` (ignoring any client-claimed privilege escalation), returns `RegisterResponse{NodeID, NodeToken, TokenExpiresAt, AuthorizedPolicy}`.
2. **Heartbeat (`POST /api/v1/node/v1/heartbeat`):**
   - Request: `HeartbeatRequest{ProtocolVersion, NodeID, RequestedStatus, Capabilities, Telemetry, FreeRAMMB}`.
   - Records live `NodeCapabilityReport` (`cpu_cores`, `avail_ram_mb`, `primary_sandbox`, `aggregate_limits_enforced`, `limit_scope_note`, `runner_rss_bytes`, `sampled_tree_rss_bytes`, etc.), returns `HeartbeatResponse{NodeStatus, ActiveCancelAssignmentIDs, ServerTime}`.
   - Self-reported status cannot reactivate `draining`, `quarantined`, or `revoked` nodes.
3. **Pull Work Poll (`POST /api/v1/node/v1/poll`):**
   - Request: `PollWorkRequest{ProtocolVersion, NodeID, RequestID, FreeSlots, SupportedWorkloads, Telemetry}` (`FreeSlots` validated in `[0..4]`).
   - Idempotent on `(node_id, request_id)` — repeating the same `RequestID` replays the active assignment & `LeaseToken` without double-scheduling.
   - Returns `PollWorkResponse{WorkAvailable, RetryAfterMs, Reason, Assignment}` with `WorkAssignment` containing child spec, `AuthorizedScope`, `ExecutionPermissions`, `PlanHash`, `BaselineCommit`, `DependencyCandidateHash`, `DependencyLineage`, `SourceBundleHash`, `SourceBundleBytes`, and monotonic `LeaseToken`.
4. **Source Bundle Download (`GET /api/v1/node/v1/assignments/{id}/source?lease_token=...`):**
   - Streams deterministic `git bundle` pinned strictly to the upstream candidate commit (`DependencyCandidateHash` or `BaselineCommit`) plus `X-HAISE-Bundle-SHA256`.
5. **Lease Renewal & Progress (`POST /api/v1/node/v1/assignments/{id}/{lease/renew,events}`):**
   - Renews unexpired lease fenced on `(assignment_id, node_id, lease_token)` and returns `CancelRequested` flag if operator drained/quarantined/revoked/cancelled work.
6. **Chunked Resumable Artifact Upload (`PUT /api/v1/node/v1/assignments/{id}/artifact`):**
   - Streams patch/archive chunks with `X-HAISE-Lease-Token`, `X-HAISE-Upload-Offset`, `X-HAISE-Upload-Final`, `X-HAISE-Artifact-SHA256`, `X-HAISE-Artifact-Format` (`patch` | `tar.gz`), enforcing byte offset continuity and final SHA-256 digest match.
7. **Fenced Result Submission (`POST /api/v1/node/v1/assignments/{id}/result`):**
   - Request: `AssignmentResultRequest` with binding fields + `ArtifactManifest` (`haise.p4.artifact.v1`). Verified by [`TestP4_01`..`TestP4_14`](file:///home/antigravity/Sskadii1/haise/internal/api/p4_protocol_test.go).
