# HAISE P2.5 Execution Security Specification (`haise.exec.v1`)

**Contract Version:** `haise.exec.v1`  
**Core Package:** `internal/execsec/`  
**Integration Boundaries:** `internal/provider`, `internal/debate`, `internal/controlplane`, `internal/store`, `cmd/haise`

---

## 1. Design Objectives

Phase P2.5 inserts a deterministic policy validation and OS/container isolation boundary between **AI/repository-controlled command intents** and **host OS execution** before Phase P3 introduces concurrent worker pools:

1. **Eliminate Shell Interpretation:** Remove `sh -lc` across coordinator targeted verifications, worker `verify_command` execution, and external CLI provider invocations.
2. **Allowlist & Canonicalize First:** Accept only versioned `haise.exec.v1` structured operations (`ExecutionRequest`) or strict legacy mappings (`ParseLegacyVerificationCommand`), resolve workspace symlinks (`EvalSymlinks`), reject dangerous toolchain flags, and compute a canonical `SpecSHA256`.
3. **Fail Closed (`SANDBOX_BLOCKER`):** Untrusted execution never falls back to unsandboxed host execution when no real isolation backend is available.
4. **Prevent Credential & Host Leakage:** Untrusted sandboxes receive curated minimal environments (`BuildSanitizedEnv`) with zero host API keys/tokens; authenticated host CLI providers run via direct `exec.Command` argv with strictly provider-scoped credentials (`BuildProviderEnv`).
5. **Cryptographically Auditable Evidence:** Store Schema v3 binds verification evidence rows to `(attempt, lease_token, plan_hash, operation_id, spec_sha256, execution_backend, blocked)` and prevents blocked results from passing completion or bound approval gates.

---

## 2. Structured Contract (`haise.exec.v1`)

Defined in `internal/execsec/contract.go`:

- **`ExecutionRequest`:** `version`, `operation_id`, `args`, `work_dir`, `workspace_root`, `trust_class`, `network_policy`, `preferred_backend`, `read_only_workspace`, `timeout`, `max_output_bytes`, `memory_limit_bytes`, `cpu_quota_seconds`, `file_size_limit_bytes`, `max_open_files`, `env_overrides`, `allow_non_zero`.
- **`ResolvedExecution`:** Canonicalized, immutable invocation containing host-resolved `executable`, separated `argv`, symlink-resolved `workspace_root`/`work_dir`, deterministic `env` slice, and canonical `spec_sha256`.
- **`ExecutionResult`:** Records `operation_id`, `display_command`, `backend`, `spec_sha256`, `exit_code`, capped `stdout`/`stderr` (`stdout_truncated`/`stderr_truncated`), `duration`, `timed_out`, `blocked`, and `denial_reason`.

---

## 3. Registered Operation Allowlist & Banned Flags

Defined in `internal/execsec/registry.go`:

| `operation_id` | Binary & Fixed Prefix | Permitted Arguments / Flags | Explicitly Banned Flags & Patterns |
|---|---|---|---|
| `go.test` | `go test` | Safe booleans (`-v`, `-race`, `-short`, `-json`, `-failfast`), validated scalar flags (`-count`, `-run`, `-timeout`, `-parallel`, `-cpu`, `-p`), safe workspace-relative package targets (`./...`, `.`, `./pkg/...`) | `-exec`, `-toolexec`, `-vettool`, `-modfile`, `-overlay`, `-ldflags`, `-gcflags`, `-asmflags`, `-gccgoflags`, `-coverpkg`, `-o`, `-c`, `-cpuprofile`, `-memprofile`, `-blockprofile`, `-mutexprofile`, `-trace`, `-outputdir` |
| `go.vet` | `go vet` | `-v`, safe workspace-relative targets | `-vettool`, `-toolexec`, `-modfile`, `-overlay`, `-c`, `-flags` |
| `go.build` | `go build` | `-v`, `-race`, safe workspace-relative targets | `-toolexec`, `-modfile`, `-overlay`, `-ldflags`, `-gcflags`, `-asmflags`, `-o`, `-a`, `-n` |
| `python.pytest` | `python3 -m pytest` | `-q`, `-v`, `-x`, `-k`, `--maxfail`, safe relative paths (`::node` permitted on file path) | `-c`, `--rootdir`, `-o`, `--override-ini`, `--confcutdir`, `-p`, `--basetemp`, `--import-mode` |
| `rust.cargo_test` | `cargo test` | `--lib`, `--bins`, `--tests`, `--quiet`, `--verbose`, `--offline`, `--test <ident>` | `--manifest-path`, `--target-dir`, `--config`, `-Z` |
| `node.test` | `node --test` | Safe workspace-relative test file paths (validated via `ValidateWorkspaceSubpath`) | All `-` / `--` flags (`-e`, `--eval`, `-r`, `--require`, `--import`) |
| `fs.file_exists` | `test -f` | Exactly 1 safe workspace-relative path (validated via `ValidateWorkspaceSubpath`) | Leading `-`, `..`, `/`, `\` or symlink escapes |
| `fixture.exec` | Fixture only | Synthetic unit-test fixtures (`TrustSyntheticFixture` + `BackendFixture` ONLY) | Forbidden unconditionally for `untrusted_model`, `untrusted_repo`, and `trusted_internal` |

**Shell Metacharacter Guard:** `ParseLegacyVerificationCommand` and raw argument validators fail closed (`EXEC_POLICY_DENIED`) on `;`, `|`, `&`, `` ` ``, `$`, `>`, `<`, `(`, `)`, `{`, `}`, `\`, `'`, `"`, `\x00`, `\r`, `\n`, `\t`, or unregistered binaries (`sh`, `bash`, `curl`, `wget`, `rm`, `sleep`, etc.).

---

## 4. Trust Classes, Network Policies & Environment Isolation

- **Trust Classes:**
  - `untrusted_model` (Sublead `VerificationRequest`s) — enforces `NetworkNone`, forbids `BackendFixture`.
  - `untrusted_repo` (task/project `VerifyCommand` running on repository code) — enforces `NetworkNone`, forbids `BackendFixture`.
  - `trusted_internal` (internal maintenance ops) — forbids `BackendFixture`.
  - `synthetic_fixture` — strictly reserved for deterministic in-memory unit tests selecting `BackendFixture`.
- **Sandbox `Env` (`BuildSanitizedEnv`):** Includes only minimal toolchain keys (`PATH`, `HOME=/tmp`, `TMPDIR=/tmp`, `LANG=C.UTF-8`, `GOTOOLCHAIN=local`, `GOFLAGS=-buildvcs=false`, `GOPROXY=off`, `GOSUMDB=off`, `GOCACHE=/tmp/gocache`, `GOPATH=/tmp/gopath`, `GOMODCACHE=/go/pkg/mod`, `PYTHONDONTWRITEBYTECODE=1`). Untrusted `env_overrides` allow only `NO_COLOR` and `TZ`. Zero host secrets or `os.Environ()` pass-through.
- **Provider `Env` (`BuildProviderEnv`):** Preserves only minimal POSIX runtime variables (`PATH`, `HOME`, `TMPDIR`, `USER`, `LANG`, `TERM`, `SSL_CERT_*`, `XDG_*`) plus credentials explicitly mapped to the target `providerID`:
  - `cli-codex`: `OPENAI_API_KEY`, `CODEX_API_KEY`
  - `cli-antigravity`: `ANTIGRAVITY_API_KEY`, `GEMINI_API_KEY`, `GOOGLE_API_KEY`
  - `cli-copilot`: `GITHUB_TOKEN`, `GH_TOKEN`, `COPILOT_GITHUB_TOKEN`
  - Host tokens (`HAISE_AUTH_TOKEN`, `AWS_*`, sibling provider keys) are stripped unconditionally.

---

## 5. Sandbox Backends & Fail-Closed Selection (`internal/execsec`)

1. **`DockerSandboxBackend` (`docker`):**
   - `Probe()` runs `docker info --format '{{.ServerVersion}}'` and checks whether a local OCI image (`HAISE_SANDBOX_DOCKER_IMAGE`) is configured and present locally via `docker image inspect` (network pulls disabled).
   - When configured and present, executes with `--rm --init --network=none --read-only --cap-drop=ALL --security-opt=no-new-privileges:true --pids-limit=128 --user=65534:65534`.
   - When unconfigured or missing locally, `Probe()` and `Execute()` fail closed with `ReadinessSandboxBlocker` (`SANDBOX_BLOCKER`).
2. **`LinuxNamespaceBackend` (`linux-ns`):**
   - Invokes `unshare --mount --uts --ipc --net --pid --fork --map-root-user` executing a **compile-time static POSIX shell bootstrap** (`linuxSandboxBootstrap`) receiving all parameters strictly as positional `argv` (`$1..$10 + "$@"` — zero string interpolation).
   - Mounts only curated read-only toolchain roots (`/usr`, `/bin`, `/sbin`, `/lib`, `/lib64`, `/go`, `/etc/ld.so.cache`, `/etc/alternatives`, and optional `/opt/{pyenv,nvm,cargo,rustup}` — explicitly excluding `/opt/antigravity`, `/home/*`, `/etc/passwd`, `/var/run/docker.sock`).
   - Mounts task workspace at `/workspace` (remounted `ro` when `ReadOnlyWorkspace: true`), mounts private ephemeral `tmpfs` (`128m`, `nodev,nosuid`) at `/tmp`, binds `/dev/{null,zero,urandom}`, executes `pivot_root`, mounts private `/proc`, unmounts `/old_root`, mounts a Go binary-hashed read-only pre-built Go stdlib cache stored under a user-private `0700` parent (`~/.cache/haise/go-stdcache-v2-<sha256[:12]>`, with UID-scoped fallback) as `lowerdir` beneath a per-run `overlayfs` `/tmp/gocache` for Go ops, restores curated `PATH`, clears `OLDPWD`/`ORIG_PATH`, and drops privileges via nested:
     `unshare --user --map-user=65534 --map-group=65534 -- setpriv --no-new-privs --inh-caps -all --ambient-caps -all -- prlimit --data=2GiB --cpu=120s --fsize=128MiB --nofile=256`.
   - Process-group cancellation (`Setpgid: true`) kills `-pid` (`SIGKILL`) and reaps the `CLONE_NEWPID` tree on context timeout or task pause/cancel.
   - Live `Probe()` executes an end-to-end minimal namespace + `pivot_root` + privilege-drop test rather than trusting binary presence alone.
3. **`UnavailableBackend` & `AutoSelectBackend`:**
   - `AutoSelectBackend` evaluates `docker`, then `linux-ns`, returning `UnavailableBackend` (`ErrSandboxBlocker`) if neither is ready — **never falling back to unsandboxed host execution**.
4. **`TrustedFixtureBackend` (`fixture`):**
   - Strictly rejects any `TrustClass != TrustSyntheticFixture` both in `ValidateAndResolve` and inside `TrustedFixtureBackend.Execute`.

---

## 6. Store Schema v3 & Evidence Integrity

- **`internal/store/migrations.go` (`migrateV3`):** Adds `attempt`, `lease_token`, `plan_hash`, `operation_id`, `spec_sha256`, `execution_backend`, and `blocked` columns to `evidence` and sets `schema_version = '3'`.
- **`SaveEvidenceFenced` (`internal/store/sqlite.go`):** Rejects `ev.Blocked && ev.Verified` unconditionally with `store.ErrInvalidEvidence`, enforces valid monotonic `lease_token`, and emits audit fields in `"evidence.recorded"`.
- **`ApproveTaskBound` (`internal/store/sqlite_p2.go`):** Orders latest evidence by `ORDER BY created_at DESC, rowid DESC LIMIT 1`, requiring `blocked = 0 AND verified = 1`, matching `ArtifactHash`, matching `BaselineCommit`, and corroborating `PlanHash`.
