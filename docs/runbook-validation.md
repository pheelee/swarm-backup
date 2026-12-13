# Runbook validation

## 2026-12-12: isolated amd64 Swarm

`TestRecoveryRunbooks` passed with three Docker 27.5.1 DinD nodes, the
integration MinIO release `RELEASE.2025-02-07T23-21-09Z`, and production
backup and manager binaries. The outer disposable daemon ran Docker 29.9.3.

- **New node:** restored a selected snapshot to a clean worker and checked
  the file content and mode.
- **Planned move:** stopped the service, backed up the inactive source,
  restored to the worker, started the service there, and confirmed the
  worker's next snapshot had the source snapshot as its parent.
- **Whole Swarm loss:** stopped the Swarm-hosted MinIO service, copied its
  storage outside the nodes, removed Swarm membership and the test target
  and S3 volumes, rebuilt the Swarm and S3 from that copy, recreated secrets
  and the backup stack, restored the target, checked its content and mode,
  and restarted the application fixture.

The total-loss test simulates loss by removing Swarm state and the named
test volumes; it does not physically destroy the nodes. The application is
a test fixture, not a production workload.

## 2026-12-12: mixed-architecture restore

A private two-node Swarm used separate Ubuntu 24.04 guests on `arch`, linked
over a loopback-only QEMU socket: an amd64 KVM guest and an arm64 guest
emulated by QEMU 11.1.4 TCG. Both ran Docker 29.1.3 and architecture-specific
integration images with restic 0.18.1. MinIO ran on the amd64 guest.

On each node, the fixture generator created a source volume and manifest.
`sb backup now` backed up each volume to the shared repository, and
`sb restore` restored it to a new volume on the opposite node. The same
fixture manifest comparer used by the cross-node integration test passed
in both directions:

- amd64 → emulated arm64: snapshot `3250872de6121048bbf43b65b1fb22ef7766a90e2be5135cf3cd6be30dc00f93`.
- emulated arm64 → amd64: snapshot `6746a80a045151017f4fa10d28e905c3bca016588653f27d0f9f511811de287a`.

The restore jobs also reported content and metadata verification successful.
This tests arm64 userspace and kernel behavior under emulation, not a native
arm64 machine or its storage hardware.

## 2026-12-13: RustFS integration

The integration suite ran on an isolated amd64 QEMU guest on `arch`, using
RustFS 1.0.7 and Docker 27.5.1 DinD nodes. All tests passed except the recovery
runbook, which exposed that Docker image export does not retain the registry
digest reference. After fixing the image transfer, `TestRecoveryRunbooks`
passed separately, including the whole-Swarm recovery with RustFS storage.
The harness removed its test containers, networks and temporary image tag.
