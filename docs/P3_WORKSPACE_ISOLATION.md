# HAISE V9 — Phase P3 Workspace Isolation & Containment Protocol

## 1. Guarantee: User Repository `main` Never Modified

Across every P3 run (including multi-worker parallel branches, diamond DAG merges, rework retries, and crashes):
1. `CandidateManager.EnsureCandidateRepo` creates a private clone (`git clone --no-hardlinks --quiet -- <userRepoPath> <candRepo>`) under `<dataDir>/candidates/<parentTaskID>/repo`, detached at `BaselineCommit`.
2. User workspace (`proj.RepoPath`) is treated strictly read-only for source cloning; neither HEAD nor working tree is touched (`TestP3_14`, `verify_p3_e2e.sh`).
3. Child execution worktrees are detached checkouts under `<dataDir>/workspaces/<parentTaskID>/<childID>-att<N>-lease<T>/wt`, checked out at either `BaselineCommit` (root tasks) or `refs/haise/depbase/<hash16>` (dependent tasks).
4. All internal Git invocations use `provider.NewHardenedGitCmd` (`-c core.fsmonitor=false -c core.hooksPath=/dev/null -c protocol.ext.allow=never`).

---

## 2. Read-Only & Scope-Authorized Enforcement

- **Authorized File Scope (`AuthorizedScope`):**
  - `validateRelScopeEntries` rejects absolute paths, `..` traversal segments, empty entries, and NUL bytes at graph materialization (`TestP3_17`).
  - After a worker turn completes, `ExtractAndValidateWorkerArtifacts` compares all modified, added, deleted, and untracked files in the child worktree against `child.AuthorizedScope` (`isPathAuthorized`).
  - Out-of-scope edits fail immediately with `mast.CodeUnauthorizedScopeChange` (`TestP3_15`), discard the diff without touching the candidate repo, and escalate the child.
- **Read-Only Children (`ExecutionPermissions.ReadOnly == true`):**
  - Any dirty working tree or untracked file on a read-only child (`exploration` / `independent_review`) triggers immediate escalation (`ErrUnauthorizedArtifactExtraction` / `mast.CodeUnauthorizedScopeChange`, `TestP3_18`) before any artifact extraction.

---

## 3. Symlink-Safe Immutable Artifact Extraction

Before any worker diff enters the integration queue (`CandidateManager.ExtractAndValidateWorkerArtifacts`):
1. Every changed/untracked path inside `wsPath` is checked with `os.Lstat` and `execsec.ValidateWorkspaceSubpath` to ensure zero symlinks or path-traversal targets (`ErrPathTraversal` / `ErrUnauthorizedArtifactExtraction`, `TestP3_16`).
2. Changed files are staged selectively in the detached child worktree (`git diff --binary HEAD`), excluding internal artifacts, written to `<dataDir>/candidates/<parentTaskID>/artifacts/<childID>-att<N>-lease<T>.patch` (`0600`), and SHA-256 hashed (`ArtifactHash`, plus `DiffHash` and per-file `ArtifactHashes`).
3. Before applying any queued patch onto the candidate repo, `readAndVerifyRegularFile` verifies via `os.Lstat` (regular file, not symlink) and recomputes SHA-256 against `item.ArtifactHash` (`ErrInvalidArtifact` on mismatch or tampering).

---

## 4. Sandbox & Provider Containment in Multi-Worker P3

- **Child Verification Commands:** Parsed via `execsec.ParseLegacyVerificationCommand`, mapped to `OperationID`, validated against banned toolchain flags & shell metacharacters, and executed via `ComputeProvider.RunSandboxed` (`AutoSelectBackend` -> `docker` or `linux-ns`, never host fallback). Unavailable sandbox returns `ErrSandboxBlocker` (`TestP3_36`); malicious verify command returns `ErrPolicyDenied` (`TestP3_37`).
- **Go Stdlib Cache Hardening (`linux-ns`):** User-private `0700` Go stdlib build cache under `~/.cache/haise/go-stdcache-v2-<hash>` with symlink rejection (`TestLinuxNamespaceProbeReportsPerProcessLimitScopeAndSymlinkCacheRejected`) and cross-process `syscall.Flock` serialization + per-container `overlayfs` `/tmp/gocache`.
- **External CLIs:** Live CLI providers fail closed unless explicit containment (`RequireContainment`) is configured without bypassing flags (`--dangerously-skip-permissions` / `--yolo` explicitly blocked, `TestP3_20`). Live external CLI execution remains `P3_BLOCKED` (`CONFIG_BLOCKER`) on `devbox`.

---

## 5. Test-Tampering Detection (`mast.DetectTestTampering`)

During artifact extraction/integration, test diffs touching `*_test.*` or test files without explicit test scope trigger `mast.DetectTestTampering` (`TestP3_19`) if they inject `t.Skip` / `pytest.mark.skip` / `.skip(` or reduce test definitions (`-func Test...` without replacement), escalating with `FM-3.6_TEST_TAMPERING`.
