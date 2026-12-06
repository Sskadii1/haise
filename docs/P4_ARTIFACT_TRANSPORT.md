# HAISE P4 Source Bundle & Resumable Artifact Transport

## 1. Private Candidate Lineage & Git Bundle Transfer
- **Zero User-Repo Contamination (`TestP4_32`):** Remote workers never mount or mutate the user's working tree (`proj.RepoPath`). `CandidateManager.EnsureDependencyBaseCommit` integrates upstream completed children inside the control plane's private `<dataDir>/candidates/<parentID>` clone (`TestP4_33`).
- **Pinned Git Bundles (`CreateSourceBundle`):** Before leasing a child to a worker, `ClusterScheduler` resolves the child's exact dependency base SHA (`DependencyCandidateHash`, referencing completed parent outputs), creates an ephemeral tag (`refs/haise/bundle/<hash8>`), emits a single deterministic git bundle capped by `maxSourceBytes` (`64 MiB` default), computes `SourceBundleHash` (SHA-256), and cleans up temporary refs.
- **Worker Unpack:** Remote runner downloads `GET /api/v1/node/v1/assignments/{id}/source?lease_token=...`, verifies downloaded bytes against `SourceBundleHash` **before** executing `git fetch`, checks out the exact `DependencyCandidateHash` (or `BaselineCommit`), and executes its Intelligence turn + sandboxed verification cleanly in isolation.

---

## 2. Content-Addressed Resumable Chunked Upload (`PUT .../artifact`)
1. Runner computes canonical Git patch over changed authorized paths relative to assignment base commit, SHA-256 hashes it, and uploads chunks via `PUT /api/v1/node/v1/assignments/{id}/artifact`.
2. Control plane holds per-upload synchronization (`uploadMu`), tracks durable byte progress in `part` files (`0600`), validates `X-HAISE-Upload-Offset` against existing partial size (rejecting out-of-order resume offsets without losing valid committed prefix, `TestP4_31`), updates `node_assignments` transfer metadata fenced by `lease_token`, and atomically promotes to final artifact path when `X-HAISE-Upload-Final=true` matches `expectedSHA256`.
3. `AcceptRemoteResult` validates the uploaded regular file SHA-256 + `ArtifactManifest` (`haise.p4.artifact.v1`) + patch scope/safety rules, then enqueues a serialized `IntegrationItem` onto `Integrator` (preserving P3 3-way conflict detection, candidate verification, and bound approval).

---

## 3. Observed Transfer Telemetry (`devbox` Loopback Multi-Process)
- **`verify_p4a_e2e.sh` (4 scenarios, 8 assignments created):** `source_bytes_transferred = 5226 B`, `artifact_bytes_transferred = 2300 B`, `artifact_transfer_ms_last = 15.462 ms`.
- **`TestP4ControlledBenchmarkSuite` (4-child task per config, warm runs):** `source_bytes = 6144–6160 B`, `artifact_bytes = 6560 B`, `artifact_transfer_ms_last = 9.23–11.21 ms`.
