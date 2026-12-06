# HAISE P4B Operator Quickstart — Physical Multi-Machine Deployment

> **Status:** **`P4B_PHYSICAL_VALIDATION_PENDING`** — Physical deployment across your actual ThinkBook (Node A), Lenovo Legion 5 (Node B), and Desktop (Node C) has **NOT** occurred yet. Do not report physical validation complete until Section D acceptance tests and measurements are executed and recorded on real hardware.

This runbook guides the initial physical deployment of HAISE (`0.4.0-p4a`) across three personal machines connected via Tailscale, keeping all secrets off Git/shell history, preserving fail-closed sandboxing (`linux-ns`) and bound approvals, and capping the initial test to **1 remote worker slot using `mock` intelligence only** (live CLIs `codex`/`agy`/`copilot` remain disabled until **P4C**, and Node D Colab remains out of scope until **P5**).

---

## 1. Target Topology & Roles

| Node | Expected Hardware | HAISE Role | Initial Execution Policy |
| :--- | :--- | :--- | :--- |
| **Node A: ThinkBook** | 16 GB RAM | `client_only` (browser dashboard only) | Zero privileged installs; zero employer data or credentials |
| **Node B: Lenovo Legion 5** | Ryzen 7 5800H, RTX 3060 Laptop (6 GB VRAM expected), 8 GB RAM | `control_plane` (Primary Control Plane) | `--workers 1 --local-workers 0`; SQLite WAL persistence; Tailscale bind |
| **Node C: Desktop** | Ryzen 7 7700, RTX 3060 Ti (8 GB VRAM expected), OS & RAM TBD | `worker` (Primary Execution Node) | `--max-workers 1 --providers mock --workloads cpu,io` |
| **Node D: Colab** | — | Out of scope until Phase **P5** | Not enrolled in P4B |

---

## 2. OS & Architecture Compatibility Matrix

Verified directly against commit `0e51c1a7c7f3de1fb74f6052f80bd4a97bcef7bc` (`go1.26.0`):

| Target (`GOOS`/`GOARCH`) | Compiles? | Verified Outcome & Usage |
| :--- | :--- | :--- |
| `linux/amd64` (`CGO_ENABLED=0`) | **Yes** | Primary target for Legion 5 CP and Desktop Runner (native Linux or WSL2). Produces a statically linked stripped ELF binary (`14 MiB` / `13,664,382` bytes). |
| `linux/arm64` (`CGO_ENABLED=0`) | **Yes** | Verified compiles for ARM64 Linux nodes/containers. |
| `windows/amd64` | **No** | Fails compile on Linux-only execution isolation primitives (`internal/execsec/cgroup_v2.go:197` `syscall.Kill`; `internal/execsec/sandbox_fixture.go` `NewLinuxNamespaceBackend`, `Setpgid`, `syscall.Kill`). **Windows hosts MUST run CP/Runner inside WSL2 Linux or operate strictly as `client_only` browser.** |
| `darwin/arm64` | **No** | Fails compile (`internal/execsec/sandbox_fixture.go:153` `NewLinuxNamespaceBackend` undefined). macOS hosts may act strictly as browser clients. |

---

## 3. Binary Acquisition & Reproducible Source Build

> **Release Upload Note:** Automated draft prerelease binary attachment from the cloud sandbox failed with `HTTP 401: Bad credentials` against `uploads.github.com` (empty draft cleaned; zero remote tags created). Build reproducibly from source on Linux/WSL2 `amd64` or verify against the pinned SHA-256 below.

### Reproducible `linux/amd64` Build Command

Run inside a clean clone of branch `fix/haise-p4b1-browser-auth-tls` (or `feat/haise-p4-distributed-cluster` once merged; `go >= 1.26.0`, no CGO toolchain needed):

```bash
git fetch origin fix/haise-p4b1-browser-auth-tls
git checkout fix/haise-p4b1-browser-auth-tls

CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build \
  -trimpath -buildvcs=false -ldflags="-s -w -buildid=" \
  -o haise ./cmd/haise

sha256sum haise
```

**Observed Reproducible Reference (`go version go1.26.0 linux/amd64`, P4B.1 hotfix):**
- Binary size: `13,697,150` bytes (`14M`), statically linked stripped ELF x86-64.
- Verified SHA-256 (`fix/haise-p4b1-browser-auth-tls`):
  `b947cfac42f01e46d90e6f03cffe5da6d94c94478282b24c92df2cd061031f1b`

Place the built `haise` binary outside git worktrees (for example `/usr/local/bin/haise` or `~/.local/bin/haise` with `chmod 0755`), and **never** commit binaries inside the repository.

### Windows 11 + WSL2 Legion One-Command Launcher (PowerShell 5.1+)

On Lenovo Legion 5 (Windows 11 + Ubuntu 24.04 WSL2), launch/attach to the WSL2 Control Plane (`127.0.0.1:8443`, `--workers 1 --local-workers 0`, preserving existing SQLite DB, `auth.token`, and PKI) and run sanitized TLS 1.3 + dashboard route verification in one PowerShell command:

```powershell
powershell -NoProfile -ExecutionPolicy Bypass -File .\scripts\p4b_legion_launcher.ps1
```

See [`docs/P4B1_BROWSER_AUTH_TLS_ANALYSIS.md`](P4B1_BROWSER_AUTH_TLS_ANALYSIS.md) for the root cause analysis of the pre-hotfix Chrome auth loop and Windows Schannel `CRYPT_E_NO_REVOCATION_CHECK` (`0x80092012`) plus the Tailscale HTTPS (`tailscale cert`) sustainable PKI path.

---

## 4. Pre-Deployment Read-Only Node Discovery

Run discovery **before** editing system settings or starting daemons. Both scripts are read-only and never print tokens, keys, credentials, or raw environment dumps.

### On Windows (Desktop if Windows host; ThinkBook optional for specs)

```powershell
powershell -NoProfile -ExecutionPolicy Bypass -File .\scripts\p4b_discover_node.ps1
# Optional structured JSON:
powershell -NoProfile -ExecutionPolicy Bypass -File .\scripts\p4b_discover_node.ps1 -Json
```

Check `os_name`, `total_ram_mb`, `gpu_model`/`gpu_vram_mb`, `wsl_available`, `wsl_distros` (confirm a **WSL2** Linux distro is installed if Desktop runs Windows), and `tailscale`.

### On Linux or Inside WSL2 (Legion Control Plane & Desktop Runner)

```bash
bash ./scripts/p4b_discover_node.sh
# Show Tailscale IPv4 locally (omitted by default) or emit JSON:
bash ./scripts/p4b_discover_node.sh --show-tailscale-ip --json | jq .
```

**Critical Readiness Checks:**
1. **`wsl_mode`:** Must be `native_linux` or `wsl2` (never WSL1).
2. **`user_namespace_ready=true`:** Live `unshare --user --map-root-user --mount --pid` check passed.
3. **`go_in_home_warning=false`:** `linux-ns` mounts system toolchains (`/usr`, `/bin`, `/lib*`, `/go`, `/opt/*`) and **excludes `/home`**. Go **MUST** be installed under `/usr/local/go` or `/usr/bin`, **not** `~/go` or `~/.local`.
4. **`cgroup_v2_delegated`:** If `false`, HAISE defaults safely to per-process `prlimit` (`aggregate_limits_enforced=false`). Do **NOT** pass `--require-aggregate-limits` unless running under a delegated `systemd` scope/service (`Delegate=yes`) or Docker.

---

## 5. Network Security & Tailscale 5-Layer Defense-in-Depth

HAISE enforces five independent security boundaries simultaneously:
1. **Strict Bind Validation (`internal/policy/policy.go`):** `ValidateServerBind` rejects `0.0.0.0`, `::`, LAN IPs (`192.168.x.x`, `10.x.x.x`), `client_only`, `ephemeral_colab`, and empty `--auth-token`. Control Plane binds **only** to Tailscale CGNAT (`100.64.0.0/10`) or loopback (`127.0.0.1`/`::1`).
2. **Tailscale WireGuard Mesh + Least-Privilege ACL:** Only tagged devices may reach TCP `8443` on Legion CP.
3. **TLS 1.3 (`MinVersion: tls.VersionTLS13`, `InsecureSkipVerify: false`):** No plaintext remote control-plane traffic and no insecure skip flags (`-k`).
4. **Domain-Separated Auth:**
   - Operator CLI/UI requests use `<CP_DATA_DIR>/auth.token` (`0600`).
   - Node Runner enrollment uses a single-use, time-bounded `enr_...` token (`--ttl-seconds 900`), producing a node-scoped `nd_...` credential (`0600`) denied on operator routes.
5. **Operator Ceilings & Fail-Closed Sandbox:** Legion's `NodeOperatorPolicy` overrides untrusted self-reports (`--max-workers 1`, `--providers mock`), while Desktop executes candidate steps inside `linux-ns` without network access (`AllowNetwork=false`).

### Example Tailscale ACL Policy (Restrict TCP `8443` Only)

Add tags `tag:haise-cp` (Legion), `tag:haise-worker` (Desktop), and `tag:haise-client` (ThinkBook/phone) in your Tailscale ACL policy:

```jsonc
{
  "tagOwners": {
    "tag:haise-cp":     ["autogroup:admin"],
    "tag:haise-worker": ["autogroup:admin"],
    "tag:haise-client": ["autogroup:admin"]
  },
  "acls": [
    {
      "action": "accept",
      "src": ["tag:haise-worker", "tag:haise-client"],
      "dst": ["tag:haise-cp:8443"]
    }
  ]
}
```

---

## Section A. Legion Control Plane Setup (12 Steps)

Run all steps on **Node B (Lenovo Legion 5 — Linux / WSL2)**. Keep at least **2 GB free RAM** on the 8 GB host; do not run local coding workers or local LLMs on Legion during P4B.

### Step A1 — Run Discovery & Record Legion Tailscale IP
```bash
bash ./scripts/p4b_discover_node.sh --show-tailscale-ip
```
Verify `tailscale_state=Running` and record `<LEGION_TS_IP>` (in `100.64.0.0/10`) and optional MagicDNS hostname `<LEGION_MAGICDNS>`. Confirm `avail_ram_mb` gives healthy headroom.

### Step A2 — Verify or Install `haise` Binary
Build or install `haise` (`0.4.0-p4a`) to `/usr/local/bin/haise` (Section 3) and confirm:
```bash
haise version
sha256sum "$(command -v haise)"
```

### Step A3 — Run Pre-Flight Environment Doctor
```bash
haise doctor | jq .
```
Inspect `hardware` (`total_ram_bytes`, `avail_ram_bytes`), `sandbox_backends`, and confirm expected state (`mock` ready; external CLIs disabled/unnecessary on CP when `--local-workers 0`).

### Step A4 — Initialize Persistent Control-Plane State & PKI Directory (`0700`)
```bash
mkdir -p "$HOME/.haise-cp/pki"
chmod 700 "$HOME/.haise-cp" "$HOME/.haise-cp/pki"
```

### Step A5 — Generate TLS 1.3 PKI (Note 24-Hour Expiry)
Include **every** Tailscale IP, MagicDNS name, and loopback host you will connect to in `--hosts`:
```bash
haise pki generate \
  --dir "$HOME/.haise-cp/pki" \
  --hosts "<LEGION_TS_IP>,<LEGION_MAGICDNS>,127.0.0.1,localhost"
```
> **Important:** `haise pki generate` (`internal/transport/tls.go`) issues ECDSA P-256 certs valid for **24 hours**. For multi-day physical runs beyond 24h, regenerate PKI before expiry (or supply external CA/server certs with `--tls-cert`/`--tls-key`) and redistribute the refreshed `ca.crt` to Node C/clients. Never copy `ca.key` or `server.key` off Legion!

### Step A6 — Start Control Plane Bound to Tailscale (`--local-workers 0`)
Run in a dedicated terminal or `tmux` session on Legion:
```bash
haise serve \
  --listen "<LEGION_TS_IP>:8443" \
  --data-dir "$HOME/.haise-cp" \
  --workers 1 \
  --local-workers 0 \
  --node-role control_plane \
  --node-name legion-cp \
  --heartbeat-timeout 20s \
  --lease-ttl 30s \
  --tls-cert "$HOME/.haise-cp/pki/server.crt" \
  --tls-key "$HOME/.haise-cp/pki/server.key"
```
- Optional mTLS: add `--tls-client-ca "$HOME/.haise-cp/pki/ca.crt"` (requires generating client cert/key with `--client-cn` and configuring clients with `--client-cert`/`--client-key`).
- Do **not** add `--require-aggregate-limits` unless running inside a delegated `systemd` unit (`Delegate=yes`, see Step A12).
- Wait until `haise serve` prints its startup readiness line without binding or TLS errors.

### Step A7 — Verify Private Token Permissions (`0600`)
In a **second** shell on Legion:
```bash
ls -l "$HOME/.haise-cp/auth.token" "$HOME/.haise-cp/haise.db"
stat -c '%a %n' "$HOME/.haise-cp/auth.token"
```
Confirm `auth.token` mode is strictly `600`. **Never print or paste `auth.token` into logs or shared chat.**

### Step A8 — Export `HAISE_CA_CERT` in Operator Shell
```bash
export HAISE_CA_CERT="$HOME/.haise-cp/pki/ca.crt"
export HAISE_API="https://<LEGION_TS_IP>:8443"
export HAISE_DATA_DIR="$HOME/.haise-cp"
```
> **CLI Flag Note:** `haise node *` accepts `--ca-cert`, whereas `haise status`, `haise pool`, `haise project *`, and `haise task *` do **not** accept `--ca-cert` and read TLS trust exclusively from `HAISE_CA_CERT`. Always export `HAISE_CA_CERT`.

### Step A9 — Verify Fail-Closed Auth Boundary & Control-Plane Health
```bash
# Unauthenticated HTTPS MUST return 401:
curl -s --tlsv1.3 --cacert "$HAISE_CA_CERT" -o /dev/null -w 'unauth=%{http_code}\n' "$HAISE_API/api/v1/health"

# Authenticated status & resource governor pool:
haise status --api "$HAISE_API" --data-dir "$HAISE_DATA_DIR" | jq .
haise pool --api "$HAISE_API" --data-dir "$HAISE_DATA_DIR" | jq .
```
Confirm `status == "ok"`, `local_workers_cap == 0`, and idle CP `process_rss_bytes` is low (typically `< 35 MiB`).

### Step A10 — Mint Single-Use Worker Enrollment Token (`mock` + 1 Slot Only)
```bash
haise node enroll-token \
  --api "$HAISE_API" \
  --data-dir "$HAISE_DATA_DIR" \
  --ca-cert "$HAISE_CA_CERT" \
  --name desktop-worker \
  --role worker \
  --max-workers 1 \
  --providers mock \
  --workloads cpu,io \
  --ttl-seconds 900
```
- Store the returned `enrollment_token` (`enr_...`) briefly in memory/secure clipboard only; it expires in 15 minutes (`900s`) and burns after one use.
- **Policy Caution:** `haise node policy <node-id>` currently only sets `--enabled`, `--max-workers`, `--max-memory-mb`, and `--require-aggregate-limits` (no `--providers`/`--workloads` flags). Setting `--providers mock` here on `enroll-token` locks Desktop strictly to `mock` unless updated via `PUT /api/v1/cluster/nodes/<id>/policy`.

### Step A11 — Stage Only Public CA Cert + Single-Use Token on Desktop
Transfer **only**:
1. Public `$HOME/.haise-cp/pki/ca.crt` (e.g., via `tailscale file cp` or `scp`, target `~/.haise-runner/ca.crt` mode `0644`).
2. Single-use `enr_...` enrollment token over an ephemeral private channel.

**NEVER** copy `ca.key`, `server.key`, `auth.token`, or `haise.db` to Desktop or ThinkBook.

### Step A12 — Confirm Worker Enrollment & Optional `systemd` Delegate Unit
After Desktop completes Section B, verify on Legion:
```bash
haise node list --api "$HAISE_API" --data-dir "$HAISE_DATA_DIR" --ca-cert "$HAISE_CA_CERT" | jq .
```
- **24-Hour Worker Token Rotation:** Long-running nodes automatically expire `node_token` after **24 hours** (`internal/store/sqlite_p4.go`). Rotate proactively before expiry with:
  ```bash
  haise node rotate-token --api "$HAISE_API" --data-dir "$HAISE_DATA_DIR" --ca-cert "$HAISE_CA_CERT" <DESKTOP_NODE_ID>
  ```
- **Optional Delegated `systemd` Unit (Linux native):** To enable cgroup v2 delegation (`Delegate=yes`), create `~/.config/systemd/user/haise-cp.service` with `Delegate=yes` under `[Service]` and `ExecStart=/usr/local/bin/haise serve ...`. Enable `--require-aggregate-limits` only after verifying both CP and Runner report `aggregate_limits_enforced=true`.

---

## Section B. Desktop Runner Setup (10 Steps)

Run on **Node C (Desktop — Ryzen 7 7700 / RTX 3060 Ti)**. If Desktop boots Windows, perform Step B1 in Windows PowerShell and perform Steps B2–B10 **inside WSL2 Ubuntu 24.04 Linux**.

### Step B1 — Run Read-Only Discovery (Windows + Linux/WSL2)
If Desktop runs Windows:
```powershell
powershell -NoProfile -ExecutionPolicy Bypass -File .\scripts\p4b_discover_node.ps1
```
Inside Linux or WSL2 Ubuntu:
```bash
bash ./scripts/p4b_discover_node.sh --control-plane "https://<LEGION_TS_IP>:8443" --ca-cert "$HOME/.haise-runner/ca.crt"
```
(If `ca.crt` is not staged yet, omit `--control-plane`/`--ca-cert` first and re-run clock skew check in Step B4.)

### Step B2 — Verify Sandbox Prerequisites & System Go Path
Confirm from discovery output:
1. `user_namespace_ready=true` (if `false` on Ubuntu 24.04 due to AppArmor userns restriction, configure a targeted AppArmor profile for `/usr/local/bin/haise` or configure Docker sandbox — never run unsandboxed).
2. `go_in_home_warning=false` — ensure `go` is installed in `/usr/local/go/bin/go` (with symlink or `PATH` entry) so `linux-ns` can verify Go tasks without mounting `/home`.
3. `wsl_mode` is `native_linux` or `wsl2` (if WSL2, verify Tailscale reaches `<LEGION_TS_IP>:8443`).

### Step B3 — Build or Verify `haise` Binary on Desktop
Build/verify `haise` (`0.4.0-p4a`, P4B.1 SHA-256 `b947cfac42f01e46d90e6f03cffe5da6d94c94478282b24c92df2cd061031f1b`) at `/usr/local/bin/haise`. Run `haise doctor | jq .` and check `linux-ns` readiness.

### Step B4 — Prepare Runner Directory & Check Clock Skew
```bash
mkdir -p "$HOME/.haise-runner"
chmod 700 "$HOME/.haise-runner"
# After copying Legion's public ca.crt into ~/.haise-runner/ca.crt:
chmod 644 "$HOME/.haise-runner/ca.crt"
bash ./scripts/p4b_discover_node.sh --control-plane "https://<LEGION_TS_IP>:8443" --ca-cert "$HOME/.haise-runner/ca.crt"
```
Verify `clock_skew_sec` is small (`|skew| <= 10s`); sync NTP/WSL clock before continuing if skewed (certs/tokens expire within 24h).

### Step B5 — Enroll Desktop Worker Against Legion CP
```bash
haise node enroll \
  --control-plane "https://<LEGION_TS_IP>:8443" \
  --enrollment-token "<enr_single_use_token>" \
  --name desktop-worker \
  --role worker \
  --data-dir "$HOME/.haise-runner" \
  --credentials "$HOME/.haise-runner/credentials.json" \
  --ca-cert "$HOME/.haise-runner/ca.crt"
```
Clear your terminal/shell history if `<enr_...>` was typed interactively.

### Step B6 — Verify Runner Credentials Permissions (`0600`)
```bash
stat -c '%a %n' "$HOME/.haise-runner/credentials.json"
jq '{node_id, node_name, role, control_plane_url, token_expires_at, ca_cert_path}' "$HOME/.haise-runner/credentials.json"
```
Notice this `jq` projection deliberately omits `node_token`. Mode must be `600`. Record `node_id` (`<DESKTOP_NODE_ID>`).

### Step B7 — Launch Desktop Runner (`--workers 1`)
```bash
haise node run \
  --data-dir "$HOME/.haise-runner" \
  --credentials "$HOME/.haise-runner/credentials.json" \
  --workers 1 \
  --heartbeat-interval 5s \
  --poll-interval 150ms
```
Outbound HTTPS/TLS 1.3 polling only — **zero inbound ports** need to be opened on Desktop!

### Step B8 — Verify Telemetry & Policy on Legion CP
Back on Legion (or via `p4b_smoke_check.sh`):
```bash
./scripts/p4b_smoke_check.sh \
  --api "$HAISE_API" \
  --data-dir "$HAISE_DATA_DIR" \
  --ca-cert "$HAISE_CA_CERT" \
  --min-workers 1 \
  --worker-id "<DESKTOP_NODE_ID>"
```
Verify:
- `status=online`
- `max_workers=1`
- `providers=mock`
- `primary_sandbox=linux-ns`
- Real `avail_ram_mb` matches Desktop host/WSL2 allocation.

### Step B9 — Drain & Resume Controls (Operator Safety)
From Legion when pausing Desktop safely without dropping active assignments mid-tick:
```bash
haise node drain --api "$HAISE_API" --data-dir "$HAISE_DATA_DIR" --ca-cert "$HAISE_CA_CERT" "<DESKTOP_NODE_ID>" --reason "maintenance"
haise node resume --api "$HAISE_API" --data-dir "$HAISE_DATA_DIR" --ca-cert "$HAISE_CA_CERT" "<DESKTOP_NODE_ID>" --reason "ready"
```

### Step B10 — Clean Shutdown & Decommissioning
Stop Desktop runner cleanly with `Ctrl+C` (`SIGINT`/`SIGTERM` cancels active sub-contexts and waits cleanly). If compromised or retired, revoke immediately from Legion:
```bash
haise node revoke --api "$HAISE_API" --data-dir "$HAISE_DATA_DIR" --ca-cert "$HAISE_CA_CERT" "<DESKTOP_NODE_ID>" --reason "retired"
```

---

## Section C. ThinkBook and Smartphone Access (`client_only`)

Use **Node A (ThinkBook)** and your smartphone purely as remote HTTPS UI clients over Tailscale:

1. **Prerequisites:** Install/connect Tailscale client only (no `haise` binary, no Go toolchain, no SSH keys, no employer repos/credentials on ThinkBook).
2. **Trust the Public CA (`ca.crt`):**
   - Copy **only** public `ca.crt` from Legion (`$HOME/.haise-cp/pki/ca.crt`).
   - Import `ca.crt` into the browser or user certificate store as trusted CA (on ThinkBook Chrome/Edge/Firefox user trust store; on iOS/Android user CA profile for dev testing). **Never** disable TLS verification or bypass browser warnings if hostname doesn't match SAN — regenerate PKI with exact SANs instead (Step A5).
3. **Connect to Dashboard:**
   - Open `https://<LEGION_TS_IP>:8443/` (or `https://127.0.0.1:8443/` locally on Legion).
   - The dashboard loads in `UNAUTHENTICATED` state without firing any `/api/v1/*` requests or SSE streams and displays a dedicated masked **Operator Sign In** form (zero browser `prompt()` popups).
   - Paste Legion's `<CP_DATA_DIR>/auth.token` once and click **Sign In**; HAISE validates it against `/api/v1/health`, keeps it strictly in tab-scoped `sessionStorage` (never `localStorage`, never URL query strings), and opens header-authenticated SSE streaming.
4. **Verify Mobile/Client Controls:**
   - Check live SSE stream updates (`SSE: Connected`), **Cluster & Remote Nodes** panel, **Adaptive Worker Pool & Resource Governor** (`Pool: 0/0 (req 0)` / remote-only notice on Legion), Task list, Diff, and Approval actions.
   - Click **Log Out** in the top bar when finished (clears `sessionStorage`, aborts SSE & polling, and scrubs visible state).

---

## Section D. Physical Acceptance Tests & Measurement Table

Run both scripts from **Legion (Node B)** while **Desktop Runner (Node C)** is online (`--providers mock`, `--max-workers 1`):

### D1 — Automated Smoke Check
```bash
./scripts/p4b_smoke_check.sh \
  --api "$HAISE_API" \
  --data-dir "$HAISE_DATA_DIR" \
  --ca-cert "$HAISE_CA_CERT" \
  --min-workers 1
```

### D2 — Core Physical Acceptance Suite (Non-Interactive Checks 1–5)
Creates an ephemeral synthetic Go project (`mock` intelligence only), executes a `t1 -> t2` DAG pinned to Desktop over TLS 1.3, verifies sandboxed `go test -v ./...`, checks Legion repo remains clean pre-approval, rejects wrong bound commit SHA, approves with exact `BASE_SHA` + `ART_HASH`, and verifies Drain -> Queue While Drained -> Resume completion:
```bash
./scripts/p4b_physical_acceptance.sh \
  --api "$HAISE_API" \
  --data-dir "$HAISE_DATA_DIR" \
  --ca-cert "$HAISE_CA_CERT" \
  --cp-pid "$(pgrep -n -f 'haise serve')" \
  --mode core
```

### D3 — Full Physical Acceptance Suite (Interactive Fault Recovery + Stale Fencing)
Runs all Core checks **plus** mid-flight CP restart survival and abrupt Desktop Runner kill -> heartbeat timeout -> lease expiry -> restart recovery, printing a Desktop-side non-destructive stale-result HTTP check command (without ever copying `node_token` to Legion):
```bash
./scripts/p4b_physical_acceptance.sh \
  --api "$HAISE_API" \
  --data-dir "$HAISE_DATA_DIR" \
  --ca-cert "$HAISE_CA_CERT" \
  --cp-pid "$(pgrep -n -f 'haise serve')" \
  --mode full
```

### D4 — Physical Measurement Record (`P4B_PHYSICAL_VALIDATION_PENDING`)

Populate **after** running D1–D3 on real ThinkBook, Legion 5, and Desktop hardware:

| Metric | Target / Gate | Measured Physical Value (TBD) |
| :--- | :--- | :--- |
| Legion OS / Available RAM | Linux / 8 GB total, >= 2 GB free | `PENDING` |
| Desktop OS / Real RAM / GPU | Discovered via `p4b_discover_node` | `PENDING` |
| Desktop Primary Sandbox & Cgroup Status | `linux-ns` (`READY`), `agg` documented | `PENDING` |
| ThinkBook Browser Dashboard & SSE Live | Loads over Tailscale TLS 1.3; `401` unauth | `PENDING` |
| Legion CP Idle -> Active `VmRSS` | `< 150 MiB` idle, `< 300 MiB` active | `PENDING` |
| Desktop Runner Idle -> Active `VmRSS` | Low steady footprint | `PENDING` |
| Check A: Remote `t1 -> t2` DAG & Bound Approval | Clean CP repo pre-approval; wrong SHA rejected; exact SHA/art -> `COMPLETED` | `PENDING` |
| Check B: Drain -> Queued -> Resume | 0 assignments while drained; `COMPLETED` on resume | `PENDING` |
| Check C: CP Restart Mid-Flight | SQLite WAL preserves assignment; runner auto-reconnects | `PENDING` |
| Check D: Worker Kill Failover & Stale Result | `assignments_expired` & `assignments_reassigned` increment; stale HTTP != 2xx | `PENDING` |
| Transfer Bytes & Last Latencies (`ms`) | `source_bytes`, `artifact_bytes`, sched / asgn / artifact / recovery `ms` | `PENDING` |

---

## Section E. Troubleshooting (12 Known Failure Modes)

| # | Symptom / Error | Root Cause | Remediation |
| :-: | :--- | :--- | :--- |
| **1** | `ValidateServerBind`: server refuses to start on `0.0.0.0`, `::`, LAN IP (`192.168.*`), or `--node-role client_only` | Fail-closed network policy (`internal/policy/policy.go`) restricts remote binds to Tailscale `100.64.0.0/10` or loopback `127.0.0.1`/`::1` | Pass Legion's exact `<LEGION_TS_IP>:8443` and `--node-role control_plane`. Ensure Tailscale is `Running`. |
| **2** | `x509: certificate relies on legacy Common Name` / unknown CA / missing `--ca-cert` on `haise status` | Server cert lacks `<LEGION_TS_IP>` or `<LEGION_MAGICDNS>` SAN, or subcommand (`status`/`pool`/`project`/`task`) ignores `--ca-cert` | Regenerate PKI with `--hosts "<LEGION_TS_IP>,<LEGION_MAGICDNS>,127.0.0.1,localhost" --force` and run `export HAISE_CA_CERT=/path/to/ca.crt`. |
| **3** | TLS expired after 24h, or Runner logs `node token expired` (`401`) | `haise pki generate` certs default to 24h (`--valid-days 1`, configurable up to 365; never silently overwrites without `--force`) and `node_token` defaults to **24h TTL** | Explicitly rotate PKI (`haise pki generate ... --valid-days 30 --force`) + redistribute `ca.crt`, or run `haise node rotate-token <node-id>` (or re-enroll if already expired). |
| **4** | Cert rejected as "not yet valid" or leases expire immediately upon assignment | Clock skew between Legion CP and Desktop Runner | Check `bash ./scripts/p4b_discover_node.sh --control-plane ...` (`clock_skew_sec`), sync NTP (`timedatectl set-ntp true` / `wsl --shutdown` on Windows). |
| **5** | `haise node enroll` fails with invalid/expired/used enrollment token | `enr_...` tokens are single-use and expire after `--ttl-seconds` (default `900s`) | Mint a fresh token on Legion via `haise node enroll-token` and enroll immediately. |
| **6** | `go build ./cmd/haise` fails on Windows (`syscall.Kill`, `Setpgid`, `NewLinuxNamespaceBackend` undefined) | HAISE execution isolation is Linux-only | Compile & run inside **WSL2 Ubuntu Linux** (`CGO_ENABLED=0 GOOS=linux GOARCH=amd64`). Use native Windows strictly for ThinkBook browser access or PowerShell launcher. |
| **7** | `linux-ns` reports unavailable (`EPERM` / AppArmor) on Ubuntu 24.04 | `kernel.apparmor_restrict_unprivileged_userns=1` or `kernel.unprivileged_userns_clone=0` blocks unprivileged user namespaces | Check `sysctl` flags with `p4b_discover_node.sh`; grant an AppArmor userns profile to `/usr/local/bin/haise` or configure Docker sandbox (`HAISE_SANDBOX_DOCKER_IMAGE`). |
| **8** | Sandboxed `go test` fails with `go: command not found` while `which go` works interactively | Go was installed under `$HOME` (`~/go` / `~/.local`); `linux-ns` excludes `/home` | Reinstall/symlink Go under `/usr/local/go` and confirm `go_in_home_warning=false` in `p4b_discover_node.sh`. |
| **9** | Node remains idle with `AGGREGATE_LIMITS_REQUIRED: ... lacks delegated cgroup v2` | `--require-aggregate-limits` was enabled while `aggregate_limits_enforced=false` | Either omit `--require-aggregate-limits` for initial P4B (`prlimit` isolation still active), or run Runner under `systemd` with `Delegate=yes`. |
| **10** | Tasks remain queued (`ADMISSION_DEFERRED_MEMORY`) or Legion 8 GB host swaps | Host available RAM dropped below Legion `ResourceGovernor` reserved headroom (`max(2048 MiB, 20%)`) | Keep `--local-workers 0` on Legion, close heavy browser tabs/IDEs on 8 GB Legion, or check `/api/v1/pool`. |
| **11** | Desktop/ThinkBook cannot reach `https://<LEGION_TS_IP>:8443` or WSL2 Runner unreachable | Tailscale ACL denies `:8443`, host firewall blocks `tailscale0`, or WSL2 NAT mode drops Tailscale routing | Apply Section 5 ACLs, allow inbound TCP `8443` on `tailscale0`, or enable WSL2 `networkingMode=mirrored` in `.wslconfig`. |
| **12** | Windows `curl.exe` fails with `CRYPT_E_NO_REVOCATION_CHECK` (`0x80092012`), HTTP `000` | Built-in Windows `curl.exe` uses Schannel, which requires online CRL/OCSP revocation endpoints absent on offline local dev CAs | Never pass `curl -k` or disable Windows revocation globally. Use `scripts/p4b_legion_launcher.ps1` (verifies via WSL2 OpenSSL `curl` + `haise status`), or switch to `tailscale cert` publicly trusted HTTPS certs for native Schannel compatibility (see [`P4B1_BROWSER_AUTH_TLS_ANALYSIS.md`](P4B1_BROWSER_AUTH_TLS_ANALYSIS.md)). |
