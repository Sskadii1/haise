# HAISE Phase P4B Physical Deployment Guide (Node B Control Plane + Node C / ThinkBook Workers)

> **Status:** **`P4B_PHYSICAL_VALIDATION_PENDING`** — Do NOT treat devbox loopback results as physical multi-host measurements. Execute this checklist directly on your physical nodes.

---

## 1. Pre-Flight Node Discovery (Non-Destructive)
Copy or run [`scripts/p4b_discover_node.sh`](file:///home/antigravity/Sskadii1/haise/scripts/p4b_discover_node.sh) on Node B (Control Plane), Node C (Desktop Worker), and Node A (ThinkBook client/worker if authorized):
```bash
bash scripts/p4b_discover_node.sh
# Compare clock skew once CP is listening:
bash scripts/p4b_discover_node.sh --cp-url https://<CP_TAILSCALE_IP>:8443 --ca-cert /path/to/ca.crt
```
Verify:
- Tailscale IP (`100.64.0.0/10`) reachable cleanly across hosts.
- Clock skew `< 5s` (NTP/chrony synchronized; lease timeouts rely on steady UTC comparison only on CP side, while TLS certificate validity depends on synchronized host clocks).
- On Linux nodes requiring strict tree-wide aggregate memory/PID guarantees, configure systemd user slice delegation (`Delegate=memory cpu pids`) or pre-build the OCI sandbox image (`HAISE_SANDBOX_DOCKER_IMAGE`) so `haise doctor` reports `aggregate_limits_enforced=true` before launching with `--require-aggregate-limits`.

---

## 2. Control Plane Setup (Node B — Lenovo Legion 5)

1. Generate PKI certificates binding Tailscale IP + MagicDNS hostname (`server_cert` SANs):
```bash
./bin/haise pki generate --dir ~/.haise/pki --hosts "127.0.0.1,<NODE_B_TAILSCALE_IP>,<NODE_B_MAGICDNS>" --clients "node-c-desktop"
```
2. Start HAISE control plane bound strictly to Tailscale IP with TLS 1.3 (and optional `--tls-client-ca` for strict mTLS):
```bash
./bin/haise serve \
  --listen "<NODE_B_TAILSCALE_IP>:8443" \
  --data-dir ~/.haise \
  --workers 4 \
  --local-workers 0 \
  --heartbeat-timeout 20s \
  --lease-ttl 30s \
  --tls-cert ~/.haise/pki/server.crt \
  --tls-key ~/.haise/pki/server.key
```
3. Distribute **only** `ca.crt` (never `ca.key` or `~/.haise/auth.token`) to Node C.

---

## 3. Enroll & Launch Remote Worker Runner (Node C — Desktop / Linux)

1. On **Node B** (operator), issue a single-use enrollment token capped by explicit operator limits:
```bash
./bin/haise node enroll-token \
  --api "https://<NODE_B_TAILSCALE_IP>:8443" \
  --data-dir ~/.haise \
  --ca-cert ~/.haise/pki/ca.crt \
  --name node-c-desktop \
  --max-workers 4 \
  --max-memory-mb 12288 \
  --providers "mock,cli-codex,cli-antigravity"
```
2. On **Node C** (worker), enroll once (saves `0600` credentials) and run:
```bash
./bin/haise node enroll \
  --control-plane "https://<NODE_B_TAILSCALE_IP>:8443" \
  --enrollment-token "<ENR_TOKEN>" \
  --name node-c-desktop \
  --data-dir ~/.haise-runner \
  --credentials ~/.haise-runner/credentials.json \
  --ca-cert /path/to/ca.crt

./bin/haise node run \
  --data-dir ~/.haise-runner \
  --credentials ~/.haise-runner/credentials.json \
  --workers 4
```

---

## 4. Physical Verification Smoke Check
Run on Node B after Node C comes online:
```bash
bash scripts/p4b_smoke_check.sh \
  --api "https://<NODE_B_TAILSCALE_IP>:8443" \
  --token "$(cat ~/.haise/auth.token)" \
  --ca-cert ~/.haise/pki/ca.crt \
  --min-workers 1
```
Then execute one real multi-file project task pinned or balanced onto `node-c-desktop`, verify `task diff` + `task evidence`, confirm bound `task approve`, and measure actual cross-LAN latencies and failover timing before transitioning `P4B` to validated.
