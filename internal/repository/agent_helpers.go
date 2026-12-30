package repository

import (
	"context"
	"io"
	"os"

	"github.com/pheelee/swarm-backup/internal/config"
)

// RestoreSnapshotRootXattrs restores and verifies the extended attributes of
// the volume root (_data) from the snapshot's parent tree entry.
func RestoreSnapshotRootXattrs(ctx context.Context, client Restic, snapshotID, sourcePath, root string) error {
	return restoreSnapshotRootXattrs(ctx, client, snapshotID, sourcePath, root)
}

// VerifyRestoredSnapshot walks root and verifies every entry's type, size,
// ownership, mode, mtime, symlink target, device numbers, and absence of
// missing/extra entries against the snapshot tree (excluding source sockets).
func VerifyRestoredSnapshot(ctx context.Context, client Restic, snapshotID, sourcePath, root string) (int64, error) {
	selector := snapshotID + ":" + sourcePath
	result, err := client.Run(ctx, "cat", "tree", selector)
	if err != nil {
		return 0, err
	}
	expected := make(map[string]restoreTreeNode)
	if err := collectRestoreTree(ctx, client, result.Stdout, "", expected, 0); err != nil {
		return 0, err
	}
	if err := verifyRestoredEntries(root, expected); err != nil {
		return 0, err
	}
	return int64(len(expected)), nil
}

// ComputeRelabelLabels applies set/unset label mutations to current labels
// (preserving non-backup.* labels) and validates the resulting backup.* config.
func ComputeRelabelLabels(
	current, setLabels map[string]string,
	unsetLabels []string,
	fallback config.Retention,
) (map[string]string, config.VolumeSettings, error) {
	return relabelLabels(current, relabelWorkerOptions{
		Set:   setLabels,
		Unset: unsetLabels,
	}, fallback)
}

// DirectoryEmpty reports whether dir exists and contains zero directory entries.
func DirectoryEmpty(dir string) (bool, error) {
	f, err := os.Open(dir)
	if err != nil {
		return false, err
	}
	defer func() { _ = f.Close() }()
	_, err = f.Readdirnames(1)
	if err == io.EOF {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	return false, nil
}

// RelabelAfterVolumeRemoved invokes the build-tagged failure-injection hook
// (no-op in production builds).
func RelabelAfterVolumeRemoved(volumeRoot, volume string) error {
	return relabelAfterVolumeRemoved(volumeRoot, volume)
}
