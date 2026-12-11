# swarm-backup: Tasks

Status: **DRAFT, awaiting approval**. Tick `[x]` when the task is done **and** its verification step passed. Update `requirements.md`/`design.md` before the code when something changes.

## Implementation tasks

### Foundation
- [ ] **T1** Repo skeleton: Go module, `cmd/sb`, `cmd/sb-manager` (stub), `internal/` layout, Makefile targets (`test`, `lint`, `build`, `integration`), golangci-lint config, pinned Go version and dependency versions, Renovate config. *Req:* R19.2. *Verify:* `make lint test build` passes in CI (amd64); `GOARCH=arm64 go build ./...` succeeds; Go/dependency versions are pinned in Renovate-updatable form.
- [ ] **T2** CI workflow (amd64 runners only): unit and integration tests, multi-arch image build with buildx via Go cross-compilation (no QEMU), ELF arch check of every binary in each image variant, push to ghcr on `main`/tags, release static `sb` binaries for linux/amd64, linux/arm64 and darwin/arm64. All actions pinned by SHA. *Req:* R19.1–R19.4. *Verify:* workflow run green; `docker manifest inspect` shows both arches; ELF check fails on a deliberately wrong-arch binary; release contains all three artifacts.
- [ ] **T3** Structured logfmt logging, error classification, bounded exponential retry/backoff and timeout helpers. *Req:* R18.1–R18.3. *Verify:* unit tests for log fields/format, classification, backoff bounds and deadlines on Docker, restic/S3, alert and manager API calls.
- [ ] **T4** Secret loading + redaction; all components use the same shared S3 credentials, with no restricted-agent credential scheme. *Req:* R12.1–R12.3. *Verify:* tests confirm required values are loaded from secret files and never appear in logs/errors/alerts/tags/argv; stack review confirms the shared S3 credential set.
- [ ] **T5** Config: env parsing, defaults, label parsing and validation. Labels are the only per-target configuration; do not add a central targets file. *Req:* R1.1–R1.3, R1.5, R1.7, R4.1. *Verify:* table-driven unit tests incl. invalid values; manual design review confirms labels-only configuration.
- [ ] **T6** Snapshot scheme: tag building/parsing, path scheme, `labels` tag codec. *Req:* R2.1–R2.3, R2.5. *Verify:* unit tests (round-trip, tag charset).
- [ ] **T7** restic wrapper: env construction (`RESTIC_PASSWORD_FILE`, `AWS_*`, optional `-o s3.*`), JSON output parsing, exit-code mapping; use restic's concurrency defaults. *Req:* R18.2. *Verify:* unit tests with a fake restic binary.
- [ ] **T8** Agent read-only Docker interface + allow-list test; keep job Docker access node-local and operation-specific, with volume write methods isolated to relabel. *Req:* R16.2. *Verify:* unit test fails if the agent references a non-allowed client method; job tests enforce its operation-specific interface.
- [ ] **T9** Alerts: Shoutrrr client (delivery URL, bounded retry), failure-only policy. Notify on failed backup, skipped `stop` target, prune/check, restore, quiesce undo and recovery sweep; include target, node and error class where applicable. *Req:* R11.1, R11.2, R11.4. *Verify:* `httptest` cases cover each event, no success notification, bounded retry and delivery failure not failing the run.

### Agent
- [ ] **T10** Scheduler: cron + deterministic per-node jitter + single-run guard + heartbeat for `sb health`. *Req:* R4.1, R4.2, R4.7. *Verify:* unit tests with fake clock.
- [ ] **T11** Discovery: list local volumes, filter driver/opts, parse labels, skip invalid with alert, active-copy filter (running application container mounts it; ignore swarm-backup agent/job mounts) with `--include-inactive` bypass. *Req:* R1.1, R1.2, R1.5, R1.6, R4.8. *Verify:* unit tests with fake Docker (active, inactive, own/other backup jobs, stopped container, other volume).
- [ ] **T12** Backup run: sequential per-target restic backups; read-only source, no symlink following, `--one-file-system`, excludes, metadata-only handling of sockets/FIFOs/device nodes, continue on failure, verify source filesystem identity before and after copying with forget on post-check mismatch, run summary. A one-shot job can use a read-only named-volume proof mount; design and verify an equivalent identity proof for the scheduled agent before release. *Req:* R3.1–R3.5, R4.3–R4.5, R7.1. *Verify:* unit tests with fake restic/docker for flags, recursive/root-anchored exclusions, special entries and sequential execution; integration tests for the scheduled agent's wrong-root refusal before restic, valid aliases and post-check mismatch cleanup; manual check that crash-consistency caveat is documented.

### Integration harness
- [ ] **T13** Test harness: pinned dind swarm images (1 manager, 2 workers), pinned MinIO, image loading, helpers to deploy stack/run `sb`, teardown, and the isolation safeguards in design §14. *Req:* R19.2, R21.1. *Verify:* `make integration` brings up and tears down the cluster cleanly twice in a row; test image versions are Renovate-updatable.
- [ ] **T14** Fixture generator + manifest + comparer (byte content, entry type, uid/gid, modes incl. setuid/setgid/sticky, mtime, ACLs, xattrs incl. file caps, hardlinks, sparse files, symlinks, FIFO/device/socket metadata, empty dir, non-ASCII, volume-root metadata). Exclude source sockets from restore comparison; reject unexpected restored entries. *Req:* R5.1, R5.2. *Verify:* unit test: comparer detects deliberate differences in every preserved property.
- [ ] **T15** Integration: agent backup of a labeled volume; recursive/root-anchored excludes; a directory marked with `CACHEDIR.TAG` is backed up unless explicitly excluded; read-only source; wrong volume-root lookalike refused; symlink not followed; move a service from node A to B: the leftover copy on A is skipped as inactive despite backup-worker mounts, B continues the same history (parent continuity). *Req:* R2.4, R3.1–R3.5, R4.5, R4.8. *Verify:* integration test.

### Prune
- [ ] **T16** Prune service: unlock, per-target forget (retention from latest backup tag, `--keep-last 1`), safety-copy retention (configurable, default 30 days), prune, rotating `check --read-data-subset=n/N` (default N=30), stale + duplicate detection, alerts. Only prune may invoke `forget --prune`/`prune`. Duplicate requires at least two snapshots per node in the staleness window with different creation times. *Req:* R6.1–R6.5, R10.3, R13.2, R13.3. *Verify:* unit tests for retention, rotation and duplicate boundaries; allow-list/code-path test ensures only prune invokes `forget --prune`/`prune`; integration: two targets with different retention keep their own history and a one-run move overlap does not flag duplicate.
- [ ] **T17** Lock interplay: agent backup during prune waits and then succeeds. *Req:* R6.6. *Verify:* integration test.

### CLI and jobs
- [ ] **T18** Job framework: restricted service spec builder (single-replica service with restart disabled, pin, secrets, networks, caps, labels), JSON-lines protocol with task-specific results, log follower, immutable-ID monitoring and ownership-checked cleanup on completion or cancellation, `sb jobs gc`, exit codes. Support local Docker sockets, Docker contexts and SSH hosts as described in design §8.1. Manual cleanup removes only recognized, old, finished single-task jobs. This is not an exactly-once guarantee; use independent idempotency and locking. *Req:* R18.4. *Verify:* unit tests (spec builder, protocol, cleanup and exit codes); integration: a no-op job round-trip; verify context and SSH connections against an isolated test manager.
- [ ] **T19** `sb init`, `sb ls`, `sb snapshots`, `sb status` (swarm + direct mode). *Req:* R10.1–R10.4, R20.3. *Verify:* integration tests for both modes; `sb init` twice is a no-op.
- [ ] **T20** `sb backup now` incl. `--include-inactive`. *Req:* R4.6, R4.9. *Verify:* integration test.
- [ ] **T21** `sb restore`: preflight (service refs; refuse unless `--force` or `--quiesce`; snapshot selection incl. duplicates), job (volume creation with labels, local checks, empty check, safety copy, restore with `--sparse --verify`, overwrite+delete, root metadata, verification), dry-run, move reminder. *Req:* R8.1–R8.10, R8.12, R8.13, R13.4. *Verify:* unit tests for preflight; integration for each refusal and success path.
- [ ] **T23** `sb forget-target`. *Req:* R6 (retired targets). *Verify:* integration test.
- [ ] **T24** `sb relabel`: preflight, job A (local check, backup with new labels, confirm snapshot, remove + re-create volume), job B (restore + verify), recovery hint on failure. *Req:* R1.4. *Verify:* integration: opt in an unlabeled volume and change retention on a labeled one, content and metadata identical afterwards; injected failure after remove prints a working restore command.

### Packaging and docs
- [ ] **T25** Dockerfiles: `swarm-backup` (scratch + sb + checksum-verified static restic per arch + CA), `swarm-backup-manager` (scratch + sb-manager + embedded CA/tzdata). Pin base images and restic versions in Renovate-updatable form. *Req:* R15.1, R19.1, R19.2. *Verify:* CI build and native amd64 version checks; inspect all image binaries for the correct ELF architecture in CI; run arm64 version checks on the mixed-architecture test cluster.
- [ ] **T26** `backup-stack.yml` (agent, prune, manager, networks, secrets, configs, caps, read-only, tmpfs, cache volume, documented placeholders; no socket proxy). *Req:* R12.1, R16.1, R17.3, R20.1. *Verify:* integration harness deploys it unmodified (placeholders via env); every placeholder is documented and no socket proxy is used.
- [ ] **T27** README: setup (common host bind-mount alias for different Docker data roots/disks, mount persistence and startup ordering) and opt-in examples (stack labels, `docker volume create --label`, `sb relabel`, including its Swarm manager socket requirement and `--node` target), crash-consistency caveat, fidelity limits, volume-pruning safety, socket blast radius, shared S3 key risk + bucket versioning, active-copy rule, memory guidance, runbooks (whole target on new node, planned move, everything-is-gone bootstrap incl. S3 on the same swarm), limitations + offsite copy. *Req:* R5.3, R7.1, R13.1, R16.3, R17.4, R20.2. *Verify:* M: each runbook followed once on the test cluster; notes recorded in `docs/runbook-validation.md`.

### Gate tests
- [ ] **T28** Cross-node restore test: back up on node A, restore on node B, full manifest comparison. *Req:* R21.2, R5.1, R5.2. *Verify:* integration test passes.
- [ ] **T29** Manual cross-arch restore check on a mixed cluster: amd64 → arm64 and arm64 → amd64, using the manifest comparer. *Req:* R21.3, R8.10. *Verify:* M: result recorded in `docs/runbook-validation.md`.
- [ ] **T30** Cross-cutting rerun safety: inject interruption at critical points and rerun backup, prune, restore/relabel and job operations; ensure retries do not corrupt data or produce unsafe duplicate/destructive effects. *Req:* R18.5. *Verify:* integration/failure-injection tests cover each operation's externally visible side effects and a safe rerun.

> **Release gate:** T28 passes in CI and the T29 manual check is recorded.

### Manager, leases and quiescing

- [ ] **T31** Manager Docker interface + allow-list test. *Req:* R15.6. *Verify:* unit test.
- [ ] **T32** Lease state machine (in memory): TTL, renew, max, per-target mutex, global semaphore, idempotency, refcounts. *Req:* R14.6, R14.11–R14.13. *Verify:* unit tests with fake clock.
- [ ] **T33** Quiesce/undo against Docker at service level only (never container stop/kill): find consuming services by volume mount source; accept only `stop` consistency targets; persist pre-quiesce state in labels before changes; scale-to-0, global constraint, wait-for-terminal with timeout + rollback, exact-state restore, spec-drift detection, own-service refusal. *Req:* R7.2, R14.1–R14.5, R14.7, R14.10, R14.14, R14.15. *Verify:* unit tests with fake Docker for every state transition, timeout/rollback and refusal path.
- [ ] **T34** Expiry handling + recovery sweep (startup + periodic). *Req:* R14.8, R14.9. *Verify:* unit tests.
- [ ] **T35** HTTP API, bearer auth (constant time), `/healthz`, `sb-manager health`, structured logs, alerts. *Req:* R15.3, R15.4, R18.1. *Verify:* unit tests (`httptest`).
- [ ] **T36** Integration: replicated and global consumers are stopped and restored, and global tasks on other nodes are **not** restarted by the constraint change. *Req:* R14.3, R14.4. *Verify:* integration test (task IDs on other nodes unchanged).
- [ ] **T37** Agent `stop` mode: lease client, renew loop, local container check, always-release, fail-closed with alert if quiescing is unavailable. *Req:* R7.3–R7.6. *Verify:* unit + integration tests.
- [ ] **T38** `sb restore --quiesce` (lease held by the job). *Req:* R8.11. *Verify:* integration test.
- [ ] **T39** Stack: manager service (manager socket, UID 65532 + socket GID, read-only, cap_drop ALL), encrypted `sb-control` joined only by agent, manager and jobs, `sb-manager` DNS alias, token secret. *Req:* R15.2, R15.5. *Verify:* integration harness deploys it; `docker inspect` shows user/caps/read-only and network membership; agent and restore job reach the manager using its default URL.
- [ ] **T40** Failure injection: agent killed mid-lease; manager killed mid-quiesce; redeploy during window; manager unreachable. *Req:* R21.4, R14.8, R14.9, R7.5, R7.6. *Verify:* integration tests assert services return to their previous state and alerts fire (Shoutrrr captured by a test server).
- [ ] **T41** README documentation for `stop` mode, manager blast radius, failure behaviour. *Req:* R16.3. *Verify:* M review.

## Done criteria
- Every AC in `requirements.md` maps to a ticked task whose verification passed.
- No TODOs in `docs/spec/`.
- Runbooks followed end-to-end once (T27).
