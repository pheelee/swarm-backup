# swarm-backup: Design

Status: **DRAFT, awaiting approval**. Requirement references use the form `R<n>.<m>` (see `requirements.md`).

---

## 1. Component split (confirmed, with one change)

| Component | Kind | Placement | Docker socket | Repo creds | Purpose |
|---|---|---|---|---|---|
| **agent** | service, `mode: global` | every node | node-local (read-only API use) | shared S3 keys | discover, back up, report |
| **manager** | service, replicas 1 | `node.role==manager` | swarm manager socket | none | quiesce only (leases) |
| **prune** | service, replicas 1, internal scheduler | any node (default: manager) | **none** | shared S3 keys | forget/prune, check, stale/duplicate detection |
| **job** | `replicated-job`, launched per operation | pinned to `--node` | node-local | shared S3 keys | whole-volume restore, `backup now`, list/snapshots |
| **CLI `sb`** | binary/image run by operator | a manager node | swarm manager socket | none (swarm mode) / operator-supplied (direct mode) | launch jobs, preconditions, show results |

Confirmed from the prompt:
- **Scaling logic stays in the manager, not in agents.** Workers cannot call the Swarm management API. Undo/dead-man logic needs one owner. Giving every agent service-write access would make any node compromise a cluster-wide service-control compromise.
- **Prune runs centrally.** It needs an exclusive repo lock and knowledge of every target.

Challenged:
- **The prune service does not need a manager node or the Docker socket.** It only talks to S3. It keeps `node.role==manager` as a default placement (stable nodes), but the constraint can be dropped. *Reason:* the least privilege needed is no socket at all.
- **The CLI does not run restic itself by default.** Swarm secrets are readable only inside service tasks, so in *swarm mode* every repository operation runs as a job that has the secrets mounted. The CLI only orchestrates, and reads the job's JSON result from the service logs. *Direct mode* (`--direct`, credentials from env/files) runs restic locally for bootstrap ("everything is gone").

## 2. Architecture

```
            operator ── sb (on a manager, manager socket)
                         │ creates replicated-jobs pinned to --node, reads job logs
                         ▼
 ┌───────────── node A ─────────────┐      ┌──────── manager node ────────┐
 │ agent (global)                   │      │ manager                      │
 │  /var/run/docker.sock (local)    │─────▶│  /var/run/docker.sock (mgr)  │
 │  /var/lib/docker/volumes:ro      │ ovl  │  HTTP :8080 on sb-control    │
 │  cache volume, tmpfs /tmp        │      └──────────────────────────────┘
 │  restic ──────────────┐          │      ┌──────────────────────────────┐
 └───────────────────────│──────────┘      │ prune (replicas 1, no socket)│
                         ▼                 └──────────────┬───────────────┘
                 S3-compatible endpoint  ◀────────────────┘
       (optional: agents/jobs/prune join an external S3 overlay network)
```

Networks:
- `sb-control`: overlay, `encrypted: "true"`, not attachable. Members: agent, manager, jobs. Prune does not join. The manager has the network alias `sb-manager`, so agents and jobs can use `http://sb-manager:8080` regardless of the stack name.
- Optional external S3 network (`SB_S3_NETWORK`): joined by agent, prune and jobs when S3 runs in the swarm.

## 3. Go module, binaries, images

Module `github.com/pheelee/swarm-backup` with:
- `cmd/sb`: one binary, subcommands `agent`, `prune`, `job`, `health`, and the operator commands (§8.2).
- `cmd/sb-manager`: manager binary, subcommands `serve`, `health`.
- `internal/…`: config, labels, snapshot scheme, restic wrapper, docker wrappers (read-only and manager interfaces), alerts, cron, lease logic, logging, errors.

Images (both multi-arch):
- `ghcr.io/pheelee/swarm-backup-manager`: `FROM scratch`, only `sb-manager`, CA bundle, tzdata embedded (`time/tzdata`), `USER 65532`. No restic. **Separate image** because it holds the most privileged credential (the manager socket), so it gets the smallest possible content.
- `ghcr.io/pheelee/swarm-backup`: the production image used by agent, prune, jobs and CLI is `FROM scratch` + static `sb` + the **official static restic release binary** (pinned version, SHA-256 checked per arch in the Dockerfile) + CA bundle.
  - The agent runs in this scratch image. restic ships static Go binaries and needs only a writable `TMPDIR` (tmpfs) and its cache dir. Health is a subcommand. *Cost:* no shell for debugging. For debugging, operators run `sb` in direct mode, or a `--debug-image` override with an Alpine-based variant (not built by default).
- Dependencies: Docker Go client (`github.com/docker/docker/client`), a small cron parser (`github.com/robfig/cron/v3`), and `golang.org/x/sys/unix` for Linux filesystem metadata/xattrs. The MVP uses a narrow read-only HTTP adapter instead of the Docker client and has no scheduler yet. Everything else is stdlib (`log/slog`, `net/http`, `crypto/subtle`).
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
2. Job A on node N (volumes root mounted `:ro`, node socket): check that no local container mounts the volume (R8.5). Back up the current content as a normal `kind=backup` snapshot carrying the **new** labels, so the history starts here for newly opted-in volumes. Confirm the snapshot appears in `restic snapshots`. Then `VolumeRemove` and `VolumeCreate` (driver `local`, same driver options, new labels).
3. Job B on node N: restore that snapshot into the re-created (empty) volume with full verification (§8.4 steps 4–6).
4. If anything fails after the remove, the CLI prints the snapshot ID and the exact `sb restore … --node N` command to recover.

Downtime = backup + restore time of that volume. Rejected alternative: a central targets config file (dropped by decision: labels only).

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

Targets are processed sequentially; restic uses its own concurrency defaults. Consistency defaults to `crash` and can be overridden per volume with `backup.consistency`.

**Notifications and services**

| Variable | Purpose |
|---|---|
| `SB_MANAGER_URL` | Manager API URL; default `http://sb-manager:8080` via `sb-control` |

**Secrets** are mounted as files under `/run/secrets/`:

- `sb_repo_password`: restic repository password
- `sb_s3_access_key` and `sb_s3_secret_key`: S3 credentials
- `sb_shoutrrr_url`: Shoutrrr delivery URL
- `sb_manager_token`: manager API token

The restic child receives secrets via `RESTIC_PASSWORD_FILE` and `AWS_*` environment variables, never via arguments. The Shoutrrr URL is redacted from logs and alerts. Components log in logfmt.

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
  --one-file-system [--exclude-file <generated>]
  --retry-lock <SB_LOCK_WAIT> --json
```
- `--host swarm` is constant, and the path is identical on every node. restic picks the parent snapshot by host + paths, so history continues across nodes (R2.4).
- Volume names (`[a-zA-Z0-9][a-zA-Z0-9_.-]*`) are safe in tags (no commas).
- The `labels` tag lets a restore re-create the volume with the same opt-in settings (R8.2).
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

MVP jobs prove source identity with an additional read-only named-volume mount at
`/source-check`. `ContainerInspect` of the worker (using its default Docker
hostname) must report the expected volume name and a read-only volume mount;
`os.SameFile` must match that mount's root to the stable source directory. Retain
the initial identity and recheck after backup. A host bind alias is valid; a
lookalike directory is not. The not-yet-implemented scheduled agent needs an
equivalent identity guarantee; dynamic proof mounts cannot be assumed available
in a long-running global service. Resolving that strategy is a release prerequisite.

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
- **Swarm mode (default):** run on a manager with the manager socket. Each repository operation = `docker service create --mode replicated-job` using the `swarm-backup` image, the secrets, `sb-control` and the optional S3 network, constraint `node.hostname==<node>` (or any node for read-only queries), label `swarm-backup.component=job` on both the service and container specs. The job writes JSON-lines events and one final `result` line to stdout. The CLI follows the service logs, prints progress, decodes the result, removes the service, and maps the exit code.
- **Direct mode (`--direct`):** credentials from `SB_*` env and `*_FILE` paths. Runs restic locally. Allowed for read-only commands, `init`, and whole-volume `restore`. A direct-mode `restore` must run on the destination node itself, with access to its Docker socket. This is the bootstrap path when the swarm or its secrets are gone.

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

### 8.3 Exit codes
`0` ok · `1` completed with failures (some targets failed / stale) · `2` usage/config error · `3` precondition refused (in use, non-empty, duplicate) · `4` transient failure after retries (S3, lock, manager) · `5` verification failed · `6` internal error.

### 8.4 Restore job flow (R8)
1. CLI preflight on the manager: snapshot selection (R8.12, R8.13). Service references to the destination volume name with replicas > 0 or global mode → refuse unless `--force`/`--quiesce` (R8.4).
2. Job service spec mounts the destination as `type=volume, source=<dest>, target=/restore, VolumeOptions.Labels=<labels from snapshot>, DriverConfig=local`. Swarm creates the volume on the pinned node if it is missing, with the labels (R8.2). If the volume already exists, its labels are left unchanged (use `sb relabel` to change them). The node socket is mounted for the local checks.
3. Job: if `--quiesce`, take a lease (purpose `restore`) and renew it. Check that no other local container mounts `<dest>` (R8.5). Check that it is empty (R8.6). If `--safety-copy`, back it up with `kind=safety`.
4. `restic restore <id>:/source/volumes/<name>/_data --target /restore --sparse --verify` (+ `--overwrite always --delete` if overwriting).
5. Apply the root directory metadata (uid/gid/mode/mtime/xattrs of `_data` from the stored snapshot tree) to `/restore` (R5.2). Read `restic cat snapshot <id>` for the root tree ID, then `restic cat blob <tree-id>` for directory nodes. `restic ls --json` omits xattrs and symlink targets in the pinned MVP version (0.20.0), so it is insufficient for full metadata verification.
6. Verification (R8.3): `--verify` re-reads every restored file and checks it against the snapshot's blob hashes. Then walk `/restore` and compare it with the stored tree nodes (per-entry type, size, uid/gid, mode, mtime, link target, xattrs and hardlinks, plus missing/extra entries). Release the lease.
7. Result line → CLI. If older snapshots came from another node → reminder (R13.4).

`--dry-run` stops after step 1 plus a job that only checks the preconditions on the node (no volume creation: the dry-run job does not mount the volume and checks through the socket instead).

## 9. Docker API access per component (R16)

No socket proxy. Each component mounts its own node's `/var/run/docker.sock`. A `:ro` bind mount does **not** restrict the API, so the allowed calls are enforced in code by narrow Go interfaces (the component gets only that interface, never the raw client), plus a unit test that the only client methods referenced in the package are in the allow-list.

### 9.1 Agent (node-local by construction)
`Info`, `VolumeList`, `VolumeInspect`, `ContainerList` (filter `volume=<name>`), `ContainerInspect`. Read-only.
Why the node-local problem is solved: the socket is the local daemon's. There is no network hop, so no VIP can route to another node.

### 9.2 Job / CLI
Job: `Info`, `VolumeInspect`, `ContainerList`, `ContainerInspect`; additionally `VolumeRemove` and `VolumeCreate` in the relabel job only (separate interface). CLI (manager socket): `ServiceCreate`/`ServiceRemove`/`ServiceLogs`/`ServiceList`/`ServiceInspect`, `TaskList`, `NodeList`, limited to services labelled `swarm-backup.component=job` for create/remove.

### 9.3 Manager
`Info`, `ServiceList`, `ServiceInspectWithRaw`, `ServiceUpdate` (replicas, `TaskTemplate.Placement.Constraints`, `Spec.Labels` only), `TaskList`, `NodeInspect`. It never touches services labelled `swarm-backup.component=*` (R14.15).

## 10. Manager and quiesce protocol

### 10.1 API (JSON, `Authorization: Bearer`)
| Method | Body | Success | Errors |
|---|---|---|---|
| `POST /v1/quiesce` | `{target, node_id, purpose: backup\|restore, consistency, request_id}` | `200 {lease, ttl_seconds, max_until, services:[…]}` | `400`, `401`, `403` (consistency≠stop / own service), `409` target busy, `429` limit + `Retry-After`, `504` scale-down timeout (already rolled back) |
| `POST /v1/renew` | `{lease}` | `200 {ttl_seconds}` | `404` unknown/expired lease → agent must abort |
| `POST /v1/release` | `{lease, result: ok\|failed, message}` | `200` (also for an already-released lease) | `401` |
| `GET /healthz` | – | `200` | – |

### 10.2 Durable state (service labels)
Per affected service, per lease:
- `swarm-backup.quiesce.<lease>` = JSON `{"kind":"replicas","prev":3}` or `{"kind":"constraint","added":"node.id!=abc"}` plus `"at"` and `"target"`.
- `swarm-backup.quiesce.version` = service version index after our update (R14.10).

Leases live **in memory** (id, target, expiry, max, services). After a restart the manager knows no leases, so the sweep restores every labelled service. A running agent then gets `404` on renew and aborts (alert). *Rationale:* restart is rare. Restoring is always safe. Rebuilding leases from labels would add complexity for an edge case.

### 10.3 Quiesce algorithm
1. Validate. Per-target mutex. Global semaphore. Idempotency on `request_id`.
2. Find services whose `TaskTemplate.ContainerSpec.Mounts[]` has `Type=volume && Source==<name>`.
3. For each: write the label first (`ServiceUpdate` with the version index), then in a second update scale replicated → `0` (only when the refcount goes 0→1; otherwise only the label), or append the constraint for global. Swarm's updater does not restart tasks whose only change is a placement constraint they still satisfy, so global tasks on other nodes keep running. **To be confirmed by an integration test (T36).**
4. Wait until every task of those services *on `node_id`* (any task, for replicated) has a terminal state and `DesiredState != running`. Poll with backoff until the timeout. On timeout → undo (§10.4) and return `504`.

### 10.4 Undo (release / expiry / sweep)
For each service carrying `swarm-backup.quiesce.<lease>`: re-inspect. If the label is gone → the spec was replaced (redeploy) → alert, done. Otherwise remove our label. Replicated: if no other `quiesce.*` label remains and replicas are still `0` → set `prev`. Global: remove exactly the `added` constraint string if present. Retry transient errors with backoff (bounded, then alert and leave it to the sweep).

### 10.5 Choice: scale to 0 for replicated services
Scale-to-0 is chosen over a temporary constraint for replicated services. A constraint excluding one node would just reschedule the replicas onto another node, which, with node-local data, starts the service with an empty or wrong volume. Scale-to-0 really stops it, and the undo is a single integer. Global services can't be scaled, so they get the per-node constraint.

## 11. Security model
- **Agent:** root (reading arbitrary UIDs), `cap_drop: ALL`, `cap_add: [DAC_READ_SEARCH]`, read-only rootfs, volumes root mounted `:ro`, tmpfs `/tmp`. **Blast radius:** node socket = root on that node. It also holds the repo password and the shared full-access S3 keys, so it can read and delete the whole repo.
- **Job:** root with `CHOWN, DAC_OVERRIDE, FOWNER, FSETID, SETFCAP, MKNOD` (needed to restore ownership, modes and caps). Node socket. Short-lived.
- **Manager:** UID 65532, primary GID = docker socket GID (same on all managers, documented assumption), all caps dropped, read-only rootfs. **Blast radius:** manager socket = root on the manager node and full control of the swarm. Mitigated by its tiny surface (4 endpoints, token, encrypted overlay, call allow-list). No restic, no S3 access.
- **Prune:** no socket, no `sb-control`. Holds the shared S3 keys.
- **CLI:** whoever runs it already has the manager socket.
- **S3 credentials:** one full-access key set shared by all components (decision; restricted agent keys deferred, see §15). The README recommends bucket versioning and an offsite copy, because a compromised node can delete the repo.
- Secrets: files only. The child restic gets the password via `RESTIC_PASSWORD_FILE` and S3 keys via env. Log redaction for any value read from `/run/secrets`.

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
- Sockets are recorded but cannot be meaningfully restored; they are recreated by the application. FIFOs/devices: the agent never reads content (restic does not open them for reading).
- Not preserved: ctime, atime (restic restores atime only if stored; we do not rely on it), inode numbers, `trusted.*` xattrs (need `CAP_SYS_ADMIN`; not granted), SELinux labels when the host enforces policies that differ between nodes.
- Root metadata: handled explicitly (§8.4 step 5).

## 14. Test strategy
- **Unit (amd64 CI):** label parsing, tag scheme, jitter, active-copy filter, retention selection, stale/duplicate detection, error classification, redaction, API allow-list checks, lease state machine (fake clock, fake docker), idempotency, refcounting.
- **Integration (`//go:build integration`):** a harness starts 3 `docker:<pinned>-dind` nodes on one bridge network, forms a swarm (1 manager + 2 workers), starts MinIO, and loads the locally built images into each node (`docker save | docker load`). Fixtures: a generator creating files with varied uid/gid/modes, setuid, ACLs, `user.*` xattrs, file caps, hardlinks, sparse files, symlinks (incl. dangling and pointing outside), a FIFO, an empty dir, a non-ASCII name. Manifest = path, type, uid, gid, mode, size, mtime, xattrs, sha256, link target, hardlink group, allocated blocks (sparse).
- **Cross-arch:** not in CI (amd64-only runners, by decision). CI checks that the arm64 image variants contain arm64 ELF binaries. The restic repository format is architecture-independent, and `sb` is pure Go. Cross-arch restore is checked manually once per release on a mixed cluster with the same manifest comparer (R21.3).
- **Failure injection:** kill the agent task during a lease, kill the manager container between label write and scale-down, `docker stack deploy` the consumer during a lease, stop the manager service before a `stop` run.

## 15. Rejected alternatives
| Alternative | Reason rejected |
|---|---|
| Docker socket proxy | Dropped by decision. A proxy filters by endpoint, not by service, so it would add a component without bounding the manager's real blast radius. Node-local proxy reachability was a source of wrong answers. Narrow Go interfaces + allow-list tests instead. |
| Host bind directories in v1 | Product simplicity. Marker files, overlap rules and path-containment matching are about a third of the design. The identity prefix keeps the door open. |
| Scaling logic in agents | Workers can't manage services. No central undo owner. Larger blast radius. |
| Container-level stop | Swarm reschedules immediately (R7.2). |
| Central targets config file | Dropped by decision (labels only). `sb relabel` covers existing volumes. |
| Per-node histories (`target+node`) | Leftover copies after a move would keep being backed up, and restore would need a node choice. Active copy keeps one clean history per volume name. |
| Native arm64 CI runners / QEMU tests | Dropped by decision (amd64-only CI, Go cross-compilation). Covered by an ELF check + a manual cross-arch check. |
| Restricted S3 keys for agents | Deferred by decision: one full-access key set for now. Future hardening: agents get `GetObject/PutObject/ListBucket` + `DeleteObject` only on `<prefix>/locks/*`; prune gets full access. |
| Per-node restic host (`--host <node>`) | Breaks parent detection and continuous history when a target moves. |
| One repo per target/node | Loses cross-target dedup and complicates listing. One repo as required. |
| Prune from agents | Exclusive lock contention and racing retention. |
| Leases persisted and rebuilt after manager restart | More code for a rare event. Restoring is always the safe direction. |
| Temporary constraint for replicated services | Reschedules onto other nodes with empty volumes. |
| swarm-cronjob / external scheduler | Extra component with its own socket access. An internal cron is ~50 lines. |
| rustic | Excluded by requirement. |
| Alpine base for the agent | Not needed. restic is static. Scratch reduces CVE noise. |

## 16. Assumptions
- A1: At any time, at most one node has an opted-in volume of a given name **in use**. Inactive copies on other nodes are allowed and ignored (R4.8). Two active copies = duplicate, alerted, not supported.
- A2: All nodes expose their Docker volume directory at the same host path (`SB_VOLUME_ROOT`, default `/var/lib/docker/volumes`). Actual Docker data roots and disks may differ; persistent host bind-mount aliases provide the common path. Backing disks and aliases must be mounted before backup tasks start.
- A3: The Docker socket GID is the same on all manager nodes.
- A4: Docker Engine ≥ 23 on all nodes. `docker volume prune` only removes anonymous volumes by default from 23.0; `replicated-job` and `cap_add`/`cap_drop` for services exist since 20.10.
- A5: The repository is created with `sb init` once, before the agents' first run. Agents never create it.
- A6: CI runs on GitHub-hosted amd64 runners only.
- A7: The CLI runs on a manager node (or with `DOCKER_HOST` pointing at one) in swarm mode.
