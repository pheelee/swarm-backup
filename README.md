# swarm-backup

swarm-backup is specified as a Docker Swarm backup and restore system for
opted-in, named local volumes. It uses restic and S3-compatible storage, with a
global backup agent, a service-level quiesce manager, a prune service, and an
operator CLI.

Implementation is in progress. The repository has partial agent, discovery,
backup, prune, and Swarm job components, direct-mode repository commands, and
an authenticated manager API with service-level quiesce leases and recovery.
Isolated failure-injection tests have passed, but release verification remains
incomplete. Do not deploy this version or rely on it for production backups.
The task checklist records which verification steps have passed.

## Specifications

- [Requirements](docs/spec/requirements.md): behavior and acceptance criteria.
- [Design](docs/spec/design.md): architecture, interfaces, security, and failure handling.
- [Tasks](docs/spec/tasks.md): implementation steps and their verification.

Build against all three documents. A task is complete only when its stated
verification passes; unchecked tasks are not available features.

## Prerequisites

- A supported Go toolchain, Docker with Swarm and Buildx, and a container
  registry. Pin tool, image, dependency, and GitHub Actions versions as
  required by R19.
- An isolated, trusted test Docker daemon for integration tests. The
  Docker-in-Docker harness requires privileged containers; never point it at a
  production daemon or mount a host Docker socket into a test node. The
  integration suite also runs a restricted no-op Swarm job using a local
  integration-only image:

  ```sh
  docker build --target swarm-backup-integration --tag swarm-backup:integration .
  docker build --target integration-minio --tag swarm-backup:minio-integration .
  docker build --target swarm-backup --tag swarm-backup:integration-runtime .
  docker build --target swarm-backup-manager --tag swarm-backup:integration-manager .
  SB_TEST_IMAGES=swarm-backup:integration,swarm-backup:integration-runtime,swarm-backup:integration-manager make integration
  ```
  The MinIO test image uses a checksum-verified official release binary.
- S3-compatible object storage and a separate restic repository for each test
  environment. The required integration suite uses MinIO.
- For release verification, an isolated mixed amd64/arm64 Swarm and a place to
  record the manual results.

## Swarm deployment (in progress)

`backup-stack.yml` expects pinned image references, an external non-secret
Swarm config, and five external secrets. Create `sb_runtime_env` from
`examples/runtime.env` after replacing the repository and S3 settings. Keep
secret values out of that config; the config loader accepts only an allowlist
of non-secret `SB_*` settings.

Create secrets from protected files (never pass secret contents as command-line
arguments), then create the runtime config:

```sh
docker config create sb_runtime_env examples/runtime.env
docker secret create sb_repo_password /secure/path/repo-password
docker secret create sb_s3_access_key /secure/path/s3-access-key
docker secret create sb_s3_secret_key /secure/path/s3-secret-key
docker secret create sb_shoutrrr_url /secure/path/shoutrrr-url
docker secret create sb_manager_token /secure/path/manager-token
```

Restic commands fail closed if an argument or decoded snapshot label contains a
loaded secret value. Use distinct, sufficiently long credentials that do not
occur in repository paths, volume names, or backup labels.

Before deploying, prepare the same host-side alias path, by default
`/srv/swarm-backup/volumes`, on every node. It must expose that node's actual
Docker named-volume root, even when the underlying disk or Docker data root
differs. Set `SB_HOST_VOLUME_ROOT` to the alias and ensure it equals
`SB_VOLUME_ROOT` in the runtime config. Mount the backing filesystem before
Docker starts the agent; verify the mount identity and persistence across
reboots. Also set `SB_DOCKER_SOCKET_GID` to the same Docker socket group ID on
every manager, and set both image variables to pinned tags or digests:

```sh
export SB_IMAGE=ghcr.io/pheelee/swarm-backup@sha256:<multi-arch-index>
export SB_MANAGER_IMAGE=ghcr.io/pheelee/swarm-backup-manager@sha256:<multi-arch-index>
export SB_JOB_IMAGE="$SB_IMAGE"
export SB_HOST_VOLUME_ROOT=/srv/swarm-backup/volumes
export SB_DOCKER_SOCKET_GID=<common-socket-group-id>
docker stack deploy -c backup-stack.yml swarm-backup
```

The stack's encrypted `sb-control` network is limited to agents, manager, and
jobs. The separate encrypted `sb-s3` network is used by agent, prune, and jobs;
prune has no Docker socket or control-network access. The manager has the
Swarm socket and therefore full control of the Swarm despite the socket bind
being read-only. The agent socket grants root-equivalent control of its node;
the operator CLI also has manager-level access. Use an isolated test cluster
before deployment. The manager requires the token and alert URL secrets, but
does not receive repository or S3 credentials.

For operator commands, keep `SB_JOB_IMAGE` set and load the same non-secret
settings from a local copy of the runtime config, for example
`SB_CONFIG_FILE=examples/runtime.env sb backup now`.
Use separate copies for each environment and do not commit real
repository addresses or other sensitive operational metadata.

Opt in only volumes that should be backed up. For a service-stack volume:

```yaml
volumes:
  database:
    labels:
      backup.enable: "true"
      backup.consistency: crash
      backup.retention: 7/4
```

For an existing local volume:

```sh
docker volume create \
  --label backup.enable=true \
  --label backup.consistency=crash \
  --label backup.retention=7/4 \
  database
```

The agent backs up only a local copy mounted by a running application
container. A leftover volume on a node after a move is inactive and skipped;
the copy on the node now running the service continues the snapshot history.
`crash` consistency reads a live filesystem and is not a point-in-time
snapshot; databases may need crash recovery and consistency is not guaranteed.
`stop` consistency is mediated at Swarm service level by the manager and must
fail closed when a lease cannot be obtained or renewed. Never stop application
containers individually for a backup.
The agent renews its lease while backing up; a renewal failure cancels the
backup, and the manager restores services when the lease is released or expires.
Manager restart recovery uses the durable service labels, but agents must treat
an unavailable manager as a skipped target. The manager's Swarm socket grants
full Swarm control and is a root-equivalent trust boundary; keep its encrypted
control network limited to agents and backup/restore jobs, and give it no S3 or
repository credentials. Enable `stop` consistency only after testing manager
recovery and failure behavior in an isolated cluster.

Do not run `docker volume prune --all`: it can remove data for services scaled
to zero. Review exact volume labels and service references before removing any
volume. All components share one full-access S3 key set; use S3 bucket
versioning and an independently administered offsite copy to reduce the
impact of a compromised node or deleted repository.

Restic's working set depends on repository metadata and the volume's file
tree; measure representative runs before setting limits. Small arm64 nodes
need additional memory and disk-cache headroom. The backup format does not
preserve ctime, atime, inode numbers, sockets, `trusted.*` xattrs, or SELinux
labels without suitable restore privileges. These are fidelity limits, not
test failures.

### Recovery runbooks

These procedures passed an isolated recovery exercise; see
[`docs/runbook-validation.md`](docs/runbook-validation.md) for its scope and
limitations. Use the same non-secret `SB_CONFIG_FILE` and protected Swarm
secrets used for deployment. Run `sb` from a manager with access to its Docker
socket. Record target names, snapshot IDs, node names, service specifications,
and independent storage recovery instructions before an incident. Direct-mode
restore is not implemented.

**Whole target on a new node**

1. Join the new node to the Swarm, prepare and verify its volume-root alias,
   and confirm the backup stack and secrets are available.
2. Keep consumers stopped. Run `sb snapshots volume:<name>` and choose a
   snapshot, then run `sb restore volume:<name> --node <new-node> --snapshot <id>`.
   If a destination already contains data, inspect it first; restore refuses
   a nonempty volume without `--overwrite`.
3. Verify application data and metadata before starting or moving consumers.
   Verify that the application runs correctly before removing an old copy.

**Planned move**

1. Stop writes and scale the application service to zero. Run
   `sb backup now --node <old-node> --target volume:<name> --include-inactive`,
   then choose the resulting ID from `sb snapshots volume:<name>`.
2. Restore that snapshot to the destination with
   `sb restore volume:<name> --node <new-node> --snapshot <id>` while the
   service remains stopped. Verify the restored data and metadata.
3. Update the service's placement to the new node and scale it back up. Check
   the application, run `sb backup now --node <new-node> --target volume:<name>`,
   and confirm the new snapshot. Remove the old copy only after these checks.

**Whole Swarm lost**

1. Recover S3 and its backing storage from an independently protected copy
   first, including its endpoint and credentials, if S3 ran on the lost
   Swarm. If both the Swarm and its only S3 copy are lost, these backups
   cannot recover the data.
2. Rebuild the Swarm and node volume-root aliases. Recreate the runtime config
   and external secrets from protected copies, then deploy the backup stack.
   Verify repository access with `sb ls` and `sb snapshots volume:<name>`;
   do not initialize a new empty repository over the recovered one.
3. Restore every target to its intended node using an explicit snapshot ID,
   as in the new-node procedure. Verify its contents and metadata, then
   recreate and start application services. Test the applications before
   resuming normal operation.

Use `sb relabel <volume> --node <hostname> --set backup.enable=true` to opt in
an existing volume; use `--set backup.retention=7/4` or
`--unset backup.exclude` to change its settings. Relabel refuses active service
references unless `--force` or `--quiesce` is supplied, and always refuses a
local container consumer. One node-pinned job snapshots the existing data with
the new labels, confirms that snapshot, re-creates the volume with its original
driver options and labels, then restores and verifies the data. A quiesce lease
is held through the full operation. If removal succeeds but a later step fails,
the command prints the snapshot ID and a `sb restore` recovery command.

To run the integration harness, first select a disposable, rootful Docker
daemon that is not participating in a Swarm. Set `SB_TEST_DOCKER_HOST` to its
Unix socket, `SB_TEST_DAEMON_ID` to the exact ID returned by that socket, and
`SB_TEST_DIND_CONFIRM=I_CONFIRM_THIS_IS_AN_ISOLATED_TEST_DAEMON`; then run
`make integration` before release. GitHub Actions does not run this suite or
gate publication on it. The harness refuses mismatched IDs, active Swarm daemons,
rootless daemons, and non-Unix endpoints. It creates a uniquely labelled
internal network, three privileged DinD nodes and MinIO, then removes only
resources bearing its own run labels. It does not mount host sockets or paths
into DinD nodes. Set `SB_TEST_IMAGES` to a comma-separated list of locally
available image names to load those images into each nested daemon. Never use
the production Docker socket for this test.

The scheduled Renovate workflow uses the GitHub App configured by the
`GHA_IRBE_AUTOMATION_APP_ID` repository variable and
`GHA_IRBE_AUTOMATION_APP_PRIVATE_KEY` repository secret. Install the app on
this repository with read/write access to contents, issues, pull requests, and
workflows; see [Renovate's GitHub App permissions](https://docs.renovatebot.com/modules/platform/github/#running-as-a-github-app)
for the full list. Set `GHCR_IO_TOKEN` as a repository secret if Renovate needs
to inspect private GHCR images. The workflow can also be started manually from
GitHub Actions.

The root `Dockerfile` provides `swarm-backup` and `swarm-backup-manager`
targets. Build and publish both architectures with Buildx:

```sh
docker buildx build --platform linux/amd64,linux/arm64 \
  --target swarm-backup --tag ghcr.io/pheelee/swarm-backup:vX.Y.Z --push .
docker buildx build --platform linux/amd64,linux/arm64 \
  --target swarm-backup-manager --tag ghcr.io/pheelee/swarm-backup-manager:vX.Y.Z --push .
```

The backup target uses checksum-verified Restic archives; verify the image
architecture and Restic version before using an image as `SB_JOB_IMAGE`.

## Build from scratch

1. **Foundation — T1–T9.** Create the Go module, command entry points,
   Makefile, and CI scaffolding. Implement strict configuration and label
   parsing, Docker API interfaces, bounded retries and alerts, restic
   execution, snapshot tagging, and lock-wait configuration. Add the unit tests
   specified for each task; complete the image and release parts of T2 during
   delivery.
2. **Agent — T10–T12.** Discovery, scheduling, and sequential backup execution
   are implemented, including source filesystem identity checks before and
   after each copy and snapshot cleanup on post-copy mismatch. Complete the
   isolated integration verification for source aliases and wrong-root refusal.
3. **Integration infrastructure — T13–T15.** Build a disposable multi-node
   Docker-in-Docker Swarm with MinIO and a metadata manifest comparer. Test
   cross-node backups, exclusions, special files, active-copy selection, and
   failure handling once the required components and images exist. RustFS may
   also be tested as an S3-compatible backend; it does not replace the required
   MinIO suite.
4. **Repository operations — T16–T21 and T23–T24.** Pruning, restricted
   one-shot jobs, repository initialization/queries, on-demand backups,
   restore, and relabel are implemented. Verify locking, cleanup, exit-code,
   restore, and relabel behavior in the isolated cluster before release.
5. **Quiesce manager — T31–T41.** Lease state, durable service undo records,
   authenticated endpoints, expiry recovery, and agent/one-shot backup
   integration are implemented and have passed isolated deployment,
   global-service, restore, and failure-injection tests.
6. **Delivery — T25–T27 and T39.** Multi-architecture builds, CI, stack, and
   operator setup documentation are implemented. Verify pinned image
   references, stack placeholders, deployment, and runbooks in the isolated
   cluster.
7. **Release gates — T28–T30 and T41.** Run the required cross-node and
   failure-injection tests; verify snapshot metadata, backup and restore
   fidelity, arm64 image binaries, and both directions of manual cross-arch
   restore. Record the results and complete the operational runbooks before
   release.

After the module and Makefile exist, run the unit tests, linter, and build
targets defined in T1. Run integration and release checks only after their
harnesses and targets have been implemented. Do not treat an unimplemented
command as a test.

## Direct repository commands (partial)

The direct repository commands use explicit direct mode:
`sb --direct init`, `sb --direct ls`, `sb --direct snapshots <target>`, and
`sb --direct status`. They invoke the local `restic` binary from `PATH` and use
`SB_REPOSITORY`, with `SB_REPO_PASSWORD`, `SB_S3_ACCESS_KEY`, and
`SB_S3_SECRET_KEY` or their corresponding `*_FILE` variables. When both forms
are set, the file takes precedence. The password is passed to restic through a
temporary, permission-restricted file that is removed when the command exits.
Direct restore, backup, prune, and destructive operations are not available.

Without `--direct`, those repository commands submit a single-task Swarm job.
They require `SB_JOB_IMAGE` to specify a tagged or digest-pinned image, the
`sb-control` overlay network (or `SB_CONTROL_NETWORK`), the Swarm secrets
`sb_repo_password`, `sb_s3_access_key`, `sb_s3_secret_key`, and
`sb_shoutrrr_url`, and an active manager Docker endpoint. The manager also
requires `sb_manager_token` and `sb_shoutrrr_url`; `sb backup now` jobs mount
the manager token for stop-consistency leases, and `sb relabel` jobs mount it
for stop-consistency or `--quiesce` (the secret is required by the job either
way). `SB_S3_NETWORK`
attaches the job to an additional network when configured. The operator uses
Docker CLI endpoint resolution, including the selected Docker context and SSH
contexts; SSH connections require an installed SSH client.

`sb forget-target <target> --yes` is a Swarm job that forgets all matching
backup and safety snapshots without pruning repository data. Direct mode
intentionally does not expose this destructive operation.

`sb backup now [--node <hostname>]... [--target <identity>]...
[--include-inactive]` runs one restricted job on each selected ready node (all
ready nodes by default). It reports per-node results; an explicitly requested
target must be active or known inactive on at least one selected node.
`--include-inactive` requires both an explicit node and target. The command
passes the manager token to its job and requests a lease for stop-consistency
targets; it fails closed if quiescing is unavailable. Inactive-target backup, source bind aliases, and scheduled stop-mode backups
have passed isolated integration testing. Docker and node PID 1 must share a
mount namespace for source identity verification.

`sb restore <target> --node <hostname> [--snapshot <id>] [--from-node <node>]`
supports `--as <new-volume>`, `--dry-run`, `--overwrite`, `--safety-copy`,
`--force`, and `--quiesce`. It pins the restore job to the requested node,
refuses active service references unless forced or quiesced, checks local
containers and destination contents in the job, and verifies Restic content
plus restored entry metadata. Dry-run runs a pinned read-only preflight job,
reports snapshot/service/local-volume results, and does not mount or create the
destination volume. Cross-node restore, quiesced overwrite, and refusal paths
have passed isolated integration testing.
Use `--snapshot <id>` to restore a reported safety copy explicitly; automatic
selection chooses only normal backups.

`sb relabel <volume> --node <hostname> (--set K=V | --unset K)...` updates
backup labels on an existing local volume, including opting in an unlabeled
volume. It preserves non-backup Docker labels and driver options. Use
`--force` only to bypass the manager-visible service-reference check; it does
not bypass the node-local consumer check. `--quiesce` stops referencing
services and keeps them stopped until the backup, volume replacement, restore,
and verification finish. The relabel job is the only job allowed to mount the
configured volumes root read-write, and only for this operation. Opt-in,
retention changes, and recovery after an injected removal failure have passed
isolated integration testing.

The Swarm-only `sb jobs gc [--dry-run]` command is implemented for recognized,
single-replica job services with one terminal task older than 24 hours. It
rechecks service ownership, version, and task identity before removal. Other
job operations remain subject to the isolated integration gates below.

## Operational reminders

- Use volume labels as the only per-target configuration. Back up only an
  active copy mounted by a running application container unless the operator
  explicitly requests an inactive copy. A service scaled to zero eventually
  becomes stale unless it is backed up again.
- The prune service defaults to 05:00 UTC daily, keeps safety-copy snapshots
  for 30 days, and checks one of 30 rotating data subsets per run. These
  defaults are configurable with `SB_PRUNE_SCHEDULE`, `SB_SAFETY_KEEP`, and
  `SB_CHECK_READ_DATA_SUBSETS`; stale detection defaults to `36h` via
  `SB_STALE_AFTER`.
- `crash` consistency reads a live filesystem, not a point-in-time snapshot.
  Database crash recovery may be needed and is not guaranteed. `stop`
  consistency must fail closed if a service-level quiesce lease cannot be
  obtained; never stop individual containers for quiescing.
- Bind the actual Docker volume root read-only at a common host alias on each
  node, including nodes with different Docker data roots or disks. Ensure the
  underlying mount is available before the agent starts. Verify filesystem
  identity, rather than trusting the alias or a directory name.
- Treat Docker socket access as privileged: even a read-only socket bind grants
  full Docker API access. Document the node and Swarm blast radius of each
  component, keep secrets out of logs and arguments, and use external Swarm
  secrets. Keep an independent offsite repository copy.
- Never use `docker volume prune --all` indiscriminately: it can remove volumes
  belonging to services scaled to zero. Avoid `--all`, or use
  `--filter label!=backup.enable=true` with suitable safeguards.
- Restoration limitations include ctime, atime, inode numbers, sockets,
  `trusted.*` xattrs, and SELinux labels without suitable restore privileges.
  Measure resource use, especially on small arm64 nodes, before deployment.
- Before release, provide and follow runbooks for a whole-volume restore to a
  new node, a planned move, and recovery when the whole Swarm is lost,
  including when S3 normally runs on that Swarm.
