# swarm-backup

[![CI](https://github.com/pheelee/swarm-backup/actions/workflows/ci.yml/badge.svg?branch=main)](https://github.com/pheelee/swarm-backup/actions/workflows/ci.yml)

**swarm-backup** backs up opted-in Docker Swarm local volumes to an S3-compatible repository using [restic](https://restic.net/).

swarm-backup uses a **two-component, single-image** architecture communicating over **gRPC**, with an embedded **Web UI**:
- **Manager (`swarm-backup manager`, `replicas: 1`)**: runs the embedded Web UI & HTTP API (OIDC + RBAC), gRPC control server, service-level quiesce & lease coordinator, prune & rotating integrity-check scheduler, repository read/admin operations, and Shoutrrr alerts.
- **Agent (`swarm-backup agent`, `mode: global`)**: runs on every Swarm node, connects outbound to the manager over gRPC on the encrypted `sb-control` overlay, reports all eligible local volumes (including unlabeled volumes for Web UI onboarding), runs scheduled backups, and executes manager-dispatched **Backup Now**, **Restore**, and **Relabel** operations locally.

> [!WARNING]
> Exercise the software in an isolated Swarm before production deployment.
> Keep an independent offsite copy of your repository and enable bucket versioning; do not rely on a single S3 bucket as your only backup.

---

## Features

- **Single multi-arch `FROM scratch` image** (`ghcr.io/pheelee/swarm-backup`) for `linux/amd64` and `linux/arm64`—zero manager/agent version skew.
- **Web UI replaces the CLI**: Overview (stats, repository health, data check, Admin maintenance), Volumes (backed-up targets, retention insights, newest-first vertical snapshot timeline, one-click restore point selection), and Nodes (live gRPC agents, heartbeats, and per-node volume inventory for one-click onboarding via relabelling).
- **Labels-only opt-in**: configure `backup.enable`, `backup.retention`, `backup.consistency`, and `backup.exclude` via Docker volume labels, or onboard existing unlabeled volumes directly from the Web UI (**Nodes → `<node>` → Onboard**).
- **Active-copy continuity**: backs up only opted-in volumes mounted by a running application container, keeping one continuous restic parent history when migrating workloads between nodes.
- **Service-level quiescing**: optional `stop` consistency and quiesced restore/relabel scale replicated Swarm services to `0` (or exclude the node on global services) with durable service-label recovery and fail-closed renewable leases.
- **High-fidelity Linux backups & verified restores**: preserves content, UID/GID, mode bits (setuid/setgid/sticky), POSIX ACLs, `user.*` & `security.capability` xattrs, hardlinks, sparse files, symlinks, FIFOs/device `st_rdev`, and `_data` root directory metadata.

---

## Requirements

- Docker Engine ≥ 23 with Swarm enabled on Linux `amd64` and/or `arm64` nodes.
- An S3-compatible endpoint and credentials.
- An external HTTPS reverse proxy in front of the manager's Web UI (`:8080`) and an OIDC identity provider with a named role claim.
- Go 1.27+ (with `buf` / `protoc-gen-go` / `protoc-gen-go-grpc` for protobuf changes) when building from source.

---

## Build and Test

```sh
make proto-check
make lint
make test
make build
```

Cross-compile for `arm64` without QEMU:

```sh
GOARCH=arm64 CGO_ENABLED=0 go build -trimpath ./cmd/swarm-backup
```

---

## Deploy to a Swarm

### 1. Prepare the common host volume path on every node
Ensure every Swarm node exposes its Docker volumes directory at the same path (default `/srv/swarm-backup/volumes`). If nodes use different Docker data roots or disks, create a persistent bind-mount alias (e.g. in `/etc/fstab` or a systemd mount unit) that mounts **before** Docker starts the agent.

### 2. Create the runtime config and external secrets
Copy `examples/runtime.env` and set your repository URL, S3 options, schedules, and `SB_VOLUME_ROOT` (non-secret values only):

```sh
docker config create sb_runtime_env /secure/path/runtime.env
docker secret create sb_repo_password /secure/path/repo-password
docker secret create sb_s3_access_key /secure/path/s3-access-key
docker secret create sb_s3_secret_key /secure/path/s3-secret-key
docker secret create sb_shoutrrr_url /secure/path/shoutrrr-url
docker secret create sb_manager_token /secure/path/manager-token
docker secret create sb_oidc_client_secret /secure/path/oidc-client-secret
```

Prefer the file-based `sb_oidc_client_secret` Swarm secret over `SB_OIDC_CLIENT_SECRET`, as service environment variables are visible via `docker service inspect`.

### 3. Deploy `backup-stack.yml`
Attach the `manager` service to your external HTTPS reverse-proxy network and route your domain (e.g. `https://backup.example.com`) to port `8080`:

```sh
export SB_IMAGE=ghcr.io/pheelee/swarm-backup:<pinned-tag-or-digest>
export SB_HOST_VOLUME_ROOT=/srv/swarm-backup/volumes
export SB_DOCKER_SOCKET_GID=<docker-socket-gid-on-managers>
export SB_OIDC_ISSUER=https://idp.example.com
export SB_OIDC_CLIENT_ID=swarm-backup
export SB_OIDC_REDIRECT_URL=https://backup.example.com/auth/callback
export SB_OIDC_ROLE_CLAIM=roles

docker stack deploy -c backup-stack.yml backup
```

### 4. Initialize the repository
Sign in to the Web UI as an `Admin`, open **Overview → Operations**, and click **Initialize repository** (idempotent no-op if already initialized). Alternatively set `SB_AUTO_INIT=true` in `sb_runtime_env`.

---

## Opting In Volumes

### New volumes (stack file or CLI)
```yaml
volumes:
  db:
    labels:
      backup.enable: "true"
      backup.consistency: "stop"
      backup.retention: "14/8"
      backup.exclude: "/cache;*.tmp"
```

### Existing unlabeled volumes (Web UI onboarding)
1. Open **Nodes** in the Web UI and click the node holding the volume.
2. Under **Not onboarded**, click **Onboard** next to the volume.
3. Review the pre-filled Relabel modal (`backup.enable=true`, `Quiesce` checked), run preflight, acknowledge the impact, and confirm.
4. The agent holds a `relabel` quiesce lease across: backup with new labels → confirm snapshot → remove verified exited leased task containers → recreate volume with new labels → verified restore → release lease.

---

## Safety, Consistency, and Fidelity Notes

- **Active-copy rule**: Scheduled backups only copy opted-in volumes mounted by at least one running application container on that node. A service scaled to `0` everywhere is not backed up and will trigger a stale alert after `SB_STALE_AFTER` (default `36h`). Use **Backup now** with **Include inactive volumes** before a planned long stop.
- **Volume pruning safety**: A service scaled to `0` leaves its volumes unused; `docker volume prune --all` will delete them. Never use `--all`, or protect opted-in volumes with `docker volume prune --filter label!=backup.enable=true`.
- **`crash` vs `stop` consistency**: `crash` copies the live filesystem and is **not** a point-in-time snapshot; databases depend on crash recovery, which is not guaranteed. Use `backup.consistency=stop` for databases—if the manager is unreachable or refuses a lease, `stop` targets fail closed and alert.
- **Not preserved on restore**: `ctime`, `atime`, inode numbers, `trusted.*` xattrs (requires `CAP_SYS_ADMIN`, not granted), SELinux labels across differing host policies, and Unix-domain sockets (applications recreate them).
- **Security & blast radius**: No Docker socket proxy is used. Binding `/var/run/docker.sock` (even `:ro`) grants full Docker/Swarm API control to any compromised process:
  - **Manager** compromise = Swarm-wide control + full S3 repository access. Deploy behind HTTPS + OIDC role controls for trusted administrators only.
  - **Agent** compromise = root on that node + shared full-access S3 repository credentials. Enable S3 bucket versioning and maintain an offsite copy.
- **Memory on small `arm64` nodes**: Targets are processed sequentially and each node keeps a persistent `sb_cache` volume to minimize restic index downloads. Plan ~256–512 MiB headroom on small nodes (e.g. Raspberry Pi) during large backups or restores.

---

## Runbooks

### 1. Restore a volume onto a new node
1. Open **Volumes** → select `volume:<name>`.
2. Click a snapshot card in the timeline and click **Restore selected snapshot**.
3. Choose the destination **Node**, review preflight, acknowledge, and confirm. The agent creates the volume with its saved `backup.*` labels, restores with `--sparse --verify`, applies/verifies `_data` root metadata & xattrs, and verifies the full tree.

### 2. Planned migration of a stack from Node A to Node B
1. Stop or scale down the stack on Node A.
2. In the Web UI, run **Backup now** on Node A with **Include inactive volumes** checked so the latest state is captured.
3. Run **Restore** targeting Node B (latest snapshot).
4. Update the stack's placement constraint to Node B and start it.
5. Node A's leftover volume is automatically skipped as `inactive` and can be removed once Node B is verified.

### 3. Total-loss disaster recovery ("everything is gone")
1. Rebuild the Swarm (and restore S3 from your independent offsite copy if S3 ran on the same Swarm).
2. Recreate `sb_runtime_env` and the external Swarm secrets, then deploy `backup-stack.yml`.
3. Open the Web UI (**Volumes**) and restore each target onto its new node.
4. *Without deploying the stack:* any host with stock `restic`, `RESTIC_PASSWORD_FILE`, and S3 credentials can run `restic snapshots --tag sb` and `restic restore <id>:/source/volumes/<name>/_data --target <dir> --sparse --verify`.
