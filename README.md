# swarm-backup

swarm-backup is specified as a Docker Swarm backup and restore system for
opted-in, named local volumes. It uses restic and S3-compatible storage, with a
global backup agent, a service-level quiesce manager, a prune service, and an
operator CLI.

This repository currently contains the specifications only. The software,
images, stack file, test harness, and operational commands described below must
be implemented before they can be used.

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
  production daemon or mount a host Docker socket into a test node.
- S3-compatible object storage and a separate restic repository for each test
  environment. The required integration suite uses MinIO.
- For release verification, an isolated mixed amd64/arm64 Swarm and a place to
  record the manual results.

## Build from scratch

1. **Foundation — T1–T9.** Create the Go module, command entry points,
   Makefile, and CI scaffolding. Implement strict configuration and label
   parsing, Docker API interfaces, bounded retries and alerts, restic
   execution, snapshot tagging, and lock-wait configuration. Add the unit tests
   specified for each task; complete the image and release parts of T2 during
   delivery.
2. **Agent — T10–T12.** Discover eligible volumes and active application
   mounts, then implement the scheduler and sequential backup runner. Verify
   the real source filesystem before and after each copy and discard a snapshot
   when post-copy checks fail. A safe identity-proof mechanism for the
   long-running agent is a release prerequisite; a matching path name alone
   is insufficient.
3. **Integration infrastructure — T13–T15.** Build a disposable multi-node
   Docker-in-Docker Swarm with MinIO and a metadata manifest comparer. Test
   cross-node backups, exclusions, special files, active-copy selection, and
   failure handling once the required components and images exist. RustFS may
   also be tested as an S3-compatible backend; it does not replace the required
   MinIO suite.
4. **Repository operations — T16–T21 and T23–T24.** Implement retention and
   integrity checks, restricted one-shot job orchestration, repository
   initialization and queries, on-demand backups, restore with verification and
   safety options, and relabeling. Enforce the tasks' locking, cleanup, exit-code, and
   idempotency requirements.
5. **Quiesce manager — T31–T38 and T40.** Implement authenticated,
   service-level leases, durable undo state, renewal, expiry, recovery sweeps,
   conflict detection, and agent/restore integration. Test manager and agent
   failures before enabling `stop` consistency or `--quiesce`.
6. **Delivery — T25–T27 and T39.** Add pinned multi-architecture image builds, the
   Swarm stack, CI, and release artifacts. Document every stack placeholder,
   secret, network, volume-root mount, and operator command.
7. **Release gates — T28–T30 and T41.** Run the required cross-node and
   failure-injection tests; verify snapshot metadata, backup and restore
   fidelity, arm64 image binaries, and both directions of manual cross-arch
   restore. Record the results and complete the operational runbooks before
   release.

After the module and Makefile exist, run the unit tests, linter, and build
targets defined in T1. Run integration and release checks only after their
harnesses and targets have been implemented. Do not treat an unimplemented
command as a test.

## Operational requirements to implement and document

- Use volume labels as the only per-target configuration. Back up only an
  active copy mounted by a running application container unless the operator
  explicitly requests an inactive copy. A service scaled to zero eventually
  becomes stale unless it is backed up again.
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
- Document restoration limitations: ctime, atime, inode numbers, sockets,
  `trusted.*` xattrs, and SELinux labels without suitable restore privileges
  are not preserved. Measure and document resource use, especially on small
  arm64 nodes.
- Before release, provide and follow runbooks for a whole-volume restore to a
  new node, a planned move, and recovery when the whole Swarm is lost,
  including when S3 normally runs on that Swarm.
