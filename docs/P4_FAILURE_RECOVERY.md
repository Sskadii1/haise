# HAISE P4 Distributed Failure & Recovery Model

## 1. Control-Plane Restart & Unexpired Lease Survival
- **`recoverP4InFlight` ([`internal/store/sqlite_p4.go`](file:///home/antigravity/Sskadii1/haise/internal/store/sqlite_p4.go)):** When the control plane restarts, `RecoverInFlightTasks` preserves remote `node_assignments` in `ASSIGNED`, `RUNNING`, `CANCELLING`, or `ARTIFACT_RECEIVED` whenever `lease_expires_at > now`, preventing spurious aborts of healthy remote work (`TestP4_26`).
- **Runner Bounded Exponential Backoff ([`internal/runner/runner.go`](file:///home/antigravity/Sskadii1/haise/internal/runner/runner.go)):** When the control plane is unreachable during restart, the runner keeps its persisted credentials (`0600`), backs off heartbeats/polls cleanly without crashing active sandboxes, reconnects automatically when CP returns, and finishes/uploads the assignment without re-enrollment (`TestP4_37`, `verify_p4a_e2e.sh` Scenario B).

---

## 2. Worker Crash / `SIGKILL` Failover & Stale Result Rejection
1. If a worker dies abruptly (`SIGKILL`, network drop, power loss), periodic `ClusterScheduler.SweepLiveness` detects missing heartbeats beyond `HeartbeatTimeout` and expired `lease_expires_at`.
2. `ExpireStaleNodeAssignments` atomically marks the node `offline`, marks its lease `EXPIRED`, requeues eligible `child_tasks` to `QUEUED` (incrementing `assignments_expired` and `assignments_reassigned`), and wakes the parent task scheduler (`TestP4_23`).
3. A surviving worker polls the requeued child on attempt `N+1` with a strictly higher monotonic `lease_token`, completes execution, and uploads artifacts cleanly.
4. Any delayed upload, renewal, or result arriving later from the former worker on the stale `lease_token` is rejected with `store.ErrStaleLease` (`TestP4_24`, `TestP4_36`, `verify_p4a_e2e.sh` Scenario C).
- **Measured `devbox` Failover Latency (`Failover_SIGKILL_RecoveryLatency`):** `failover_sigkill_to_completed_ms = 11,021 ms`, SQLite `store_recovery_duration_ms = 10.29 ms` (`verify_p4a_e2e.sh` Scenario C store sweep `recovery_duration_ms_last = 8.894 ms`).

---

## 3. Graceful Drain, Single-Runner Fallback, Quarantine & Revocation
- **Drain & Fallback (`haise node drain` / `resume`):** Draining stops new work assignment while letting in-flight work complete cleanly; the cluster automatically routes subsequent ready children onto healthy surviving runners — including single-runner fallback when only 1 worker remains (`TestP4_27`, `TestP4_38`, `verify_p4a_e2e.sh` Scenario D).
- **Quarantine & Revoke:** Quarantining blocks scheduling immediately and sets `CancelRequested = true` so active assignments terminate via runner heartbeat cancellation; revoking additionally invalidates authentication (`HTTP 403`) (`TestP4_09`, `TestP4_28`).
