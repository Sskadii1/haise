# HAISE V9 — Phase P3 Controlled Concurrency Benchmark Results

## 1. Testbed & Methodology (`internal/controlplane/p3_benchmark_test.go`)

- **Command Executed (`2026-12-05`):**
  ```bash
  HAISE_RUN_BENCHMARKS=1 go test -v -timeout 600s -count=1 ./internal/controlplane -run TestP3ControlledBenchmarkSuite
  ```
- **Host Environment (`devbox`, Live Unmocked `LinuxSystemResourcesProvider`):**
  - **OS / Kernel:** `Linux devbox 6.18.65 #1-NixOS SMP PREEMPT_DYNAMIC x86_64`
  - **CPUs:** `2` vCPUs (`Intel(R) Xeon(R) CPU @ 2.30GHz`)
  - **Memory:** `7,958 MB` total RAM (`~7,283 MB` available), cgroup v2 (`/cmdlauncher.slice`) `memory.max = 7,446 MiB`, `cpu.max = max`, `pids.max = max`
  - **Toolchain & Sandbox:** `go version go1.26.0 linux/amd64`; `linux-ns` (`unshare` + `pivot_root` + `uid=65534` + `no-new-privs` + `prlimit`)
- **Workloads & Measurement Protocol:**
  - `1` cold warmup run + `3` measured warm runs per configuration (`4` independent children `B1..B4` in a complex task reaching `AWAITING_APPROVAL` / `COMPLETED`; isolated `t.Run` engine + SQLite teardown between every sample).
  - **Workload A (`WorkloadA_IO_Bound_4Children`):** `workload_class = "io"`, `memory_mb = 256`, `DelayMs = 300`, `MockIntelligenceProvider` worker turns + serialized integration + final sandboxed `go test ./...` verification.
  - **Workload B (`WorkloadB_CPU_Bound_LinuxNS_GoTest`):** `workload_class = "cpu"`, `memory_mb = 256`, `DelayMs = 0`, per-child + final parent `go test ./...` executed live inside ephemeral `linux-ns` sandboxes.
  - **Transparency Disclosure:** Worker turns inside both workloads use `MockIntelligenceProvider` (live external CLIs `codex`/`agy`/`copilot` are `CONFIG_BLOCKER` on `devbox`), while candidate Git operations, `linux-ns` `go test ./...` verification, `ResourceGovernor`, and SQLite persistence run for real on `devbox`.

---

## 2. Measured Results (Median + Min–Max Across 3 Warm Runs)

### Workload A — I/O-Bound 4-Child Concurrent Execution (`workload_class="io"`, `DelayMs=300`)

| Requested Workers | Effective Cap (`cpu` default / `io` runtime) | Peak Concurrent Workers | Wall Time med (min–max) ms | Queue Wait med (min–max) ms | Child Exec Total med (min–max) ms | Serial Integration med (min–max) ms | Sandbox Verify Total med (min–max) ms | Peak Control Plane RSS (MiB) | Sampled Peak Tree RSS (MiB) |
|---:|:---:|:---:|:---:|:---:|:---:|:---:|:---:|:---:|:---:|
| **1** | `1` / `1` | **1** | `8222 (7566–8299)` | `8758 (7878–8883)` | `1215 (1212–1216)` | `405 (401–417)` | `4986 (4918–5049)` | `18.70` | `69.56` |
| **2** | `2` / `2` | **2** | `7736 (7217–7834)` | `5580 (2224–6615)` | `1214 (1213–1217)` | `412 (406–436)` | `5047 (4869–5193)` | `19.25` | `105.74` |
| **4** | `2` / `4` | **4** | `7342 (7215–7371)` | `445 (425–517)` | `1218 (1212–1233)` | `476 (410–500)` | `4954 (4897–5003)` | `19.49` | `19.93` |

### Workload B — CPU-Bound 4-Child `linux-ns` `go test ./...` (`workload_class="cpu"`)

| Requested Workers | Effective CPU Cap | Peak Concurrent Workers | Wall Time med (min–max) ms | Queue Wait med (min–max) ms | Child Exec Total med (min–max) ms | Serial Integration med (min–max) ms | Sandbox Verify Total med (min–max) ms | Peak Control Plane RSS (MiB) | Sampled Peak Tree RSS (MiB) |
|---:|:---:|:---:|:---:|:---:|:---:|:---:|:---:|:---:|:---:|
| **1** | `1` | **1** | `7326 (6904–7495)` | `7701 (6431–8442)` | `15 (11–16)` | `469 (445–469)` | `4892 (4884–5086)` | `19.45` | `69.64` |
| **2** | `2` | **2** | `7040 (6951–7167)` | `4935 (4788–5845)` | `18 (13–24)` | `424 (394–470)` | `4894 (4820–4905)` | `19.70` | `101.36` |
| **4** | `2` | **2** | `6951 (6852–7196)` | `5710 (1674–5989)` | `14 (11–18)` | `440 (414–491)` | `4932 (4758–4947)` | `19.43` | `114.60` |

---

## 3. Analysis & Engineering Takeaways

1. **I/O Scaling (`1 -> 2 -> 4` Workers):** On `2`-vCPU `devbox`, `ResourceGovernor` grants up to `EffectiveIOCap = 4` (`effectiveCPUs * 2`) for `io`-classified children. Queue wait across the 4 children fell by **94.9%** (`8,758 ms -> 445 ms`), driving end-to-end wall time down from `8,222 ms` to `7,342 ms` (`~880 ms` saved directly matching `~900 ms` overlapped child waits) with `peak_workers = 4`. *(Note: `tel.EffectiveConcurrency` logs `PoolSnapshot.EffectiveMaxAdmitted`, which reflects CPU capacity `2`, while per-request admission decisions record workload-specific caps.)*
2. **CPU Oversubscription Prevention (`devbox = 2 vCPUs`):** When requesting `4` workers on CPU-bound `Workload B`, `ResourceGovernor` capped admission honestly at **`eff_cap = 2`** and **`peak_workers = 2`** — preventing thrashing on the 2-core container rather than blindly running 4 parallel Go test builds. Notice why total wall time across `1 -> 2` (`7,326 ms -> 7,040 ms -> 6,951 ms`) shows bounded speedup: serialized parent debate (`~1.2s`) plus serialized `linux-ns` per-child + final parent `go test` verification (`~4.9s` sequential total inside `Integrator`) dominates total wall clock on a 2-vCPU VM.
3. **Control-Plane Memory Discipline:** Across all 24 benchmark executions (`1..4` workers), HAISE control-plane process RSS stayed within **`18.70–19.70 MiB`** (far below the `300 MB` active target).
4. **Sampling Disclosure on `Sampled Peak Tree RSS`:** In `Workload A (w=4)`, `sampled_tree_mib = 19.93 MiB` was lower than `w=1` (`69.56 MiB`) and `w=2` (`105.74 MiB`) because short-lived `go test` subprocesses inside `linux-ns` can exit between periodic `/proc` tree walks (disclosed verbatim in `PoolSnapshot.SampleNote` and `haise doctor --json`). Across CPU-heavy `Workload B`, sampled tree RSS scaled naturally with 1 vs 2 parallel `go test` trees (`69.64 MiB -> 101.36–114.60 MiB`), well inside the `7,446 MiB` cgroup limit.
