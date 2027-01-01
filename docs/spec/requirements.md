# swarm-backup: Requirements

Status: **Approved**
Scope: Named local Docker volumes only, with a two-component architecture (**manager** and **agent**) communicating over **gRPC**, operations integrated into agents, and operator workflows served via the embedded **Web UI**. Restores operate on whole volumes; file-level restore is out of scope.

Conventions:
- EARS patterns: *Ubiquitous* ("The system shall…"), *Event* ("When…"), *State* ("While…"), *Unwanted* ("If…, then…"), *Optional* ("Where…").
- **Target**: one named local Docker volume opted in for backup. Identity `volume:<name>`.
- **Manager**: singleton Swarm service running the Web UI, HTTP API, gRPC control server, quiesce/lease coordinator, prune/check scheduler, repository read/admin operations, and alerts.
- **Agent**: global Swarm service running on every node, responsible for local volume discovery/inventory, scheduled and on-demand backups, whole-volume restores, and volume relabelling.
- Every acceptance criterion (AC) is verified by a test (`U` = unit, `I` = integration, `F` = failure-injection) or a documented manual check (`M`).

---

## R1 Opt-in, Volume Discovery, and Per-Target Configuration

- **R1.1** The agent shall treat a named local volume as a backup target only if its effective setting `backup.enable` is `true`. [U, I]
- **R1.2** The agent shall read per-volume settings from Docker volume labels `backup.enable` (`true`|`false`), `backup.retention` (`<daily>/<weekly>`, e.g. `7/4`), `backup.consistency` (`crash`|`stop`, default `crash`), and `backup.exclude` (restic exclude patterns separated by `;`). [U]
- **R1.3** Volume labels are the only per-target configuration (no central targets file). Docker volume labels are immutable after volume creation. [M: design review]
- **R1.4** The agent shall ignore unnamed/anonymous Docker volumes (volumes with the `com.docker.volume.anonymous` label or a 64-character lowercase hexadecimal name), volumes whose driver is not `local`, and `local` volumes whose driver options mount a remote filesystem (`type` set to `nfs`, `cifs`, and the like). [U]
- **R1.5** The agent shall discover and report to the manager **all** eligible local volumes on its node—both opted-in targets and unlabeled or disabled local volumes—including volume name, creation time, current `backup.*` labels, label validation status, and active/inactive consumer state, so operators can target any eligible local volume for relabelling in the Web UI. Volumes mounted exclusively by `swarm-backup.component` containers (such as `sb_cache` and `sb_check_status`) shall be excluded from inventory so they are never offered for onboarding or relabelling. [U, I]
- **R1.6** If a volume's `backup.*` label value is invalid (unknown consistency, malformed retention, invalid exclude pattern), then the agent shall skip that volume during backup, report the validation error in its inventory, log the reason, send an alert, and continue with other targets. [U]
- **R1.7** The default retention shall be `7/4`, overridable through runtime configuration or a volume label. The default consistency shall be `crash`, overridable through a volume label. [U]

## R2 Target Identity and Snapshot Scheme

- **R2.1** The system shall identify a target as `volume:<name>`, independent of the node it lives on. [U]
- **R2.2** The agent shall mount the host volume root read-only at a fixed in-container backup source path so every snapshot of a target has the same path on every node: `/source/volumes/<name>/_data`. [U, I]
- **R2.3** The agent shall tag every snapshot with the target identity, node hostname, volume creation time, effective retention/consistency settings, encoded backup labels, and source root metadata (`rootuid`, `rootgid`, `rootmode`, `rootmtime`) using the exact scheme in `design.md` §5. [U]
- **R2.4** When a target is backed up on a different node than its previous snapshot, restic shall use the previous snapshot as parent so one continuous history exists per target. [I]
- **R2.5** The identity scheme shall retain the `<kind>:` prefix so other kinds (e.g. `bind:`) can be added later without changing existing snapshot tags or paths. [M: design review]

## R3 Filesystem Rules

- **R3.1** During backup, the agent shall read only from the read-only host volume root mount (`/source/volumes`) and shall not modify any source data. [I]
- **R3.2** The agent shall not follow symlinks; restic shall store them as symlinks. [I]
- **R3.3** The agent shall not cross filesystem boundaries inside a target (`--one-file-system`). [U: argument construction; M: documented]
- **R3.4** The agent shall never read the content of sockets, FIFOs, or device nodes. They are stored as metadata-only entries; `design.md` documents how restore treats them. [I]
- **R3.5** The agent shall apply per-target exclude patterns (R1.2) scoped within the volume: unanchored patterns match at any depth; a leading `/` anchors a pattern to the volume root. It shall not automatically exclude directories marked with `CACHEDIR.TAG`. [I]

## R4 Scheduling and Backup Execution

- **R4.1** The agent shall run scheduled backups on a cron schedule, daily (`0 2 * * *`) by default, configurable. [U]
- **R4.2** The agent shall add a per-node start offset, derived deterministically from the node ID, within a configurable jitter window (default `60m`). [U]
- **R4.3** The agent shall process targets on its node sequentially. [U]
- **R4.4** If one target fails, then the agent shall continue with the remaining targets and report every failure. [U, I]
- **R4.5** Before copying, the agent shall verify via node mount information (`/proc/1/mountinfo`) that its configured source directory resolves to the actual Docker volume mountpoint, not merely a lookalike directory. After copying finishes, it shall recheck source filesystem identity, source inode, and that the volume still exists with the same creation time. If any post-check fails, then it shall forget the new snapshot (without pruning), mark the run failed, and alert. [U, I]
- **R4.6** When an authorized operator triggers a manual backup from the Web UI for selected node(s) and/or target(s), the manager shall dispatch the backup operation over gRPC to the corresponding agent(s), which shall execute it with the same safety rules as a scheduled run. [I]
- **R4.7** If a scheduled run starts while a previous scheduled run on the same node is still active, then the agent shall skip the new scheduled run and log it. [U]
- **R4.8** (Active copy) In scheduled runs and default manual runs, the agent shall back up a target only if at least one running application container on its node mounts the volume; mounts held only by `swarm-backup` containers shall not count. Opted-in volumes with no running application container on that node shall be skipped without an alert and counted as `inactive` in the run summary. [U, I]
- **R4.9** A manual backup triggered from the Web UI with `include_inactive` enabled shall back up the selected target on that node even if it is inactive. [I]

## R5 Fidelity

- **R5.1** Backup followed by restore shall preserve: file content (byte-identical), numeric UID/GID, mode bits including setuid/setgid/sticky, extended attributes (including POSIX ACLs, `user.*`, and `security.capability`), hardlinks within a target, sparse files (as sparse), symlinks, device-node major/minor numbers, FIFOs, and mtime. [I]
- **R5.2** The ownership, mode, mtime, and extended attributes of the volume root (`_data`) shall be restored and verified as well. [I]
- **R5.3** The README shall list what is not preserved (at least: ctime, atime, inode numbers, SELinux labels across differing host policies, `trusted.*` xattrs, sockets) and why. [M]

## R6 Retention, Prune, and Integrity Check

- **R6.1** The manager's prune component shall apply retention per target. Each target's daily/weekly values come from the `retention` tag of its newest `kind=backup` snapshot, keeping at least the most recent snapshot (`--keep-last 1`). [U, I]
- **R6.2** Retention shall group snapshots by target so targets never affect each other's history. [U, I]
- **R6.3** Safety-copy snapshots (R8.7) shall be kept for a configurable period (`SB_SAFETY_KEEP`, default `30d`), separate from normal retention. `SB_SAFETY_KEEP` shall be a positive whole number of hours or days (such as `12h` or `30d`) and shall be formatted with restic-compatible `--keep-within` units (`<N>d` or `<N>h`, never Go duration strings containing `m` or `s`). [U]
- **R6.4** Only the manager's prune component shall run `forget --prune` / `prune`. Agents shall never run `prune`. [U: code path; M]
- **R6.5** The manager shall run `restic check --read-data-subset=<n>/<N>` on schedule, rotating `n` continuously across UTC days so all data is verified once every `N` runs (default `N = 30`, daily), and shall persist the latest attempt's result, timestamp, and subset index so it survives manager restarts. [U, I]
- **R6.6** While prune holds the exclusive repository lock, agents shall wait for the lock (bounded by `SB_LOCK_WAIT`, default `30m`) instead of failing immediately. [I]
- **R6.7** An `Admin` shall be able to trigger repository initialization (`init`, idempotent no-op if already initialized), target retirement (`forget-target`, removing all snapshots of a target without pruning), and on-demand prune (`prune-now`) from the Web UI. Where `SB_AUTO_INIT=true` is configured, the manager may initialize a missing repository on startup. [U, I]

## R7 Consistency Modes

- **R7.1** In `crash` mode the agent shall copy the live filesystem. The README and design shall state that this is not a point-in-time snapshot and that databases then depend on crash recovery, which is not guaranteed. [M]
- **R7.2** The system shall never use container-level stop/kill to quiesce; quiescing happens only at Swarm service level in the manager. [U: code path review; M]
- **R7.3** If a target has consistency `stop` and quiescing is unavailable, then the agent shall skip the target and alert. It shall never fall back to a live backup. [U]
- **R7.4** In `stop` mode the agent shall obtain a manager lease (R11) over gRPC before copying and release it afterwards, regardless of backup outcome. [I, F]
- **R7.5** Before copying in `stop` mode, the agent shall check through its node-local Docker API that no running container on its node mounts the target (and no container outside the leased services mounts it). If one does, then it shall abort, release the lease, and alert. [I, F]
- **R7.6** If the manager cannot be reached over gRPC or refuses/loses the lease, then the agent shall skip or abort the target and alert (fail closed). [F]

## R8 Whole-Target Restore

- **R8.1** When an `Operator` or `Admin` runs a restore from the Web UI specifying target, destination node, and options (`snapshot` or `from_node`, optional `as` destination volume name, `overwrite`, `safety_copy`, `force`, `quiesce`), the manager shall perform Swarm-level preflight and dispatch the restore to the destination node's agent over gRPC. [I]
- **R8.2** If the destination volume does not exist on the destination node, then the agent shall create it as a `local` volume carrying the target's `backup.*` labels from the selected snapshot. If the volume already exists, its labels shall remain unchanged. [I]
- **R8.3** When the restore completes, the agent shall verify file content against the snapshot (`restic --verify`), apply and verify volume root metadata and xattrs (R5.2), and walk the restored volume to verify that every entry's type, size, ownership, mode, mtime, link target, and device numbers match the stored snapshot tree (excluding source sockets). [I]
- **R8.4** If any Swarm service with desired replicas > 0 (or a global service) references the destination volume name, then preflight and execution shall refuse unless `force` or `quiesce` is selected. [U, I]
- **R8.5** If any local container on the destination node mounts the destination volume, then the agent shall refuse unless `force` is selected. [I]
- **R8.6** If the destination volume exists and is not empty, then the agent shall refuse unless `overwrite` is selected or `as` names a new, empty volume. [I]
- **R8.7** Where `safety_copy` is selected together with `overwrite`, the agent shall first back up the destination volume's current content as a snapshot tagged `kind=safety` before overwriting. [I]
- **R8.8** With `overwrite`, the restored volume shall exactly match the snapshot (extra files and stale root xattrs deleted). [I]
- **R8.9** Restore preflight shall evaluate snapshot selection, Swarm service references, and (via the destination agent over gRPC) local volume existence, emptiness, and local consumers, returning the complete impact and any refusal conditions without mutating Swarm or volume state. [U, I]
- **R8.10** Restore shall work when the snapshot was taken on another architecture (`amd64` → `arm64`, `arm64` → `amd64`). [M: manual check on a mixed-arch cluster, recorded in `docs/runbook-validation.md`]
- **R8.11** With `quiesce`, the agent shall hold a manager lease (`purpose=restore`) for the entire restore and verification flow. [I, F]
- **R8.12** If snapshots of a target come from more than one node within the staleness window (R15.3) and neither `snapshot` nor `from_node` is specified, then preflight and execution shall refuse and list the candidates per node. [U]
- **R8.13** When `snapshot` is not specified, the system shall select the newest `kind=backup` snapshot of the target. [U]
- **R8.14** After a successful restore onto a node where older snapshots of the target came from another node, the Web UI result shall remind the operator to remove or unlabel the old volume on that previous node. [U]

## R9 Relabelling Existing Volumes

- **R9.1** When an `Operator` or `Admin` selects any eligible local volume on a node (from the agent's reported volume inventory, R1.5) and submits a relabel action with label additions/updates (`set`) and/or removals (`unset`) and optional `force` or `quiesce`, the manager shall validate the resulting labels, run Swarm-level and agent-level preflight, and dispatch the relabel operation to that node's agent over gRPC. Preflight shall refuse volumes mounted by standalone non-Swarm containers even when `quiesce` is enabled (unless `force` is set), because Swarm quiescing cannot stop or remove non-Swarm containers. Agent relabel preflight and execution shall unconditionally refuse any volume mounted by a `swarm-backup.component` container regardless of `quiesce` or `force`. [U, I]
- **R9.2** The agent shall verify that no running container or unleased container mounts the volume (R8.5), back up its current content as a `kind=backup` snapshot carrying the **new** labels, confirm that snapshot is present in the repository, remove any verified `exited` (`!Running`) task containers belonging solely to the active quiesce lease so Docker allows volume removal, remove and re-create the local volume with the same driver options and new labels, restore the confirmed snapshot, and verify content and metadata (R8.3). This also opts in existing unlabeled volumes. [I]
- **R9.3** With `quiesce`, the agent shall hold a single manager lease (`purpose=relabel`) continuously across the backup, removal, re-creation, restore, and verification steps so quiesced services cannot restart against an empty volume. [I, F]
- **R9.4** If any step fails after the volume was removed, then the agent and Web UI shall report the confirmed snapshot ID and recovery instructions so the operator can restore the volume via the Web UI. [I, F]

## R10 Agent–Manager gRPC Communication

- **R10.1** All control-plane communication between agents and the manager shall use gRPC over the dedicated encrypted `sb-control` overlay network. [M: stack review, I]
- **R10.2** Agents shall initiate outbound connections to the manager (`sb-manager` DNS alias) and maintain a persistent bidirectional control stream for node registration, periodic heartbeats, local volume inventory updates, operation dispatch, progress streaming, and operation results. [U, I]
- **R10.3** Every gRPC RPC and stream handshake shall require a bearer token in gRPC metadata, compared in constant time against the `sb_manager_token` Swarm secret. Unauthenticated calls shall be rejected with `UNAUTHENTICATED`. [U]
- **R10.4** If the gRPC stream disconnects, then the agent shall reconnect automatically with bounded exponential backoff and re-register its node identity and volume inventory. The manager shall mark an agent offline when heartbeats cease past the configured liveness threshold. [U, I, F]
- **R10.5** Dispatched operations shall carry a unique `operation_id` and `request_id` for idempotency and cancellation. The manager shall reject dispatching an operation to an offline agent with a clear error rather than hanging indefinitely. [U, I]
- **R10.6** Agents shall use unary gRPC RPCs (`AcquireLease`, `RenewLease`, `ReleaseLease`) for quiesce lease management with per-RPC deadlines. [U, I]

## R11 Quiesce Protocol and Lease Management

- **R11.1** `AcquireLease {target, node_id, purpose, consistency, request_id}` shall return `{lease, ttl_seconds, max_until, services}` only after every task of every consuming service on `node_id` (or all tasks for replicated services) has reached a terminal state and `DesiredState != running`. [I]
- **R11.2** The manager shall find consuming services by volume mounts whose `Type=volume` and `Source` equals the volume name. [U]
- **R11.3** For a replicated service, the manager shall save the current replica count in a service label and scale to `0`. [U, I]
- **R11.4** For a global service, the manager shall add a placement constraint `node.id!=<node_id>`, record the change in a service label, and leave tasks on other nodes running without restarting them. [I]
- **R11.5** The manager shall atomically persist all pre-quiesce recovery state as service labels (`swarm-backup.quiesce.<lease>`) together with the service change in a single version-checked `ServiceUpdate`, so state survives manager restart or failover. [U, F]
- **R11.6** `RenewLease {lease}` shall extend the lease by the TTL (default `90s`, renewed every `30s`), never past the hard maximum (default `4h`). [U]
- **R11.7** `ReleaseLease {lease, result, message}` shall restore the saved state regardless of `result`; a failed result triggers an alert. [U, I]
- **R11.8** When a lease expires or reaches its hard maximum, the manager shall restore the services itself and alert. [U, F]
- **R11.9** When the manager starts, and periodically (default `60s`), a recovery sweep shall restore every service carrying quiesce labels for a lease that is not active, and alert. [U, F]
- **R11.10** If a service's specification changed outside the manager during a lease (its spec hash or recorded labels no longer match), then on release or sweep the manager shall not overwrite external changes; it shall remove only its own quiesce labels where still present and alert. Service version indexes shall be used only for compare-and-swap writes, never predicted as counters. [U, F]
- **R11.11** Leases shall be refcounted per service: a service touched by multiple leases is restored only when the last lease ends, and each global-service constraint is removed only by the lease that added it. [U]
- **R11.12** At most one lease per target shall exist at a time (`ALREADY_EXISTS` / `409` otherwise). A configurable global limit on concurrent leases (default `2`) shall apply (`RESOURCE_EXHAUSTED` / `429`). [U]
- **R11.13** Repeated calls with the same `request_id` or `lease` shall be idempotent. [U]
- **R11.14** If consuming tasks do not stop within the scale-down timeout (default `5m`), then the manager shall roll back the services, return an error, and alert. [U, F]
- **R11.15** For `purpose=backup`, the manager shall act only on targets whose effective consistency is `stop`. For `purpose=restore` and `purpose=relabel`, it may quiesce consuming services when requested by an authorized operator. The manager shall never act on any service carrying the `swarm-backup.component` label and shall offer no generic command execution. [U]
- **R11.16** The manager's in-process quiesce preview (used by Web UI restore/relabel preflight) shall return the current service impact and refusal conditions without reserving capacity or mutating Swarm state. Actual acquisition shall independently repeat every check. [U]

## R12 Web UI and HTTP API

- **R12.1** The Web UI shall be served directly by the manager service and shall completely replace the CLI. The Go backend shall serve embedded static HTML, CSS, and vanilla JavaScript assets; it shall require no Node runtime, no frontend framework, and no application database, and shall persist no repository, snapshot, target, node, session, or audit data (only the rotating data-check status file in R6.5 is persisted). [M, U]
- **R12.2** The UI shall run behind an external HTTPS reverse proxy and reject requests without a valid authenticated OIDC session. It shall support standards-compliant OIDC authorization-code discovery with PKCE, exact issuer/client/redirect configuration, state and nonce validation, `HttpOnly`/`Secure`/`SameSite=Lax` session cookies, and logout. Sessions shall expire with the provider-issued session or token lifetime; no persistent or remember-me session shall exist. [U]
- **R12.3** The UI shall read a configured OIDC named-role claim and map exact, case-sensitive role values to `Viewer`, `Operator`, and `Admin`. A user matching no configured role value shall receive no UI role. Claims shall be evaluated at session creation only. [U]
- **R12.4** Role authorization matrix (enforced server-side independent of frontend hiding):
  - `Viewer`: read-only access to all `GET` API routes.
  - `Operator`: `Viewer` permissions plus `backup-now`, `restore`, and `relabel` (each supporting optional built-in quiescing).
  - `Admin`: `Operator` permissions plus `init`, `forget-target`, `prune-now`, and `release` (emergency release of an existing quiesce lease).
  Unauthorized requests shall return `403` without disclosing resources or action details. [U]
- **R12.5** Before any write action, the UI shall display the complete preflight result (target/volume, node, snapshot, service/quiesce impact, confirmation summary, and every refusal or precondition). Submission shall require an explicit modal checkbox acknowledgment, and the server shall independently re-verify role and preflight immediately before execution. Destructive actions (`forget`, `prune`, `release`) shall display a prominent warning. [U, I]
- **R12.6** The UI shall not accept arbitrary restic flags, repository URLs, credentials, or shell commands. All actions shall execute through typed manager methods or typed gRPC operations. [U, I]
- **R12.7** The UI shall send no automatic repository polling or background refresh. Each view shall refresh only on initial open or explicit user action, and shall display the UTC timestamp of the last successful refresh and a stale-cache indicator when cached data is unavailable or expired. [U]
- **R12.8** The manager shall expose the following JSON HTTP API routes (UTC ISO 8601 timestamps, stable `UPPER_SNAKE_CASE` error codes, no raw secrets):
  - `GET /api/v1/session` — `{display_name, initials, role, picture_url}` only (no `sub` or tokens).
  - `GET /api/v1/status` — repository initialization/health status, target counts, stale/duplicate counts, snapshot count, repository size, latest backup, latest rotating data-check, active leases.
  - `GET /api/v1/targets` — target summary list.
  - `GET /api/v1/targets/{target}` — target detail.
  - `GET /api/v1/targets/{target}/snapshots` — snapshot timeline with non-mutating retention reasons.
  - `GET /api/v1/snapshots/{id}` — snapshot detail.
  - `GET /api/v1/nodes` — connected/known Swarm nodes, agent status, heartbeat, Docker health, active/inactive target counts, recent failures.
  - `GET /api/v1/nodes/{node}` — node detail including its agent-reported local volume inventory (both opted-in and unlabeled/disabled volumes).
  - `GET /api/v1/nodes/{node}/volumes` — eligible local volumes on `{node}` for relabelling and inspection.
  - `GET /api/v1/leases` — currently active quiesce leases.
  - `GET /api/v1/operations/{id}` — status and redacted progress/result of an in-flight or recent operation.
  - `GET /api/v1/repository` — repository summary.
  - `GET /api/v1/repository/check` — latest rotating data-check status.
  - `POST /api/v1/actions/init/preflight` & `POST /api/v1/actions/init`
  - `POST /api/v1/actions/backup/preflight` & `POST /api/v1/actions/backup`
  - `POST /api/v1/actions/restore/preflight` & `POST /api/v1/actions/restore`
  - `POST /api/v1/actions/relabel/preflight` & `POST /api/v1/actions/relabel`
  - `POST /api/v1/actions/forget/preflight` & `POST /api/v1/actions/forget`
  - `POST /api/v1/actions/prune/preflight` & `POST /api/v1/actions/prune`
  - `POST /api/v1/actions/release/preflight` & `POST /api/v1/actions/release`
  [U, I]
- **R12.9** Read failures shall return a redacted `502` or `503` as appropriate and preserve no repository data beyond a bounded in-memory cache. Write responses shall report `preflight`, `running`, `completed`, `failed`, or `cancelled` along with `operation_id` and redacted result detail; transient failures may be offered for explicit user retry without automatic retry. [U, I]
- **R12.10** Every write request and write outcome shall be emitted as structured audit logs containing OIDC subject, authenticated role, action, target/volume, node, snapshot ID, operation ID, and result/error class, with zero secret values or delivery URLs. [U]
- **R12.11** The UI shall provide a responsive visual language with a persistent desktop sidebar, fixed mobile bottom navigation bar, System (default)/Light/Dark appearance themes persisted in browser-local preferences, a compact current-page header, and an OIDC user-avatar menu (validated absolute HTTPS `picture` URL without userinfo/fragment rendered with `referrerpolicy=no-referrer`, initials fallback, display name, role, `POST /auth/logout`). [U, M]
- **R12.12** Selecting a target shall open a vertical timeline of only that target's currently existing snapshots, newest first, showing ID, creation time, node, kind, and Daily/Weekly retention badges when evaluated (never inventing expiry dates; displaying `Not evaluated` when evaluation fails). Selecting a snapshot shall mark it as the prospective restore point and pre-fill the Restore action with its full snapshot ID without initiating a restore automatically. Retention reasons shall be derived without mutation using the exact rules of the prune component (R6.1–R6.3), accompanied by an explanation of `backup.retention`, `SB_DEFAULT_RETENTION`, keep-last behavior, and separate safety-copy retention. [U, I]
- **R12.13** The overview, target list, and snapshot timeline shall support metadata-first rendering (`?metadata=1`) without waiting for raw-data size calculations. Unknown sizes shall be `null`, not `0`. User-visible repository and snapshot hashes shall be abbreviated to at least 8 characters (longer when needed to disambiguate in the same view), while full IDs remain in action requests and copyable details. [U, I]
- **R12.14** Action selectors (target, node, volume for relabelling, restore snapshot, active lease for release) shall use dropdowns populated from live manager/repository/agent-inventory data rather than requiring manual ID entry. [U, I]
- **R12.15** The OIDC client secret shall be accepted either from `SB_OIDC_CLIENT_SECRET_FILE` (default `/run/secrets/sb_oidc_client_secret`, recommended) or `SB_OIDC_CLIENT_SECRET`, never both and never empty. Startup shall fail closed if misconfigured without exposing the secret. [U, M]

## R13 Alerts

- **R13.1** The system shall send a Shoutrrr notification on every failed backup, skipped `stop` target, prune, check, restore, relabel, quiesce undo, or recovery-sweep action, including target/volume, node, and error class where applicable. [U, I]
- **R13.2** The system shall send no Shoutrrr notification on success. [U]
- **R13.3** Alert delivery shall retry with a bound; a failed alert delivery shall be logged and shall not fail the underlying run. [U]

## R14 Secrets and Security Model

- **R14.1** The repository password, S3 credentials, Shoutrrr delivery URL, and manager gRPC token shall come from external Swarm secrets mounted as files under `/run/secrets/`. [M: stack review, I]
- **R14.2** No component shall write secret values to logs, alerts, error messages, snapshot tags, HTTP/gRPC payloads, or process arguments (use env/files for restic; reject restic argv containing loaded secret values). [U: redaction tests]
- **R14.3** Manager and agents shall share one set of S3 credentials with full read/write access to the repository prefix. Restricted per-agent S3 credentials are out of scope; documentation shall recommend bucket versioning and an offsite copy. [M]
- **R14.4** No component shall use a Docker socket proxy. Both manager and agent bind-mount their own node's `/var/run/docker.sock` and enforce their allowed Docker API calls via narrow Go interfaces and unit allow-list tests (`design.md` §10). [U, M]
- **R14.5** Both manager and agent shall run from a single multi-arch `FROM scratch` image (`ghcr.io/pheelee/swarm-backup`) containing a single static Go binary (`swarm-backup`, `CGO_ENABLED=0`) with embedded CA certificates, tzdata, embedded Web UI assets, and a checksum-verified static restic binary. The manager service (`command: ["manager"]`) shall run as a non-root numeric UID (`65532`) with the Docker socket GID, read-only rootfs, and all capabilities dropped. The agent service (`command: ["agent"]`) shall run with read-only rootfs, `cap_drop: ALL`, and only the explicit capabilities required for faithful backup and restore (`DAC_READ_SEARCH`, `CHOWN`, `DAC_OVERRIDE`, `FOWNER`, `FSETID`, `MKNOD`, `SETFCAP`). [M: Dockerfile & stack review, I]
- **R14.6** The README shall document that a Docker socket mount (even `:ro`) grants unrestricted node/Swarm control, and shall explain the blast radius of both the manager and the agent. [M]

## R15 Volume-Pruning Safety and Drift

- **R15.1** The README shall explain that a service scaled to 0 leaves its volumes unused, that `docker volume prune --all` deletes them, and shall give safe practice (no `--all`, or `--filter label!=backup.enable=true`). [M]
- **R15.2** The manager shall flag a target as **stale** when its newest `kind=backup` snapshot is older than a configurable threshold (`SB_STALE_AFTER`, default `36h`), surfacing it in the Web UI and alerting during prune runs. [U, I]
- **R15.3** The manager shall flag a target as **duplicate** when, within the staleness window, its snapshots come from more than one node with different volume creation times (`≥ 2` snapshots from each node in the window so a one-run planned move overlap does not false-alert), surfacing it in the Web UI and alerting during prune runs. In addition, the Web UI status and targets endpoints shall flag a target as **duplicate** (and populate `active_copies` / `inactive_copies`) whenever more than one online agent currently reports an active opted-in local volume for that target, so duplicate active copies remain visible even immediately after retention pruning. [U]

## R16 Runtime, Resource Limits, Logging, and Resilience

- **R16.1** Both manager and agents shall use a persistent restic cache volume per node. [M: stack]
- **R16.2** The README shall document expected memory use, including considerations for small `arm64` nodes. [M]
- **R16.3** All components shall write structured `logfmt` logs to stdout with `target`, `node`, `lease`, `run_id`, and `operation_id` fields where applicable. [U]
- **R16.4** Errors shall be classified as `transient` or `permanent`. Only transient errors are retried, with bounded exponential backoff. [U]
- **R16.5** Every external call (Docker API, restic, S3, Shoutrrr, gRPC, OIDC) shall have an explicit timeout. [U]
- **R16.6** Aborting any run or dispatched operation at any point and running it again shall be safe (idempotent). [I, F]
- **R16.7** `swarm-backup health manager` and `swarm-backup health agent` shall serve as the respective container health checks. [I]

## R17 Build, Multi-Arch, Deployment, and Documentation

- **R17.1** The single container image (`ghcr.io/pheelee/swarm-backup`) shall be built for `linux/amd64` and `linux/arm64` and pushed to `ghcr.io` by GitHub Actions running on `amd64` only, using Go cross-compilation (`GOARCH=arm64`) without QEMU. [M: CI]
- **R17.2** All versions (Go, restic, protobuf tooling, base images, actions, test images) shall be pinned in a Renovate-updatable form. [M]
- **R17.3** Unit tests and lint shall run on `amd64` in CI. CI shall verify that the image's `arm64` variant contains `arm64` ELF binaries for `swarm-backup` and `restic`. Integration tests shall run on an isolated `amd64` test daemon before release, outside GitHub Actions. [M: CI and isolated test]
- **R17.4** `backup-stack.yml` shall define only the `manager` and `agent` services, the encrypted `sb-control` and optional `sb-s3` overlay networks, external config and secrets, and persistent cache/check-status volumes, with every placeholder documented. Required variable placeholders (`${VAR:?message}`) shall not contain hyphens (`-`) in their error text so `docker stack deploy` / `docker stack config` interpolates them reliably. [U, M]
- **R17.5** The README shall cover setup (including common host bind-mount aliases and startup mount ordering), OIDC reverse-proxy setup, opt-in examples (stack labels, `docker volume create --label`, Web UI relabelling), the active-copy rule, safe volume pruning, and runbooks: whole target restore on a new node, planned move, "everything is gone" disaster recovery (including Swarm-hosted S3 and stock `restic` bootstrap), and limitations with an offsite-copy recommendation. [M: each runbook followed once]

## R18 Verification and Tests

- **R18.1** End-to-end integration tests shall be self-contained and run in `go test ./...` without an external Swarm cluster or Docker-in-Docker daemon, wiring real `restic`, real manager (Web UI HTTP API, gRPC server, quiescer, prune/check engine), and multiple real agents over TCP gRPC with an in-memory Swarm/Docker simulator and real filesystem volume roots. [I]
- **R18.2** The cross-node test shall back up on node A, restore on node B via manager-to-agent gRPC dispatch, and assert byte-identical content and preserved metadata (R5.1, R5.2). [I]
- **R18.3** Cross-architecture restore shall be checked manually once per release on a mixed-arch cluster (`amd64` → `arm64` and reverse) using the same manifest comparer as R18.2, recorded in `docs/runbook-validation.md`. [M]
- **R18.4** Failure injection shall cover: agent killed mid-lease, agent killed mid-dispatched-operation, manager killed mid-quiesce, consumer redeploy during lease, manager unreachable during scheduled backup, and injected post-removal relabel failure. [F]
