# swarm-backup

## Docker volume storage on different disks or paths

Nodes may use different Docker data roots, including storage on a separate disk.
Expose each node's Docker volume directory through the same host-side path using
a persistent bind mount:

| Node | Actual Docker volume directory | Common host path |
|---|---|---|
| A | `/var/lib/docker/volumes` | `/srv/sb-volumes` |
| B | `/mnt/data/docker/volumes` | `/srv/sb-volumes` |

Set `SB_VOLUME_ROOT=/srv/sb-volumes` when deploying the backup stack. The agent
mounts this host path read-only at `/source/volumes`, so snapshot paths stay
identical across nodes even though their storage locations differ.

Configure these host mounts persistently through your operating system's mount
configuration. Startup ordering must ensure that the backing disk is mounted
first, then the bind mount, before Docker starts backup tasks. Do not start
backups if either mount is missing: the underlying directory may appear empty.

The alias must point to the Docker **volume directory**, not the entire Docker
data root. For example, a Docker data root of `/mnt/data/docker` normally uses
`/mnt/data/docker/volumes`.

No alias is needed when every node already exposes its volumes at the same host
path. The default for `SB_VOLUME_ROOT` is `/var/lib/docker/volumes`.
