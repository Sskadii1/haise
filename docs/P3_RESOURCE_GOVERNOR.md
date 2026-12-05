# HAISE V9 — Phase P3 Resource Governor Specification

## 1. Design Goal

Replace static fixed concurrency with an atomic, fail-safe admission controller (`controlplane.ResourceGovernor`, `internal/controlplane/governor.go`) that guarantees HAISE never oversubscribes host RAM, CPU, cgroup v2 container limits, or provider quotas when running concurrent workers.

---

## 2. Live Linux Host & Cgroup v2 Introspection

`LinuxSystemResourcesProvider.Sample()` reads authoritative Linux telemetry before admission decisions:
- **`/proc/meminfo`:** `MemTotal` and `MemAvailable`.
- **`runtime.NumCPU()` / `/proc/cpuinfo`:** Host CPU core count.
- **Process Tree RSS Sampler (`SampleProcessTreeRSSBytes`):** Walks `/proc/<pid>/stat` parent-child links + `VmRSS` to capture total live memory across the control plane and active subprocesses (with explicit disclosure: periodic walk may miss short-lived exited processes between samples).
- **Cgroup v2 (`ReadCurrentCgroupLimits` via `/proc/self/cgroup`):**
  - Reads `memory.max`, `memory.current`, `memory.peak`.
  - Reads `cpu.max` (`quota period` -> effective CPU cores `max(1, int(quota/period))` or integer fallback; `max` when unlimited).
  - Reads `pids.max` and `pids.current` (computes remaining PID headroom).
- **Verified `devbox` Live Cgroup v2 Readings (`haise doctor`):**
  - Host: `2` CPUs (`Intel(R) Xeon(R) CPU @ 2.30GHz`), `7958 MB` total RAM (`7269–7284 MB` available).
  - Cgroup (`/cmdlauncher.slice`): `memory.max = 7446 MiB` (`7808696320 B`, `cur = 832 MiB`, `peak = 2468 MiB`), `cpu.max = max`, `pids.max = max`.

---

## 3. Atomic Admission Control & Effective Capacity Formulas

Every ready child task must obtain an atomic `domain.ResourceReservation` via `ResourceGovernor.TryAdmit`:

1. **Unknown Hardware Fail-Safe (`ADMISSION_DENIED_UNKNOWN_HARDWARE`):**
   - If `HostSpecUnknown`, `TotalRAMBytes == 0`, or `CPUCores <= 0`, `EffectiveMaxConcurrency = 0` and admission denies safely.
2. **Effective System Budget (`effectiveSystemBudget`):**
   - `totalMB`: `min(hostRAM_MB, cgroupMemoryMax_MB)` if finite cgroup memory limit present.
   - `availMB`: `min(hostAvailRAM_MB, cgroupMemoryMax_MB - cgroupCurrent_MB)` bounded below by `0`.
   - `effectiveCPUs`: `min(hostCPUs, int(cgroupQuota/cgroupPeriod))` bounded below by `1`.
   - Default child requests when unspecified: CPU workload `1024 MiB` (overrideable via `p3_default_resources`), I/O workload `512 MiB`. Historical peak memory for a retrying `PlanTaskID` feeds forward into `effectiveChildMemRequestMB`.
3. **Reserved System Headroom (`reservedSystemHeadroomMB`):**
   - Reserves `max(2048 MiB, 20% of totalMB)` on nodes `> 4096 MiB` (or `min(1024 MiB, 25% of totalMB)` on smaller hosts) so OS and control plane keep stability margin.
   - Admits only when `availMB - reservedSumMB - headroomMB >= reqMem` (`ADMISSION_DEFERRED_MEMORY` otherwise).
4. **Workload-Aware Concurrency Cap (`EffectiveMaxConcurrency`):**
   - Hard global upper clamp `4`, bounded by `RequestedConcurrency`.
   - **CPU-bound (`cpu`):** capped at `min(RequestedConcurrency, effectiveCPUs)` -> **`2` on 2-vCPU `devbox`** even when `--workers 4` is requested.
   - **I/O-bound (`io`):** capped at `min(RequestedConcurrency, effectiveCPUs * 2, 4)` -> **`4` on 2-vCPU `devbox`** when RAM headroom allows.
5. **Cgroup PID Guard (`ADMISSION_DEFERRED_CGROUP_PIDS`):**
   - Defers if finite `pids.max` leaves `< 24` PIDs beyond `activeCount * 8`.
6. **Provider, Unknown Quota & Account Fairness Caps:**
   - Unknown-quota external providers (`cli-codex`, `cli-antigravity`, `cli-copilot`) conservatively cap at `1` concurrent turn (`ADMISSION_DEFERRED_UNKNOWN_QUOTA_CAP`).
   - Explicit `ProviderConcurrencyCaps` and `AccountConcurrencyCap` enforced; `ProviderQuota` SQLite reservation refunds atomically if exhausted.
7. **Starvation & Priority Fairness (`ADMISSION_DEFERRED_FAIRNESS`):**
   - `executeP3Workflow` tracks aged ready tasks exceeding `starvationThreshold` (default `5s`); aged tasks preempt lower-wait siblings cleanly without deadlock (`TestP3_11`).

---

## 4. Transparent Per-Process vs Aggregate Limit Boundary

On `linux-ns` (unprivileged user namespaces without root cgroup v2 delegation), per-process resource caps are applied via `prlimit` (`RLIMIT_DATA`, `RLIMIT_CPU`, `RLIMIT_FSIZE`, `RLIMIT_NOFILE`), while **aggregate child-tree memory and PID enforcement across forked grandchild trees** requires root cgroup v2 delegation or Docker (`DockerSandboxBackend`). Both `haise doctor` (`aggregate_limits_enforced=false`) and `LimitScopeNote` expose this honestly.
