# HAISE V9 Architecture

## 1. Design Principles

1. **Single Authoritative Control Plane:** One Go binary (`haise`) owns task state, DAG scheduling, monotonic lease fencing, policy gates, MAST loop checks, and the ordered event journal. No competing schedulers or duplicated task stores.
2. **Resource-Constrained First (8GB Legion Target):** Pure-Go embedded SQLite (`modernc.org/sqlite`) in WAL mode (`synchronous=FULL`, single writer pool) replaces external database servers (Dolt/Postgres/Redis).
3. **Orthogonal Abstractions:**
   - `IntelligenceProvider` (`internal/provider/interfaces.go`) handles reasoning/coding turns independently from hardware.
   - `ComputeProvider` (`internal/provider/interfaces.go`) handles hardware discovery, isolated Git worktrees (`NewHardenedGitCmd`), sandboxed verification execution (`RunSandboxed` via `internal/execsec`), direct-argv provider process launching (`RunProviderProcess` with `BuildProviderEnv`), `Setpgid` cleanup, SHA-256 diff capture, and cleanup.
4. **Deterministic Governance Over LLM Judgment:** Policy checks (`internal/policy`), execution policy (`internal/execsec`), MAST taxonomy guards (`internal/mast`), and the task state machine (`internal/domain`) are enforced in Go code and cannot be overridden by model outputs or Shadow-Mode Supervisors.
5. **Single Domain -> Dual Projections:** Both the `haise` CLI (`cmd/haise`) and HTTP/SSE API (`internal/api`) project over the same `controlplane.Engine` and `store.SQLiteStore` core.

---

## 2. System Topology & Data Flow

```
  Mobile Browser / ThinkBook Client (Node A)
                 │
       HTTPS / Tailscale (Bearer Auth)
                 ▼
  ┌─────────────────────────────────────────┐
  │         HAISE Control Plane (Go)        │
  │  ┌──────────────┐    ┌───────────────┐  │
  │  │ Embedded UI  │    │ HTTP + SSE    │  │
  │  │ (internal/ui)│    │ (internal/api)│  │
  │  └──────┬───────┘    └──────┬────────┘  │
  │         └─────────┬─────────┘           │
  │                   ▼                     │
  │   controlplane.Engine (P3 Bounded Pool)  │
  │   ├── governor/pool (Workers 1-4, cg2)   │
  │   ├── lineage+integrator (3-way+rollback) │
  │   ├── debate  (Peer Sublead A/B & DAG)   │
  │   ├── execsec (haise.exec.v1 + Sandbox)  │
  │   ├── policy  (Bind, Auth, Scopes, Gate) │
  │   ├── mast    (FM-1.1,1.3,1.4,3.1-3.6)   │
  │   ├── redact  (Literals & Token Regexes) │
  │   └── store.SQLiteStore (WAL + v4 Fence) │
  └─────────┬───────────────────┬────────────┘
            │                   │
            ▼                   ▼
  IntelligenceProvider    ComputeProvider + execsec
  - mock (symlink-safe)   - local-compute (cand clone+worktree)
  - cli-codex (direct argv) - docker (fail-closed OCI; SANDBOX_BLOCKER if unset)
  - cli-antigravity         - linux-ns (unshare+pivot_root+ro+netns+uid65534)
  - cli-copilot             - [P4] remote-node / [P5] colab-cli
```

---

## 3. Task Lifecycle State Machine

- **Trivial Fast-Path (`trivial`):**  
  `SUBMITTED -> VALIDATING -> QUEUED -> EXECUTING -> VERIFYING -> REVIEWING -> [AWAITING_APPROVAL ->] COMPLETED` (records `SKIPPED_TRIVIAL` telemetry with `0` Sublead calls).
- **Dual-Sublead Engineering Loop (`standard`, `complex`, `high_uncertainty`):**  
  `SUBMITTED -> VALIDATING -> QUEUED -> ANALYZING (read-only blind commits) -> DEBATING (atomic reveal, provenance check, VerificationRequests) -> PLANNING (DAG synthesis) -> EXECUTING -> VERIFYING -> REVIEWING -> [AWAITING_APPROVAL ->] COMPLETED`
- **Recovery, Rework, Pause, Cancel:**  
  - Verification failure within retry budget -> `RETRYING -> QUEUED` (halted as `ESCALATED` with `FM-1.3_STEP_REPETITION` on identical repeating errors).
  - Unresolved material disagreement, zero-evidence agreement, cyclic plan, or no-progress debate -> `ESCALATED` preserving all Sublead submissions, debate rounds, and resolution decision.
  - Operator rework -> `REWORK_REQUESTED -> QUEUED` (bounded by `max_rework_cycles`).
  - Operator pause/resume -> `PAUSED -> QUEUED` (or `AWAITING_APPROVAL`), bumping lease fencing token to invalidate any active worker.
  - Operator cancel -> `CANCELLING -> CANCELLED`, sending `SIGTERM -> SIGKILL` to `-pgid` and pruning isolated worktree.

---

## 4. Monotonic Lease Fencing & Bound Approvals

Every lease acquisition (`AcquireTaskLease`) increments a persistent `meta.lease_counter` in SQLite. All P2 mutations (`CommitSubmissionFenced`, `RevealRoundFenced`, `SaveDebateRoundFenced`, `SaveSynthesizedPlanFenced`, `SaveEvidenceFenced`, `TransitionTaskFenced`, and `AcceptVerificationAndGateFenced`) enforce `WHERE id = ? AND lease_token = ?`. When verification succeeds under human gating, `AcceptVerificationAndGateFenced` atomically binds a pending `ApprovalRecord` to `(BaselineCommit, ArtifactHash, PlanHash, LeaseToken)`; `ApproveTaskBound` rejects mismatched commits or artifact hashes (`ErrApprovalMismatch` -> HTTP `409`).

---

## 5. Evidence-Grounded Blinded Commit-Reveal Protocol

For non-trivial tasks (`standard`, `complex`, `high_uncertainty`), `debate.Coordinator` executes Sublead A (`cli-codex` default) and Sublead B (`cli-antigravity` default) in separate read-only detached Git worktrees pinned to `BaselineCommit`. Each `EngineeringHypothesis` (`haise.p2.v1`) is canonically serialized (`CanonicalMarshal`), SHA-256 hashed, and stored write-once in `sublead_submissions` (`revealed = 0`, `hypothesis.committed` event with hash only). `RevealRoundFenced` reveals both submissions atomically only after both peers commit. `ValidateHypothesisEvidence` deterministically checks references against `git show <BaselineCommit>:<path>` and `evidence` rows (**Provenance != Semantic Proof**), executing `VerificationRequest`s before `SynthesizeAndValidatePlan` builds a cycle-free DAG `SynthesizedEngineeringPlan`.
