# Hardware Inventory

## 1. Verified Execution VM (`devbox`, Active Development & P1 Test Host)

Discovered live via `lscpu`, `free -h`, `df -h`, and `haise doctor`:

| Attribute | Observed Value |
|---|---|
| Hostname / OS | `devbox` / Linux `6.18.65` x86_64 (Ubuntu 24.04 userland) |
| CPU | 2 vCPUs (`Intel(R) Xeon(R) CPU @ 2.30GHz`) |
| System RAM | `7.8 GiB` total (`~7.3 GiB` available) + `8.0 GiB` Swap |
| Disk | `98G` overlay (`85G` available) |
| GPU | None attached on `devbox` |
| Toolchains Installed (`READY`) | `go1.24.3` (plus `go1.26.0` toolchain via `go.mod`), `rustc 1.100.0`, `cargo 1.100.0`, `python3 3.12.16` (`uv`, `pip`), `node v22.23.5`, `npm 12.2.2`, `docker 29.10.0`, `gh 2.103.3`, `git`, `tmux`, `jq`, `flock`, `sqlite3 3.50.6` |
| Absent External CLIs (`CONFIG_BLOCKER`) | `gc`, `bd`, `dolt`, `colab`, `tailscale`, `llama-cli`, `n8n`, `codex`, `agy`, `copilot` |

---

## 2. Target Personal & Cloud Nodes (User Inventory)

| Node | Hardware Specs | Discovery Status | Permitted Role | Restrictions |
|---|---|---|---|---|
| **Node A: ThinkBook (Office Laptop)** | 16GB RAM; exact CPU/GPU `UNKNOWN` | Not locally accessible from `devbox` | `client_only` (browser / CLI client) | No admin privileges assumed; **NO persistent HAISE daemon**; no employer data processing without authorization. |
| **Node B: Lenovo Legion 5** | AMD Ryzen 7 5800H, RTX 3060 Laptop (expected 6GB VRAM), **8GB RAM** (possible future 64GB upgrade) | Pending local discovery (`haise doctor` on Node B) | `control_plane` (persistent scheduler, SQLite WAL state, dashboard, monitoring) | Must operate comfortably within 8GB RAM envelope (`--workers 1..2`, idle RSS < 150MB target). |
| **Node C: Desktop** | AMD Ryzen 7 7700, RTX 3060 Ti 8GB, expected 16GB RAM | Pending local discovery (`haise doctor` on Node C) | `worker` (builds, tests, Docker sandboxes, local LLM inference, authorized ARTEX/Shannon lab, CUDA) | Primary compute & sandbox execution node once connected in P4. |
| **Node D: Google Colab** | Premium Colab entitlement (~691.9 Compute Units previously observed; CPU, T4, L4, A100, G4 options) | Pending `colab usage` query in P5 | `ephemeral_colab` (on-demand CPU builds/tests or explicitly authorized GPU jobs) | Ephemeral only; **no persistent services**, **no keep-alive tricks**, **no offensive security testing**, **no paid GCP billing**. |

*Out of Scope:* Meta Muse.
