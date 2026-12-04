# HAISE V9 Architecture

## 1. Design Principles

1. **Single Authoritative Control Plane:** One Go binary (`haise`) owns task state, DAG scheduling, monotonic lease fencing, policy gates, MAST loop checks, and the ordered event journal. No competing schedulers or duplicated task stores.
2. **Resource-Constrained First (8GB Legion Target):** Pure-Go embedded SQLite (`modernc.org/sqlite`) in WAL mode (`synchronous=FULL`, single writer pool) replaces external database servers (Dolt/Postgres/Redis).
3. **Orthogonal Abstractions:**
   - `IntelligenceProvider` (`internal/provider/interfaces.go`) handles reasoning/coding turns independently from hardware.
   - `ComputeProvider` (`internal/provider/interfaces.go`) handles hardware discovery, isolated Git worktrees, process-group execution (`Setpgid`), SHA-256 diff capture, and cleanup.
4. **Deterministic Governance Over LLM Judgment:** Policy checks (`internal/policy`), MAST taxonomy guards (`internal/mast`), and the task state machine (`internal/domain`) are enforced in Go code and cannot be overridden by model outputs or Shadow-Mode Supervisors.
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
  │   controlplane.Engine (Bounded Pool)    │
  │   ├── policy (Bind, Scopes, Gates)      │
  │   ├── mast   (FM-1.1, 1.3, 3.1, 3.2)    │
  │   └── store.SQLiteStore (WAL + Fencing) │
  └─────────┬───────────────────┬───────────┘
            │                   │
            ▼                   ▼
  IntelligenceProvider    ComputeProvider
  - mock (deterministic)  - local-compute (git worktree + Setpgid)
  - cli-codex (codex)     - [P4] remote-node (Tailscale)
  - cli-antigravity (agy) - [P5] colab-cli (ephemeral CPU/GPU)
  - cli-copilot (copilot)
```

---

## 3. Task Lifecycle State Machine

- **Trivial Fast-Path:**  
  `SUBMITTED -> VALIDATING -> QUEUED -> EXECUTING -> VERIFYING -> REVIEWING -> [AWAITING_APPROVAL ->] COMPLETED`
- **Complex Engineering Loop:**  
  `SUBMITTED -> VALIDATING -> QUEUED -> ANALYZING (blinded commits) -> DEBATING (reveal) -> PLANNING -> EXECUTING -> VERIFYING -> REVIEWING -> [AWAITING_APPROVAL ->] COMPLETED`
- **Recovery, Rework, Pause, Cancel:**  
  - Verification failure within retry budget -> `RETRYING -> QUEUED` (halted as `ESCALATED` with `FM-1.3_STEP_REPETITION` on identical repeating errors).
  - Operator rework -> `REWORK_REQUESTED -> QUEUED` (bounded by `max_rework_cycles`).
  - Operator pause/resume -> `PAUSED -> QUEUED` (or `AWAITING_APPROVAL`), bumping lease fencing token to invalidate any active worker.
  - Operator cancel -> `CANCELLING -> CANCELLED`, sending `SIGTERM -> SIGKILL` to `-pgid` and pruning isolated worktree.

---

## 4. Monotonic Lease & Fencing Semantics

Every lease acquisition (`AcquireTaskLease`) increments a persistent `meta.lease_counter` in SQLite. Both `SaveEvidenceFenced` and `TransitionTaskFenced` include `WHERE id = ? AND lease_token = ?`. Whenever a lease expires, a control-plane restarts (`RecoverInFlightTasks`), or an operator pauses/cancels/reworks a task, `lease_token` advances monotonically, ensuring stale workers receive `ErrStaleLease` and cannot commit outdated diffs or verification records.

---

## 5. Blinded Sublead Commit-Reveal Protocol

For `complex` tasks, `store.CommitHypothesis` computes the SHA-256 commitment of each Sublead's analysis JSON and sets `revealed = false`. `ListHypotheses` redacts `payload_json` until `RevealHypothesesIfBothCommitted` verifies both `sublead_a` and `sublead_b` have committed for that round, preventing anchor bias and premature conformity (`Should We Be Going MAD?`, ICML 2024).
