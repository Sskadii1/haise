# HAISE P2 Failure Model & Safety Guarantees

This document catalogs every failure mode engineered against in Phase P2 + P1 critical hardening and maps each invariant to its verified implementation and test coverage.

---

## 1. Blind-Phase Leakage Prevention

- **Threat:** Sublead B reads Sublead A's initial hypothesis before committing its own independent analysis, causing conformity/anchor bias.
- **Mitigations:**
  1. Sublead A and Sublead B run in separate detached worktrees (`<task>-att<A>-r<R>-subA` vs `-subB`).
  2. Read-only cleanliness gate checks `DiffWorkspace` after each Sublead turn (`ILLEGAL_MUTATION` fails immediately).
  3. `CommitSubmissionFenced` stores payloads with `revealed = 0` and emits `"hypothesis.committed"` events containing only commit hash and role metadata.
  4. `ListSubmissions`, `ListRoundSubmissions`, `ListHypotheses`, and `GET /api/v1/tasks/{id}/debate` strip `PayloadJSON` whenever `Revealed == false`.
  5. `RevealRoundFenced` blocks with `store.ErrBlindedRevealBlocked` until both `sublead_a` and `sublead_b` rows exist for `(task_id, attempt, round)`.
- **Tests:** `TestP2_01_IndependentAnalysis`, `TestP2_02_PrematureRevealRejected`, `TestP2_04_SharedContextNoBlindLeak`.

---

## 2. Mutated, Fabricated, or Stale Submissions

- **Threat:** Agents fabricate file/symbol/test references, cite stale commits, or tamper with previously committed round payloads.
- **Mitigations:**
  1. `CommitSubmissionFenced` enforces canonical `SHA-256 == sha256(PayloadJSON)` and `BaselineCommit == task.BaselineCommit` (`store.ErrInvalidCommitment`).
  2. Subsequent attempts to commit different hashes for the same `(task_id, attempt, round, agent_role)` fail with `store.ErrImmutableSubmission`. Identical re-submissions return idempotently (`TestP2_13`).
  3. `ValidateHypothesisEvidence` strips self-asserted `ClaimSupported` / `ProvenanceValid` and checks real `git show <BaselineCommit>:<FilePath>` content, line bounds, symbol text, SHA-256, and SQLite `evidence` records.
- **Tests:** `TestP2_03_InvalidCommitmentRejected`, `TestP2_05_ValidEvidenceAccepted`, `TestP2_06_FabricatedEvidenceRejected`, `TestP2_07_StaleRepoRefRejected`, `TestP2_13_DuplicateSubmissionIdempotent`.

---

## 3. False Consensus & Unbounded Argument Loops

- **Threat:** Both Subleads agree without evidence (`AgreeWithPeer: true` with zero supported claims) OR repeat identical objections forever until budgets drain.
- **Mitigations:**
  1. **Anti-False-Consensus Gate (`SynthesizeAndValidatePlan`):** Rejects plans with `SupportedCount == 0` as `ESCALATED_INSUFFICIENT_EVIDENCE` even when `ConsensusReached == true`.
  2. **Structural DAG Validation:** Rejects cycles, unknown `DependsOn`, missing `AcceptanceTests`, and unlinked concurrent `OwnedFiles` as `ESCALATED_INVALID_PLAN`.
  3. **Repeated-Argument & No-Progress Halting:** `trackRoundSignatures` hashes `(role, category, target, statement)` and challenge tuples across rounds; repeating arguments without new verification progress halts at `ESCALATED_NO_PROGRESS`.
  4. **Hard Caps:** Enforces `MaxDebateRounds`, `MaxProviderCalls`, and `MaxWallClock`.
  5. **Escalation Preservation:** Unresolved material disagreements transition tasks to `ESCALATED` (`ESCALATED_UNRESOLVED_DISAGREEMENT`) while preserving all Sublead submissions, debate rounds, and resolution decisions in SQLite for operator inspection.
- **Tests:** `TestP2_08_AgreementWithoutEvidenceRejected`, `TestP2_10_RepeatedDebateTerminates`, `TestP2_11_MaxDebateRoundsEnforced`, `TestP2_16_InvalidDependencyCycleRejected`, `TestP2_19_MaterialUnresolvedDisagreementEscalates`.

---

## 4. Concurrency, Stale Leases & Crash Recovery

- **Threat:** Slow/orphaned worker commits stale debate records or evidence after a lease expires, or daemon crash leaves in-flight debate corrupt.
- **Mitigations:**
  1. Every P2 persistence operation (`CommitSubmissionFenced`, `RevealRoundFenced`, `SaveDebateRoundFenced`, `SaveSynthesizedPlanFenced`, `AcceptVerificationAndGateFenced`) runs inside an explicit SQLite transaction checking `task.LeaseToken == leaseToken && leaseToken > 0` (`store.ErrStaleLease`).
  2. Approval gate creation (`AcceptVerificationAndGateFenced`) atomically writes ledgers, creates a pending `ApprovalRecord` bound to `(BaselineCommit, ArtifactHash, PlanHash, LeaseToken)`, and moves the task to `AWAITING_APPROVAL` (or `COMPLETED` if no gate).
  3. Human approval (`ApproveTaskBound`) verifies both `BaselineCommit` and `ArtifactHash` match the latest verified evidence (`store.ErrApprovalMismatch` -> HTTP `409 Conflict`) and bumps `lease_token`.
  4. Crash recovery (`RecoverInFlightTasks`) recovers interrupted `ANALYZING`/`DEBATING`/`PLANNING` tasks with bumped lease tokens; already-committed rounds replay idempotently via `ListRoundSubmissions`, and retry increments cleanly allocate fresh `attempt` keys (`attempt = ReworkCount + RetryCount + 1`).
- **Tests:** `TestP2_12_ProviderTimeoutSafeRecovery`, `TestP2_14_RestartDuringDebateRestoresConsistentState`, `TestP2_15_StaleLeaseCannotAdvanceWorkflow`, `TestP2_17_HumanApprovalCannotBeBypassed`, `TestP2_20_ConcurrentSubmissionsRaceFree`, `TestHardening_ApprovalBoundToCommitAndArtifactHash`, `TestHardening_CrossProviderIdentityIsolation`.

---

## 5. Authentication & Secret Redaction Hardening

- **Defect Fixed from P1:** P1 previously skipped bearer token validation when `--listen` used loopback (`127.0.0.1` / `localhost`) and only matched 5 literal env vars.
- **P2 Fixes (`internal/policy/policy.go`, `internal/api/server.go`, `cmd/haise/main.go`, `internal/redact/redact.go`):**
  1. `ValidateServerBind` requires non-empty `authToken` on **all** bind addresses including loopback; `withAuth` fails closed (`401`) if `authToken` is ever empty.
  2. `haise serve` auto-generates a 32-byte `crypto/rand` hex token at `<dataDir>/auth.token` with mode `0600` when `--auth-token` and `HAISE_AUTH_TOKEN` are unset, never printing the secret to stdout/stderr.
  3. `internal/redact.Redactor` scrubs explicit secret literals, 8 env var keys (`GH_TOKEN`, `GITHUB_TOKEN`, `COPILOT_GITHUB_TOKEN`, `OPENAI_API_KEY`, `ANTHROPIC_API_KEY`, `GEMINI_API_KEY`, `HAISE_AUTH_TOKEN`, `HAISE_TOKEN`), `Bearer ...`, `sk-...`, `gh[pousr]_...`, `github_pat_...`, and `AIza...` across API errors, SSE events, and persisted failure/stdout/stderr excerpts.
