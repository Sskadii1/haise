# HAISE Implementation Roadmap

| Phase | Scope | Status | Verification Gate |
|---|---|---|---|
| **P0** | Upstream & Environment Audit (`gascity`, 10 ref repos, 6 papers, licenses, toolchain probe, GO/NO-GO decision) | **COMPLETED** | `UPSTREAM_AUDIT.md`, `UPSTREAM_MANIFEST.md`, `CAPABILITY_MATRIX.md`, `haise doctor` |
| **P1** | Minimal Working Single-Node Runtime (Go + SQLite WAL core, state machine, fencing, MAST, policy, Git worktree compute, `mock` + CLI probes, HTTP/SSE API, mobile UI, CLI) | **COMPLETED** | `go test -race ./...` + `scripts/verify_p1_e2e.sh` + RSS < 150MB/300MB |
| **P2** | Dual-Sublead Loop (Live cross-provider Sublead A [Codex] vs Sublead B [Antigravity], bounded structured critique, evidence-grounded conflict resolution) | **NEXT** | Multi-round blinded debate + conflict resolution tests with mock & live CLIs |
| **P3** | Elastic Worker Pool (Dynamic Workers 1–4 role assignment, concurrent independent DAG branches, BOAD-inspired online role credit metrics, Docker/sandbox runner) | PLANNED | Multi-worker DAG execution + integration merge gate tests |
| **P4** | Distributed Execution (Node B control plane + Node C Desktop worker over Tailscale, lease epoch fencing across nodes, artifact transfer, offline queue resilience) | PLANNED | Cross-node placement, disconnect/reconnect recovery, stale lease rejection |
| **P5** | Colab Compute Provider (Go wrapper around `googlecolab/google-colab-cli`, CU balance check, CPU smoke test, explicitly budgeted GPU job, teardown) | PLANNED | CPU smoke test on live Colab CLI + budget enforcement unit tests |
| **P6** | Supervisor (Policy engine + `llama.cpp` local LLM adapter + Shadow-Mode evaluation across 4B–9B / 20B–35B MoE / 27B models) | PLANNED | Reproducible latency, VRAM/RAM, JSON validity & false-approval benchmark |
| **P7** | Mobile Operations (Mobile notification webhooks, PWA polish, offline queue indicator, quick diff review UX) | PLANNED | Mobile viewport E2E & redacted notification verification |
| **P8** | Specialized Workflows (Automated CI triage, ARTEX/Shannon isolated lab adapter, n8n external HTTP webhook workflow for MMO/business) | PLANNED | Scope manifest enforcement & human approval gate checks |
| **P9** | Scientific Evaluation & Optimization (Controlled 7-config ablation study matching Section 19 protocol) | PLANNED | Reproducible benchmark table with observed metrics & MAST failure breakdown |
