# HAISE P4 Distributed Scheduling & Policy Placement

## 1. Pull-Based Worker Scheduling Model
- Nodes operate behind outbound TLS 1.3 connections (**pull scheduling**) via `ClusterScheduler` ([`cluster_scheduler.go`](file:///home/antigravity/Sskadii1/haise/internal/controlplane/cluster_scheduler.go)), so remote worker laptops/desktops behind NAT/CGNAT do not need inbound listening sockets.
- `haise serve --local-workers 0` sets local CP worker execution capacity to `0` while running Dual-Sublead synthesis, private candidate integration, SQLite persistence, and operator APIs. When `--local-workers > 0`, local and remote workers share the same authoritative child queue and global cap.

---

## 2. Hard Operator Ceilings & Placement Rules (`ValidateNodeCompatibility`)
Every candidate `(node, child)` match during `PollWorkForNode` enforces strict fail-closed placement gates:
1. **Protocol & Lifecycle Gate:** Node must be `schedulable` (`online`), protocol version must match `haise.node.v1`, and `TokenExpiresAt` must remain valid.
2. **Untrusted Telemetry Override:** Operator `NodeOperatorPolicy` (`Enabled`, `MaxWorkers`, `MaxMemoryMB`, `AllowedProviders`, `AllowedWorkloadClasses`, `RequireAggregateLimits`) is authoritative in SQLite. Even if a node self-reports 16 cores / 64 GB RAM / `FreeSlots=4`, operator caps override self-reports (`TestP4_15`).
3. **Global Concurrency Ceiling (`<= 4`):** `localActive + remoteActive` across the entire cluster is capped at `globalMaxWorkers` (hard ceiling `4`). When reached, polls return `WorkAvailable: false` (`GLOBAL_WORKER_CAP_REACHED`, `TestP4_16`).
4. **Target Node Pinning:** `child.TargetNodeID` (via `p3_child_configs[id].target_node_id`) routes exclusively to matching `node.ID` or `node.Name` (`TestP4_17`).
5. **Provider & Workload Compatibility:** Matches `child.ProviderID` against both `pol.AllowedProviders` and `tel.ReadyProviders`, and matches workload class (`cpu` / `io`) against `pol.AllowedWorkloadClasses` and `tel.SupportedWorkloads` (`TestP4_18`).
6. **Fail-Closed Aggregate Resource Limits (`RequireAggregateLimits`):** When CP `--require-aggregate-limits`, `pol.RequireAggregateLimits`, or `child.ExecutionPermissions.RequireAggregateLimits` is `true`, nodes reporting `AggregateLimitsEnforced == false` (such as unprivileged `devbox`) are skipped (`AGGREGATE_LIMITS_REQUIRED`, `TestP4_19`).
7. **Execution Policy Network Ban:** Children with `ExecutionPermissions.AllowNetwork == true` are unconditionally denied remote/local coding dispatch (`TestP4_20`).
8. **RAM Headroom & Reservation:** Checks `pol.MaxMemoryMB` and host `AvailRAMMB - headroom >= reqMB` before assignment creation.
9. **Parent-Attempt Graph Matching:** `PollWorkForNode` resolves `activeAttempt` from the parent's materialized children (`max(ParentAttempt)`) so cross-attempt rework graphs never leak stale children (`cluster_scheduler.go` & [`sqlite_p3.go`](file:///home/antigravity/Sskadii1/haise/internal/store/sqlite_p3.go)).

---

## 3. CLI & Dashboard Management
- **Enrollment & Lifecycle:** `haise node enroll-token`, `haise node enroll`, `haise node run`, `haise node list`, `haise node inspect`, `haise node drain`, `haise node resume`, `haise node quarantine`, `haise node revoke`, `haise node rotate-token`, `haise node policy` ([`cmd/haise/p4_cli.go`](file:///home/antigravity/Sskadii1/haise/cmd/haise/p4_cli.go)).
- **Mobile Dashboard:** **Cluster & Remote Nodes** panel displays global vs local worker allocation, per-node status/hardware telemetry/sandbox scope (`aggregate_limits_enforced`), active fenced leases, and P4 transfer/latency metrics ([`internal/ui/static/app.js`](file:///home/antigravity/Sskadii1/haise/internal/ui/static/app.js)).
