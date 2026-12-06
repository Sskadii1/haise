# HAISE P4A Controlled Loopback Benchmark Results (`devbox`)

> **Important Scope Disclosure:** All benchmarks below were executed via **`HAISE_RUN_BENCHMARKS=1 go test -v -timeout 360s -count=1 ./internal/runner -run TestP4ControlledBenchmarkSuite`** (`241.352s` total) on a **single 2-vCPU (`Intel Xeon @ 2.30GHz`), 7,958 MB RAM Linux VM (`devbox`)** over **loopback TLS 1.3 (`127.0.0.1`)** using `mock` intelligence turns (`Workload A` `delay_ms=300` I/O-bound, and `Workload B` live `linux-ns` `go test ./...` CPU-bound). They intentionally demonstrate protocol, bundle/patch serialization, and host-contention behavior on loopback — **they are NOT multi-machine LAN/Tailscale benchmarks** (`P4B_PHYSICAL_VALIDATION_PENDING`).

---

## 1. Throughput & Memory Comparison (`1` Cold Warmup + `3` Warm Measured Runs)

### Workload A — 4 Parallel Children (`delay_ms = 300`, no `go test`)

| Configuration | Warm Wall Median (ms) | Min–Max Wall (ms) | Idle CP RSS (KiB) | Active CP RSS (KiB) | Idle Runners RSS (KiB) | Active Runners RSS (KiB) | Source Bytes | Artifact Bytes | Last Sched / Assign / Xfer (ms) |
|---|---:|---:|---:|---:|---:|---:|---:|---:|---|
| **`LocalOnly_2Workers`** (`--local-workers 2`) | **2,909** | 2,747–3,031 | 18,416 | 23,712 | 0 | 0 | 0 | 0 | 0.00 / 0.00 / 0.00 |
| **`Remote_1Runner_2Slots`** (`--local-workers 0`, 1x2) | **5,322** | 5,032–5,350 | 18,160 | 23,720 | 9,364 | 17,924 | 6,144 | 6,560 | 78.10 / 16.82 / 9.23 |
| **`Remote_2Runners_4Slots`** (`--local-workers 0`, 2x2) | **5,527** | 5,241–6,482 | 18,464 | 23,940 | 12,456 | 34,924 | 6,144 | 6,560 | 144.96 / 50.30 / 9.63 |

### Workload B — 4 Parallel Children (`go test ./...` inside `linux-ns`)

| Configuration | Warm Wall Median (ms) | Min–Max Wall (ms) | Idle CP RSS (KiB) | Active CP RSS (KiB) | Idle Runners RSS (KiB) | Active Runners RSS (KiB) | Source Bytes | Artifact Bytes | Last Sched / Assign / Xfer (ms) |
|---|---:|---:|---:|---:|---:|---:|---:|---:|---|
| **`LocalOnly_2Workers`** (`--local-workers 2`) | **7,318** | 7,291–7,338 | 18,416 | 23,932 | 0 | 0 | 0 | 0 | 0.00 / 0.00 / 0.00 |
| **`Remote_1Runner_2Slots`** (`--local-workers 0`, 1x2) | **13,097** | 12,872–13,279 | 18,160 | 24,724 | 9,364 | 17,984 | 6,160 | 6,560 | 99.53 / 13.22 / 10.70 |
| **`Remote_2Runners_4Slots`** (`--local-workers 0`, 2x2) | **21,636** | 20,736–21,783 | 18,464 | 24,776 | 12,456 | 35,436 | 6,144 | 6,560 | 464.20 / 67.39 / 11.21 |

---

## 2. Failover Latency Measurement (`Failover_SIGKILL_RecoveryLatency`)

- **Scenario:** Control plane (`--heartbeat-timeout 5s --lease-ttl 6s`), 2 enrolled 1-slot remote runners (`delay_ms=1500`). Attempt 1 killed via `SIGKILL` immediately upon lease assignment; surviving runner recovers and finishes `go test ./...`.
- **Observed Wall Time (`SIGKILL` -> `COMPLETED`):** **`11,021 ms`** (`11.02 s`)
- **Store Liveness Sweep Latency (`recovery_duration_ms_last`):** **`10.29 ms`**
- **Lease Accounting:** `assignments_expired = 1`, `assignments_reassigned = 1`

---

## 3. Analysis & Engineering Takeaways
1. **Remote Overhead Profile:** Adding TLS 1.3 handshake/transfer, git bundle export/unpack, remote patch validation, and remote poll cadence adds ~2.4 s fixed overhead over local execution on small 4-child mock workflows (`Workload A` `2,909 -> 5,322 ms`).
2. **2-vCPU Single-Host Contention:** In `Workload B`, running 4 concurrent `go test` compiler invocations across 2 runners sharing `devbox`'s **2 physical vCPUs** causes severe CPU contention (`13,097 ms -> 21,636 ms`). This confirms why true CPU-bound distributed scaling requires physically separate hardware nodes (Node B + Node C in P4B) rather than co-located loopback daemons.
3. **Lightweight Memory Profile:** Even with HTTPS TLS 1.3 serving, SQLite WAL journaling, and 2 active runner processes, CP RSS peaked at **`24,776 KiB`** (~24.2 MiB) and each runner process consumed only **`~9.4–17.9 MiB`**.
