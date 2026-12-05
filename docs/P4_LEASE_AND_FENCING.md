# HAISE P4 Monotonic Lease & Stale-Result Fencing

## 1. Schema v5 Durable Assignment State Machine
SQLite Schema v5 ([`internal/store/migrations.go`](file:///home/antigravity/Sskadii1/haise/internal/store/migrations.go), [`sqlite_p4.go`](file:///home/antigravity/Sskadii1/haise/internal/store/sqlite_p4.go)) extends durable orchestration with:
- Extended `nodes` columns: `protocol_version`, `telemetry_json`, `authorized_policy_json`, `token_expires_at`, `revoked_at`, `drain_reason`, `quarantine_reason`, `failure_count`, `last_error`, `updated_at`.
- `child_tasks.target_node_id`: node pinning support.
- `node_enrollment_tokens`: single-use hashed tokens (`token_hash`, `node_name`, `allowed_role`, `authorized_policy_json`, `expires_at`, `consumed_at`, `consumed_by_node_id`).
- `node_assignments`: `id`, `parent_task_id`, `child_task_id`, `attempt_number`, `node_id`, `lease_token`, `lease_expires_at`, `request_id` (unique per `(node_id, request_id)`), `state`, `cancel_requested`, provenance hashes (`plan_hash`, `baseline_commit`, `dependency_candidate_hash`, `source_bundle_hash`), artifact hashes/paths (`artifact_path`, `artifact_hash`, `manifest_json`), and timestamps.
- `p4_metrics`: cumulative heartbeat counts/bytes, assignments created/expired/reassigned, source/artifact byte totals, and last latency gauges.

---

## 2. Fenced Lease Lifecycle
1. **Atomic Assignment Acquisition (`CreateNodeAssignmentFenced`):** Increments `meta.lease_counter`, creates `node_assignments` row (`ASSIGNED`), transitions `child_tasks` from `QUEUED` to `RUNNING` with matching `lease_token`, and increments `assignments_created`.
2. **Idempotent Poll Protection:** Duplicate polls bearing an active `(node_id, request_id)` return the existing `WorkAssignment` + `LeaseToken` without creating redundant assignments (`TestP4_21`).
3. **Bounded Lease Renewal (`RenewNodeAssignmentLeaseFenced`):** Validates `id = ? AND node_id = ? AND lease_token = ? AND state IN ('ASSIGNED','RUNNING','ARTIFACT_RECEIVED') AND lease_expires_at > now`, extends `lease_expires_at`, and rejects wrong nodes or stale tokens (`TestP4_22`).
4. **Liveness Sweep & Reassignment (`ExpireStaleNodeAssignments`):**
   - Nodes silent beyond `HeartbeatTimeout` are marked `offline`.
   - Active assignments with expired leases (or owned by newly offline/revoked nodes past grace) transition to `EXPIRED` while `child_tasks` atomically returns to `QUEUED` (if retries remain) or `ESCALATED`/`FAILED`, incrementing `assignments_expired` and `assignments_reassigned` (`TestP4_23`).
5. **Stale & Duplicate Rejection (`AcceptRemoteAssignmentResultFenced`):**
   - After failover or completion, any late upload (`UpdateNodeAssignmentTransferFenced`), renewal, or result submission presenting the old `lease_token`, wrong `attempt_number`, wrong `plan_hash`, or wrong `baseline_commit` is rejected with `store.ErrStaleLease` (`HTTP 409`, `TestP4_24`, `TestP4_25`, `TestP4_36`).
   - Verified end-to-end across real processes under `SIGKILL` (`TestP4_36` & `scripts/verify_p4a_e2e.sh`).
