# HAISE V9 — Phase P3 Failure Recovery, Fencing & MAST Guards

## 1. Crash & Restart Recovery (`RecoverInFlightTasks` + `recoverP3InFlightScoped`)

On every control-plane startup (`Engine.Start`), `SQLiteStore.RecoverInFlightTasks` inspects both parent tasks and P3 child/integration tables cleanly:

1. **Completed Children Preserved:** Children already in `ChildCompleted` with valid `IntegratedCommit` are **never re-executed** across restarts (`TestP3_32`, `TestP3_33`).
2. **In-Flight Child Reset & Lease Token Bump:**
   - Any child in `ChildRunning`, `ChildVerifying`, `ChildIntegrating`, `ChildQueued`, `ChildAwaitingIntegration`, `ChildRetrying`, or `ChildReworkRequired` with expired lease or matching `localOwnerPrefix` is fenced by bumping `child.LeaseToken` (`nextLeaseTokenTx`), clearing `LeaseOwner` / `LeaseExpiresAt`, and resetting state cleanly:
     - `ChildAwaitingIntegration` or `ChildIntegrating` children stay queued for integration (`ChildAwaitingIntegration`) if their patch item still exists cleanly in `integration_queue` — **synchronizing `integration_queue.lease_token` to the child's bumped `LeaseToken`** so `UpdateIntegrationItemFenced` succeeds on recovery without re-running completed worker turns (`TestP3_33`).
     - Interrupted `ChildRunning` / `ChildVerifying` / `ChildRetrying` / `ChildReworkRequired` children transition back to `ChildQueued` for deterministic re-dispatch (`TestP3_32`).
   - Interrupted `integration_queue` items left in `INTEGRATING` reset cleanly to `QUEUED` with the synchronized child `lease_token`.
3. **Synthesized Plan Reuse (`GetValidatedSynthesizedPlanByHash`):**
   - `Engine.runComplexAnalysisPhase` inspects `task.SynthesizedPlanHash`; if present and validated in `synthesized_plans`, it skips redundant Dual-Sublead debate rounds on recovery (`0` wasted Sublead calls, `TestP3_32`, `TestP3_33`), transitions cleanly through `ANALYZING -> PLANNING -> EXECUTING`, and resumes `executeP3Workflow` from persisted child & integration state.
4. **Pause, Rework & Cancel Interactions (`engine.go`, `sqlite_p3.go`):**
   - **`RequestRework`:** Resets `SynthesizedPlanHash` cleanly (`""`) and cleans candidate artifacts when full parent rework is requested.
   - **`PauseTask` / `CancelTask`:** Cancelling a parent task cancels all non-terminal child tasks (`ChildCancelled`), removes child worktrees and candidate staging artifacts cleanly.

---

## 2. Monotonic Child Lease Fencing

Every child lease acquisition (`AcquireChildLease`) bumps `meta.lease_counter`:
- Stale tokens from crashed or timed-out workers are rejected with `store.ErrStaleLease` across ALL mutation entrypoints:
  - `TransitionChildFenced`
  - `CompleteChildAttemptFenced`
  - `EnqueueIntegrationItemFenced`
  - `UpdateIntegrationItemFenced`
- Verified explicitly in `TestP3_30`.

---

## 3. P3 MAST Failure Taxonomy Additions (`internal/mast/detector.go`)

Phase P3 extends P1/P2 MAST guards with child-graph and conflict failure codes:
- `FM-1.1_SPEC_VIOLATION`: Duplicate `PlanTaskID` entries (`DetectDuplicatePlanTasks`) or invalid DAG inputs.
- `FM-1.3_STEP_REPETITION`: Identical repeated child verification or integration conflict signatures immediately halt infinite rework loops (`ChildEscalated`, `TestP3_34`).
- `FM-1.4_DEPENDENCY_DEADLOCK`: Triggered by `DetectDependencyDeadlock` when zero active/queued/integrating children remain yet blocked/non-terminal children cannot progress (`TestP3_34`).
- `FM-3.2_VERIFICATION_FAILURE`: Child verification command failed inside sandbox (`TestP3_28`).
- `FM-3.4_UNAUTHORIZED_SCOPE_CHANGE`: Out-of-scope file modifications, path traversal, or dirty writes on `ReadOnly` children (`TestP3_15`, `TestP3_18`).
- `FM-3.5_UNPRODUCTIVE_REWORK`: Distinct rework failures exhausting `MaxReworkCycles` escalate cleanly to operator (`TestP3_26`, `TestP3_27`, `TestP3_34`).
- `FM-3.6_TEST_TAMPERING`: Diffs adding test skips or removing tests without authorized test scope escalate immediately (`TestP3_19`).
