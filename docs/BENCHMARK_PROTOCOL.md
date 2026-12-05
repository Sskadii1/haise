# HAISE Benchmark & Scientific Evaluation Protocol (P3, P4A, P6 & P9)

## 1. Principles & Honesty Rules

- **No Synthetic Claims:** Published gains from `SWE-Debate`, `BOAD`, `SWE-Gym`, and `Magentic-One` motivate design choices only; HAISE will only report improvements directly measured by running this protocol.
- **Controlled Variables:** Every comparative experiment must hold constant:
  1. Exact target repository commit SHA (`BaselineCommit`).
  2. Exact task specification and acceptance test suite (`VerifyCommand`).
  3. Provider model identifiers, temperature/parameters, and execution timeout/retry budget.
- **Phase P3 Scaling Harness (`HAISE_RUN_BENCHMARKS=1`, `TestP3ControlledBenchmarkSuite`):** Evaluates `1 vs 2 vs 4` requested workers across I/O-bound and CPU-bound `linux-ns` `go test` workloads (`1 cold + 3 warm` runs per point) in [P3_BENCHMARK_RESULTS.md](P3_BENCHMARK_RESULTS.md).
- **Phase P4A Loopback Cluster Harness (`HAISE_RUN_BENCHMARKS=1`, `TestP4ControlledBenchmarkSuite`):** Evaluates `LocalOnly_2Workers` vs `Remote_1Runner_2Slots` vs `Remote_2Runners_4Slots` over real TLS 1.3 (`1 cold + 3 warm` runs) plus a `SIGKILL` failover sample in [P4_BENCHMARK_RESULTS.md](P4_BENCHMARK_RESULTS.md), disclosing `devbox` loopback 2-vCPU contention explicitly rather than extrapolating to physical hosts.

---

## 2. Phase P9 Controlled Ablation Configurations (Section 19)

1. **C1 — Single Coding Agent:** Single worker turn without verification gating or debate.
2. **C2 — Single Agent + Deterministic Verification:** Single worker + `SWE-Gym`-style executable `VerifyCommand` + MAST `FM-3.1` guard.
3. **C3 — Independent Multiple Attempts (`Best-of-N`):** `N` independent uncommunicated samples selected by deterministic verification (`Should We Be Going MAD?` baseline).
4. **C4 — Dual-Sublead Without Debate:** Independent Sublead A & B commit-reveal merged deterministically without cross-review rounds.
5. **C5 — Dual-Sublead With Bounded Debate:** Independent commit-reveal + bounded cross-critique (`MaxDebateRounds = 2`).
6. **C6 — Adaptive Worker Allocation:** C5 + dynamic Workers 1–4 DAG concurrency & online credit tracking.
7. **C7 — Complete HAISE + Supervisor:** C6 + Shadow-Mode / active Supervisor evaluation.

### Recorded Metrics per Configuration (`debate_telemetry` + P9 Harness)
- Persisted P2 research telemetry (`debate.DebateTelemetry` via `debate_telemetry` table and `GET /api/v1/tasks/{id}/debate`): `IndependentAnalysisMs`, `DebateDurationMs`, `TotalDurationMs`, `ProviderCalls`, `ClaimsTotal/Supported/Refuted/Unresolved`, `RepeatedArguments`, `VerificationActions`, `DebateRounds`, `PlanAcceptanceOutcome`, `HumanInterventionRequired`, `PeakRSSBytes`, and `ObservableTokenUsage` (recorded strictly as `"UNKNOWN"` unless directly returned by the provider adapter — never estimated or fabricated).
- Pass rate (verified test pass without post-hoc regressions).
- Regression rate on existing test suite.
- Human intervention count & rework cycles.
- False approvals (Supervisor or agent claiming pass when hidden regression/test fails).
- Wall-clock latency (ms), peak `VmRSS` / `VmHWM` (bytes), total CPU time, and provider-reported units/tokens (never estimated or fabricated).

---

## 3. Phase P6 Local Supervisor Model Evaluation Harness

Models discovered dynamically on Node B (6GB VRAM), Node C (8GB VRAM), or authorized Colab runtime (`llama.cpp`) across size classes (`4B–9B`, `20B–35B` MoE, `27B` dense):
- Model load time (ms)
- Peak Host RAM & GPU VRAM (MiB via `/proc/<pid>/status` & `nvidia-smi`)
- Prompt eval speed (tokens/s) & generation speed (tokens/s)
- End-to-end bounded-diff review latency (ms)
- Defect detection rate, false approvals, false rejections
- Strict JSON schema & tool-calling validity rate
- Compute Units consumed per Colab task (via `colab usage`)
