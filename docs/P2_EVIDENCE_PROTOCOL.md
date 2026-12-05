# HAISE P2 Evidence-Grounded Validation Protocol

**Contract Version:** `haise.p2.v1`  
**Core Implementation:** `internal/debate/contracts.go`, `internal/debate/validator.go`, `internal/debate/coordinator.go`

---

## 1. Fundamental Distinction: Provenance Validation != Semantic Proof

> [!IMPORTANT]
> **Provenance Validation != Semantic Proof.**  
> Confirming that a cited file exists at `BaselineCommit`, that line ranges are in bounds, or that a symbol string appears in that slice **only establishes that the Sublead cited a real codebase location** (`PROVENANCE_VALID`). It does **NOT** prove that the Sublead's causal explanation or proposed fix is semantically true or bug-free.  
> Semantic truth requires **deterministic execution** (targeted `VerificationRequest` commands, full `VerifyCommand` execution in an isolated worktree, reproduction of counterexamples, and/or human review).

For this reason:
- `ValidateHypothesisEvidence` strips any `Status` or `VerifiedStatus` supplied by an AI provider and recomputes statuses solely in Go control-plane code.
- Even when two Subleads submit `PROVENANCE_VALID` citations, if they make contradictory assertions on the same `(Category, Target)` or face an unresolved `blocking`/`major` `EngineeringChallenge`, `ReconcileCrossRoundClaims` refuses to trust static provenance alone and marks the contested claims **`INCONCLUSIVE`** unless settled by a deterministic `VerificationRequest` (`deterministic_verification:<evidence_id>`).

---

## 2. Versioned Debate Contracts (`haise.p2.v1`)

All structured debate objects use strict Go JSON contracts in `internal/debate/contracts.go`:

- `EngineeringHypothesis` — top-level round submission bound to `(TaskID, Attempt, Round, AgentRole, ProviderID, BaselineCommit)`.
- `TechnicalClaim` — falsifiable claim with `ClaimID`, `Category` (`root_cause | dependency | contract | security | regression | edit_scope`), `Target`, `Statement`, `Material`, `Status`, `References`.
- `EvidenceReference` — citation anchored to `CommitSHA` (`== Task.BaselineCommit`) plus `FilePath`, optional `StartLine`/`EndLine`, optional `Symbol`, optional `FileSHA256`, or prior `TestResultID`/`ArtifactID` + `ArtifactSHA256`.
- `EngineeringChallenge` — structured critique (`ChallengeID`, `ChallengerRole`, `TargetClaimID`, `Severity`: `blocking | major | minor`, `References`, `Resolved`).
- `Counterexample` — reproducible failure scenario targeting a `TargetClaimID`.
- `ProposedEditPlan` & `ProposedPlanTask` — task DAG (`ID`, `OwnedFiles`, `DependsOn`, `AcceptanceTests`, `VerificationCmd`).
- `VerificationRequest` — deterministic read-only command (`Command`, `ExpectedOutcome`: `exit_zero | exit_nonzero`, `TargetClaimID`).
- `DebateRound` — aggregated round outcome (`SupportedClaims`, `RefutedClaims`, `InconclusiveClaims`, `UnverifiedClaims`, `ActiveBlockingIssues`, `RepeatedArguments`, `HaltReason`).
- `ResolutionDecision` — deterministic outcome (`ACCEPTED`, `SKIPPED_TRIVIAL`, `ESCALATED_UNRESOLVED_DISAGREEMENT`, `ESCALATED_INSUFFICIENT_EVIDENCE`, `ESCALATED_NO_PROGRESS`, `ESCALATED_INVALID_PLAN`, `ESCALATED_BUDGET_EXCEEDED`).
- `DebateTelemetry` — research telemetry (`IndependentAnalysisMs`, `DebateDurationMs`, `TotalDurationMs`, `ProviderCalls`, `ClaimsTotal/Supported/Refuted/Unresolved`, `RepeatedArguments`, `VerificationActions`, `DebateRounds`, `ObservableTokenUsage`, `PeakRSSBytes`).

---

## 3. Deterministic Evidence & Provenance Lifecycle

### Reference Provenance Status (`EvidenceReference.VerifiedStatus`)

1. **`PROVENANCE_UNCHECKED`:** Initial state; any agent-supplied status is reset to this before validation.
2. **`PROVENANCE_MISSING`:** Reference omits both file path and artifact/test ID.
3. **`PROVENANCE_STALE`:** `CommitSHA` is missing or differs from `Task.BaselineCommit`, or cited `EvidenceRecord.CommitSHA` != `Task.BaselineCommit`.
4. **`PROVENANCE_FABRICATED`:** Any of:
   - Cited path escapes repository root (`..`, `/`, `.`)
   - File does not exist in `git show <BaselineCommit>:<FilePath>`
   - `FileSHA256` mismatch against exact blob SHA-256 at `BaselineCommit`
   - Invalid or out-of-bounds `StartLine` / `EndLine`
   - Cited `Symbol` substring absent from cited line range/file
   - Cited `TestResultID` / `ArtifactID` absent from `evidence` table, owned by another task, or mismatched `ArtifactSHA256`
5. **`PROVENANCE_VALID`:** All commit, file/line/symbol/SHA-256 or evidence-record bindings match deterministically.

### Claim Status (`TechnicalClaim.Status`)

- **`UNVERIFIED`:** Lacks concrete valid references.
- **`REFUTED`:** Contains any `PROVENANCE_FABRICATED` or `PROVENANCE_STALE` reference, a reproduced `Counterexample`, or a failed `VerificationRequest`.
- **`INCONCLUSIVE`:** Static provenance passed, but faces an active conflicting peer claim on the same `(Category, Target)` or an unresolved `blocking`/`major` `EngineeringChallenge` / unreproduced `Counterexample` without deterministic execution settlement.
- **`SUPPORTED`:** Validated with `PROVENANCE_VALID` file or execution evidence (or settled directly via `VerificationRequest`) with zero remaining unresolved blocking contradictions.
- **`SUPERSEDED`:** Replaced cleanly across rounds by an updated claim ID under `mergeActiveState`.

---

## 4. VerificationRequest Settlement Flow

When either Sublead emits a `VerificationRequest` (`runTargetedVerifications` in `coordinator.go`):
1. Up to 4 deduplicated requests per round execute inside a fresh detached Git worktree at exact `BaselineCommit` via `ComputeProvider.RunCommand` (`Setpgid` process-group isolation, 30s timeout).
2. Output and exit code are hashed, secret-redacted (`redact.String`), and stored as immutable `EvidenceRecord` (`Step = "debate_verify_r<N>"`) under the worker's `lease_token` fence.
3. `ReconcileCrossRoundClaims` evaluates `MatchedExpected` (`exit_zero` vs `exit_nonzero`): matching evidence promotes the target claim to `SUPPORTED` (`ValidatedBy = "deterministic_verification:<evID>"`); failing evidence marks it `REFUTED`.
4. Results feed into the next round's `StructuredContextJSON` (`verification_outcomes`) so both Subleads can update plans cleanly without guessing.

---

## 5. Honest Token Accounting (`UNKNOWN` When Unavailable)

`DebateTelemetry.ObservableTokenUsage` defaults to **`"UNKNOWN"`** unless underlying `TurnOutput.InputTokens` / `OutputTokens` pointers are explicitly populated by the provider adapter. HAISE **never** estimates token counts from prompt character length or wall-clock time.
