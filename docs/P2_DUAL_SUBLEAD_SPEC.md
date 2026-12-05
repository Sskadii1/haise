# HAISE P2 Specification: Evidence-Grounded Dual-Sublead Engineering

**Branch:** `feat/haise-p2-dual-sublead`  
**Contract Version:** `haise.p2.v1`  
**Status:** Implemented & verified under deterministic `mock` and custom test providers (`P2_MOCK_VALIDATED`); live `codex`/`agy` CLI debate remains `CONFIG_BLOCKER` on `devbox` (`P2_BLOCKED`).

---

## 1. Peer Dual-Sublead Architecture

HAISE Phase P2 implements two equal-authority peer logical engineering roles (`internal/domain/types.go`, `internal/debate/coordinator.go`):

- **Sublead A (`sublead_a`):** Default provider `cli-codex` (overridable via `Task.SubleadAProviderID` or `--sublead-a-provider` without modifying orchestration code). Focuses on constructive engineering analysis, root-cause hypotheses, dependency/contract analysis, and DAG `ProposedEditPlan` construction.
- **Sublead B (`sublead_b`):** Default provider `cli-antigravity` (overridable via `Task.SubleadBProviderID` or `--sublead-b-provider`). Focuses on independent alternative analysis, adversarial critique, counterexamples, regression boundaries, and targeted `VerificationRequest` generation.

Both roles execute in read-only mode (`TurnInput.ReadOnly = true`) inside separate detached Git worktrees pinned to `Task.BaselineCommit`. Any file modification during analysis or debate fails the round cleanly (`violated read-only analysis invariant by modifying files`). Provider identity, account identity (`SubleadAAccountID` / `SubleadBAccountID`), session ID (`<task>-att<A>-r<R>-<role>`), and worktree path are strictly isolated.

---

## 2. Independent Analysis & Blind Commit–Reveal Protocol

Before seeing any peer output, both Subleads receive the identical task specification, `BaselineCommit`, bounded repository file listing/manifests (`buildCompactRepoContext`), acceptance criteria, and engineering constraints.

Enforced in SQLite (`internal/store/sqlite_p2.go`, table `sublead_submissions`):

1. **Canonical Serialization & Hashing:** `debate.CanonicalMarshal` serializes each `EngineeringHypothesis` deterministically (`encoding/json`) and computes its 64-hex `SHA-256` digest (`CanonicalSHA256`).
2. **Write-Once Fenced Commitments:** `CommitSubmissionFenced` binds `(task_id, attempt, round, agent_role)` under monotonic `lease_token`. Re-submitting an identical digest is idempotent; attempting to mutate an existing submission fails with `ErrImmutableSubmission`; mismatched `CanonicalSHA256` or `BaselineCommit` fails with `ErrInvalidCommitment`.
3. **Zero Blind Leak:** Pre-reveal events emit `"hypothesis.committed"` metadata + `canonical_sha256` only — never `payload_json`. Both `ListSubmissions` and `ListHypotheses` return `PayloadJSON == ""` until revealed.
4. **Atomic Reveal:** `RevealRoundFenced` atomically checks that both `sublead_a` and `sublead_b` have committed for `(task_id, attempt, round)` (returning `ErrBlindedRevealBlocked` otherwise) before setting `revealed = 1` and emitting `"hypotheses.revealed"`.

---

## 3. Adaptive Bounded Debate Policy (`internal/debate/policy.go`)

| Complexity Class | `SkipDebate` | Default `MaxDebateRounds` | Default `MaxProviderCalls` | Default Wall-Clock Budget | Behavior |
|---|---|---|---|---|---|
| `trivial` | `true` | `0` | `0` | `0s` | Fast-path execution (`SKIPPED_TRIVIAL` telemetry recorded; 0 Sublead calls) |
| `standard` | `false` | `1` | `6` | `60s` | Single-round Dual-Sublead blind commit-reveal + optional 1 critique round |
| `complex` | `false` | `3` | `10` | `120s` | Multi-round structured critique, verification requests, and convergence/escalation |
| `high_uncertainty` | `false` | `3` | `10` | `120s` | Strict disagreement escalation (`StrictUncertaintyEscalation = true`) |

Explicit task overrides (`MaxDebateRounds`, `MaxProviderCalls`, `DebateBudgetSeconds`) take precedence when `> 0`. Round loops halt early on:
- Evidence-grounded convergence (`InconclusiveCount == 0`, `SupportedCount > 0`, `ActiveBlockingIssues == 0`, both `AgreeWithPeer == true`),
- Repeated arguments with zero progress (`repeated_arguments_no_progress`),
- Provider call ceiling (`max_provider_calls_reached`), or
- Wall-clock deadline (`debate_timeout_or_cancelled`).

---

## 4. Deterministic Plan Synthesis (`internal/debate/plan.go`)

`SynthesizeAndValidatePlan` compiles Sublead proposals into a `SynthesizedEngineeringPlan` containing `Objectives`, `ExplicitRequirements`, `NonGoals`, `DependencyDAG`, `FileOwnership`, `ModuleOwnership`, `ImplementationTasks`, `AcceptanceTests`, `RegressionRequirements`, `RiskClassification`, `UnresolvedAssumptions`, `SupportedClaimIDs`, and `PlanSHA256`.

Deterministic structural gates reject plans (`ESCALATED_INVALID_PLAN` / `ESCALATED_INSUFFICIENT_EVIDENCE` / `ESCALATED_UNRESOLVED_DISAGREEMENT`) when:
1. `SupportedClaimCount == 0` (including when both Subleads set `AgreeWithPeer: true` — **anti-false-consensus gate**).
2. Any `ClaimInconclusive`, unresolved `blocking`/`major` `EngineeringChallenge`, or unverified `Material` claim remains.
3. `DependencyDAG` contains self-dependencies, unknown dependency task IDs, or DFS cycles.
4. Two tasks claim concurrent ownership of the same file without an explicit `DependsOn` edge.
5. `Objectives`, `ExplicitRequirements`, `ImplementationTasks`, or `AcceptanceTests` are empty.

Validated plans persist in `synthesized_plans` and bind to `tasks.synthesized_plan_hash` and pending `ApprovalRecord.PlanHash`.

---

## 5. Research Foundations & Epistemic Boundaries

HAISE distinguishes between published literature, our Go engineering adaptations, unverified hypotheses, and deferred empirical experiments (scheduled for Phase P9):

| Foundation | Published Evidence | HAISE P2 Engineering Adaptation | Unverified Hypothesis | Experimental Validation Still Required (P9) |
|---|---|---|---|---|
| **SWE-Debate** (`arXiv:2507.23348`) | Multi-perspective competitive reasoning over bug traces improved resolution on SWE-bench in the cited study. | Blinded peer `sublead_a` / `sublead_b` analysis over identical `BaselineCommit` with structured claims, fault targets, and DAG synthesis. | Dual-Sublead cross-provider critique catches design regressions earlier than single-agent Best-of-N under 8GB RAM budgets. | Compare P9 configs C2/C3/C4/C5 on identical repository commits & test suites (`BENCHMARK_PROTOCOL.md`). |
| **Should We Be Going MAD?** (`PMLR 235`) | Multi-agent debate can underperform simple Best-of-N (`C3`) or collapse via conformity when ungrounded. | Blind commit-reveal preventing anchor bias + `PolicyForTask` gating (`trivial` skip, `standard` 1-round, anti-false-consensus gate). | Strict blind commit-reveal plus provenance/test settlement avoids conformity drift better than unblinded debate. | Controlled comparison of C3 (Best-of-N) vs C4 (commit-reveal without debate) vs C5 (bounded debate). |
| **SWE-Gym** (`PMLR 267`) | Executable repository tests reliably separate valid fixes from plausible hallucinations. | `VerificationRequest` runs real shell commands (`go test`, etc.) inside detached `BaselineCommit` worktrees to settle contested claims. | Targeted baseline verification commands settle Sublead disagreements faster and more reliably than extra debate turns. | Measure `VerificationActions` vs debate round count and false-consensus escape rates across P9 benchmarks. |
| **MAST** (`arXiv:2503.13657`) | Structured multi-agent systems suffer recurring failure modes (`FM-1.1`, `FM-1.3`, `FM-3.1`, `FM-3.2`). | Deterministic repeated-argument detection, loop halting, unresolved disagreement escalation, and provenance validation. | Explicit taxonomy escalations prevent silent wrong-plan commits and unbounded quota burn. | Quantify MAST failure mode frequencies across C1–C7 runs in P9. |
| **BOAD** (`arXiv:2512.23631`) | Dynamic worker coordination over subgoals improves SWE task decomposition in the authors' setup. | DAG `ImplementationTasks` with explicit `FileOwnership` & `ModuleOwnership` boundaries preparing P3 elastic execution. | Explicit ownership DAGs prevent merge conflicts when scaling to 2–4 concurrent workers in P3. | Compare P2 single-worker vs P3 multi-worker execution (`C6`) merge conflict & pass rates. |
| **Magentic-One** (`arXiv:2411.04468`) | Outer `TaskLedger` / inner `ProgressLedger` tracking supports stall detection and recovery. | `TaskLedger` updated with `SynthesizedPlan` steps & `PlanSHA256`; `ProgressLedger` & `debate_telemetry` persisted per attempt. | Ledger-guided replay restores multi-round context without losing dissenting evidence across daemon restarts. | Measure crash-restart recovery completion latency and ledger accuracy under P4/P9 load. |
| **OpenAI Symphony** (`be10a1b7`) | Authoritative single-store workflow state and per-task workspace isolation simplify recovery. | SQLite WAL control-plane state (`sublead_submissions`, `debate_rounds`, `synthesized_plans`, `debate_telemetry`) + per-turn detached worktrees. | Strict lease-fenced persistence eliminates split-brain debate state on single-node restarts. | Stress-test multi-node epoch fencing across Node B and Node C in P4. |
