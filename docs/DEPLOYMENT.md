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

### Tailscale Private Mesh (Mobile-First Multi-Host Remote Access)
When binding to a Tailscale CGNAT address (`100.64.0.0/10`), bearer auth (`auth.token` auto-generated `0600` or `--auth-token`) is **mandatory** and enforced by `policy.ValidateServerBind`, and multi-host deployments should enable TLS 1.3 (`haise pki generate` + `--tls-cert`/`--tls-key`):

```bash
./bin/haise pki generate --dir ~/.haise-cp/pki --hosts "<LEGION_TS_IP>,127.0.0.1,localhost"
./bin/haise serve \
  --listen "<LEGION_TS_IP>:8443" \
  --data-dir ~/.haise-cp \
  --workers 1 \
  --local-workers 0 \
  --node-role control_plane \
  --tls-cert ~/.haise-cp/pki/server.crt \
  --tls-key ~/.haise-cp/pki/server.key
```

*Policy Rejections:*
- Attempting `--listen 0.0.0.0:8443` or a LAN/public IP is rejected immediately.
- Attempting `--node-role client_only` (ThinkBook) or `--node-role ephemeral_colab` is rejected immediately.

*OS Compatibility & Full Physical Runbook:*
- Native Windows (`windows/amd64`) and macOS (`darwin/arm64`) binaries do not compile due to Linux-only `internal/execsec` namespace/cgroup primitives; run CP/Runner inside WSL2 Linux or use those hosts strictly as `client_only` browser clients.
- See [`P4B_OPERATOR_QUICKSTART.md`](P4B_OPERATOR_QUICKSTART.md) and [`P4B_PHYSICAL_DEPLOYMENT.md`](P4B_PHYSICAL_DEPLOYMENT.md) for the complete physical deployment walkthrough (`P4B_PHYSICAL_VALIDATION_PENDING`).

---

## 4. Basic CLI Operations

```bash
# Export TLS trust for status/pool/project/task commands in HTTPS mode:
export HAISE_CA_CERT="$HOME/.haise-cp/pki/ca.crt"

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

Open `http://127.0.0.1:8372/` (loopback HTTP) or `https://<LEGION_TS_IP>:8443/` over Tailscale TLS 1.3 on ThinkBook/desktop/smartphone browser for the live SSE dashboard.
