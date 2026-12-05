# HAISE V9 — Phase P3 Serialized Candidate Integration Protocol

## 1. Purpose

Even when multiple coding workers execute concurrently on isolated detached worktrees, **mutating the candidate repository is strictly serialized** by `controlplane.Integrator` (`internal/controlplane/integrator.go`) under per-parent locking, deterministic commit lineage, sibling conflict detection, and sandboxed verification rollback.

---

## 2. Queue State Machine (`integration_queue`)

1. Worker turns that finish without out-of-scope edits, symlink escapes, or test tampering extract immutable patches (`<dataDir>/candidates/<parentTaskID>/artifacts/<childID>-att<N>-lease<T>.patch`, SHA-256 hashed) and call `EnqueueIntegrationItemFenced` (`WHERE child_id = ? AND lease_token = ?`).
2. `EnqueueIntegrationItemFenced` rejects duplicate enqueues once a child already holds an `ACCEPTED` integration item (`ErrDuplicateResult`, `TestP3_31`), or when `lease_token` is stale (`ErrStaleLease`, `TestP3_30`).
3. `Integrator.ProcessQueue` claims items sequentially via `ClaimNextIntegrationItem` (FIFO by queue sequence) and transitions child state `AWAITING_INTEGRATION -> INTEGRATING` with fenced token checks.

---

## 3. Sibling Overlap Check & Atomic Patch Apply + Rollback

Before modifying `candRepo`:
1. **`preCandidate := cp.CandidateCommit`** (pinned baseline on first integration; prior integrated HEAD subsequently).
2. **Sibling File-Overlap Detection (`detectSiblingFileOverlaps`):**
   - Computes transitive ancestors of the current child.
   - Compares patch touched files (`parsePatchTouchedFiles`) against `IntegratedFiles` already committed by **non-dependency** sibling children.
   - Any overlap produces a structured `domain.ConflictReport` (`OverlapFiles`, `ConflictingChildren`), marks the queue item `CONFLICT`, emits `p3.integration_conflict`, and invokes `handleConflictReworkOrEscalate` (`TestP3_26`).
3. **Immutable Artifact Integrity & Clean Reset:**
   - Re-reads the regular patch artifact file via `os.Lstat` and verifies `sha256` against `item.ArtifactHash`.
   - Resets `candRepo` cleanly (`resetCandidateClean`) to `preCandidate`.
4. **3-Way Patch Application & Rollback:**
   - Runs `NewHardenedGitCmd(..., "apply", "--3way", "--index", "--whitespace=nowarn", ...)` on `candRepo`.
   - Apply failure immediately invokes `resetCandidateClean(..., preCandidate)`, builds `domain.ConflictReport`, marks queue item `ROLLED_BACK`, and triggers rework/escalation while preserving `cp.CandidateCommit` byte-for-byte (`TestP3_27`).
5. **Deterministic Local Commit:**
   - Commits staged changes under deterministic commit metadata (`GIT_AUTHOR_DATE` / `GIT_COMMITTER_DATE` / `HAISE Child Integration: <PlanTaskID>`) producing new `postCommit` (`IntegratedCommit`).

---

## 4. Verification Before Accepting Candidate Commit

Once committed at `postCommit`:
1. If `child.VerifyCommand` (or fallback `proj.VerifyCommand` / `parentTask.VerifyCommand` for multi-child DAGs without child-specific verify commands) is non-empty, `Integrator` runs the command via `ComputeProvider.RunSandboxed` inside the candidate worktree **before finalizing `IntegrationCheckpoint.CandidateCommit`**:
   - Disallowed shell commands or policy violations fail closed (`ExecPolicyDenied`) without fallback (`TestP3_37`).
   - Unavailable sandbox fails closed (`ErrSandboxBlocker`, `TestP3_36`).
   - Non-zero test exit immediately rolls back `candRepo` to `preCandidate`, records failure evidence tied to `(lease_token, plan_hash, operation_id, spec_sha256, execution_backend)`, marks the queue item `VERIFICATION_FAILED`, and routes the child to `handleVerificationReworkOrFail` (`TestP3_28`).
2. Only on passing verification does `Integrator` update `IntegrationCheckpoint` (`CandidateCommit = postCommit`, appending child ID & integrated files), mark the item `ACCEPTED`, transition `child -> COMPLETED`, invalidate any stale pending `ApprovalRecord` from prior commits (`TestP3_29`), and promote newly unblocked downstream children.

---

## 5. Final Unified Parent Verification & Bound Gate

After all children finish cleanly (`completedCount == len(finalChildren)`), `executeP3Workflow` runs final parent `VerifyCommand` (`go test -v ./...`, etc.) against the final unified `cp.CandidateCommit`, records parent verification `EvidenceRecord` (`blocked = 0, verified = 1`), writes `P3Telemetry`, and transitions via `AcceptVerificationAndGateFenced` to `AWAITING_APPROVAL` (or `COMPLETED` if ungated). Any post-approval candidate change invalidates stale pending approvals cleanly.
