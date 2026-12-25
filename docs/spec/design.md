# swarm-backup: Design

Status: **DRAFT, awaiting approval**. Requirement references use the form `R<n>.<m>` (see `requirements.md`).

---

## 1. Component split

| Component | Kind | Placement | Docker socket | Repo creds | Purpose |
|---|---|---|---|---|---|
| **agent** | service, `mode: global` | every node | node-local (read-only API use) | shared S3 keys | discover, back up, report |
| **manager** | service, replicas 1 | `node.role==manager` | swarm manager socket | alert URL only | quiesce only (leases) |
| **prune** | service, replicas 1, internal scheduler | any node (default: manager) | **none** | shared S3 keys | forget/prune, check, stale/duplicate detection |
| **job** | single-replica service with restart disabled, launched per operation | pinned to `--node` | node-local | shared S3 keys | whole-volume restore, `backup now`, list/snapshots |
| **CLI `sb`** | binary/image run by operator | a manager node | swarm manager socket | none (swarm mode) / operator-supplied (direct mode) | launch jobs, preconditions, show results |

- Keep service scaling and recovery in the manager; agents must not have service-write access.
- Run prune centrally for repository-wide retention and exclusive locking. It needs no Docker socket; manager placement is the default, not a requirement.
- In swarm mode, run repository operations in jobs with secrets mounted. The CLI orchestrates the jobs and reads their JSON results. Direct mode runs restic locally for bootstrap with operator-supplied credentials.

## 2. Architecture

```
            operator ── sb (on a manager, manager socket)
                         │ creates single-replica services pinned to --node, reads task logs
                         ▼
 ┌───────────── node A ─────────────┐      ┌──────── manager node ────────┐
 │ agent (global)                   │      │ manager                      │
 │  /var/run/docker.sock (local)    │─────▶│  /var/run/docker.sock (mgr)  │
 │  SB_VOLUME_ROOT:ro               │ ovl  │  HTTP :8080 on sb-control    │
 │  cache volume, tmpfs /tmp        │      └──────────────────────────────┘
 │  restic ──────────────┐          │      ┌──────────────────────────────┐
 └───────────────────────│──────────┘      │ prune (replicas 1, no socket)│
                         ▼                 └──────────────┬───────────────┘
                 S3-compatible endpoint  ◀────────────────┘
       (optional: agents/jobs/prune join an external S3 overlay network)
```

The optional UI service is a singleton pinned to a manager node. It binds that node's Docker socket and joins `sb-control` for fixed manager lease CLI operations; treat compromise as Swarm compromise.

Networks:
- `sb-control`: overlay, `encrypted: "true"`, not attachable. Members: agent, manager, jobs, and the UI action service. Prune does not join. The UI reaches only the authenticated manager lease routes through fixed `sb quiesce` commands; it has no generic manager proxy. The manager has the network alias `sb-manager`, so clients can use `http://sb-manager:8080` regardless of the stack name.
- Optional external S3 network (`SB_S3_NETWORK`): joined by agent, prune and jobs when S3 runs in the swarm.

The stack marks each service and its containers with `swarm-backup.component`
(`agent`, `prune`, `manager`, or `ui`). Agents use their container label to identify
themselves, and the manager refuses to quiesce any labelled service.

## 3. Go module, binaries, images

Module `github.com/pheelee/swarm-backup` with:
- `cmd/sb`: one binary, subcommands `agent`, `prune`, `job`, `health`, and the operator commands (§8.2).
- `cmd/sb-manager`: manager binary, subcommands `serve`, `health`.
- `internal/…`: config, labels, snapshot scheme, restic wrapper, docker wrappers (read-only and manager interfaces), alerts, cron, lease logic, logging, errors.

Images (both multi-arch):
- `ghcr.io/pheelee/swarm-backup-manager`: `FROM scratch`, only `sb-manager`, CA bundle, tzdata embedded (`time/tzdata`), `USER 65532`. No restic. **Separate image** because it holds the most privileged credential (the manager socket), so it gets the smallest possible content.
- `ghcr.io/pheelee/swarm-backup`: the production image used by agent, prune, jobs and CLI is `FROM scratch` + static `sb` + the **official static restic release binary** (pinned version, SHA-256 checked per arch in the Dockerfile) + CA bundle.
  - The agent runs in this scratch image. restic ships static Go binaries and needs only a writable `TMPDIR` (tmpfs) and its cache dir. Health is a subcommand. *Cost:* no shell for debugging. For debugging, operators run `sb` in direct mode, or a `--debug-image` override with an Alpine-based variant (not built by default).
- Dependencies: Docker Go client (`github.com/docker/docker/client`) plus Docker CLI endpoint resolution (`github.com/docker/cli/cli/command`) for host/context/TLS/SSH parity, a small cron parser (`github.com/robfig/cron/v3`), and `golang.org/x/sys/unix` for Linux filesystem metadata/xattrs. Use the standard library for logging, HTTP and constant-time comparisons.
- Build: CI runs on amd64 only. Dockerfiles use `FROM --platform=$BUILDPLATFORM golang:<pinned>` and cross-compile with `GOOS=linux GOARCH=$TARGETARCH CGO_ENABLED=0`. The restic binary for `$TARGETARCH` is downloaded and checksum-verified in the build stage. The final scratch stage only has `COPY` steps, so no QEMU is needed. CI checks the ELF machine type of every binary in each image variant (R19.4).

## 4. Configuration

### 4.1 Volume labels (the only opt-in)
| Label | Values | Default |
|---|---|---|
| `backup.enable` | `true`/`false` | `false` |
| `backup.retention` | `<daily>/<weekly>`, e.g. `14/8` | `7/4` |
| `backup.consistency` | `crash`/`stop` | `crash` |
| `backup.exclude` | restic patterns separated by `;`, relative to volume root | none |

Stack file example (labels apply only when the volume is created; `docker stack deploy` does not update labels on existing volumes):
```yaml
volumes:
  db:
    labels:
      backup.enable: "true"
      backup.consistency: "stop"
      backup.retention: "14/8"
```
Note: `docker stack deploy` prefixes the volume name with the stack name (`<stack>_db`). The target identity uses the real volume name.

### 4.2 Changing labels on existing volumes: `sb relabel` (R1.4)
Labels are the only configuration, and they are fixed at creation. `sb relabel <volume> --node N --set backup.enable=true …` is the supported way to opt in an existing volume or change its settings:
Run the CLI on a Swarm manager node with access to its Docker socket, or remotely with `DOCKER_HOST` pointing to a manager. It does not need to run inside the `swarm-backup-manager` service. The `--node` argument selects the node holding the volume, where the jobs run; it need not be a manager.

1. CLI preflight: no consuming service with replicas > 0 (as R8.4; `--force` or `--quiesce` overrides).
2. One node-pinned relabel job checks that no local container mounts the volume (R8.5), backs up its current content as a normal `kind=backup` snapshot carrying the **new** labels, and confirms that snapshot appears in the repository. It then removes and re-creates the local volume (same driver options, new labels), restores the confirmed snapshot, and verifies content and metadata before exiting. The job holds a `restore`-purpose lease for the full operation when `--quiesce` is selected; splitting removal and restore across jobs would leave a window where quiesced services could restart against an empty volume.
3. The relabel job mounts the configured volumes root read-write only for the lifetime of this operation so it can restore into the newly created volume while retaining the lease. It still validates the Docker mountpoint and filesystem identity before and after the operation. Its node-local Docker interface is the only one with `VolumeRemove` and `VolumeCreate`.
4. If anything fails after the remove, the CLI prints the snapshot ID and the exact `sb restore … --node N` command to recover.

Downtime = backup + restore time of that volume. Do not add a central targets configuration file.

### 4.3 Runtime config (env, all components)

For a basic backup, configure the repository address and credentials, initialize the repository and opt in at least one volume. All other settings below are optional; some S3 providers or deployments may need additional options. Notifications and quiescing require their respective secrets and services.

**Repository and storage**

| Variable | Purpose |
|---|---|
| `SB_REPOSITORY` | restic repository, e.g. `s3:https://host[:port]/bucket/prefix` |
| `SB_S3_REGION` | S3 region; otherwise use restic's default |
| `SB_S3_BUCKET_LOOKUP` | `auto`, `path` or `dns`; when set, passed as restic's `-o s3.bucket-lookup=`; otherwise use restic's default |
| `SB_S3_NETWORK` | Optional external overlay network when S3 runs in the swarm |
| `SB_VOLUME_ROOT` | Host path exposing the volume directory; default `/var/lib/docker/volumes`. Use the same path on all nodes, with a persistent bind-mount alias if their actual storage paths differ (see README). |
| `SB_LOCK_WAIT` | Maximum wait for a repository lock; default `30m`, passed as restic's `--retry-lock` |

**Backup scheduling and defaults**

| Variable | Purpose |
|---|---|
| `SB_SCHEDULE` | Backup cron schedule; default `0 2 * * *` |
| `SB_JITTER` | Per-node start offset window; default `60m` |
| `SB_DEFAULT_RETENTION` | Default retention for volumes without a retention label; default `7/4` |
| `SB_STALE_AFTER` | Age after which a target is stale; default `36h` |
| `SB_PRUNE_SCHEDULE` | Prune schedule; default `0 5 * * *` |
| `SB_SAFETY_KEEP` | Safety-copy retention; default `30d` |
| `SB_CHECK_READ_DATA_SUBSETS` | Number of runs in the rotating repository check; default `30` |

Targets are processed sequentially; restic uses its own concurrency defaults. Consistency defaults to `crash` and can be overridden per volume with `backup.consistency`.

**Notifications and services**

| Variable | Purpose |
|---|---|
| `SB_MANAGER_URL` | Manager API URL; default `http://sb-manager:8080` via `sb-control` |
| `SB_MANAGER_LISTEN_ADDRESS` | Manager bind address; default `:8080` |

The Swarm stack mounts the external `sb_runtime_env` Docker config and sets
`SB_CONFIG_FILE` to its path. This file contains only allow-listed, non-secret
`KEY=value` settings; secret values remain in Swarm secrets. Operator commands
may use the same format by setting `SB_CONFIG_FILE` to a local copy.

**Secrets** are mounted as files under `/run/secrets/`:

- `sb_repo_password`: restic repository password
- `sb_s3_access_key` and `sb_s3_secret_key`: S3 credentials
- `sb_shoutrrr_url`: Shoutrrr delivery URL
- `sb_manager_token`: manager API token

The restic child receives secrets via `RESTIC_PASSWORD_FILE` and `AWS_*` environment variables, never via arguments. The Shoutrrr URL is redacted from logs and alerts. Components log in logfmt.
Before launching restic, reject arguments containing loaded secret values, including
decoded snapshot label metadata. This fails closed rather than putting secrets
in process arguments or recoverable snapshot tags.

## 5. Snapshot scheme (R2)

restic call for target `volume:<name>`:
```
restic backup /source/volumes/<name>/_data
  --host swarm
  --tag sb
  --tag target=volume:<name>
  --tag node=<hostname>
  --tag kind=backup            (or kind=safety)
  --tag vcreated=<volume CreatedAt, unix seconds>
  --tag retention=<d>/<w>
  --tag consistency=<crash|stop>
  --tag labels=<base64url(JSON of backup.* labels + exclude list)>
  --tag rootuid=<numeric uid>
  --tag rootgid=<numeric gid>
  --tag rootmode=<uint32 os.FileMode>
  --tag rootmtime=<UTC RFC3339Nano>
  --one-file-system [--exclude-file <generated>]
  --retry-lock <SB_LOCK_WAIT> --json
```
- `--host swarm` is constant, and the path is identical on every node. restic picks the parent snapshot by host + paths, so history continues across nodes (R2.4).
- Volume names (`[a-zA-Z0-9][a-zA-Z0-9_.-]*`) are safe in tags (no commas).
- The `labels` tag lets a restore re-create the volume with the same opt-in settings (R8.2).
- Root metadata tags preserve the `_data` directory's numeric ownership, Go mode bits, and modification time (R5.2); older snapshots without these tags cannot satisfy root-metadata fidelity and must be refused for restore.
- `node` is metadata only.
- An exclude file is passed only when the target has exclude patterns. Translate `/pattern` to `<source>/pattern` and unanchored `pattern` to `<source>/**/pattern`, so matching stays inside the volume without losing recursive restic semantics. Cache directories are not automatically excluded.

## 6. Agent

Loop: cron (+ deterministic jitter `hash(nodeID) mod SB_JITTER`) → run.
One run (`run_id` = ULID):
1. `docker info` → node ID/hostname. Single-run guard (in-process mutex; R4.7).
2. List volumes (driver `local`, no remote `type` opt), parse labels (§4.1) → opted-in volumes. Invalid → alert, skip (R1.5).
3. Active-copy filter (R4.8): keep only volumes mounted by at least one *running* application container on this node (`ContainerList` with filters `volume=<name>`, `status=running`). Exclude the worker's exact container ID and containers labelled `swarm-backup.component=agent|job`. The others are skipped, logged at info level and counted as `inactive`. `backup now --include-inactive` bypasses this filter for named targets (R4.9).
4. Per target (sequentially):
   1. Inspect the volume → `CreatedAt`; verify that the source directory is the actual Docker volume (R4.5).
   2. `consistency=stop`: obtain a lease via `POST /v1/quiesce`, start the renew goroutine, and check that no local container mounts it any more (R7.5). If quiescing is unavailable, skip and alert (R7.3).
   3. Exec restic (§5), parse the JSON summary.
   4. Inspect the volume and source filesystem identity again. Missing volume, different `CreatedAt` or changed/mismatched source identity → `restic forget <new id>` (single snapshot, no prune), fail (R4.5).
   5. For `stop` mode, `POST /v1/release {result}` always (deferred, with its own timeout).
5. Shoutrrr on failures (one message per run, listing every failed target).

Why "active copy": after a service moves from node A to node B, both nodes hold a volume with the same name and labels. Only B's copy is in use, so only B backs it up, and the history stays continuous and correct without any manual cleanup. The trade-off: a target whose service is scaled to 0 everywhere is not backed up and goes stale (alert after `SB_STALE_AFTER`). Use `sb backup now --include-inactive` before a planned long stop.

Health: `sb health` checks that the scheduler heartbeat file in tmpfs was updated within 2× the tick interval.

Agents and source-reading jobs receive a read-only bind of the node's
`/proc/1/mountinfo`. Compare the source path and Docker-reported mountpoint by
their filesystem device and filesystem-relative path, as resolved in the
worker and node mount namespaces respectively. Recheck the volume and source
inode after backup. Missing or inconsistent mount information fails closed.
This permits host bind aliases and separate filesystems without accepting
lookalike directories; the node's PID 1 and Docker daemon must share a mount
namespace.

## 7. Prune service

Internal schedule (default daily 05:00, after the agents' window):
1. `restic unlock` (removes only stale locks).
2. `restic snapshots --tag sb --json` → group by `target` tag.
3. Per target: retention from its newest `kind=backup` snapshot's `retention` tag. Run `restic forget --tag sb,target=<t>,kind=backup --group-by paths --keep-daily d --keep-weekly w --keep-last 1`. Safety copies: `forget --tag sb,target=<t>,kind=safety --keep-within <SB_SAFETY_KEEP>`.
4. `restic prune` (exclusive lock; agents wait via `--retry-lock`).
5. `restic check --read-data-subset=<n>/<N>`, `n = (day-of-year mod N)+1`.
6. Stale and duplicate detection (R10.3, R13.3) → alert.
7. Clean up leftover finished jobs is **not** done here (no socket). The CLI removes its own jobs, and `sb jobs gc` exists for manual cleanup.

`--keep-last 1` makes sure a target that stopped being backed up (volume deleted, service stopped) keeps its last snapshot until an operator forgets it (`sb forget-target`).

## 8. CLI and jobs

### 8.1 Modes
- **Swarm mode (default):** run on a manager with the manager socket. Each repository operation uses a single-replica service with restart disabled, the `swarm-backup` image, the secrets, `sb-control` and the optional S3 network, constraint `node.hostname==<node>` (or any node for read-only queries), and label `swarm-backup.component=job` on both the service and container specs. The CLI follows the specific task's JSON-lines log, forwards only progress/log messages, and requires exactly one final `result`; it removes the service and maps the exit code. This does not guarantee exactly-once execution during failures; operations with side effects need independent idempotency and locking. Use the Docker Go client for socket access in the scratch image and support Docker contexts and SSH hosts in the operator binary. SSH access requires an environment with an SSH client; the scratch image does not provide one. Initialization must not be run concurrently against the same repository.
- **Direct mode (`--direct`):** credentials from `SB_*` env and `*_FILE` paths. Runs restic locally. Currently allowed for read-only commands and `init`; direct-mode restore is not implemented. This is the bootstrap path when the swarm or its secrets are gone.
- A successful snapshots job must return a JSON array, including an explicit empty array for an empty repository. Missing or malformed snapshot data and structured events after the final result are protocol failures, not an empty healthy repository.
- CLI and worker processes handle SIGINT and SIGTERM by cancelling in-flight work. The CLI then attempts ownership-checked service cleanup with an independent timeout; abrupt termination or a lost manager connection can still leave services for manual cleanup.
- Job monitoring and removal use the immutable ID returned by Swarm. If creation's response is lost, cleanup may resolve the generated name but must verify the ID, name and ownership labels before removing by ID.
- The repository-job service specification uses a single replica with restarts disabled, DNS round-robin endpoint mode (jobs do not receive inbound traffic), a read-only root filesystem, all capabilities dropped, temporary `/tmp` and cache mounts, and the shared secrets. Backup jobs add only `DAC_READ_SEARCH` to read arbitrary volume owners; restore jobs add only `CHOWN`, `DAC_OVERRIDE`, `FOWNER`, `FSETID`, `MKNOD`, and `SETFCAP` for faithful writes to the dedicated destination volume. Agents, prune, and jobs use their writable `/cache` mount for restic's cache. Only the repository and explicitly supported S3/lock settings are forwarded from the operator environment.
- The operator CLI requires `SB_JOB_IMAGE` to name a tagged or digest-pinned image. It resolves the configured `SB_CONTROL_NETWORK` (default `sb-control`), optional `SB_S3_NETWORK`, and the repository/S3 Swarm secrets by exact name before creating the service.

### 8.2 Commands
```
sb init
sb ls                                   # targets, last backup, node, size, stale/dup flags
sb snapshots <target>
sb status                               # exit 1 if any stale/duplicate
sb backup now [--node N]... [--target T]... [--include-inactive]
sb restore <target> --node N [--snapshot ID|--from-node M] [--as NAME]
           [--dry-run] [--overwrite] [--safety-copy] [--force] [--quiesce]
sb relabel <volume> --node N (--set K=V | --unset K)... [--force] [--quiesce]
sb forget-target <target> --yes        # removes all snapshots of a retired target (next prune frees space)
sb jobs gc
```

Restore operates on whole volumes; file-level restore is out of scope for v1.
`sb jobs gc` removes only recognized, single-task job services whose task has
been in a terminal state for at least 24 hours. It rechecks ownership, service
version and task identity immediately before removal; `--dry-run` lists eligible
services without removing them. This is manual cleanup, not a distributed lock:
Swarm may still change a service between the final check and removal.

### 8.3 Exit codes
`0` ok · `1` completed with failures (some targets failed / stale) · `2` usage/config error · `3` precondition refused (in use, non-empty, duplicate) · `4` transient failure after retries (S3, lock, manager) · `5` verification failed · `6` internal error.

### 8.4 Restore job flow (R8)
1. CLI preflight on the manager: snapshot selection (R8.12, R8.13). Service references to the destination volume name with replicas > 0 or global mode → refuse unless `--force`/`--quiesce` (R8.4).
2. Job service spec mounts the destination as `type=volume, source=<dest>, target=/restore, VolumeOptions.Labels=<labels from snapshot>, DriverConfig=local`. Swarm creates the volume on the pinned node if it is missing, with the labels (R8.2). If the volume already exists, its labels are left unchanged (use `sb relabel` to change them). The node socket is mounted for the local checks.
3. Job: if `--quiesce`, take a lease (purpose `restore`) and renew it. The manager ignores labelled backup job services during restore-purpose discovery without modifying them; the job's node-local consumer check still rejects other containers. Check that no other local container mounts `<dest>` (R8.5). Check that it is empty (R8.6). If `--safety-copy`, back it up with `kind=safety` from `/restore`. An explicitly selected safety snapshot is restorable from that path; automatic selection uses only `kind=backup`.
4. `restic restore <id>:/source/volumes/<name>/_data --target /restore --sparse --verify` (+ `--overwrite always --delete` if overwriting).
5. Apply and read back the root directory UID/GID/mode/mtime from the snapshot's root metadata tags on `/restore` (R5.2). Restore and verify its extended attributes from the `_data` directory entry in the snapshot's parent tree, removing stale attributes on overwrite. The job must refuse snapshots without the root metadata tags or directory entry rather than silently restoring incomplete metadata.
6. Verification (R8.3): `--verify` re-reads every restored file and checks it against the snapshot's blob hashes. Then walk `/restore` and compare it with the stored tree nodes (per-entry type, regular-file size, uid/gid, mode, mtime, symlink target, plus missing/extra entries). Source sockets are excluded. Release the lease.
7. Result line → CLI. If older snapshots came from another node → reminder (R13.4).

`--dry-run` selects the snapshot, checks manager-visible service references, then runs a pinned preflight job with the volume-root alias mounted read-only and the node-local Docker socket. It reports local volume existence, emptiness and consumers without mounting or creating the destination volume.

## 9. Docker API access per component (R16)

No socket proxy. Each component mounts its own node's `/var/run/docker.sock`. A `:ro` bind mount does **not** restrict the API, so the allowed calls are enforced in code by narrow Go interfaces (the component gets only that interface, never the raw client), plus a unit test that the only client methods referenced in the package are in the allow-list.

### 9.1 Agent (node-local by construction)
`Info`, `VolumeList`, `VolumeInspect`, `ContainerList` (filter `volume=<name>`), `ContainerInspect`. Read-only.
Why the node-local problem is solved: the socket is the local daemon's. There is no network hop, so no VIP can route to another node.

### 9.2 Job / CLI
Job: `Info`, `VolumeInspect`, `ContainerList`, `ContainerInspect`; additionally `VolumeRemove` and `VolumeCreate` in the relabel job only (separate interface). Only the relabel job mounts the configured volumes root read-write; backup and restore use read-only source roots. CLI (manager socket): `ServiceCreate`/`ServiceRemove`/`ServiceLogs`/`ServiceList`/`ServiceInspect`, `TaskList`, `NodeList`, limited to services labelled `swarm-backup.component=job` for create/remove.

### 9.3 Manager
`Info`, `ServiceList`, `ServiceInspectWithRaw`, `ServiceUpdate` (replicas, `TaskTemplate.Placement.Constraints`, `Spec.Labels` only), `TaskList`, `NodeInspect`. It never touches services labelled `swarm-backup.component=*` (R14.15).

## 10. Manager and quiesce protocol

### 10.1 API (JSON, `Authorization: Bearer`)
| Method | Body | Success | Errors |
|---|---|---|---|
| `POST /v1/quiesce/preview` | `{target, node_id, purpose: backup\|restore, consistency, request_id}` | `200 {target, node_id, purpose, services:[{id,name,action}]}`; no mutation or reservation | `400`, `401`, `403` own service, `409` target busy, `429` limit, `502` manager Docker API failure |
| `POST /v1/quiesce` | `{target, node_id, purpose: backup\|restore, consistency, request_id}` | `200 {lease, ttl_seconds, max_until, services:[…]}` | `400`, `401`, `403` (consistency≠stop / own service), `409` target busy, `429` limit + `Retry-After`, `504` scale-down timeout (already rolled back) |
| `POST /v1/lease` | `{lease}` | `200 {lease,target,node_id,purpose,expires_at,max_until,services:[…]}` | `400`, `401`, `404` unknown/expired lease |
| `POST /v1/renew` | `{lease}` | `200 {ttl_seconds}` | `404` unknown/expired lease → agent must abort |
| `POST /v1/release` | `{lease, result: ok\|failed, message}` | `200` (also for an already-released lease) | `401` |
| `GET /healthz` | – | `200` | – |

### 10.2 Durable state (service labels)
Per affected service, per lease:
- `swarm-backup.quiesce.<lease>` = JSON `{"kind":"replicas","prev":3}` or `{"kind":"constraint","added":"node.id!=abc"}` plus `"at"`, `"target"`, `"original_spec_hash"` and `"quiesced_spec_hash"`.
- The hashes cover the complete original and intended quiesced service specifications, excluding only the manager's quiesce labels. Swarm version indexes are opaque; the next index must never be predicted as `current + 1`. Each write still uses Docker's version-based compare-and-swap.
- On a failed write, re-inspect: an exact match to the intended spec confirms completion despite an ambiguous error. Retry version conflicts with bounded backoff only while the full pre-write spec, including quiesce labels, is unchanged.
- Recovery of legacy records using `swarm-backup.quiesce.version` remains supported. Upgrade only with no active leases; older managers cannot decode the new hash fields.

Leases live **in memory** (id, target, expiry, max, services). After a restart the manager knows no leases, so the sweep restores every labelled service. A running agent then gets `404` on renew and aborts (alert). *Rationale:* restart is rare. Restoring is always safe. Rebuilding leases from labels would add complexity for an edge case.

### 10.3 Quiesce algorithm
1. Validate. Per-target mutex. Global semaphore. Idempotency on `request_id`.
2. Find services whose `TaskTemplate.ContainerSpec.Mounts[]` has `Type=volume && Source==<name>`.
3. For each: atomically persist the recovery label and scale replicated → `0`, or append the constraint for global, in one version-checked `ServiceUpdate` (only when the refcount goes 0→1). Never issue a label-only update first: an intermediate Swarm reconciliation can race the subsequent scale-down. Verify in T36 that global tasks on other nodes keep running without restarting.
4. Wait until every task of those services *on `node_id`* (any task, for replicated) has a terminal state and `DesiredState != running`. Poll with backoff until the timeout. On timeout → undo (§10.4) and return `504`.
5. Before stop-consistent backup, the agent waits at most 30 seconds for the leased services' node-local task containers to stop. Retained containers are accepted only when inspection confirms `exited`, not running, and matching task and leased service IDs. Quiesced restore (unless forced) and quiesced relabel still require those containers to disappear, because even stopped containers can prevent volume removal. Both waits use the renewing lease's context, refuse consumers outside the returned service IDs, and never remove containers or volumes themselves.

### 10.4 Undo (release / expiry / sweep)
For each service carrying `swarm-backup.quiesce.<lease>`: re-inspect. If the label is gone → the spec was replaced (redeploy) → alert, done. If the spec matches the original hash, the scale-down never took effect; only remove our label. If it matches neither hash, preserve the external changes, remove only our labels and alert. Otherwise undo the recorded change. Replicated: if no other `quiesce.*` label remains and replicas are still `0` → set `prev`. Global: remove exactly the `added` constraint string if present. Retry transient errors with backoff (bounded, then alert and leave it to the sweep).

### 10.5 Choice: scale to 0 for replicated services
Scale-to-0 is chosen over a temporary constraint for replicated services. A constraint excluding one node would just reschedule the replicas onto another node, which, with node-local data, starts the service with an empty or wrong volume. Scale-to-0 really stops it, and the undo is a single integer. Global services can't be scaled, so they get the per-node constraint.

## 11. Security model
- **Agent:** root (reading arbitrary UIDs), `cap_drop: ALL`, `cap_add: [DAC_READ_SEARCH]`, read-only rootfs, volumes root mounted `:ro`, tmpfs `/tmp`. **Blast radius:** node socket = root on that node. It also holds the repo password and the shared full-access S3 keys, so it can read and delete the whole repo.
- **Job:** root with `CHOWN, DAC_OVERRIDE, FOWNER, FSETID, SETFCAP, MKNOD` (needed to restore ownership, modes and caps). Node socket. Short-lived.
- **Manager:** UID 65532, primary GID = docker socket GID (same on all managers, documented assumption), all caps dropped, read-only rootfs. **Blast radius:** manager socket = root on the manager node and full control of the swarm. Mitigated by its tiny surface (health plus three authenticated endpoints, token, encrypted overlay, call allow-list). It holds only the manager token and alert URL; no restic or S3 credentials.
- **Prune:** no socket, no `sb-control`. Holds the shared S3 keys.
- **CLI:** whoever runs it already has the manager socket.
- **S3 credentials:** one full-access key set shared by all components. Recommend bucket versioning and an offsite copy, because a compromised node can delete the repo.
- Repository, S3, alert, and manager secrets: files only. The UI's OIDC client secret may alternatively be supplied via `SB_OIDC_CLIENT_SECRET`; it must not be inherited by `sb` subprocesses. Docker service environment values may be visible through Swarm inspection, so the file-based OIDC secret remains preferable. The child restic gets the password via `RESTIC_PASSWORD_FILE` and S3 keys via env. Redact secrets from logs and error responses.

## 12. Failure modes

| Failure | Behaviour |
|---|---|
| S3 unreachable | restic fails → transient, retried (bounded), target failed, alert. Other targets continue. |
| Repo locked by prune | `--retry-lock` waits up to `SB_LOCK_WAIT`, then transient failure. |
| Agent killed mid-backup (crash mode) | Stale restic lock (cleared by prune `unlock` / restic's stale detection). No partial snapshot (restic commits atomically). If the target becomes stale, prune flags it and alerts. |
| Agent killed mid-lease | Renew stops → lease expires (≤ TTL) → manager restores services, alert. |
| Manager killed mid-quiesce | Labels already written → new manager's startup sweep restores. Agent sees an error/404 → aborts, alert. |
| Manager failover to another node | Same as above (labels live in Raft via service specs). |
| Redeploy during lease | Stack deploy resets replicas and labels → task starts on the node → agent's local container check aborts (R7.5), or restic finishes but the release finds the label gone → alert, no overwrite. |
| Volume deleted/recreated during backup | Post-check (R4.5) → snapshot forgotten, failed. |
| Same volume name on two nodes, one in use (leftover after a move) | Only the in-use copy is backed up (R4.8). History stays continuous. The leftover only uses disk space; the CLI's move reminder (R13.4) suggests removing it. |
| Same volume name in use on two nodes at once | Both are backed up into one history → duplicate flag + alert (R13.3). Restore refuses to auto-select (R8.12). Not supported in v1. |
| Service scaled to 0 everywhere | Target inactive on all nodes → not backed up → stale alert. Intentional (R4.8). |
| `sb relabel` fails after the volume was removed | CLI prints the snapshot ID and the restore command. The snapshot was confirmed in the repo before the remove. |
| Node dies | Its targets go stale → alert. Runbook: restore on another node. |
| Disk full on restore | restic error → job fails, exit 4/6. Volume left partially restored. Re-run with `--overwrite`. |
| Shoutrrr delivery down | Logged, run result unaffected (R11.4). Notifications cannot be delivered while Shoutrrr is unavailable. |

## 13. Fidelity notes (R5)
- restic stores/restores uid/gid, mode, mtime, symlinks, hardlinks (within one restore), xattrs (Linux, incl. `system.posix_acl_*` and `security.capability`), device nodes, FIFOs. `--sparse` writes sparse files.
- Record device-node major and minor numbers in the Linux fixture manifest so comparisons detect a changed device identity without reading the device.
- Compare each Linux device node's `st_rdev` with the snapshot tree's `device` value, including zero; the separate `device_id` field identifies the filesystem used for hardlink grouping.
- Include character and block device nodes and a closed Unix-domain socket in the fixture. Omit source socket entries from restore comparison because sockets are not restored; unexpected restored entries must still fail comparison.
- Sockets are recorded but cannot be meaningfully restored; they are recreated by the application. FIFOs/devices: the agent never reads content (restic does not open them for reading).
- Not preserved: ctime, atime (restic restores atime only if stored; we do not rely on it), inode numbers, `trusted.*` xattrs (need `CAP_SYS_ADMIN`; not granted), SELinux labels when the host enforces policies that differ between nodes.
- Root metadata: handled explicitly (§8.4 step 5).

## 14. Web UI (`swarm-backup-ui`)

- Separate Swarm service deployed behind an existing external HTTPS reverse proxy. It is not responsible for TLS termination when the proxy provides it.
- Go backend serving static HTML/CSS/vanilla JavaScript frontend assets. No separate Node runtime, frontend framework, database or persisted application data. In-memory caches are bounded and served on request; explicit refresh replaces or invalidates the relevant cache entry, while expired entries are marked stale rather than polled automatically. Responses record last-refresh UTC.
- Standards-compliant OIDC authorization-code flow: discovery, issuer and client configuration, exact redirect URI, state and nonce, secure server-side session or encrypted cookie, logout. Session lifetime follows the provider-issued session/token lifetime. No remember-me or persistent session. Supply the client secret either as `SB_OIDC_CLIENT_SECRET` or using `SB_OIDC_CLIENT_SECRET_FILE` (default `/run/secrets/sb_oidc_client_secret`), not both. The environment value is withheld from `sb` subprocesses and may be exposed to Docker service inspectors; prefer the secret file where feasible.
- Named role claim configured by the deployment. Match exact, case-sensitive values for `Viewer`, `Operator`, and `Admin`. `Viewer` reads data. `Operator` executes backup-now, restore, relabel, and quiesce. `Admin` additionally executes forget-target, prune-now, and lease release. Role values are evaluated at session creation; no additional provider revalidation is required for a role before each write.
- `GET /api/v1/session` returns only `display_name`, `initials`, `role`, and an optional validated HTTPS `picture_url`; never return `sub`, ID/access/refresh tokens, or the OIDC claims map. Derive `display_name` from verified claims in order `name`, `preferred_username`, `email`, then `sub`. Derive initials from the first/last words of the chosen name, or the first two characters of the chosen fallback value. Validate image URLs as absolute HTTPS with host and without userinfo or fragment. Render the picture with `referrerpolicy=no-referrer`; fall back to initials if it fails. Store display profile only in the same ephemeral memory session as the subject/role.
- `GET` APIs require `Viewer`. Preflight/action `POST` APIs require the action's role. Server-side authorization is independent of frontend hiding. Unknown or unauthorized roles receive `403`.
- Read backend uses existing Swarm repository/password/S3 configuration and `sb` read/query or restic read operations only. It never exposes repository credentials or arbitrary restic flags. The fixed prune/quiesce CLI actions use the existing `sb_shoutrrr_url` and `sb_manager_token` secrets; these values are never returned to the browser or written to logs.
- Write backend executes existing `sb` Swarm-mode CLI/job behavior using fixed server-side argument construction; browser input is never treated as CLI arguments. The UI service mounts its local Docker socket to invoke the CLI. This is intentionally privileged: the Docker socket grants unrestricted Engine/Swarm control even when bind-mounted read-only and when Linux capabilities are dropped. OIDC roles and fixed handlers constrain normal application requests but do not constrain an attacker who compromises the UI process. Deploy only on a trusted manager node behind the configured HTTPS proxy; treat UI compromise as Swarm compromise. v1 does not directly call Docker or restic mutation APIs.
- Before every write, call the existing CLI preflight and render its complete outcome. Submission requires an acknowledged modal checkbox. `forget`, `prune`, and `release` display destructive warnings. The server repeats preflight immediately before execution and refuses stale/invalid requests.
- API uses JSON and exact routes in R22.9. Every response has `data`, `error`, `refresh` and no top-level secret fields. `data` is object/array based on route; `error` is `null` or `{"code":"UPPER_SNAKE_CASE","message":"redacted human text","details":{"fields":"..."}}`; `refresh` is `{"refreshed_at":"RFC3339 UTC","source":"cache|repository|session|unavailable|none","stale":true|false}`. `GET` schemas: status `{repository,targets,target_details,stale,duplicates,snapshot_count,repository_size_bytes,last_backup,last_check}` (`target_details` contains the target summaries from the same refresh); target `{target,last_backup,node,size_bytes,snapshot_count,consistency,retention,stale,duplicate,active_copies,inactive_copies}`; snapshot `{id,time,node,kind,size_bytes,volume_created_at,tags,retained}`; node `{node,last_heartbeat,last_agent_run,docker_health,active_targets,inactive_targets,recent_failures}`. Write preflight/action requests use only `target`, `node`, `snapshot`, `settings`, `force` fields where applicable; action responses use `{status,run_id,job_id,result,error}`. Write status is `preflight`, `running`, `completed`, `failed`, or `cancelled`; transient write failures may expose an explicit retry action, but the backend does not automatically retry UI write submissions.
- `GET /api/v1/swarm/nodes` returns `{nodes:[hostname,...]}` for ready, active Swarm nodes with unique hostnames, using the fixed read-only `sb swarm nodes --json` command. Action target, node, and restore-snapshot fields use dropdowns populated from current target metadata, this Swarm inventory, and target snapshot metadata respectively. Label keys/values and lease IDs remain editable because no authoritative option inventory is exposed for them.
- Audit output is structured application log lines with subject, role, action, target/node/snapshot/run identifiers where applicable, result, and error class. Logs contain no secrets or delivery URL values.
- Repository reads inherit existing restic lock, retry, timeout and error classification settings. Read refresh failures produce `502` or `503` and may leave a bounded, timestamped cache; manual refresh always replaces or invalidates the relevant view. `GET /api/v1/status?metadata=1`, `/api/v1/targets?metadata=1`, and `/api/v1/targets/{target}/snapshots?metadata=1` omit expensive raw-data size calculations and report sizes as `null`; the original full responses remain available without that parameter. The overview and volume views render this metadata first. The overview and repository page request repository size once after rendering and on explicit refresh, without polling. A missing or failed size calculation leaves metadata visible. Repository and snapshot hashes are abbreviated in user-visible views, with longer snapshot prefixes when needed to distinguish IDs in the same timeline. Full IDs are retained for action requests, and full preflight/result details remain copyable.
- UI service hardening: read-only root filesystem, non-root UID, dropped capabilities, fixed command allowlist, no arbitrary command/argument endpoint, and no secret values in logs/errors/browser payloads. The approved Docker socket mount remains a high-impact exception: it grants effectively unrestricted Engine/Swarm control and is not made safe by `:ro`, non-root UID, or dropped capabilities. The existing repository/S3, manager-token, and alert-delivery secrets remain mounted as files and are available only to the UI process.
- Visual language: persistent desktop sidebar, fixed bottom navigation on narrow screens, restrained surfaces and borders, accent color, summary cards, concise tables and readable status badges. Provide System (default), Light and Dark themes; System follows OS preference and explicit choices persist in browser-local preferences.
- Selected-volume timeline: show only currently existing snapshots for that volume, newest first. Show backup timestamp prominently, snapshot ID, node/kind where available, and Daily and/or Weekly reason badges only if evaluated. A snapshot can have both. Do not put an availability/expiry prediction on each card.
- Volume retention panel: use the effective policy stored on the newest successful backup, explain `<daily>/<weekly>`, `backup.retention`, `SB_DEFAULT_RETENTION` default `7/4`, the first successful backup after a setting change, overlap between daily/weekly picks, keep-last behavior, and separate safety-copy retention. Explain at volume level that there is no fixed expiry date because future backups and settings can change retention.
- Selecting a snapshot marks a prospective restore point only. Restore execution is out of scope until the later write-action implementation is complete.

## 14. Test strategy
- **Unit (amd64 CI):** label parsing, tag scheme, jitter, active-copy filter, retention selection, stale/duplicate detection, error classification, redaction, API allow-list checks, lease state machine (fake clock, fake docker), idempotency, refcounting.
- **Integration (`//go:build integration`):** a harness starts 3 `docker:<pinned>-dind` nodes on one bridge network, forms a swarm (1 manager + 2 workers), starts RustFS, and loads the locally built images into each node (`docker save | docker load`). Fixtures: a generator creating files with varied uid/gid/modes, setuid, ACLs, `user.*` xattrs, file caps, hardlinks, sparse files, symlinks (incl. dangling and pointing outside), a FIFO, an empty dir, a non-ASCII name. Manifest = path, type, uid, gid, mode, size, mtime, xattrs, sha256, link target, hardlink group, allocated blocks (sparse).
- Run the integration suite on an isolated amd64 daemon before release; GitHub Actions does not run the DinD harness or gate image publication on it.
- Use a version- and digest-pinned official RustFS image only for the disposable test cluster.
- Make the local nested-Swarm harness require an explicitly selected Unix Docker socket and confirmed daemon ID, refuse a host daemon participating in Swarm, and use uniquely labelled disposable containers and an internal network. Nested Docker daemons must listen only on container-local Unix sockets; do not mount a host Docker socket or other host path into them. Never point the harness at production. Dind containers require `--privileged`, so use only a trusted local test daemon and pinned trusted images.
- The integration-only image may inject a relabel failure immediately after volume removal, pause a backup after snapshot creation, or pause a manager after persisting a quiesce record. These hooks use markers in the disposable node or container and are absent from production binaries.
- Exercise recovery runbooks in a separate disposable Swarm. For total-loss recovery, stop an S3 service, copy its data outside the nodes, remove the test Swarm and its target and S3 volumes, then rebuild the Swarm and recover S3 and the target from that independent copy.
- After committing the quiesce record and service change, the manager must confirm
  the complete specification still matches the intended quiesced state before
  accepting the lease. A concurrent redeploy fails closed and triggers rollback.
- The SSH endpoint integration test installs a pinned OpenSSH package into the
  disposable manager using packages fetched by a separate unprivileged helper.
  Its test SSH server listens only on that node's loopback interface.
- **Cross-arch:** run CI on amd64 and check that arm64 image variants contain arm64 ELF binaries. Check cross-arch restore manually once per release on a mixed cluster with the same manifest comparer (R21.3).
- **Failure injection:** kill the agent task during a lease, kill the manager container after the durable quiesce commit, `docker stack deploy` the consumer during a lease, stop the manager service before a `stop` run.

## 15. Implementation constraints
- Support named local volumes only in v1; use labels for per-target settings.
- Use one shared repository with a constant restic host and path scheme so target history continues across nodes.
- Keep scheduling internal, pruning central, and quiescing at service level in the manager. Do not use a socket proxy or container-level stop.
- Use one shared full-access S3 credential set. Restrict its exposure and document the risk and offsite-copy requirement.
- Cross-compile arm64 on amd64 CI without QEMU; validate cross-architecture restores manually.
- After a manager restart, recover services from their saved labels rather than rebuilding in-memory leases.

## 16. Assumptions
- A1: At any time, at most one node has an opted-in volume of a given name **in use**. Inactive copies on other nodes are allowed and ignored (R4.8). Two active copies = duplicate, alerted, not supported.
- A2: All nodes expose their Docker volume directory at the same host path (`SB_VOLUME_ROOT`, default `/var/lib/docker/volumes`). Actual Docker data roots and disks may differ; persistent host bind-mount aliases provide the common path. Backing disks and aliases must be mounted before backup tasks start.
- A3: The Docker socket GID is the same on all manager nodes.
- A4: Docker Engine ≥ 23 on all nodes. `docker volume prune` only removes anonymous volumes by default from 23.0; `replicated-job` and `cap_add`/`cap_drop` for services exist since 20.10.
- A5: The repository is created with `sb init` once, before the agents' first run. Agents never create it.
- A6: CI runs on GitHub-hosted amd64 runners only.
- A7: The CLI runs on a manager node (or with `DOCKER_HOST` pointing at one) in swarm mode.
