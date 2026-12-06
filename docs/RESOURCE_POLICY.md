# HAISE Resource & Quota Policy

## 1. Control-Plane Memory, Cgroup & Concurrency Budgets

- **Idle Control-Plane RSS Design Target:** `< 150 MB` (`haise serve` on Node B 8GB Legion; `19,508 KiB` HTTPS `--local-workers 0` CP + `10,700–10,712 KiB` per runner in `verify_p4a_e2e.sh`; `18,340 KiB` in P3 E2E).
- **Active Control-Plane RSS Design Target:** `< 300 MB` (`23,608 KiB` HTTPS CP / `17,332–17,424 KiB` per active runner in P4A E2E; `24,776 KiB` peak CP in P4 benchmarks; `22,552 KiB` CP / `43,300 KiB` PeakTreeRSS in P3 E2E).
- **Worker Concurrency (`--workers [1..4]` & Cluster Global Cap):** Bounded global cap `4` across all local + remote slots combined (`ClusterScheduler` enforces `localActive + remoteActive <= globalMaxWorkers <= 4`).
  - **Operator Policy Ceilings (`NodeOperatorPolicy`):** Server-side `MaxWorkers`, `MaxMemoryMB`, `AllowedProviders`, `AllowedWorkloadClasses`, and `RequireAggregateLimits` strictly override untrusted node self-reports.
  - **CPU-bound (`cpu`):** `min(RequestedConcurrency, effectiveCPUs)` -> **`2` on `devbox`** (`2` vCPUs).
  - **I/O-bound (`io`):** `min(RequestedConcurrency, effectiveCPUs * 2, 4)` -> **`4` on `devbox`** (`2` vCPUs) when RAM headroom holds.
- **System Headroom & Delegated Cgroup v2 Guards:** Reserves `max(2048 MiB, 20% of totalMB)` on `> 4096 MiB` hosts (`min(1024 MiB, 25%)` on smaller hosts); `CgroupV2DelegatedEnforcer` enforces aggregate tree caps when delegated and **fails closed** (`ErrAggregateLimitsRequired` / `AGGREGATE_LIMITS_REQUIRED`) when `--require-aggregate-limits` or child policy demands delegation on undelegated hosts (`devbox` reports `AggregateLimitsEnforced = false`).
- **SQLite Connections:** Single writer (`SetMaxOpenConns(1)`) in WAL mode to bound memory and eliminate write-lock contention.
- **Output & Transfer Caps:** Command stdout/stderr buffers capped at `32 KiB`; P4 control JSON capped at `1 MiB` (`MaxControlBodyBytes`), source bundles `64 MiB`, and uploaded patch/archives bounded & verified via SHA-256.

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
