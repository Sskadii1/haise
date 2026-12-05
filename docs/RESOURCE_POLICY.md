# HAISE Resource & Quota Policy

## 1. Control-Plane Memory, Cgroup & Concurrency Budgets

- **Idle Control-Plane RSS Design Target:** `< 150 MB` (`haise serve` on Node B 8GB Legion; `16,464 KiB` measured on `devbox` with `--workers 4`).
- **Active Control-Plane RSS Design Target:** `< 300 MB` (`21,140 KiB` CP / `50,944 KiB` PeakTreeRSS in P3 E2E; `18.70–19.70 MiB` CP across controlled P3 benchmarks).
- **Worker Concurrency (`--workers [1..4]`):** Bounded global cap `4` (never exceeding `RequestedConcurrency` or `ResourceGovernor.EffectiveMaxConcurrency`).
  - **CPU-bound (`cpu`):** `min(RequestedConcurrency, effectiveCPUs)` -> **`2` on `devbox`** (`2` vCPUs).
  - **I/O-bound (`io`):** `min(RequestedConcurrency, effectiveCPUs * 2, 4)` -> **`4` on `devbox`** (`2` vCPUs) when RAM headroom holds.
- **System Headroom & Cgroup v2 Guards:** Reserves `max(2048 MiB, 20% of totalMB)` on `> 4096 MiB` hosts (`min(1024 MiB, 25%)` on smaller hosts); reads cgroup v2 `memory.max/current`, `cpu.max`, and `pids.max/current`, defers below memory/PID headroom, and fails safe (`0` capacity) when host hardware specs are unknown.
- **SQLite Connections:** Single writer (`SetMaxOpenConns(1)`) in WAL mode to bound memory and eliminate write-lock contention.
- **Output Excerpt Caps:** Command stdout/stderr buffers capped at `32 KiB` per execution record to avoid unbounded DB bloat.

---

## 2. Loop, Retry & Timeout Limits

- **Default Task Budget:** `300` seconds (`budget_seconds`), enforced via `context.WithTimeout` + `Setpgid` process-group `SIGTERM`/`SIGKILL`.
- **Default Retries (`max_retries`):** `2` transient/execution retries.
- **Default Rework Cycles (`max_rework_cycles`):** `2` review/operator rework rounds (per-child `max_rework_cycles` escalates with `FM-3.5_UNPRODUCTIVE_REWORK` once exhausted).
- **Default Debate Rounds (`max_debate_rounds`):** `2` bounded Sublead rounds (`Should We Be Going MAD?` guidance).
- **MAST Loop & Deadlock Halting:** `FM-1.3_STEP_REPETITION` halts repeated identical failure signatures; `FM-1.4_DEPENDENCY_DEADLOCK` halts stalled dependent child graphs; `FM-3.6_TEST_TAMPERING` halts test skip/deletion diffs.
- **Starvation Preemption:** Ready child tasks aged past `starvationThreshold` (default `5s`, configurable via `p3_starvation_age_ms`) trigger `ADMISSION_DEFERRED_FAIRNESS` on newer siblings until admitted.

---

## 3. Intelligence Provider Quotas & Account Governance

- **Logical vs Physical Separation:** Logical agent identities (`sublead_a`, `sublead_b`, `worker_1..4`, `supervisor`) bind explicitly to distinct configured accounts and concurrency limits.
- **Zero Quota Circumvention:** `policy.ValidateProviderAccounts` strictly rejects `auto_account_rotation` and `backup_accounts` failover configurations.
- **Unknown-Quota Cap (`ADMISSION_DEFERRED_UNKNOWN_QUOTA_CAP`):** Unknown-quota external providers (`cli-codex`, `cli-antigravity`, `cli-copilot`) are conservatively restricted to `1` concurrent execution even when `--workers > 1`.
- **Persistent Quota Tracking:** SQLite `provider_quotas` reserves usage per `(provider_id, account_id, window_key)` before dispatch (with atomic governor rollback if quota exhausted).

---

## 4. Google Colab Compute Unit Policy (P5)

- **Default Runtime:** CPU for software verification/builds.
- **GPU Gate:** T4/L4/A100/G4 allocation requires explicit task-level budget authorization and auto-tears down immediately upon completion (`colab stop` / `colab run`).
- **Prohibited Workloads:** Persistent services, anti-timeout keep-alives, private corporate code without explicit authorization, and all offensive security tools.
