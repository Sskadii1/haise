# HAISE Phase P4C Live External Provider Validation Runbook

> **Status:** **`P4C_LIVE_PROVIDER_VALIDATION_PENDING`** — On `devbox`, `codex`, `agy`, and `copilot` binaries are absent (`CONFIG_BLOCKER`). Only `mock` intelligence turns were executed in P4A verification.

---

## 1. Target Provider Readiness Requirements
On Node B (Dual-Sublead orchestrator) and Node C (remote coding workers):
1. Install and authenticate official provider CLIs cleanly under explicit non-rotated operator accounts:
   - `codex` (`cli-codex`)
   - `agy` (`cli-antigravity`)
   - `copilot` (`cli-copilot`, optional coding worker)
2. Verify readiness locally on each host:
```bash
./bin/haise doctor
```
All desired `cli-*` rows must report `READY` (zero `CONFIG_BLOCKER`) before scheduling live provider tasks. On remote worker runners, confirm `haise node inspect <node-id>` lists the discovered `ready_providers`.

---

## 2. Explicit Policy & Security Gate Checks
- Update Node C operator policy to permit only verified providers and isolated resource ceilings:
```bash
./bin/haise node policy <node-id> --api "https://<NODE_B_IP>:8443" --data-dir ~/.haise --ca-cert ~/.haise/pki/ca.crt --max-workers 2
```
- Never enable `auto_account_rotation` or `backup_accounts`; HAISE policy blocks rotation (`TestValidateProviderAccountsBlocksRotation`).
- Never relax `--require-aggregate-limits` on untrusted shared repositories without either Docker OCI (`HAISE_SANDBOX_DOCKER_IMAGE`) or delegated systemd cgroup v2 (`Delegate=yes`).

---

## 3. Live Multi-Node Validation Scenario (Operator-Executed)
1. Register a clean test Go/Rust repository with `--verify-cmd "go test -v ./..."`.
2. Submit a complex Dual-Sublead task routing Sublead A (`--sublead-a-provider cli-codex`) vs Sublead B (`--sublead-b-provider cli-antigravity`) on Node B control plane, with child workers scheduled remotely on Node C (`--local-workers 0`).
3. Verify truthfully:
   - `haise task debate <id>` records genuine canonical commit-reveal hashes, real `VerificationRequest` evidence, and `observable_token_usage` (`UNKNOWN` unless explicitly emitted by CLI JSON).
   - `haise task graph <id>` records remote worker execution (`ExecutionBackend`, `ArtifactHash`, `DependencyCandidateHash`).
   - `haise task diff <id>` matches clean scoped edits, user repository stays untouched prior to approval, and bound `haise task approve <id> --expected-commit ... --expected-artifact-hash ...` finishes cleanly.
