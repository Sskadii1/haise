# Upstream Manifest (Pinned Revisions & Licenses)

All upstream references inspected on **2026-12-04** via GitHub API / `gh`.

| Upstream Repository | Inspected Commit SHA | Commit Date (UTC) | License (SPDX / Verified) | Reuse Tier (1–7) | HAISE Integration Role |
|---|---|---|---|---|---|
| `gastownhall/gascity` | `7d17f8fcd8608370ce60c53e417b0e1dd7450dbc` (`v1.5.1` tag also checked) | `2026-12-04T16:35:04Z` | `MIT` | Tier 4 / 5 (Provider specs & architectural reference; **NOT** core runtime) | Reused CLI profile args (`codex`, `agy`, `copilot`) and single-domain -> CLI + HTTP/SSE API projection model. |
| `gastownhall/gastown` | `94cc82289d2ead275a62e1db4ef1d4ada4a1f98e` | `2026-11-12T21:49:05Z` | `MIT` | Reference only | Superseded predecessor of Gas City; inspected for historical context. |
| `openai/symphony` | `be10a1b79df723d6d7612b5651c8522704dafb2e` | `2026-09-15T22:12:07Z` | `Apache-2.0` | Architectural Spec Reuse | Adopted `SPEC.md` per-task isolated workspace, single authoritative state, and repo-level policy concepts. |
| `AgentsMesh/AgentsMesh` | *HTTP 404 Not Found* | N/A | Unknown / Dead URL | Excluded | Upstream repo unavailable (`AgentsMesh/AgentsMeshRunner` deprecated). |
| `agent-of-empires/agent-of-empires` | `4d4be84d8dd5d83778e5ef0bbf891a991654d7c5` | `2026-12-04T16:52:47Z` | `MIT` | Reference only | Inspected mobile-accessible TUI/Web multi-CLI UX pattern. |
| `YerbaPage/SWE-Debate` | `8a7d46263e7bea4cd6563c19166b7592ac386b13` | `2025-11-11T08:17:13Z` | `Apache-2.0` | Reference / P2 Algorithm | Guides blinded trace/hypothesis competitive debate for complex tasks. |
| `iamxjy/BOAD-SWE-Agent` | `a32a4f8e0d2130dddb9c7fe7fb068e3d8d50e6fc` | `2025-12-30T15:19:44Z` | `MIT` (verified in `LICENSE`) | Reference / P3–P9 Algorithm | Guides online sub-agent credit scoring (excluding heavy offline bandit search). |
| `googlecolab/google-colab-cli` | `a28eb1b4ffef286daaf5c8b1c6e04af4f20ed02a` | `2026-12-03T22:32:53Z` | `Apache-2.0` | Tier 5 (External Adapter in P5) | Official Python CLI to be wrapped by Go `ColabComputeProvider`. Linux/macOS only. |
| `googlecolab/colab-mcp` | `b9ab3899e0f1fa493390b1fd6d54aa2e464ecdf1` | `2026-04-01T20:41:35Z` | `Apache-2.0` | Secondary Reference | Optional interactive MCP notebook workflow; deferred behind `google-colab-cli`. |
| `ggml-org/llama.cpp` | `0570c970176489f4e89d9168822e1b0516a349d0` | `2026-12-04T16:54:45Z` | `MIT` | Tier 5 (External Binary in P6) | Local GGUF inference server/CLI for Shadow-Mode Supervisor benchmarking. |
| `n8n-io/n8n` | `ec13c2139c73856c8b60bfe68559e4605e107a3e` | `2026-12-04T16:57:48Z` | `Sustainable Use License 1.0` + `.ee.` Proprietary | Tier 5 (Strict External API Boundary in P8) | Never vendor or modify source; invoke exclusively via HTTP webhooks/REST APIs. |

## Embedded Go Module Dependencies (`go.mod`)

| Module | Version | License | Purpose |
|---|---|---|---|
| `modernc.org/sqlite` | `v1.64.0` | BSD-3-Clause | Pure-Go embedded SQLite engine (WAL persistence, zero CGO). |
| `github.com/google/uuid` | `v1.6.0` | BSD-3-Clause | Deterministic entity/event ID generation. |
