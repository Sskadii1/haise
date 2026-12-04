# HAISE Resource & Quota Policy

## 1. Control-Plane Memory & Concurrency Budgets

- **Idle Control-Plane RSS Design Target:** `< 150 MB` (`haise serve` on Node B 8GB Legion).
- **Active Control-Plane RSS Design Target:** `< 300 MB` (while executing bounded worker pool & serving SSE dashboard).
- **Default Worker Concurrency (`--workers`):** `2` on 8GB control-plane/devbox nodes; configurable higher on 16GB+ Node C Desktop.
- **SQLite Connections:** Single writer (`SetMaxOpenConns(1)`) in WAL mode to bound memory and eliminate write-lock contention.
- **Output Excerpt Caps:** Command stdout/stderr buffers capped at `32 KiB` per execution record to avoid unbounded DB bloat.

---

## 2. Loop, Retry & Timeout Limits

- **Default Task Budget:** `300` seconds (`budget_seconds`), enforced via `context.WithTimeout` + `Setpgid` process-group `SIGTERM`/`SIGKILL`.
- **Default Retries (`max_retries`):** `2` transient/execution retries.
- **Default Rework Cycles (`max_rework_cycles`):** `2` review/operator rework rounds.
- **Default Debate Rounds (`max_debate_rounds`):** `2` bounded Sublead rounds (`Should We Be Going MAD?` guidance).
- **MAST `FM-1.3` Unproductive Loop Halting:** Halts immediately into `ESCALATED` when identical failure signature (`command + exit + stderr + diff_hash`) repeats `>= 2` times or total loops exceed `max_retries + max_rework_cycles + 1`.

---

## 3. Intelligence Provider Quotas & Account Governance

- **Logical vs Physical Separation:** Logical agent identities (`sublead_a`, `sublead_b`, `worker_1..4`, `supervisor`) bind explicitly to distinct configured accounts and concurrency limits.
- **Zero Quota Circumvention:** `policy.ValidateProviderAccounts` strictly rejects `auto_account_rotation` and `backup_accounts` failover configurations.
- **Persistent Quota Tracking:** SQLite `provider_quotas` reserves usage per `(provider_id, account_id, window_key)` before dispatch.

---

## 4. Google Colab Compute Unit Policy (P5)

- **Default Runtime:** CPU for software verification/builds.
- **GPU Gate:** T4/L4/A100/G4 allocation requires explicit task-level budget authorization and auto-tears down immediately upon completion (`colab stop` / `colab run`).
- **Prohibited Workloads:** Persistent services, anti-timeout keep-alives, private corporate code without explicit authorization, and all offensive security tools.
