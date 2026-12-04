# HAISE Deployment Guide

## 1. Prerequisites

- Linux x86_64 or arm64 (tested on Ubuntu 24.04 / Linux `6.18.65`).
- Go toolchain (`1.24+` with `go1.26.0` toolchain auto-managed via `go.mod`, or native Go `1.26+`).
- `git` (for isolated worktrees and baseline commit pinning).

No external database server (`dolt`, `postgres`, `redis`) or `tmux` daemon is required for P1 single-node operation.

---

## 2. Build & Probe

```bash
go build -o bin/haise ./cmd/haise
./bin/haise doctor
```

Inspect `haise doctor` output to confirm local toolchains (`READY`) and see exact `CONFIG_BLOCKER` status for optional external CLIs (`codex`, `agy`, `copilot`, `colab`, `tailscale`, `llama-cli`).

---

## 3. Running Single-Node Control Plane (Node B / Local Dev)

### Loopback-only (local development)
```bash
./bin/haise serve \
  --listen 127.0.0.1:8372 \
  --data-dir ~/.haise \
  --workers 2 \
  --node-role control_plane
```

### Tailscale Private Mesh (Mobile-First Remote Access)
When binding to a Tailscale CGNAT address (`100.64.0.0/10`), `--auth-token` is **mandatory** and enforced by `policy.ValidateServerBind`:

```bash
./bin/haise serve \
  --listen 100.x.y.z:8372 \
  --data-dir ~/.haise \
  --workers 2 \
  --node-role control_plane \
  --auth-token "<long-random-secret>"
```

*Policy Rejections:*
- Attempting `--listen 0.0.0.0:8372` or a public IP is rejected immediately.
- Attempting `--node-role client_only` (Node A ThinkBook) or `--node-role ephemeral_colab` is rejected immediately.

---

## 4. Basic CLI Operations

```bash
# Register a git repository
./bin/haise project add --name my-app --repo /abs/path/to/my-app --verify-cmd "go test ./..." --require-approval

# Submit a task
./bin/haise task submit --project my-app --title "Fix edge case" --complexity complex --provider mock

# Inspect diff & verification evidence
./bin/haise task diff <task-id>
./bin/haise task evidence <task-id>

# Approve, request rework, or cancel
./bin/haise task approve <task-id> --reason "verified"
./bin/haise task rework <task-id> --reason "add edge case test"
./bin/haise task cancel <task-id> --reason "superseded"
```

Open `http://127.0.0.1:8372/` (or `http://100.x.y.z:8372/` over Tailscale) on desktop or smartphone browser for the live SSE dashboard.
