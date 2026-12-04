# HAISE P2 Live CLI Provider Setup & Blocker Diagnostics

Default Dual-Sublead assignment pairs **Sublead A (`cli-codex`)** with **Sublead B (`cli-antigravity`)** (`internal/debate/coordinator.go` `ResolveSubleadProviderIDs`). Both adapters are implemented in `internal/provider/cli_intelligence.go` with strict separation between read-only analysis/debate flags and workspace-write execution flags aligned with inspected `gastownhall/gascity` CLI profiles (`7d17f8fcd`).

---

## 1. Configured CLI Profiles & Read-Only Separation

| Provider ID | Primary Binary | Read-Only Sublead Args | Workspace-Write Worker Args | Auth Env / Credential Signal |
|---|---|---|---|---|
| `cli-codex` | `codex` | `exec --sandbox read-only --ask-for-approval never` | `exec --sandbox workspace-write --ask-for-approval never` | `OPENAI_API_KEY` or `~/.codex/auth.json` |
| `cli-antigravity` | `agy` (alt: `antigravity`) | `--print --mode plan` | `--print --mode accept-edits` | `GEMINI_API_KEY`, `GOOGLE_API_KEY`, or `~/.config/antigravity` |
| `cli-copilot` | `copilot` | `--no-ask-user -p` | `--yolo --no-ask-user -p` | `COPILOT_GITHUB_TOKEN`, `COPILOT_PROVIDER_API_KEY`, `GH_TOKEN` |

---

## 2. Current `devbox` Environment Status (`P2_BLOCKED` for Live CLI Providers)

Observed `./bin/haise doctor` output on `devbox` (`2026-12-04`):
- `mock`: `READY` (`deterministic built-in test and smoke provider`)
- `cli-codex`: `CONFIG_BLOCKER` (`binary "codex" not found on PATH`)
- `cli-antigravity`: `CONFIG_BLOCKER` (`binary "agy" not found on PATH`)
- `cli-copilot`: `CONFIG_BLOCKER` (`binary "copilot" not found on PATH`)

Because `codex` and `agy` are not installed on `devbox`, live external Sublead execution could **not** be run here and is explicitly classified **`P2_BLOCKED`** (`CONFIG_BLOCKER`). HAISE never fakes or substitutes `mock` silently when explicit `cli-codex` / `cli-antigravity` execution is requested.

---

## 3. Account Separation Policy (No Circumvention)

- HAISE allows binding separate explicit account labels via `SubleadAAccountID` (`--sublead-a-account`) and `SubleadBAccountID` (`--sublead-b-account`) without sharing credentials or state between providers.
- `policy.ValidateProviderAccounts` strictly prohibits `auto_account_rotation: true` and `backup_accounts` failover. Users must respect each provider's concurrency limits, authentication sessions, and Terms of Service.

---

## 4. Operator Validation Procedure on Node B / Node C

Once official `codex` and `agy` CLIs are installed and authenticated on Node B (Legion) or Node C (Desktop):

1. Verify both providers report `READY` (neither `CONFIG_BLOCKER` nor `AUTH_BLOCKER`):
   ```bash
   ./bin/haise doctor
   ```
2. Start the control plane on loopback (auto-generates `~/.haise/auth.token` mode `0600`):
   ```bash
   ./bin/haise serve --listen 127.0.0.1:8372 --data-dir ~/.haise --workers 2
   ```
3. Register a repository and submit a `complex` Dual-Sublead task explicitly selecting live providers:
   ```bash
   ./bin/haise project add --name live-repo --repo /abs/path/to/repo --verify-cmd "go test ./..." --require-approval
   ./bin/haise task submit --project live-repo --title "Verify live Dual-Sublead" \
     --complexity complex --provider cli-codex \
     --sublead-a-provider cli-codex --sublead-b-provider cli-antigravity \
     --require-approval
   ```
4. Inspect debate commitments, claim verification statuses, synthesized DAG plan, and telemetry:
   ```bash
   ./bin/haise task debate <task-id>
   ```
5. Approve with exact commit and artifact hash binding:
   ```bash
   ./bin/haise task approve <task-id> --expected-commit <sha> --expected-artifact-hash <sha256> --reason "Live Dual-Sublead verified"
   ```
