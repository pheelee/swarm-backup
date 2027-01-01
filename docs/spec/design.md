# swarm-backup: Design

Status: **Approved**. Requirement references use the form `R<n>.<m>` (see `requirements.md`).

---

## 1. Component Split

swarm-backup uses **two components**: **manager** and **agent**.

| Component | Kind | Placement | Docker socket | Repo creds | Purpose |
|---|---|---|---|---|---|
| **manager** | service, `replicas: 1` | `node.role==manager` | Swarm manager socket | shared S3 keys + repo password | Web UI & HTTP API, gRPC control server, quiesce/lease coordinator, prune & rotating data-check scheduler, repository read/admin (`init`, `snapshots`, `stats`, `forget-target`), alerts |
| **agent** | service, `mode: global` | every node | node-local socket | shared S3 keys + repo password | Local volume discovery & inventory reporting (for backups and relabelling), scheduled & on-demand backups, whole-volume restore, volume relabelling |

Key architectural decisions:
- **No CLI (`sb`) and no ephemeral Swarm job services**: all operator workflows (status, target/snapshot browsing, repository init, backup now, restore, relabel, forget-target, prune now, quiesce/release) live in the manager's Web UI. Eliminating ephemeral Swarm jobs removes service-creation races, log-streaming fragility, `sb jobs gc`, `SB_JOB_IMAGE`, and Swarm-side job orchestration overhead.
- **Jobs integrated into agents**: the agent on each node already has node-local Docker access, the host volume root, `/proc/1/mountinfo`, restic, and repository credentials. Executing backup-now, restore, and relabel directly inside the target node's agent over gRPC simplifies orchestration and provides live volume inventory and progress streaming.
- **Prune and UI integrated into the manager**: the manager already runs as a singleton on a manager node. Hosting the Web UI, prune/check scheduler, repository reader, and quiesce coordinator in one process eliminates the separate `prune` and `ui` services, removes inter-service HTTP/CLI hops, and lets the UI inspect active leases and data-check status directly in memory.
- **gRPC control plane**: agents connect outbound to the manager over a persistent bidirectional gRPC stream on the encrypted `sb-control` overlay, avoiding Swarm VIP routing issues and giving the manager real-time node health and per-node volume inventories.

---

## 2. Architecture

```
            browser ── HTTPS reverse proxy ──▶ ┌────────────── manager node ──────────────┐
                                               │ manager (replicas: 1, node.role==manager)│
                                               │  • Web UI + HTTP API (:8080)             │
                                               │  • gRPC Control Server (:9090, sb-control)│
                                               │  • Quiesce & Lease Coordinator           │
                                               │  • Prune & Rotating Check Scheduler      │
                                               │  • Repository Read / Admin (restic)      │
                                               │  • /var/run/docker.sock (manager)        │
                                               │  • cache volume, check_status volume     │
                                               └────────▲────────────────────────┬────────┘
                                                        │ gRPC (bidi stream +    │
                                                        │ unary lease RPCs)      │
                                                        │ on sb-control (enc.)   │
 ┌───────────── node A ─────────────┐                   │                        │
 │ agent (global)                   │───────────────────┘                        │
 │  • /var/run/docker.sock (local)  │                                            │
 │  • /source/volumes  (:ro)        │                                            │
 │  • /target/volumes  (:rw)        │                                            │
 │  • /proc/1/mountinfo (:ro)       │                                            │
 │  • cache volume, tmpfs /tmp      │                                            │
 │  • restic ──────────────┐        │                                            │
 └─────────────────────────│────────┘                                            │
                           ▼                                                     ▼
                           └────────────▶ S3-compatible endpoint ◀───────────────┘
                                  (optional: external S3 overlay in backup-stack.yml)
```

Networks:
- `sb-control`: overlay, `encrypted: "true"`, `attachable: false`. Members: `manager` (DNS alias `sb-manager`) and `agent`. Only gRPC traffic flows over `sb-control`.
- Optional external S3 overlay network: declared statically in `backup-stack.yml` and joined by `manager` and `agent` when S3 runs inside the Swarm.
- External reverse-proxy network (deployment-specific): joined by `manager` only to expose the Web UI HTTP listener (`:8080`) to the external HTTPS reverse proxy.

Service/container ownership labels:
- `swarm-backup.component=manager` on the manager service and containers.
- `swarm-backup.component=agent` on the agent service and containers.
- Agents ignore `swarm-backup.component` containers during active-copy checks, and the manager refuses to quiesce any service carrying `swarm-backup.component` (R11.15).

---

## 3. Go Module, Binary, Image, and Protobuf

Module `github.com/pheelee/swarm-backup`:
- `proto/swarmbackup/v1/control.proto`: Protocol Buffers v3 schema for the gRPC control plane (`ControlService`). Generated Go stubs live under `internal/gen/swarmbackup/v1/` and are verified for freshness in CI.
- `cmd/swarm-backup`: single static binary with subcommands `manager`, `agent`, and `health <manager|agent>`. Embeds `web/` static assets via `go:embed`.
- `internal/…`:
  - `config`, `labels`, `snapshot`, `restic`, `alerts`, `logging`, `failure`, `resilience`, `checkstatus`
  - `dockermanager`, `dockeragent` (separate narrow allow-listed Docker interfaces + tests so manager and agent packages remain strictly isolated)
  - `quiesce` (lease state machine, durable service labels, spec hashing, recovery sweep)
  - `prune` (retention, prune runner, rotating subset check, stale/duplicate detection, non-mutating retention-reason evaluator)
  - `grpcserver`, `grpcclient` (auth interceptors, stream lifecycle, agent registry, operation dispatch/tracking)
  - `agent` (volume discovery/inventory, mountinfo identity verifier, scheduled backup runner, integrated restore & relabel executors)
  - `ui` (OIDC + PKCE + sessions, RBAC, bounded read cache, JSON API handlers, audit logger, embedded static asset server)

Image (single multi-arch `linux/amd64` and `linux/arm64`, `FROM scratch`):
- `ghcr.io/pheelee/swarm-backup`: static `swarm-backup` binary (with embedded `web/` assets) + pinned static `restic` binary (SHA-256 verified per arch) + CA bundle + `time/tzdata`.
- Using a single image eliminates manager/agent protocol version skew, shares image layers on manager nodes (which run both `manager` and the global `agent`), and simplifies CI and deployment (`SB_IMAGE`). Per-service runtime hardening (`user`, capabilities, mounts, secrets, networks) is enforced in `backup-stack.yml`.

Build:
- CI runs on `amd64` only. The Dockerfile uses `FROM --platform=$BUILDPLATFORM golang:<pinned>` and cross-compiles with `GOOS=linux GOARCH=$TARGETARCH CGO_ENABLED=0`. No QEMU is needed. CI verifies ELF machine types for `swarm-backup` and `restic` in both architecture variants (R17.1, R17.3).
- Core dependencies: `github.com/docker/docker/client`, `google.golang.org/grpc`, `google.golang.org/protobuf`, `github.com/robfig/cron/v3`, `golang.org/x/sys/unix`, and standard library for HTTP, logging, crypto, and constant-time comparisons.

---

## 4. Configuration and Secrets

### 4.1 Volume Labels (Per-Target Configuration, R1.2–R1.3)

| Label | Values | Default |
|---|---|---|
| `backup.enable` | `true` / `false` | `false` |
| `backup.retention` | `<daily>/<weekly>`, e.g. `14/8` | `7/4` (or `SB_DEFAULT_RETENTION`) |
| `backup.consistency` | `crash` / `stop` | `crash` |
| `backup.exclude` | restic patterns separated by `;`, relative to volume root | none |

Labels are fixed at Docker volume creation time. Existing volumes (unlabeled or labeled) are opted in or updated through the Web UI **Relabel** action (R9).

### 4.2 Runtime Configuration (`sb_runtime_env` Config + Environment)

Both services mount the external `sb_runtime_env` Docker config at `/run/configs/swarm-backup.env` (`SB_CONFIG_FILE`), containing only allow-listed non-secret `KEY=value` settings.

**Repository and storage**
| Variable | Purpose |
|---|---|
| `SB_REPOSITORY` | restic repository, e.g. `s3:https://host[:port]/bucket/prefix` |
| `SB_S3_REGION` | Optional S3 region |
| `SB_S3_BUCKET_LOOKUP` | Optional `auto`, `path`, or `dns` (`-o s3.bucket-lookup=`) |
| `SB_VOLUME_ROOT` | Host path exposing the Docker volume directory; default `/var/lib/docker/volumes` |
| `SB_LOCK_WAIT` | Maximum wait for an exclusive restic lock; default `30m` (`--retry-lock`) |
| `SB_AUTO_INIT` | Optional `true`/`false` (default `false`); if `true`, manager initializes a missing repository on startup |

**Scheduling and retention**
| Variable | Purpose |
|---|---|
| `SB_SCHEDULE` | Agent backup cron schedule; default `0 2 * * *` |
| `SB_JITTER` | Per-node deterministic start offset window; default `60m` |
| `SB_DEFAULT_RETENTION` | Default `<daily>/<weekly>` retention; default `7/4` |
| `SB_STALE_AFTER` | Age after which a target is flagged stale; default `36h` |
| `SB_PRUNE_SCHEDULE` | Manager prune/check cron schedule; default `0 5 * * *` |
| `SB_SAFETY_KEEP` | Safety-copy retention window in positive whole hours or days (e.g. `12h`, `30d`); default `30d` |
| `SB_CHECK_READ_DATA_SUBSETS` | Number of rotating subsets `N`; default `30` |

**gRPC, Manager, and Web UI**
| Variable | Purpose |
|---|---|
| `SB_GRPC_LISTEN_ADDRESS` | Manager gRPC bind address on `sb-control`; default `:9090` |
| `SB_MANAGER_GRPC_ADDR` | Agent target address for manager gRPC; default `sb-manager:9090` |
| `SB_UI_LISTEN_ADDRESS` | Manager Web UI HTTP bind address; default `:8080` |
| `SB_CHECK_STATUS_FILE` | Path for persisted rotating data-check status; default `/var/lib/swarm-backup/data-check.json` |
| `SB_OIDC_ISSUER` | Exact OIDC issuer URL |
| `SB_OIDC_CLIENT_ID` | OIDC client ID |
| `SB_OIDC_REDIRECT_URL` | Exact OIDC callback URL behind the external HTTPS proxy |
| `SB_OIDC_ROLE_CLAIM` | OIDC claim name carrying role values; default `roles` |
| `SB_OIDC_ROLE_VIEWER` / `OPERATOR` / `ADMIN` | Exact case-sensitive role claim values mapped to `Viewer`, `Operator`, `Admin` |
| `SB_OIDC_CLIENT_SECRET_FILE` | Path to OIDC client secret file; default `/run/secrets/sb_oidc_client_secret` |
| `SB_OIDC_CLIENT_SECRET` | Alternative env var for OIDC client secret (mutually exclusive with `SB_OIDC_CLIENT_SECRET_FILE`; secret file preferred) |

### 4.3 Secrets (`/run/secrets/`)

| Secret | Mounted on | Purpose |
|---|---|---|
| `sb_repo_password` | manager, agent | restic repository password (`RESTIC_PASSWORD_FILE`) |
| `sb_s3_access_key` | manager, agent | S3 access key (`AWS_ACCESS_KEY_ID`) |
| `sb_s3_secret_key` | manager, agent | S3 secret key (`AWS_SECRET_ACCESS_KEY`) |
| `sb_shoutrrr_url` | manager, agent | Shoutrrr notification URL (agent uses it if manager is unreachable during scheduled backup failure) |
| `sb_manager_token` | manager, agent | Shared bearer token authenticating gRPC calls on `sb-control` |
| `sb_oidc_client_secret` | manager | OIDC client secret (preferred over env var) |

Before launching `restic`, both components reject any argv containing loaded secret values (including decoded snapshot label metadata). All secret values and Shoutrrr URLs are redacted from logs, errors, alerts, and API payloads (R14.2).

---

## 5. Snapshot Scheme (R2)

Every backup of target `volume:<name>` executes:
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
- Constant `--host swarm` and constant `/source/volumes/<name>/_data` path ensure restic continues one parent chain when a volume moves between nodes (R2.4).
- `labels` preserves `backup.*` settings so restore on a new node recreates the volume with identical opt-in labels (R8.2).
- `rootuid`/`rootgid`/`rootmode`/`rootmtime` preserve `_data` directory metadata; restore refuses snapshots lacking these tags or the `_data` tree entry (R5.2).
- Exclude translation: `/pattern` → `<source>/pattern`, unanchored `pattern` → `<source>/**/pattern`. Directories with `CACHEDIR.TAG` are not auto-excluded (R3.5).

---

## 6. Agent Design

### 6.1 Dual Volume-Root Mounts and Source Identity Verification
To guarantee kernel-enforced read-only source access during backups (R3.1) while supporting integrated restore and relabel writes:
- `SB_VOLUME_ROOT` is bind-mounted **read-only** at `/source/volumes` (used exclusively by backup and safety-copy reads).
- `SB_VOLUME_ROOT` is bind-mounted **read-write** at `/target/volumes` (used exclusively by restore and relabel writes).
- `/proc/1/mountinfo` is bind-mounted **read-only** at `/run/swarm-backup-host-mountinfo`.

Before and after every backup or relabel, the agent resolves the volume's Docker-reported `Mountpoint` in the node's mount namespace and `/source/volumes/<name>/_data` (or `/target/volumes/<name>/_data`) in the agent's mount namespace, verifying matching filesystem device, filesystem-relative path, inode, and volume `CreatedAt`. Missing or inconsistent mount info fails closed (R4.5).

### 6.2 Local Volume Discovery and Inventory Reporting (R1.5)
The agent inspects all Docker volumes on its node via `VolumeList`:
1. Filter out non-`local` drivers and `local` volumes with remote filesystem driver options (`type` such as `nfs`, `cifs`, `smb`, `sshfs`, etc.) (R1.4).
2. For each eligible local volume, parse `backup.*` labels (recording any validation error rather than dropping the volume) and check running application containers (`ContainerList` with `volume=<name>`, `status=running`, excluding containers carrying `swarm-backup.component`).
3. Classify each volume as:
   - `opted_in`: `backup.enable == true` with valid labels
   - `invalid`: `backup.*` labels present but malformed (records `validation_error`)
   - `unlabeled` / `disabled`: eligible local volume not opted in — **included in inventory** so operators can select it in the Web UI for relabelling!
4. Push `VolumeInventory` over the gRPC control stream on registration, after any backup/restore/relabel operation, on periodic heartbeat refresh, and on demand (`RequestInventory`).

### 6.3 Scheduled Backup Loop
Cron (`SB_SCHEDULE`) + deterministic per-node jitter (`hash(nodeID) mod SB_JITTER`):
1. Acquire in-process scheduled-run guard; if a previous scheduled run is still active, skip and log (R4.7).
2. Refresh `docker info` (node ID, hostname) and discover opted-in volumes. Invalid labels → alert and skip (R1.6).
3. Apply active-copy filter (R4.8): skip opted-in volumes with zero running application containers, counting them as `inactive`.
4. Process active targets sequentially (R4.3):
   1. Acquire per-volume execution lock (serializes against any dispatched restore/relabel on the same volume).
   2. Verify volume `CreatedAt` and `/source/volumes/<name>/_data` mountinfo identity (R4.5).
   3. If `consistency=stop`: call unary `AcquireLease(purpose=backup, consistency=stop)` over gRPC, start 30 s `RenewLease` goroutine, and wait up to 30 s for leased services' local task containers to stop (accepting `exited` containers matching task & leased service IDs; refusing any other local consumer, R7.5). Fail closed on any error (R7.3, R7.6).
   4. Execute `restic backup` (§5), parse JSON summary.
   5. Re-verify volume existence, `CreatedAt`, mountinfo identity, and source inode. On mismatch: `restic forget <new_id>` (no prune), fail target (R4.5).
   6. Deferred `ReleaseLease` with its own timeout.
5. Report run summary to manager over gRPC (and send Shoutrrr alert directly on failures if manager is unreachable).

### 6.4 Integrated Operation Executors (Dispatched via gRPC)
The agent serializes dispatched mutating operations cleanly with per-volume locks and streams `OperationProgress` events followed by one terminal `OperationResult`:

- **`BackupNow`**: runs the same per-target backup pipeline as §6.3 for the requested targets (or all active targets on this node), bypassing the active-copy filter when `include_inactive=true` (R4.9).
- **`RestorePreflight`**: inspects local volume existence, emptiness of `/source/volumes/<dest>/_data` (if present), and local container consumers without mutating or creating anything (R8.9).
- **`Restore`**:
  1. If `quiesce=true`, acquire and renew a `purpose=restore` lease over gRPC; wait up to 30 s for leased services' local task containers to stop (accepting verified `exited` containers matching task and leased service IDs; refusing any running container or any container outside the leased services unless `force=true`).
  2. Check no other local container mounts `<dest>` (unless `force=true`, R8.5).
  3. If `<dest>` does not exist, create it via `VolumeCreate` (`driver=local`, `labels` from snapshot, R8.2). Verify `/target/volumes/<dest>/_data` mountinfo identity.
  4. Check emptiness (refuse unless `overwrite=true`, R8.6). If `overwrite && safety_copy`, run `restic backup` from `/source/volumes/<dest>/_data` with `kind=safety` (R8.7).
  5. Run `restic restore <id>:/source/volumes/<src>/_data --target /target/volumes/<dest>/_data --sparse --verify` (plus `--overwrite always --delete` when overwriting, R8.8).
  6. Apply and verify root directory UID/GID/mode/mtime from snapshot root tags and root xattrs from the `_data` parent tree entry (removing stale xattrs on overwrite, R5.2).
  7. Walk `/target/volumes/<dest>/_data` and verify every entry's type, regular-file size, UID/GID, mode, mtime, symlink target, device `st_rdev`, and absent extra/missing entries against the snapshot tree (excluding source sockets, R8.3).
  8. Release lease (deferred) and push refreshed `VolumeInventory`.
- **`RelabelPreflight`**: inspects local volume existence, driver/opts eligibility, current labels, resulting merged labels, and local container consumers without mutating anything.
- **`Relabel`** (R9):
  1. If `quiesce=true`, acquire and renew a single `purpose=relabel` lease over gRPC for the entire flow (R9.3); wait up to 30 s for leased services' local task containers to stop, refusing any running container or any container outside the leased services (unless `force=true`).
  2. Verify mountinfo identity, inspect volume driver options, and compute merged `backup.*` labels (preserving non-`backup.*` labels).
  3. Run `restic backup` from `/source/volumes/<volume>/_data` as `kind=backup` carrying the **new** labels; confirm the new snapshot ID exists in the repository via `restic snapshots`.
  4. If `quiesce=true`, remove any retained local containers mounting `<volume>` **only after** re-inspecting each container to confirm `State == "exited"`, `!Running`, and matching Swarm task and leased service IDs (Swarm retains exited task containers under `TaskHistoryLimit`, which otherwise block `VolumeRemove`). Never remove running or unleased containers.
  5. Remove the volume (`VolumeRemove`) and immediately re-create it (`VolumeCreate`) with the same driver options and new labels.
  6. Restore the confirmed snapshot into `/target/volumes/<volume>/_data` and run full verification (same as `Restore` steps 5–7).
  7. If any step after `VolumeRemove` fails, return the confirmed snapshot ID in `OperationResult` so the UI displays exact recovery instructions (R9.4).
  8. Release lease (deferred) and push refreshed `VolumeInventory`.

### 6.5 Agent Health Check
`swarm-backup health agent` verifies that the agent's heartbeat file in `/tmp` was updated within 2× the tick interval (updated by both the scheduler loop and gRPC connection loop, R16.7).

---

## 7. gRPC Control Protocol (`swarmbackup.v1.ControlService`)

Defined in `proto/swarmbackup/v1/control.proto`, listening on `sb-manager:9090` over the encrypted `sb-control` overlay network (R10.1).

### 7.1 Authentication and Transport
- Every unary RPC and bidirectional stream handshake carries `authorization: Bearer <token>` in gRPC metadata.
- The manager's gRPC interceptor compares the token in constant time against `sb_manager_token` and rejects invalid/missing tokens with `codes.Unauthenticated` (R10.3).
- Transport encryption is provided by Docker Swarm's encrypted overlay (`sb-control`, IPsec). Plaintext HTTP/2 (`h2c`) runs inside the encrypted overlay; no separate gRPC CA/cert rotation is required.
- gRPC keepalive pings detect dead peers promptly; agents reconnect on disconnect with bounded exponential backoff and immediately re-send `Register` and `VolumeInventory` (R10.4).

### 7.2 Service Definition (Summary)

```protobuf
service ControlService {
  // Persistent outbound bidirectional stream initiated by each agent.
  rpc Connect(stream AgentMessage) returns (stream ManagerMessage);

  // Unary quiesce lease RPCs (used by agents for stop-mode backup, restore, relabel).
  rpc AcquireLease(QuiesceRequest) returns (AcquireLeaseResponse);
  rpc RenewLease(LeaseRef) returns (RenewLeaseResponse);
  rpc ReleaseLease(ReleaseLeaseRequest) returns (ReleaseLeaseResponse);
}
```

Stream messages:
- `AgentMessage` (`oneof`):
  - `Register`: `node_id`, `hostname`, `arch`, `agent_version`
  - `Heartbeat`: `sent_at`, `docker_healthy`, `last_scheduled_run` (timestamp, status, active/inactive/failed counts)
  - `VolumeInventory`: `observed_at`, `volumes[]` (`name`, `created_at`, `labels`, `driver_opts`, `status` [`OPTED_IN|DISABLED|UNLABELED|INVALID`], `validation_error`, `active`, `running_containers`, `effective_retention`, `effective_consistency`)
  - `OperationProgress`: `operation_id`, `phase`, `message`, `timestamp`
  - `OperationResult`: `operation_id`, `status` (`COMPLETED|FAILED|CANCELLED|REFUSED`), `error_code`, `error_class` (`transient|permanent`), `message`, `payload` (structured preflight report, backup summary, restore verification summary, or relabel result including `confirmed_snapshot_id`)
- `ManagerMessage` (`oneof`):
  - `RegisterAck`: `heartbeat_interval_seconds`
  - `RequestInventory`: `reason`
  - `DispatchOperation`: `operation_id`, `request_id`, `oneof` (`BackupNowSpec`, `RestorePreflightSpec`, `RestoreSpec`, `RelabelPreflightSpec`, `RelabelSpec`)
  - `CancelOperation`: `operation_id`, `reason`

---

## 8. Manager Design

The manager (`swarm-backup manager`) runs five coordinated in-process subsystems:

1. **gRPC Control Server & Agent Registry**:
   - Tracks connected agents keyed by `node_id` (and indexed by `hostname`), storing connection state (`online`/`offline`), last heartbeat, Docker health, last scheduled run summary, and latest `VolumeInventory`.
   - Marks an agent `offline` if heartbeats cease past 3× `heartbeat_interval` (default 90 s) or the stream closes.
   - Dispatches typed operations to online agents, tracks in-memory operation state (`running`, `completed`, `failed`, `cancelled`, `refused`) with bounded history retention (e.g. last 200 operations) for UI inspection (`GET /api/v1/operations/{id}`).
   - Rejects dispatching to offline agents immediately with a clear error (R10.5).

2. **Quiesce & Lease Coordinator** (§9):
   - Called both by gRPC unary handlers (`AcquireLease`, `RenewLease`, `ReleaseLease` for agents) and directly in-process by Web UI handlers (`leases`, emergency `release`, and restore/relabel preflight preview).

3. **Prune & Rotating Data-Check Scheduler** (R6):
   - Internal cron scheduler (`SB_PRUNE_SCHEDULE`, default `0 5 * * *`) plus on-demand trigger from Web UI (`Admin`). Single-run mutex prevents concurrent prune runs.
   - Steps:
     1. `restic unlock` (removes stale locks only).
     2. `restic snapshots --tag sb --json` → group by `target` tag.
     3. Per target: read `retention` tag from newest `kind=backup` snapshot; run `restic forget --tag sb,target=<t>,kind=backup --group-by paths --keep-daily d --keep-weekly w --keep-last 1`. For safety copies: `restic forget --tag sb,target=<t>,kind=safety --keep-within <SB_SAFETY_KEEP>`.
     4. `restic prune`.
     5. `restic check --read-data-subset=<n>/<N>` where `n = (utc_day_number mod N) + 1` (continuous across year boundaries); atomically write result, timestamp, and subset index to `SB_CHECK_STATUS_FILE` (`/var/lib/swarm-backup/data-check.json` on `sb_check_status` volume).
     6. Stale (R15.2) and duplicate (R15.3, `≥ 2` snapshots from each node with different `vcreated` inside `SB_STALE_AFTER`) detection → alert on findings.
   - Only this component may call `restic prune` / `forget --prune` (enforced by unit test, R6.4).

4. **Repository Read & Admin Engine**:
   - Executes read-only `restic` queries (`snapshots`, `stats`) and `Admin` operations (`init`, `forget` for retired targets without pruning) using the mounted secrets and `/cache` volume.
   - Non-mutating retention-reason evaluator computes Daily/Weekly/Safety reasons using the exact same grouping and rules as the prune scheduler (R12.12).
   - On startup, probes repository state; if uninitialized and `SB_AUTO_INIT=true`, runs `restic init`. Otherwise surfaces `uninitialized` state in the Web UI so an `Admin` can initialize it cleanly (R6.7).

5. **Web UI & HTTP API Server** (§11):
   - Listens on `SB_UI_LISTEN_ADDRESS` (default `:8080`), serving embedded static assets, OIDC auth routes, `GET /healthz` (unauthenticated, used by `swarm-backup health manager`), and `/api/v1/*` JSON routes.

Graceful shutdown (`SIGINT`/`SIGTERM`): stops accepting new HTTP/gRPC work, cancels in-flight operations cleanly, and exits with bounded timeout. Active quiesce leases are recovered automatically by the startup sweep when the replacement manager starts (R11.9).

---

## 9. Quiesce Protocol and Durable State (R11)

- **Durable recovery labels** per affected service, per lease:
  `swarm-backup.quiesce.<lease>` = JSON `{"kind":"replicas","prev":3}` or `{"kind":"constraint","added":"node.id!=abc"}` plus `"at"`, `"target"`, `"original_spec_hash"`, and `"quiesced_spec_hash"`.
- **Atomic write & spec verification**:
  - Persist the recovery label AND scale replicated → `0` (or append `node.id!=<node_id>` for global) in **one** version-checked `ServiceUpdate` when refcount transitions `0 → 1`. Never issue a label-only update first.
  - Swarm version indexes are opaque: use only for compare-and-swap, never predict `current + 1`.
  - After committing, re-inspect and confirm the full spec matches `quiesced_spec_hash`; a concurrent redeploy fails closed and triggers rollback.
- **Scale-to-0 rationale**: adding a node-exclusion constraint to a replicated service reschedules it onto another node with an empty or wrong local volume. Scaling to 0 stops it cleanly; global services cannot be scaled and therefore use `node.id!=<node_id>` (tasks on other nodes stay running without restarting).
- **In-memory leases**: track `lease_id`, `target`, `node_id`, `purpose`, `expiry` (default TTL 90 s, renew every 30 s), `max_until` (default 4 h), `services[]`, per-target mutex, global semaphore (default 2), `request_id` idempotency, and per-service refcounts.
- **Undo (release / expiry / startup & 60 s sweep)**:
  - Re-inspect each service carrying `swarm-backup.quiesce.<lease>`.
  - Label gone → spec replaced externally (redeploy) → alert, done.
  - Spec matches `original_spec_hash` → scale-down never took effect → remove label only.
  - Spec matches neither hash → external change occurred → preserve external change, remove only our label, alert.
  - Otherwise undo: replicated restores `prev` if no other `quiesce.*` label remains and replicas are still `0`; global removes the exact `added` constraint.

---

## 10. Docker API Access per Component (R14.4)

No socket proxy is used. Allowed Docker API calls are enforced via narrow Go interfaces and unit tests verifying no package references non-allow-listed client methods.

- **Manager** (Swarm manager socket):
  `Info`, `NodeList`, `NodeInspect`, `ServiceList`, `ServiceInspectWithRaw`, `ServiceUpdate` (restricted to `Replicas`, `TaskTemplate.Placement.Constraints`, and `Spec.Labels` only), `TaskList`. Never touches services labelled `swarm-backup.component=*`, and **never** calls `ServiceCreate`, `ServiceRemove`, or `ServiceLogs`.
- **Agent** (node-local socket):
  - Read-only discovery/backup interface: `Info`, `VolumeList`, `VolumeInspect`, `ContainerList`, `ContainerInspect`.
  - Isolated restore/relabel mutation interface (used exclusively by restore and relabel executors): `VolumeCreate`, `VolumeRemove`, and `ContainerRemove` (strictly guarded to verified `exited` `!Running` task containers belonging to an active quiesce lease during relabel).

---

## 11. Web UI and HTTP API (R12)

- **Deployment & Auth**:
  - Served by `swarm-backup manager` on `:8080` behind an external HTTPS reverse proxy.
  - OIDC authorization-code flow with discovery, PKCE, state, nonce, `HttpOnly`/`Secure`/`SameSite=Lax` session cookies, `POST /auth/logout`, no persistent sessions.
  - Exact case-sensitive role claim mapping (`Viewer`, `Operator`, `Admin`), evaluated at session creation.
  - `GET /api/v1/session` returns only `{display_name, initials, role, picture_url}` (validated absolute HTTPS URL without userinfo/fragment; rendered with `referrerpolicy=no-referrer`; initials fallback).
- **JSON Envelope**:
  Every `/api/v1/*` response has `{data, error, refresh}` with zero secret fields:
  - `error`: `null` or `{"code":"UPPER_SNAKE_CASE","message":"redacted human text","details":{...}}`
  - `refresh`: `{"refreshed_at":"RFC3339 UTC","source":"cache|repository|live|session|unavailable|none","stale":true|false}`
- **Read Performance & Presentation**:
  - No automatic polling; views refresh on open or explicit user action (R12.7).
  - Bounded in-memory cache for repository reads; node/volume/lease views reflect live manager state.
  - `?metadata=1` on `/api/v1/status`, `/api/v1/targets`, and `/api/v1/targets/{target}/snapshots` omits raw-data size calculations and returns `null` for unknown sizes; overview/repository views request size once after rendering (R12.13).
  - Abbreviated repository and snapshot hashes (≥8 chars, extended to disambiguate within a view); full IDs in action payloads and copyable details.
  - Selected-target vertical snapshot timeline: newest first, showing time, ID, node, kind, and non-mutating Daily/Weekly retention badges (`Not evaluated` on failure; never invent expiry dates) plus volume retention policy explanation (R12.12). Selecting a snapshot card marks it as the prospective restore point and pre-fills the Restore action with that target and full snapshot ID.
- **Write Actions & Relabel UX**:
  - All write actions follow a strict two-step flow: `POST /api/v1/actions/<action>/preflight` → modal displaying full preflight impact, refusals, and (for `forget`/`prune`/`release`) destructive warning → explicit checkbox acknowledgment → `POST /api/v1/actions/<action>` (server independently re-verifies role and preflight).
  - Dropdown selectors populated from live data:
    - **Nodes**: connected/known Swarm nodes from the agent registry.
    - **Relabel volumes**: fetched from `GET /api/v1/nodes/{node}/volumes`, showing all eligible local volumes on that node (opted-in, disabled, unlabeled, and invalid-label volumes) with their current labels and active/inactive state so operators can easily opt in existing volumes or edit labels.
    - **Targets & snapshots**: from repository metadata.
    - **Active leases (for `release`)**: from `GET /api/v1/leases`.
  - Every write request and outcome emits structured audit logs (`sub`, `role`, `action`, `target`/`volume`, `node`, `snapshot`, `operation_id`, `result`, `error_class`, zero secrets, R12.10).
- **Visual Language**:
  - Responsive layout with persistent desktop sidebar, fixed mobile bottom bar, compact current-page header, OIDC avatar menu, and System (default) / Light / Dark themes persisted in browser-local preferences (R12.11).

---

## 12. Security Model (R14)

- **Manager**: UID `65532`, primary GID = Docker socket GID, `cap_drop: ALL`, read-only rootfs, tmpfs `/tmp`. **Blast radius:** holds the Swarm manager Docker socket (full Swarm control), repository/S3 secrets, gRPC token, OIDC secret, and alert URL. Mitigated by OIDC + RBAC behind an external HTTPS reverse proxy, narrow Docker API allow-list (no `ServiceCreate`/`ServiceRemove`), no arbitrary command/restic execution, and encrypted `sb-control` overlay. Treat manager compromise as Swarm and repository compromise.
- **Agent**: root with `cap_drop: ALL`, `cap_add: [DAC_READ_SEARCH, CHOWN, DAC_OVERRIDE, FOWNER, FSETID, MKNOD, SETFCAP]`, read-only rootfs, `/source/volumes:ro`, `/target/volumes:rw`, tmpfs `/tmp`. **Blast radius:** node-local Docker socket (= root on that node) plus shared full-access S3/repository credentials. *Trade-off:* integrating restore and relabel into the agent grants restore capabilities and `/target/volumes:rw` to the persistent agent container rather than ephemeral jobs, in exchange for removing Swarm job creation entirely from the manager.
- **S3 credentials**: one shared full-access key set. Recommend bucket versioning and an independent offsite copy.
- **Secrets**: mounted as Swarm secret files under `/run/secrets/` (OIDC client secret optionally via env var, file recommended). Strictly redacted from logs, errors, alerts, tags, and API responses.

---

## 13. Failure Modes

| Failure | Behaviour |
|---|---|
| S3 unreachable | restic fails → `transient`, retried (bounded), target/operation failed, alert. Other targets continue. |
| Repo locked by prune | Agents wait via `--retry-lock` up to `SB_LOCK_WAIT`, then fail `transient`. |
| gRPC stream drops | Agent reconnects with bounded exponential backoff and re-registers inventory; manager marks agent offline after liveness timeout and rejects new dispatches to it. |
| Agent killed mid-backup (`crash`) | Stale restic lock cleared by `unlock` / restic; no partial snapshot (atomic commit). |
| Agent killed mid-lease | Renew stops → lease expires (≤ TTL) → manager restores services and alerts. |
| Agent killed mid-dispatched operation | Stream closes → manager marks operation `failed` (`agent_disconnected`) and alerts; any held lease expires and rolls back. Re-running is safe (R16.6). |
| Manager killed mid-quiesce or failover | Durable service labels live in Swarm Raft → new manager's startup sweep restores services and alerts. Agent gets gRPC error / `NOT_FOUND` on renew and aborts. |
| Consumer redeploy during lease | Spec hash diverges → agent local container check aborts, or manager undo preserves external change, removes only its labels, and alerts. |
| Manager unreachable during scheduled backup | `crash` targets still back up; `stop` targets fail closed (skipped + direct Shoutrrr alert from agent). |
| Volume deleted/recreated during backup | Post-check (R4.5) → new snapshot forgotten (no prune), target failed, alert. |
| Relabel fails after `VolumeRemove` | Confirmed snapshot already verified in repository before removal → agent & UI report snapshot ID and restore steps (R9.4). |
| Duplicate active copies on two nodes | Both back up into one history → prune flags duplicate and alerts (R15.3); restore refuses auto-select (R8.12). |
| Service scaled to 0 everywhere | Target inactive on all nodes → skipped → stale alert after `SB_STALE_AFTER`. |
| Disk full on restore | restic fails → volume partially restored → operator fixes space and re-runs restore with `overwrite`. |
| Shoutrrr delivery down | Logged, run outcome unaffected (R13.3). |

---

## 14. Fidelity Notes (R5)

- Preserved by restic + explicit agent root handling: byte-identical file content, numeric UID/GID, mode bits (incl. setuid/setgid/sticky), mtime, symlinks, hardlinks (within a volume), Linux xattrs (incl. `system.posix_acl_*`, `user.*`, `security.capability`), sparse files (`--sparse`), FIFOs, device-node major/minor numbers (`st_rdev`), and `_data` volume-root ownership/mode/mtime/xattrs.
- Sockets are recorded by restic but not restored (applications recreate them); omitted from restore comparison while unexpected restored entries still fail verification.
- Not preserved: ctime, atime, inode numbers, `trusted.*` xattrs (require `CAP_SYS_ADMIN`, not granted), SELinux labels across nodes with differing policies.

---

## 15. Test Strategy (R18)

- **Unit (`amd64` CI)**: label parsing, snapshot tag codec, jitter & cron scheduler, active-copy filter, volume inventory classification, retention & non-mutating retention-reason evaluator, stale/duplicate boundaries, error classification & redaction, Docker API allow-list tests (manager & agent), lease state machine (fake clock, fake Docker), gRPC auth/stream/dispatch tests, OIDC/RBAC/UI handler & cache tests.
- **Integration (`//go:build integration`, isolated `amd64` daemon outside CI)**:
  - Disposable 3-node `docker:<pinned>-dind` Swarm (1 manager + 2 workers) + pinned official RustFS container, guarded by explicit daemon ID confirmation and refusing any Swarm-joined host daemon.
  - Full fidelity fixture generator + manifest comparer (content SHA-256, entry type, UID/GID, modes, mtime, ACLs, xattrs, file caps, hardlinks, sparse allocated blocks, symlinks, FIFO/char/block device `st_rdev`, closed Unix socket, empty dir, non-ASCII, `_data` root metadata).
  - Covers: scheduled & manual backups, active-copy move continuity, lock interplay during prune, cross-node restore via gRPC, relabel of unlabeled and labeled volumes via agent inventory + gRPC, quiesce of replicated and global services (verifying other-node global tasks do not restart), Web UI API end-to-end flows, and failure injection (agent killed mid-lease & mid-operation, manager killed mid-quiesce, redeploy during lease, manager unreachable, post-removal relabel failure).
- **Cross-arch**: CI verifies `arm64` ELF binaries (`swarm-backup` and `restic`) in the image; manual mixed-arch restore (`amd64` ↔ `arm64`) validated once per release and recorded in `docs/runbook-validation.md`.

---

## 16. Assumptions and Constraints

- **A1**: At any time, at most one node has an opted-in volume of a given name actively in use. Inactive leftovers on other nodes are ignored (R4.8); two active copies trigger a duplicate alert (R15.3).
- **A2**: All nodes expose their Docker volume directory at the same host path (`SB_VOLUME_ROOT`, via persistent host bind-mount aliases where underlying disks differ), mounted before Docker starts the agent.
- **A3**: The Docker socket GID is identical on all manager nodes.
- **A4**: Docker Engine ≥ 23 on all nodes.
- **A5**: An external HTTPS reverse proxy terminates TLS in front of the manager's Web UI.
- **A6**: CI runs on GitHub-hosted `amd64` runners only.
- **A7**: Disaster recovery when the entire Swarm is lost either redeploys the `manager` + `agent` stack and restores through the Web UI, or recovers directly using stock `restic` with the repository password and S3 credentials.
