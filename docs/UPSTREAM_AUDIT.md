# Upstream & Research Audit (Phase P0)

**Audit Date:** 2026-12-04  
**Auditor Environment:** `devbox` Linux 6.18.65 x86_64 (`2` CPU cores @ 2.30 GHz, `7.8 GiB` RAM, `go1.24.3` host + `go1.26.0` toolchain via `go.mod`, `rustc 1.100.0`, `python 3.12.16`, `node v22.23.5`, `docker 29.10.0`, `sqlite3 3.50.6`, `gh 2.103.3`).

---

## 1. Primary Candidate Evaluation: `gastownhall/gascity`

- **Repository:** `https://github.com/gastownhall/gascity`
- **Inspected Commit / Release:** `7d17f8fcd8608370ce60c53e417b0e1dd7450dbc` (`main`, 2026-12-04) and `v1.5.1` (2026-10-24)
- **License:** MIT (`VERIFIED_IN_CODE`)

### Source-Verified Findings (`VERIFIED_IN_CODE`)

1. **Go Module Import Boundary:**
   - Top-level `pkg/` exports only `pkg/eventexport`.
   - All core orchestration machinery (`beads`, `dispatch`, `formula`, `worker`, `runtime`, `supervisor`, `api`, `convergence`, `graphroute`) lives under Go `internal/`, which the Go compiler prohibits external modules from importing without a core fork.
2. **Go Toolchain & Transitive Dependency Weight:**
   - `go.mod` on `main` declares `go 1.27.4` (`go 1.26.10` on `v1.5.1`), exceeding the host VM's preinstalled `go1.24.3`.
   - Pulls heavy cloud/cluster dependencies (`k8s.io/api`, `k8s.io/client-go v0.35.2`, `cloud.google.com/go/storage`, `Azure/azure-sdk-for-go`, `go-sql-driver/mysql`, `go.opentelemetry.io/otel`).
3. **External Runtime Dependencies (`docs/getting-started/installation.md`):**
   - Production installation mandates `dolt >= 2.6.0` (SQL server), `bd >= 1.3.0` (Beads CLI), `tmux`, `jq`, and `flock`.
   - Operating a separate Dolt SQL server alongside `bd` and `gc` supervisor consumes substantial baseline RAM and introduces operational complexity on Node B's current **8GB RAM** Lenovo Legion 5.
4. **Architectural Mismatch with HAISE Deterministic Governance (`engdocs/architecture/nine-concepts.md`):**
   - Gas City's *Primitive Test* strictly enforces **"Judgment out of Go"** (Go acts solely as session/bead transport while prompts drive all reasoning).
   - HAISE V9 explicitly requires Go-enforced deterministic guardrails: blinded Sublead commit-reveal gates, MAST loop/premature-completion halting, monotonic lease fencing across distributed nodes, anti-account-rotation rules, and mandatory human/policy approval gates that AI agents/Supervisors cannot bypass.
5. **Reusable Upstream Elements Identified:**
   - `engdocs/architecture/api-control-plane.md`: Single canonical domain -> dual CLI + HTTP/SSE projections with `202`/event stream async pattern.
   - `internal/worker/builtin/profiles.go`: Verified CLI invocation conventions for `codex` (line 341), `copilot` (line 661), and `agy` / Antigravity (line 947).
   - `internal/runtime/ssh`: Reference layout for remote SSH runtime session bridging.

### Gas City Gate Verdict

- **Primary Runtime Dependency:** **NO-GO** (fails Go module encapsulation, 8GB Node B resource envelope, Dolt+Beads external daemon overhead, and deterministic Go policy enforcement gates).
- **Selective Reuse Strategy:** **GO** — reuse Gas City's dual-projection architecture, Rig/project model, and CLI provider conventions cleanly in a standalone Go + SQLite WAL binary, keeping an optional external `gc` adapter path open if needed later.

---

## 2. Reference Repositories Audit

| Repository | Inspected SHA / Date | License | Key Finding & HAISE Disposition |
|---|---|---|---|
| `gastownhall/gastown` | `94cc82289d2ead275a62e1db4ef1d4ada4a1f98e` (2026-11-12) | MIT | Predecessor multi-agent workspace manager; superseded by Gas City. Reference only. |
| `openai/symphony` | `be10a1b79df723d6d7612b5651c8522704dafb2e` (2026-09-15) | Apache-2.0 | Elixir implementation + normative `SPEC.md`. Adopt per-task isolated workspace, single authoritative orchestrator state, and repo-owned `WORKFLOW.md` contract patterns. |
| `AgentsMesh/AgentsMesh` | **HTTP 404 Not Found** (verified 2026-12-04) | N/A | `AgentsMesh/AgentsMeshRunner` is deprecated pointing to the 404 target. Community repos `sampleXbro/agentsmesh` (MIT) and `neverfi/AgentsMesh` (Other) exist separately. Do not depend on dead upstream URL. |
| `agent-of-empires/agent-of-empires` | `4d4be84d8dd5d83778e5ef0bbf891a991654d7c5` (2026-12-04) | MIT | Rust TUI + Web multi-CLI session manager supporting Codex/Gemini/Copilot. Useful design reference for mobile session views. |
| `YerbaPage/SWE-Debate` | `8a7d46263e7bea4cd6563c19166b7592ac386b13` (2025-11-11) | Apache-2.0 | Python ICSE 2026 reference implementation. Reuse blinded multi-trace hypothesis + 3-round bounded debate pattern in P2. |
| `iamxjy/BOAD-SWE-Agent` | `a32a4f8e0d2130dddb9c7fe7fb068e3d8d50e6fc` (2025-12-30) | MIT (in `LICENSE`; API shows `NOASSERTION`) | Python ICLR 2026 reference implementation. Offline search too heavy for personal nodes; adapt lightweight online credit scoring in P3/P9. |
| `googlecolab/google-colab-cli` | `a28eb1b4ffef286daaf5c8b1c6e04af4f20ed02a` (2026-12-03) | Apache-2.0 | Official Python CLI (`colab new/sessions/status/run/exec/upload/download/stop/usage`). Linux & macOS only (Windows unsupported). Primary P5 integration target via Go wrapper. |
| `googlecolab/colab-mcp` | `b9ab3899e0f1fa493390b1fd6d54aa2e464ecdf1` (2026-04-01) | Apache-2.0 | Official MCP server for interactive notebook work; secondary to `google-colab-cli` for batch/headless jobs. |
| `ggml-org/llama.cpp` | `0570c970176489f4e89d9168822e1b0516a349d0` (2026-12-04) | MIT | Local CPU/CUDA GGUF inference server/CLI for P6 Supervisor evaluation. |
| `n8n-io/n8n` | `ec13c2139c73856c8b60bfe68559e4605e107a3e` (2026-12-04) | **Sustainable Use License 1.0 + Proprietary `.ee.`** | **License Warning:** NOT OSI open-source; `.ee.` paths require Enterprise License. Never vendor/modify n8n code; invoke strictly over external HTTP webhooks/REST APIs in P8. |

---

## 3. Research Foundation Verification & Limitations

1. **SWE-Debate (ICSE 2026, `arXiv:2507.23348`):**
   - *Verified Metadata:* Submitted 2025-07-31 (Han Li et al.). Combines dependency-graph fault propagation traces, 3-round competitive debate, and MCTS patch generation.
   - *Study Limitations:* Evaluated on SWE-bench Verified (500) and SWE-bench Lite (300); Section 4.5 notes testbed setup obstacles excluded one baseline. Does not establish gains without strong underlying code models.
   - *HAISE Application:* Blinded independent Sublead commit-reveal + bounded debate (`MaxDebateRounds`).

2. **BOAD (ICLR 2026, `arXiv:2512.23631`):**
   - *Verified Metadata:* Submitted 2025-12-29 (Iris Xu et al.). Bandit optimization over sub-agents with hindsight credit assignment (`u_omega`).
   - *Study Limitations:* Offline optimization required ~12 hours on **56 CPU cores, 440GB RAM, and an H100 GPU** running `Seed-OSS-36B-Instruct`.
   - *HAISE Application:* Do NOT run offline bandit discovery on 8GB/16GB nodes; use lightweight online role/provider outcome tracking in SQLite.

3. **SWE-Gym (ICML 2025, `PMLR 267:47717-47737`):**
   - *Verified Metadata:* Pan et al. 2,438 executable Python task environments with unit tests; achieved up to 19% resolve-rate improvements using trajectory-trained verifiers.
   - *HAISE Application:* Require deterministic executable verification (`VerifyCommand` + SHA-256 diff/output hashes) before any task can pass `VERIFYING`.

4. **MAST (NeurIPS 2025, `arXiv:2503.13657`):**
   - *Verified Metadata:* Cemri, Pan, Yang et al. (v1 2025-03-17, v3 2025-10-26). Taxonomy of 14 failure modes across 3 stages across 1,642 traces from 7 frameworks (observed failure rates 41%–86.7%).
   - *HAISE Application:* Enforces deterministic runtime guards for `FM-1.1` (spec validation), `FM-1.3` (step repetition / loop halting), `FM-3.1` (premature completion), and `FM-3.2` (verification failure).

5. **Should We Be Going MAD? (ICML 2024, `PMLR 235:45883-45905`):**
   - *Verified Metadata:* Smit, Grinsztajn, Duckworth, Barrett, Pretorius. Demonstrates default Multi-Agent Debate does NOT reliably outperform single-agent self-consistency/ensembling and is highly sensitive to agreement prompting.
   - *HAISE Application:* Supports trivial fast-path skipping debate (`ComplexityTrivial`), anti-conformity blinding, and mandatory single-agent ablation baselines in P9.

6. **Magentic-One (`arXiv:2411.04468`):**
   - *Verified Metadata:* Fourney, Bansal et al. (2024-11-07). Uses Orchestrator Task Ledger + Progress Ledger with stall detection and replanning.
   - *Study Limitations:* Documentation highlights web/terminal prompt-injection risks requiring container isolation and human oversight.
   - *HAISE Application:* Persists `TaskLedger` and `ProgressLedger` in SQLite for restart recovery and rework feedback tracking.

---

## 4. P0 Adoption Decision: **GO (Lightweight Custom Go Core + Selective Upstream/Spec Reuse)**

1. **Decision:** Proceed to **P1** using a clean Go control plane (`github.com/Sskadii1/haise`) backed by embedded `modernc.org/sqlite` (WAL mode), reusing Gas City's dual-projection API and provider CLI patterns, OpenAI Symphony's isolated workspace/spec lifecycle, and `googlecolab/google-colab-cli` / `llama.cpp` as external adapters in later phases.
2. **Honesty Constraint:** HAISE has **not** yet benchmarked task resolve-rate improvements over single-agent baselines; published results from `SWE-Debate`/`BOAD`/`SWE-Gym` are treated strictly as design motivation until P9 controlled ablations run on HAISE itself.
