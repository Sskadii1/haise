# HAISE Phase P4B Physical Deployment Guide (Node B Control Plane + Node C / ThinkBook)

> **Status:** **`P4B_PHYSICAL_VALIDATION_PENDING`** / **`P4B1_HOTFIX_CANDIDATE_PHYSICAL_VALIDATION_PENDING`** — Do NOT treat `devbox` loopback results as physical multi-host measurements. Use [`P4B_OPERATOR_QUICKSTART.md`](P4B_OPERATOR_QUICKSTART.md) for the complete 12+10 step operator walkthrough, [`scripts/p4b_legion_launcher.ps1`](../scripts/p4b_legion_launcher.ps1) for one-command Windows 11 + WSL2 Legion launch/verification, and [`P4B1_BROWSER_AUTH_TLS_ANALYSIS.md`](P4B1_BROWSER_AUTH_TLS_ANALYSIS.md) for browser auth and Windows Schannel TLS guidance.

---

## 1. Pre-Flight Node Discovery (Non-Destructive)
Run [`scripts/p4b_discover_node.sh`](../scripts/p4b_discover_node.sh) on Node B (Legion Control Plane) and Node C (Desktop Worker — Linux or WSL2). If Desktop or ThinkBook runs Windows, first run [`scripts/p4b_discover_node.ps1`](../scripts/p4b_discover_node.ps1):
```bash
bash scripts/p4b_discover_node.sh
# Compare clock skew once Legion CP is listening (pass --show-tailscale-ip to view Tailscale IP locally):
bash scripts/p4b_discover_node.sh --control-plane https://<LEGION_TS_IP>:8443 --ca-cert /path/to/ca.crt
```
Verify:
- Tailscale IP (`100.64.0.0/10`) reachable cleanly across hosts.
- Go is installed under `/usr/local/go` or `/usr/bin` (`go_in_home_warning=false`), since `linux-ns` excludes `/home`.
- Clock skew `< 5s` (NTP/chrony synchronized; note PKI certs and `node_token` both expire after **24h** by default).
- On Linux nodes requiring strict tree-wide aggregate memory/PID guarantees, configure systemd user slice delegation (`Delegate=yes`) or pre-build the OCI sandbox image (`HAISE_SANDBOX_DOCKER_IMAGE`) so `haise doctor` reports `aggregate_limits_enforced=true` before launching with `--require-aggregate-limits`.

---

## 2. Control Plane Setup (Node B — Lenovo Legion 5)

1. Generate PKI certificates binding Tailscale IP + MagicDNS hostname (`server_cert` SANs, 24h TTL):
```bash
haise pki generate --dir ~/.haise-cp/pki --hosts "127.0.0.1,localhost,<LEGION_TS_IP>,<LEGION_MAGICDNS>"
```
2. Start HAISE control plane bound strictly to Tailscale IP with TLS 1.3 and **zero local workers** (`--local-workers 0` for the 8 GB RAM host):
```bash
haise serve \
  --listen "<LEGION_TS_IP>:8443" \
  --data-dir ~/.haise-cp \
  --workers 1 \
  --local-workers 0 \
  --node-role control_plane \
  --node-name legion-cp \
  --heartbeat-timeout 20s \
  --lease-ttl 30s \
  --tls-cert ~/.haise-cp/pki/server.crt \
  --tls-key ~/.haise-cp/pki/server.key
```
3. Export `export HAISE_CA_CERT="$HOME/.haise-cp/pki/ca.crt"` in operator shells (required for `status`/`pool`/`project`/`task` subcommands).
4. Distribute **only** public `ca.crt` (never `ca.key`, `server.key`, or `auth.token`) to Node C and Node A (ThinkBook `client_only` browser).

---

## 3. Enroll & Launch Remote Worker Runner (Node C — Desktop Linux / WSL2)

1. On **Node B** (Legion), issue a single-use enrollment token capped initially to **1 worker slot and `mock` intelligence**:
```bash
haise node enroll-token \
  --api "https://<LEGION_TS_IP>:8443" \
  --data-dir ~/.haise-cp \
  --ca-cert ~/.haise-cp/pki/ca.crt \
  --name desktop-worker \
  --role worker \
  --max-workers 1 \
  --providers mock \
  --workloads cpu,io \
  --ttl-seconds 900
```
2. On **Node C** (Desktop), enroll once (saves `0600` credentials) and start 1 worker slot:
```bash
haise node enroll \
  --control-plane "https://<LEGION_TS_IP>:8443" \
  --enrollment-token "<ENR_TOKEN>" \
  --name desktop-worker \
  --role worker \
  --data-dir ~/.haise-runner \
  --credentials ~/.haise-runner/credentials.json \
  --ca-cert ~/.haise-runner/ca.crt

haise node run \
  --data-dir ~/.haise-runner \
  --credentials ~/.haise-runner/credentials.json \
  --workers 1
```

---

## 4. Physical Verification Smoke Check & Acceptance Suite
Run on Node B after Node C comes online:
```bash
bash scripts/p4b_smoke_check.sh \
  --api "https://<LEGION_TS_IP>:8443" \
  --data-dir ~/.haise-cp \
  --ca-cert ~/.haise-cp/pki/ca.crt \
  --min-workers 1

bash scripts/p4b_physical_acceptance.sh \
  --api "https://<LEGION_TS_IP>:8443" \
  --data-dir ~/.haise-cp \
  --ca-cert ~/.haise-cp/pki/ca.crt \
  --mode core
```
Then run `--mode full` (CP restart survival + worker kill failover) and record all Section D measurements in [`P4B_OPERATOR_QUICKSTART.md`](P4B_OPERATOR_QUICKSTART.md) before transitioning P4B from `P4B_PHYSICAL_VALIDATION_PENDING`.
