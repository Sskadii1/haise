# HAISE V9 — Phase P3 Dependency Graph Execution Protocol

## 1. Plan-to-Graph Materialization (`MaterializeChildGraph`)

1. Phase P2 produces `SynthesizedEngineeringPlan` containing cycle-free `ImplementationTasks` (`ID`, `OwnedFiles`, `DependsOn`, `AcceptanceTests`, `VerificationCmd`).
2. `executeP3Workflow` checks for duplicate `PlanTaskID` entries via `mast.DetectDuplicatePlanTasks` (`FM-1.1_SPEC_VIOLATION` on duplicates) and calls `buildChildTasksFromPlan` -> `store.MaterializeChildGraph(ctx, parentTask.ID, parentAttempt, specs)`.
3. **Validation & Idempotency:**
   - `validateChildDAGInput` validates non-empty unique `PlanTaskID`s, symlink-safe relative `AuthorizedScope` globs, valid internal dependency references, absence of self-dependencies, and cycle freedom via 3-color DFS (`ErrDependencyCycle`, `ErrMissingDependency`).
   - Materialization runs inside a single SQLite transaction keyed by `UNIQUE(parent_task_id, parent_attempt, plan_task_id)`. Calling `MaterializeChildGraph` again for the same `(parentTaskID, parentAttempt)` with plan specs returns the existing durable `ChildTask` rows idempotently (`TestP3_01`).
   - Root nodes (`len(Dependencies) == 0`) start in `ChildQueued`; dependent nodes start in `ChildPending`.

---

## 2. Dependency Readiness Promotion & Scheduling

After every child completion, retry/rework cycle, and serialized integration pass:
1. **`PromoteReadyChildTasks(ctx, parentTaskID, parentAttempt)`:**
   - Scans `ChildPending` nodes and promotes a child `C` to `ChildQueued` **only when every dependency `D` in `child_task_dependencies` has reached `ChildCompleted` AND possesses an `IntegratedCommit` in `COMPLETED` integrated lineage**.
   - Simply finishing a worker turn (`ChildVerifying` or `ChildAwaitingIntegration`) never unlocks dependents — upstream edits must first pass serialized integration and verification into candidate history (`TestP3_03`, `TestP3_25`).
2. **Scheduling Order:**
   - `ListReadyChildTasks` orders queued children by `priority DESC, queued_at ASC, created_at ASC`.
   - `executeP3Workflow` checks starvation age (`now - QueuedAt >= starvationThreshold`) so aged ready tasks take precedence over newer higher-priority work (`ADMISSION_DEFERRED_FAIRNESS`).

---

## 3. Transitive Dependency Base & Workspace Provenance

When a child `C` with dependencies prepares its isolated workspace (`CandidateManager.PrepareChildWorkspace`):
1. `topoDependencyChain` computes the deterministic sorted topological closure of all transitive ancestors of `C` (e.g., for diamond `A -> {B, C} -> D`, chain = `[A, B, C]`).
2. Every ancestor in `chain` must be `ChildCompleted`. Its immutable patch artifact file is re-verified against `ArtifactHash` (`sha256` match) and applied onto a fresh temporary worktree off `child.BaselineCommit`.
3. If applying an upstream ancestor patch onto another ancestor fails cleanly, conflict diagnostics persist as a structured `domain.ConflictReport`.
4. Once assembled, the synthetic base tree is committed under a deterministic internal ref `refs/haise/depbase/<hash16>` (computed over `BaselineCommit` and ordered `(depID, ArtifactHash, DiffHash)` tuples) — so **independent siblings cannot contaminate `C`**, while `C` sees all transitive dependency files (`TestP3_04`, `verify_p3_e2e.sh`).
5. `WorkerResultContract` persists both `DependencyCandidateBase` and `DependencyLineage` (`[]domain.DependencyArtifactRef`) into `ResultJSON` and `child_attempts`.

---

## 4. Failure Propagation & Deadlock Halting

- **`PropagateDependencyFailure`:** When an upstream node enters terminal failure (`ChildFailed`, `ChildCancelled`, `ChildEscalated`, or `ChildBlockedDependency`), all transitive descendants still in `ChildPending` / `ChildReady` / `ChildQueued` transition atomically to `ChildBlockedDependency` (`p3.dependency_blocked` event), while unaffected parallel branches continue to completion (`TestP3_05`).
- **`mast.DetectDependencyDeadlock` (`FM-1.4_DEPENDENCY_DEADLOCK`):** Checked each scheduler tick when zero children are active/queued/integrating yet non-terminal blocked children remain, preventing infinite scheduler stalls (`TestP3_34`).
