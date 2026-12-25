# swarm-backup

[![CI](https://github.com/pheelee/swarm-backup/actions/workflows/ci.yml/badge.svg?branch=main)](https://github.com/pheelee/swarm-backup/actions/workflows/ci.yml)

**swarm-backup** backs up opted-in Docker Swarm local volumes to an
S3-compatible repository using [restic](https://restic.net/). A global agent
discovers and backs up active volumes; a manager coordinates service-level
quiescing; a prune service applies retention and checks repository health; and
the `sb` CLI supports backup, restore, and repository operations.

> [!WARNING]
> The requirements and design are still marked as drafts pending approval.
> Exercise the software in an isolated Swarm before considering deployment.
> Keep an independent copy of the repository; do not rely on this project as
> your only backup.

## Features

- Opt in local volumes with Docker labels; configure consistency and retention
  per volume.
- Schedule backups on Swarm nodes and keep history continuous when moving a
  workload between nodes.
- Store snapshots in an S3-compatible backend through restic.
- Restore whole volumes to a selected node, preview preconditions, create
  safety copies, and verify restored content and metadata.
- Optionally quiesce Swarm services through renewable manager leases. `stop`
  consistency fails closed if a lease cannot be obtained or maintained.
- Build and publish Linux `amd64` and `arm64` images.

## Requirements

- Docker Engine with Swarm enabled, Linux nodes, and access to a Swarm manager.
- S3-compatible storage, a restic repository, and credentials for both.
- Go 1.27.4 to build from source. Docker Buildx is needed for multi-platform
  image builds.

The application targets Linux `amd64` and `arm64`; Darwin is not supported.

## Build and test

```sh
make lint
make test
make build
```

The integration suite creates a disposable Swarm inside privileged
Docker-in-Docker nodes. Run it only against a dedicated, rootful Docker daemon
that is not part of any Swarm; never use a production Docker socket.

```sh
export SB_TEST_DOCKER_HOST=unix:///path/to/isolated/docker.sock
export SB_TEST_DAEMON_ID="$(docker --host "$SB_TEST_DOCKER_HOST" info --format '{{.ID}}')"
export SB_TEST_DIND_CONFIRM=I_CONFIRM_THIS_IS_AN_ISOLATED_TEST_DAEMON
export SB_TEST_IMAGES=swarm-backup:integration,swarm-backup:integration-runtime,swarm-backup:integration-manager

docker --host "$SB_TEST_DOCKER_HOST" build --target swarm-backup-integration --tag swarm-backup:integration .
docker --host "$SB_TEST_DOCKER_HOST" pull rustfs/rustfs:1.0.7@sha256:69bd3c4d8d79b74723bfd68c9fbd9085155d4d4b44a5a136d87502f3075cc68c
docker --host "$SB_TEST_DOCKER_HOST" build --target swarm-backup --tag swarm-backup:integration-runtime .
docker --host "$SB_TEST_DOCKER_HOST" build --target swarm-backup-manager --tag swarm-backup:integration-manager .
make integration
```

The integration harness loads RustFS as needed and cleans up only resources
created by its own run. The full suite is run manually outside GitHub Actions.

## Deploy to a Swarm

1. Prepare a common host path on every node, by default
   `/srv/swarm-backup/volumes`, that resolves to that node's actual Docker
   volume root. Ensure its backing filesystem is mounted before Docker starts
   the agent, and set `SB_VOLUME_ROOT` in the runtime config to the same path.
2. Copy `examples/runtime.env` to your deployment config and set the
   repository, S3 region and bucket lookup, network, volume root, and desired
   schedules. The Swarm config must contain non-secret settings only.
3. Create the external config and secrets from protected files:

   ```sh
   docker config create sb_runtime_env /secure/path/swarm-backup.env
   docker secret create sb_repo_password /secure/path/repo-password
   docker secret create sb_s3_access_key /secure/path/s3-access-key
   docker secret create sb_s3_secret_key /secure/path/s3-secret-key
   docker secret create sb_shoutrrr_url /secure/path/shoutrrr-url
   docker secret create sb_manager_token /secure/path/manager-token
   ```

   Use distinct, strong values; keep secret contents out of shell arguments,
   config files, labels, and logs.
4. Choose pinned, multi-architecture images and set deployment variables.
   `SB_DOCKER_SOCKET_GID` must match the Docker socket group ID on managers.
   `SB_HOST_VOLUME_ROOT` must be the common host path prepared in step 1.
   CI publishes images for `main` and version tags; prefer a verified digest
   for deployment.

   ```sh
   export SB_IMAGE=ghcr.io/pheelee/swarm-backup:<pinned-tag-or-digest>
   export SB_MANAGER_IMAGE=ghcr.io/pheelee/swarm-backup-manager:<pinned-tag-or-digest>
   export SB_JOB_IMAGE="$SB_IMAGE"
   export SB_HOST_VOLUME_ROOT=/srv/swarm-backup/volumes
   export SB_DOCKER_SOCKET_GID=<docker-socket-group-id>
   docker stack deploy --compose-file backup-stack.yml swarm-backup
   ```

   Check every stack placeholder and inspect the deployed services before
   enabling backups. See [`backup-stack.yml`](backup-stack.yml) and the
   [design](docs/spec/design.md) for network and component details.

## Opt in a volume

Set labels in a stack file:

```yaml
volumes:
  database:
    labels:
      backup.enable: "true"
      backup.consistency: crash
      backup.retention: 7/4
```

Or label an existing volume when creating it:

```sh
docker volume create \
  --label backup.enable=true \
  --label backup.consistency=crash \
  --label backup.retention=7/4 \
  database
```

Only the active local copy mounted by a running application container is
scheduled by default. `crash` consistency reads a live filesystem; databases
may require crash recovery. `stop` consistency uses Swarm service-level
quiescing, never per-container stop/kill. To change labels on an existing
volume, use `sb relabel` as described below.

## Use the CLI

Run `sb --help` for all commands, or `sb help restore` and
`sb backup now --help` for command options. `sb --direct --help` describes
direct repository mode.

Run operator commands from a Swarm manager with Docker access. Set
`SB_CONFIG_FILE` to a local copy of the non-secret runtime config, and set
`SB_JOB_IMAGE` to the same pinned backup image used by the deployment.
Repository commands in Swarm mode use the external secrets and `sb-control`
network created for the stack.

```sh
sb init
sb ls
sb snapshots volume:database
sb backup now
sb backup now --node worker-1 --target volume:database --include-inactive
sb restore volume:database --node worker-2 --dry-run
sb restore volume:database --node worker-2 --snapshot <snapshot-id>
sb relabel database --node worker-1 --set backup.retention=14/8
sb forget-target volume:old-database --yes
```

`--include-inactive` requires both `--node` and `--target`. Restore supports
`--as`, `--overwrite`, `--safety-copy`, `--force`, and `--quiesce`. Review
restore preconditions and snapshot selection before applying changes.

The optional direct repository mode (`sb --direct init`, `ls`, `snapshots`,
or `status`) uses a local restic binary and operator-supplied credentials; it
does not provide direct backup or restore. See the [requirements](docs/spec/requirements.md)
for command behavior and acceptance criteria.

## Web UI

The optional `swarm-backup-ui` service provides OIDC-authenticated views and write actions through fixed `sb` CLI argument sets. It uses server-side role checks, short-lived repeated preflights, and a required confirmation checkbox for backup, restore, relabel, forget, prune, quiesce, and release. `sb prune --dry-run` previews snapshot retention removals without changing the repository; it does not estimate reclaimed bytes. Quiesce leases created from the UI are manager-controlled and expire automatically unless released or renewed with `sb quiesce renew <lease>`; the UI does not renew manual leases.

### UI deployment

1. Create the OIDC client secret in an external Swarm secret:

   ```sh
   docker secret create sb_oidc_client_secret /secure/path/oidc-client-secret
   ```

   Alternatively, configure the UI service with `SB_OIDC_CLIENT_SECRET` in its environment instead of mounting the OIDC secret and setting `SB_OIDC_CLIENT_SECRET_FILE`. Do not set both variables: startup refuses ambiguous configuration. If neither is set, the UI reads `/run/secrets/sb_oidc_client_secret`. The sample stack uses the file-based secret.

   **Environment warning:** Docker service inspectors can read environment values, and deployment tooling may record them. Prefer a Swarm secret file where practical. The UI does not pass the OIDC secret to `sb` subprocesses.

2. Register an HTTPS redirect URI with the provider for the deployed external URL, normally `https://<ui-host>/auth/callback`.
3. Set an exact named role claim and role values at the provider so the UI receives `Viewer`, `Operator`, or `Admin`. The claim key is configurable with `SB_OIDC_ROLE_CLAIM` and defaults to `roles`; matching is exact and case-sensitive. A missing role denies UI access.
4. Deploy behind an existing external HTTPS reverse proxy. The UI itself expects no TLS termination and should be reachable by the proxy over the configured internal network.
5. Pin `SB_UI_IMAGE` to a verified tag or digest. Also set `SB_IMAGE` for job creation and `SB_JOB_IMAGE`; for normal deployments set `SB_JOB_IMAGE=$SB_IMAGE`.

   ```sh
   export SB_UI_IMAGE=ghcr.io/pheelee/swarm-backup-ui:<pinned-tag-or-digest>
   export SB_IMAGE=ghcr.io/pheelee/swarm-backup:<pinned-tag-or-digest>
   export SB_JOB_IMAGE="$SB_IMAGE"
   export SB_OIDC_ISSUER=https://identity.example/
   export SB_OIDC_CLIENT_ID=swarm-backup-ui
   export SB_OIDC_REDIRECT_URL=https://backup.example/auth/callback
   export SB_OIDC_ROLE_CLAIM=roles
   docker stack deploy --compose-file backup-stack.yml swarm-backup
   ```

The stack pins the UI to a manager, mounts the local Docker socket read-only, drops Linux capabilities, runs as non-root UID `65532`, serves static assets from the scratch image, and joins `sb-control` and `s3`. It requires the existing repository/S3, alert-delivery, manager-token, and OIDC-client credentials. It has no application database or persistent UI state.

**Security warning:** T45 mounts the manager’s Docker socket into the UI container so it can execute the fixed `sb` CLI paths. This grants effectively unrestricted Docker/Swarm control; `:ro`, non-root UID, and dropped Linux capabilities do not reduce that access. OIDC roles constrain normal requests only, not a compromised UI process. Treat UI compromise as Swarm compromise and deploy only for trusted administrators behind the configured HTTPS proxy. Review the role matrix and service limitations in the [UI specification](docs/spec/requirements.md#r22-web-ui).

## Safety and limitations

- Docker socket access is privileged. A read-only socket bind still grants
  Docker API access; the manager and UI sockets grant control of the Swarm, and
  each agent socket grants control of its node.
- Keep `sb-control` restricted to agents, manager, jobs, and the UI action
  service; the UI uses only authenticated fixed manager lease calls there. Keep
  repository and S3 credentials away from the manager.
- Do not run `docker volume prune --all` indiscriminately; it can remove
  volumes for services scaled to zero.
- Restores cover whole volumes. ctime, atime, inode numbers, sockets,
  `trusted.*` xattrs, and some SELinux labels are not preserved.
- Backups on a Swarm-hosted S3 service are recoverable only if that storage is
  independently copied and restored first.

Follow the [recovery runbooks](docs/runbook-validation.md) for a new node,
planned moves, and whole-Swarm recovery. Validation notes document the
isolated test environment and its limitations.

## Documentation and support

- [Requirements and acceptance criteria](docs/spec/requirements.md)
- [Architecture, security model, and failure handling](docs/spec/design.md)
- [Implementation and verification checklist](docs/spec/tasks.md)
- [Web UI requirements and design](docs/spec/requirements.md)
- [Recovery runbook validation notes](docs/runbook-validation.md)
- [Report a bug or request help](https://github.com/pheelee/swarm-backup/issues)

## Maintainers and contributions

Maintained by [@pheelee](https://github.com/pheelee) in
[`pheelee/swarm-backup`](https://github.com/pheelee/swarm-backup). Use GitHub
issues for questions and bug reports, and submit changes as pull requests.
Keep changes focused, update relevant documentation, and run
`make lint test build`. Changes to the integration harness must be validated
against an isolated Docker daemon. The project specifications remain drafts;
discuss behavioral changes before changing their acceptance criteria.
