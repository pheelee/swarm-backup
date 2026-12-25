# swarm-backup: Requirements

Status: **DRAFT, awaiting approval**
Scope: v1 = named local volumes only, including the manager, `stop` consistency and `--quiesce`. Restores operate on whole volumes; file-level restore is out of scope.

Conventions
- EARS patterns: *Ubiquitous* ("The system shall…"), *Event* ("When…"), *State* ("While…"), *Unwanted* ("If…, then…"), *Optional* ("Where…").
- "Target" = one named local Docker volume opted in for backup. Identity `volume:<name>`.
- "Agent", "manager", "prune service", "job", "CLI" refer to components defined in `design.md`.
- Every acceptance criterion (AC) is verified by a test (U = unit, I = integration, F = failure-injection) or a documented manual check (M). The verification type is given in brackets.

---

## R1 Opt-in and per-target configuration

- **R1.1** The agent shall treat a named local volume as a target only if its effective setting `enable` is `true`. [U, I]
- **R1.2** The agent shall read per-volume settings from Docker volume labels `backup.enable`, `backup.retention` (`<daily>/<weekly>`, e.g. `7/4`), `backup.consistency` (`crash`|`stop`, default `crash`), and `backup.exclude` (restic exclude patterns, separated by `;`). [U]
- **R1.3** Volume labels are the only per-target configuration (no central targets file). Labels are fixed when the volume is created. [M: design review]
- **R1.4** When an operator runs `sb relabel <volume> --node <node> --set <k=v>… [--unset <k>…]`, the system shall back up the volume's current content, re-create the volume with the new labels, restore the content and verify it. This also opts in existing unlabeled volumes. The preconditions of R8.4/R8.5 apply. If any step fails after the volume was removed, the system shall report the snapshot ID so the content can be restored with `sb restore`. [I]
- **R1.5** If a label or config value is invalid (unknown consistency, malformed retention, bad exclude pattern), then the agent shall skip that target, log the reason and send an alert, and continue with the other targets. [U]
- **R1.6** The agent shall ignore volumes whose driver is not `local`, and volumes created with `local` driver options that mount a remote filesystem (`type` set to `nfs`, `cifs` and the like). [U]
- **R1.7** The default retention shall be `7/4`, overridable through agent configuration or a volume label. The default consistency shall be `crash`, overridable through a volume label. [U]

## R2 Target identity and snapshot scheme

- **R2.1** The system shall identify a target as `volume:<name>`, independent of the node it lives on. [U]
- **R2.2** The agent shall mount the host volume root at a fixed in-container path so every snapshot of a target has the same path on every node: `/source/volumes/<name>/_data`. [U, I]
- **R2.3** The agent shall tag every snapshot with the target identity, the node hostname, the volume creation time and the effective retention/consistency settings, using the exact scheme in design §5. [U]
- **R2.4** When a target is backed up on a different node than its previous snapshot, restic shall use the previous snapshot as parent, so one continuous history exists per target. [I]
- **R2.5** The identity scheme shall keep the `<kind>:` prefix so other kinds (e.g. `bind:`) can be added later without changing existing snapshot tags or paths. [M: design review]

## R3 Filesystem rules

- **R3.1** The agent shall mount the host volume root read-only and shall not modify any source data. [I]
- **R3.2** The agent shall not follow symlinks; restic shall store them as symlinks. [I]
- **R3.3** The agent shall not cross filesystem boundaries inside a target (`--one-file-system`). [U: argument construction; M: documented]
- **R3.4** The agent shall never read the content of sockets, FIFOs or device nodes. They are stored as metadata-only entries; the design documents how restore treats them. [I]
- **R3.5** The agent shall apply per-target exclude patterns (R1.2), scoped within the volume: unanchored patterns match at any depth; a leading `/` anchors a pattern to the volume root. It shall not automatically exclude directories marked with `CACHEDIR.TAG`. [I]

## R4 Scheduling and execution

- **R4.1** The agent shall run backups on a cron schedule, daily (`0 2 * * *`) by default, configurable. [U]
- **R4.2** The agent shall add a per-node start offset, derived deterministically from the node ID, within a configurable window (default 60 min). [U]
- **R4.3** The agent shall process the targets on its node sequentially. [U]
- **R4.4** If one target fails, then the agent shall continue with the remaining targets and report every failure. [U, I]
- **R4.5** Before copying, the agent shall verify that its configured source directory is the actual Docker volume, not merely a directory with the expected name. When a copy finishes, it shall recheck source filesystem identity and that the volume still exists with the same creation time. If any post-check fails, then it shall forget the new snapshot, mark the run failed and alert. [U, I]
- **R4.6** When an operator runs `sb backup now [--node N] [--target T]`, the system shall run the backup immediately on the selected nodes with the same rules as a scheduled run. [I]
- **R4.7** If a scheduled run starts while the previous run on the same node is still active, then the agent shall skip the new run and log it. [U]
- **R4.8** (Active copy) The agent shall back up a target only if at least one running application container on its node mounts the volume; mounts held only by swarm-backup agents/jobs shall not count. Opted-in volumes that no running application container uses (e.g. a leftover copy after a service moved to another node) shall be skipped without an alert and counted as `inactive` in the run summary. Consequence: a target whose service is scaled to 0 everywhere is not backed up and becomes stale (R10.3). [U, I]
- **R4.9** `sb backup now --target <t> --node <n> --include-inactive` shall back up the target on that node even if it is inactive (e.g. a final backup before deleting a leftover copy, or a stopped service). [I]

## R5 Fidelity

- **R5.1** Backup followed by restore shall preserve: file content (byte-identical), numeric UID/GID, mode bits including setuid/setgid/sticky, extended attributes (including POSIX ACLs, `user.*` and `security.capability`), hardlinks within a target, sparse files (as sparse), symlinks, and mtime. [I]
- **R5.2** The ownership, mode and mtime of the volume root (`_data`) shall be restored too. [I]
- **R5.3** The README shall list what is not preserved (at least: ctime, atime, inode numbers, SELinux labels unless the restore runs with suitable privileges, `trusted.*` xattrs, sockets) and why. [M]

## R6 Retention, prune and integrity check

- **R6.1** The prune service shall apply retention per target. Each target's daily/weekly values come from the retention tag of its most recent snapshot. [U, I]
- **R6.2** Retention shall group snapshots by target, so targets never affect each other's history. [U, I]
- **R6.3** Safety-copy snapshots (R8.7) shall be kept for a configurable period (default 30 days), separate from normal retention. [U]
- **R6.4** Only the prune service shall run `forget --prune`/`prune`. Agents, jobs and the CLI shall never run them. [U: code path; M]
- **R6.5** The prune service shall run `restic check --read-data-subset=<n>/<N>` on schedule, rotating `n`, so all data is read once every `N` runs (default N = 30, daily). [U]
- **R6.6** While prune holds the exclusive repository lock, agents shall wait for the lock (bounded, default 30 min) instead of failing at once. [I]

## R7 Consistency modes

- **R7.1** In `crash` mode the agent shall copy the live filesystem. The README and design shall state that this is not a point-in-time snapshot and that databases then depend on crash recovery, which is not guaranteed. [M]
- **R7.2** The system shall never use container-level stop/kill to quiesce; quiescing happens only at Swarm service level. [U: code path review; M]
- **R7.3** If a target has consistency `stop` and quiescing is not available, then the agent shall skip the target and send an alert. It shall never back it up live. [U]
- **R7.4** In `stop` mode the agent shall obtain a lease (R14) before copying and release it afterwards, whatever the backup result. [I, F]
- **R7.5** Before copying in `stop` mode, the agent shall check through its node-local Docker API that no container on its node mounts the target. If one does, then it shall abort, release the lease and alert. [I, F]
- **R7.6** If the manager cannot be reached or refuses the lease, then the agent shall skip the target and alert (fail closed). [F]

## R8 Whole-target restore

- **R8.1** When an operator runs `sb restore volume:<name> --node <node> [--snapshot <id>] [--as <newname>] [--dry-run] [--overwrite] [--safety-copy] [--force] [--quiesce]`, the CLI shall launch a one-shot Swarm job pinned to `<node>` that restores the target there. [I]
- **R8.2** If the destination volume does not exist on that node, then the job shall create it as a `local` volume carrying the target's backup labels from the snapshot. [I]
- **R8.3** When the restore completes, the job shall verify file content against the snapshot (restic `--verify`) and check that every entry's type, size, ownership, mode, mtime and link target match the stored snapshot tree metadata, and shall report the result. [I]
- **R8.4** If any Swarm service with desired replicas > 0 (or a global service) references the destination volume name, then the CLI shall refuse, unless `--force` or `--quiesce` is given. [U, I]
- **R8.5** If a container on the destination node mounts the destination volume, then the job shall refuse, unless `--force`. [I]
- **R8.6** If the destination volume exists and is not empty, then the job shall refuse unless `--overwrite` is given or `--as` names a new, empty volume. [I]
- **R8.7** Where `--safety-copy` is given together with `--overwrite`, the job shall first back up the current content as a snapshot tagged `kind=safety` and only then overwrite. [I]
- **R8.8** With `--overwrite`, the result shall exactly match the snapshot (extra files deleted). [I]
- **R8.9** With `--dry-run`, the system shall report what it would do (node, volume, snapshot, size, precondition results) and change nothing. [I]
- **R8.10** Restore shall work when the snapshot was taken on another architecture (amd64 → arm64, arm64 → amd64). [M: manual check on a mixed-arch cluster, recorded in `docs/runbook-validation.md`]
- **R8.11** With `--quiesce`, the restore job shall hold a lease (purpose `restore`) for the whole restore. [I, F]
- **R8.12** If snapshots of a target come from more than one node within the staleness window (R13.3) and neither `--snapshot` nor `--from-node` is given, then the CLI shall refuse and list the candidates per node. [U]
- **R8.13** When `--snapshot` is not given, the system shall restore the newest `kind=backup` snapshot of the target. [U]

## R10 Listing and health

- **R10.1** `sb ls` shall list every target in the repository with: last successful backup time, node, size, snapshot count, consistency mode and a stale flag. [I]
- **R10.2** `sb snapshots <target>` shall list that target's snapshots with ID, time, node, kind and size. [I]
- **R10.3** The system shall flag a target as stale when its newest `kind=backup` snapshot is older than a configurable threshold (default 36 h). [U]
- **R10.4** `sb status` shall exit non-zero when any target is stale or flagged duplicate (R13.3). [U]

## R11 Alerts

- **R11.1** The system shall send a Shoutrrr notification on every failed backup, skipped `stop` target, prune, check, restore, quiesce undo, or recovery-sweep action, including target, node and error class. [U, I]
- **R11.2** The system shall send no Shoutrrr notification on success. [U]
- **R11.4** Every component shall retry alert delivery with a bound; a failed alert delivery shall be logged and shall not fail the run. [U]

## R12 Secrets

- **R12.1** The repository password, S3 credentials, Shoutrrr delivery URL and manager API token shall come from external Swarm secrets mounted as files. [M: stack review, I]
- **R12.2** No component shall write secret values to logs, alerts, error messages, snapshot tags or process arguments (use env/files for restic). [U: redaction tests]
- **R12.3** All components that need S3 shall use one shared set of S3 credentials with full read/write access to the repository prefix. Restricted agent credentials are deferred (design §11). [M]

## R13 Volume-pruning safety and drift

- **R13.1** The README shall explain that a service scaled to 0 leaves its volumes unused, that `docker volume prune --all` deletes them, and shall give safe practice (no `--all`, or `--filter label!=backup.enable=true`). [M]
- **R13.2** The system shall flag a target as stale when its volume stops being backed up (deleted, node gone, service scaled to 0, agent broken), through R10.3. [U, I]
- **R13.3** The prune service and `sb status` shall flag a target as **duplicate** when, within the staleness window, its snapshots come from more than one node with different volume creation times (two *active* copies at once, e.g. a global service with per-node data, which v1 does not support), and the prune service shall alert. A short overlap during a planned move (one run each) shall not alert: the flag needs ≥ 2 snapshots from each node in the window. [U]
- **R13.4** After a successful restore with `--node`, if older snapshots of the target came from another node, the CLI shall remind the operator to remove or unlabel the old volume on that node. [U]

## R14 Quiesce protocol

- **R14.1** `POST /v1/quiesce {target, node_id, purpose, request_id}` shall return `{lease, ttl_seconds, max_until}` only after every task of every consuming service on that node has reached a terminal state. [I]
- **R14.2** The manager shall find consuming services by volume mounts whose source equals the volume name. [U]
- **R14.3** For a replicated service, the manager shall save the current replica count in a service label and scale to 0. [U, I]
- **R14.4** For a global service, the manager shall add a placement constraint `node.id!=<node_id>`, record the change in a service label, and leave tasks on other nodes running. [I]
- **R14.5** The manager shall store all pre-quiesce state as service labels before changing the service, so the state survives a manager restart. [U, F]
- **R14.6** `POST /v1/renew {lease}` shall extend the lease by the TTL (default 90 s, renew every 30 s), never past the hard maximum (default 4 h). [U]
- **R14.7** `POST /v1/release {lease, result}` shall restore exactly the saved state whatever `result` is; a failed result only triggers an alert. [U, I]
- **R14.8** When a lease expires or reaches its maximum, the manager shall restore the services itself and alert. [U, F]
- **R14.9** When the manager starts, and periodically (default 60 s), a sweep shall restore every service that carries quiesce labels for a lease that is not active, and alert. [U, F]
- **R14.10** If a service's spec changed outside the manager during a lease (its spec fingerprint or recorded labels no longer match), then on release the manager shall not overwrite the change; it shall remove only its own labels where still present and alert. Service version indexes are used for compare-and-swap writes, not as predictable counters. [U, F]
- **R14.11** Leases shall be refcounted per service: a service touched by several leases is restored only when the last one ends, and each global-service constraint is removed only by the lease that added it. [U]
- **R14.12** At most one lease per target shall exist at a time (409 otherwise). A configurable global limit on concurrent leases (default 2) shall apply (429 + `Retry-After`). [U]
- **R14.13** Repeated calls with the same `request_id` or lease shall be idempotent. [U]
- **R14.14** If consuming tasks do not stop within the scale-down timeout (default 5 min), then the manager shall restore the services, return an error and alert. [U, F]
- **R14.15** The manager shall act only on services that consume a target whose effective consistency is `stop`, as stated by the agent. It shall never act on swarm-backup's own services (label `swarm-backup.component`) and shall offer no generic command execution. [U]
- **R14.16** `POST /v1/quiesce/preview {target, node_id, purpose, consistency, request_id}` shall return the current service impact and refusal conditions without reserving a lease or changing Swarm state. Actual acquisition shall independently repeat every check; preview does not reserve capacity or guarantee the later request. [U]
- **R14.17** `POST /v1/lease {lease}` shall return active lease metadata and affected service IDs only for a valid current lease. It shall not renew or otherwise change the lease. [U]

## R15 Manager runtime and security

- **R15.1** The manager shall be a single static Go binary (`CGO_ENABLED=0`) in a `FROM scratch` multi-arch image with embedded CA certificates and tzdata. [M: Dockerfile, CI]
- **R15.2** The manager shall run as a non-root numeric UID, with the Docker socket's GID as primary group, a read-only root filesystem and all capabilities dropped. [M: stack review, I]
- **R15.3** `sb-manager health` shall be the container health check. [I]
- **R15.4** Every API call shall need `Authorization: Bearer <token>`, compared in constant time against the Swarm secret. [U]
- **R15.5** The manager API shall listen only on a dedicated encrypted overlay network joined by agents, restore jobs, the UI action service, and the manager. The UI shall use the manager API only for fixed quiesce preview/acquire/inspect/release calls through the `sb` CLI; it shall not expose a generic manager proxy. [M: stack review]
- **R15.6** The manager shall use only the Docker API calls listed in design §9.3, enforced by a wrapper interface and a unit test. [U]

## R16 Docker API access

- **R16.1** No component shall use a Docker socket proxy. Components that need the Docker API bind-mount their own node's `/var/run/docker.sock`. [M]
- **R16.2** The agent shall use only read-only Docker API calls (design §9.1), enforced by a wrapper interface and a unit test. [U]
- **R16.3** The README shall document that a socket mount (even `:ro`) gives full API access, and the blast radius of each component. [M]

## R17 Resource limits

- **R17.3** Each node shall use a persistent restic cache volume. [M: stack]
- **R17.4** The README shall document expected memory use, including considerations for small arm64 nodes. [M]

## R18 Logging, errors, retries

- **R18.1** All components shall write structured logfmt logs to stdout, with `target`, `node`, `lease`, `run_id` fields where they apply. [U]
- **R18.2** Errors shall be classified as `transient` or `permanent`. Only transient errors are retried, with bounded exponential backoff. [U]
- **R18.3** Every external call (Docker API, restic, S3, Shoutrrr, manager API) shall have a timeout. [U]
- **R18.4** CLI and job exit codes shall follow the table in design §8.3. [U]
- **R18.5** Aborting any run at any point and running it again shall be safe (idempotent). [I, F]

## R19 Build, multi-arch and release

- **R19.1** Images shall be built for `linux/amd64` and `linux/arm64` and pushed to ghcr.io by GitHub Actions running on amd64 only. arm64 binaries are produced by Go cross-compilation (`GOARCH=arm64`), without QEMU. [M: CI]
- **R19.2** All versions (Go, restic, base images, actions, test images) shall be pinned in a form Renovate can update (digests or exact versions with Renovate annotations). [M]
- **R19.3** Release artifacts shall include static `sb` binaries for linux/amd64 and linux/arm64. [M: CI]
- **R19.4** Unit tests shall run on amd64 in CI. Integration tests shall run on an isolated amd64 test daemon before release, outside GitHub Actions. CI shall check that each image's arm64 variant contains arm64 ELF binaries for `sb`/`sb-manager` and restic. [M: CI and isolated test]

## R22 Web UI

- **R22.1** The system shall provide a separate read/write UI service named `swarm-backup-ui` as a Swarm service. The Go backend shall serve static HTML, CSS, and vanilla JavaScript assets; the service shall require no Node runtime or frontend framework at runtime. It shall use no application database and shall persist no repository, snapshot, target, node, session, or audit data. [M, U]
- **R22.2** The UI shall be accessed behind an external HTTPS reverse proxy and shall reject requests without a valid authenticated OIDC session. It shall support standards-compliant OIDC authorization-code discovery, exact issuer/client/redirect configuration, secure state and nonce validation, `HttpOnly`/`Secure`/`SameSite=Lax` session cookies, and logout. A session shall expire when the provider-issued session or token lifetime expires; no persistent or remember-me session shall be provided. [U]
- **R22.3** The UI shall read a configured OIDC named-role claim and map exact configured role values to `Viewer`, `Operator`, and `Admin`. A user shall receive no UI role if no configured role value matches. Role matching shall be exact and case-sensitive. Claims shall be evaluated at session start only. [U]
- **R22.4** `Viewer` shall have read-only access. `Operator` shall be allowed to run backup-now, restore, relabel, and quiesce actions. `Admin` shall additionally be allowed to forget a target, prune now, and release an existing quiesce lease. No role shall permit an action outside this matrix. [U]
- **R22.5** Before a write action, the UI shall display the full existing CLI preflight/result applicable to that action, including target, node, snapshot, confirmation-impact summary, and every refusal or precondition. A write request shall proceed only after a modal checkbox acknowledgment and the server's independent role/preflight verification. [U, I]
- **R22.6** The UI shall execute every write through the existing `sb` Swarm-mode CLI/job implementation, not by directly mutating Docker or repository state. It shall not accept arbitrary CLI arguments or repository URLs. [U, I]
- **R22.7** The UI backend shall use the existing repository password and S3 credentials exposed to Swarm components. The CLI action runtime shall also receive only the existing manager API token and alert-delivery secret required by its fixed quiesce/prune commands. [M]
- **R22.8** The UI shall send no automatic repository polling or background refresh. Each view shall refresh only by explicit user action, and shall display the UTC time of the last successful refresh and a stale-cache indicator for unavailable or expired cached data. [U]
- **R22.9** The UI shall expose the following read-only API resources and exact routes:
  - `GET /api/v1/session` — authenticated user's display name, initials, role, and validated HTTPS OIDC `picture` URL when present; do not return the OIDC subject or tokens.
  - `GET /api/v1/status` — repository, target, stale, duplicate, last-data-check and refresh status.
  - `GET /api/v1/targets` — target summary list.
  - `GET /api/v1/targets/{target}` — target detail.
  - `GET /api/v1/targets/{target}/snapshots` — snapshot timeline.
  - `GET /api/v1/snapshots/{id}` — snapshot detail.
  - `GET /api/v1/nodes` — node list and health.
  - `GET /api/v1/nodes/{node}` — node detail.
  - `GET /api/v1/repository` — repository summary.
  - `GET /api/v1/repository/check` — latest rotating-data-check status.
  - `POST /api/v1/actions/backup/preflight` — backup-now preflight.
  - `POST /api/v1/actions/backup` — execute backup now.
  - `POST /api/v1/actions/restore/preflight` — restore preflight.
  - `POST /api/v1/actions/restore` — execute restore.
  - `POST /api/v1/actions/relabel/preflight` — relabel preflight.
  - `POST /api/v1/actions/relabel` — execute relabel.
  - `POST /api/v1/actions/forget/preflight` — forget-target preflight.
  - `POST /api/v1/actions/forget` — execute forget target.
  - `POST /api/v1/actions/prune/preflight` — prune-now preflight.
  - `POST /api/v1/actions/prune` — execute prune.
  - `POST /api/v1/actions/quiesce/preflight` — quiesce preflight.
  - `POST /api/v1/actions/quiesce` — execute quiesce.
  - `POST /api/v1/actions/release/preflight` — release preflight.
  - `POST /api/v1/actions/release` — execute release.
  [U, I]
- **R22.10** API responses shall use JSON, UTC ISO 8601 timestamps, stable machine-readable status/error codes, and no raw secret values. `GET` requests shall require at least `Viewer`, `POST` preflight/action requests shall require the role in R22.4, and an unauthorized request shall return `403` without disclosing resources or action details. [U]
- **R22.11** API read failures shall return a redacted `502` or `503` as appropriate and shall preserve no repository data beyond a bounded in-memory cache. Explicit refresh shall replace or invalidate the relevant cached view. [U]
- **R22.12** Write responses shall report preflight refusal, running, completed, failed, or cancelled; transient failures may be offered for retry, but no automatic retry shall occur without a separate user request. UI write responses shall include run/job IDs and redacted result detail when available. [U, I]
- **R22.13** Every write request and write result shall be emitted as structured application logs containing OIDC subject, authenticated role, action, target where applicable, node where applicable, snapshot ID where applicable, run/job ID where applicable, and result/error class. No secret value or delivery URL shall be logged. [U]
- **R22.14** The UI shall show:
  - Repository status, stale-target count, duplicate-target count, target count, snapshot count, repository size, latest successful backup, and latest rotating data-check result.
  - Target summaries and details: target, latest backup, node, size, snapshot count, consistency, retention, stale/duplicate state, and active or inactive copy status.
  - A vertical snapshot timeline for the selected volume only, with the newest snapshot first. Each card shall show snapshot time, ID, node and kind when available, and Daily and/or Weekly retention labels only when those reasons are known. Selecting a card shall mark it as a prospective restore point without initiating a restore.
  - Node summaries and details: node identity, last heartbeat/agent run, Docker health if known, active target count, inactive target count, and recent failure state.
  - Full preflight and result details for every write action.
  [U, I]
- **R22.15** A write action modal shall display the target/node/snapshot impact and require an explicit checkbox acknowledgment before submission. Destructive actions (`forget`, `prune`, `release`) shall show a prominent warning and the modal may add no additional confirmation field. [U]
- **R22.16** Read operations shall use the existing restic/S3 timeout and lock behavior. The UI shall not expose arbitrary restic commands or arguments, repository locations, credentials, or raw environment values. [U]
- **R22.17** The UI service shall use a read-only root filesystem, drop Linux capabilities, and run as a non-root UID. It mounts the local Docker socket to run the fixed, allowlisted `sb` Swarm-mode operations in R22.6. A socket mount grants effectively unrestricted Docker/Swarm control despite read-only bind options or dropped Linux capabilities; deploy only for trusted administrators behind the configured OIDC role controls and HTTPS proxy, and document that compromise of the UI can compromise the Swarm. [M]

- **R22.18** The UI shall provide a responsive visual language with a persistent desktop navigation sidebar and a fixed bottom navigation bar on narrow screens, a clear content hierarchy, restrained accent colors, summary cards, status badges and readable data views. The user shall be able to select System, Light or Dark appearance; System shall be the default and shall follow changes to the operating system preference. An explicit selection shall persist in browser-local preferences. All themes shall retain readable contrast, visible keyboard focus and equivalent functionality. [U, M]
- **R22.19** Selecting a volume shall open a vertical timeline containing only that volume's currently existing snapshots, newest first. Each entry shall show its ID, creation time, node and kind when available, and labels for daily and/or weekly retention when those reasons are known. A snapshot can have both labels; a snapshot retained only for another reason or whose reasons are unknown shall not be mislabeled as daily or weekly. The timeline shall omit already removed snapshots and shall not display predicted prune dates. Selecting a snapshot shall only select a prospective restore point; it shall not initiate a restore. [U, I]
- **R22.20** Retention reasons shall be derived without mutation using the same target, snapshot-kind, grouping and retention rules as the prune service, including separate safety-copy rules. The result shall identify its evaluation time. If reasons cannot be evaluated, display `Not evaluated` rather than inferring them from age. Viewing, refreshing or selecting a timeline entry shall never delete snapshots, run `restic prune`, restore, or change repository data. [U, I]
- **R22.21** The selected volume view shall display the retention policy from its newest successful backup, or say it is unavailable. Explain the daily/weekly counts as calendar periods containing backups, that a snapshot can satisfy both rules, that the most recent backup is retained, and that safety copies use a separate policy. Explain the `backup.retention` volume label, fallback `SB_DEFAULT_RETENTION` (default `7/4`), and that changed settings take effect for pruning after a new successful backup records them. Each current snapshot shall show its backup time and retention reasons only; a volume-level explanation shall state that future availability and expiry are not guaranteed. Never invent an expiry date. [U, I]

- **R22.22** The authenticated header shall show the current page title without a redundant workspace label. `GET /api/v1/session` shall return only `{display_name, initials, role, picture_url}`. A user-avatar button shall open a menu containing the user's display name, role and a `POST /auth/logout` action. Use the OIDC `picture` claim only when it is an absolute HTTPS URL with no user information or fragment; browser image requests shall send no referrer. If no valid picture is available or it fails to load, show initials derived from the first/last name, or the first two characters of the preferred username, email, or subject in that order. Profile claims shall come only from the verified ID token and remain in the in-memory session; do not persist or log them. [U]
- **R22.23** The OIDC client secret shall be accepted either from `SB_OIDC_CLIENT_SECRET` or from the file named by `SB_OIDC_CLIENT_SECRET_FILE` (default `/run/secrets/sb_oidc_client_secret`). Setting both explicitly or supplying an empty secret shall fail startup without exposing the secret. When supplied via environment, it shall not be inherited by `sb` subprocesses. Documentation shall explain that environment values may be visible through Docker service inspection, and recommend the secret file for deployments that need stronger secret isolation. [U, M]
- **R22.24** The overview, volume list, and selected-volume timeline shall render snapshot metadata without waiting for raw-data size calculations. Unknown sizes shall be represented as `null`, not zero. The UI may request repository size once on opening or manually refreshing a view, but shall not poll. User-visible repository and snapshot hashes shall be abbreviated to at least eight characters, using longer prefixes when needed to distinguish snapshots in the same view. Full IDs shall remain unchanged in action requests and copyable technical details. [U, I]

## R20 Deployment and documentation

- **R20.1** `backup-stack.yml` shall define the agent (global), prune service, manager, overlay network(s), external secrets and configs, with every placeholder documented. [M]
- **R20.2** The README shall include setup (including a common host bind-mount alias for different per-node Docker data roots or disks, and required mount startup ordering), opt-in examples (stack-file volume labels, `docker volume create --label`, `sb relabel` for existing volumes), the active-copy rule, safe volume pruning, and runbooks: whole target on a new node, planned move, "everything is gone" bootstrap (including S3 running on the same swarm), and a limitations section with an offsite-copy recommendation. [M: each runbook followed once]
- **R20.3** `sb init` shall create the restic repository if it does not exist and do nothing if it does. [I]

## R21 Tests

- **R21.1** Integration tests shall use RustFS as the S3 stand-in and a multi-node Swarm built from docker-in-docker nodes. [I]
- **R21.2** The cross-node test shall back up on node A, restore on node B, and assert byte-identical content and preserved metadata (R5.1, R5.2). [I]
- **R21.3** Cross-architecture restore is not tested in CI (amd64-only runners). It shall be checked manually once per release on a mixed-arch cluster (backup on amd64 → restore on arm64 and the reverse) with the same manifest comparer as R21.2. [M]
- **R21.4** Failure injection shall cover: agent killed mid-lease, manager killed mid-quiesce, redeploy during the window, manager unreachable. [F]
