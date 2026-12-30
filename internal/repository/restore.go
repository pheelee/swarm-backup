package repository

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/pheelee/swarm-backup/internal/snapshot"
)

var (
	ErrRestoreSnapshotNotFound = errors.New("restore snapshot not found")
	ErrRestoreAmbiguous        = errors.New("restore snapshot is ambiguous across nodes")
	ErrRestoreIDAmbiguous      = errors.New("restore snapshot ID prefix is ambiguous")
	ErrRestorePrecondition     = errors.New("restore precondition refused")
	ErrRestoreVerification     = errors.New("restore verification failed")
)

func SelectRestoreSnapshot(
	candidates []SnapshotInfo,
	snapshotID, fromNode string,
	now time.Time,
	staleAfter time.Duration,
) (SnapshotInfo, error) {
	if now.IsZero() || staleAfter <= 0 {
		return SnapshotInfo{}, errors.New("restore snapshot selection requires a clock and positive staleness window")
	}
	eligible := make([]SnapshotInfo, 0, len(candidates))
	for _, candidate := range candidates {
		if candidate.ID == "" || candidate.Node == "" || candidate.Time.IsZero() {
			return SnapshotInfo{}, errors.New("restore candidate is missing its ID, node, or timestamp")
		}
		if candidate.Kind == snapshot.KindBackup || (snapshotID != "" && candidate.Kind == snapshot.KindSafety) {
			eligible = append(eligible, candidate)
		}
	}
	if snapshotID != "" {
		var matches []SnapshotInfo
		for _, candidate := range eligible {
			if strings.HasPrefix(candidate.ID, snapshotID) {
				matches = append(matches, candidate)
			}
		}
		if fromNode != "" {
			filtered := matches[:0]
			for _, candidate := range matches {
				if candidate.Node == fromNode {
					filtered = append(filtered, candidate)
				}
			}
			matches = filtered
		}
		switch len(matches) {
		case 0:
			return SnapshotInfo{}, fmt.Errorf("%w: %s", ErrRestoreSnapshotNotFound, snapshotID)
		case 1:
			return matches[0], nil
		default:
			return SnapshotInfo{}, fmt.Errorf("%w: %s", ErrRestoreIDAmbiguous, snapshotID)
		}
	}
	if fromNode != "" {
		filtered := eligible[:0]
		for _, candidate := range eligible {
			if candidate.Node == fromNode {
				filtered = append(filtered, candidate)
			}
		}
		eligible = filtered
	}
	if len(eligible) == 0 {
		return SnapshotInfo{}, ErrRestoreSnapshotNotFound
	}
	if fromNode == "" {
		cutoff := now.Add(-staleAfter)
		byNode := make(map[string][]SnapshotInfo)
		for _, candidate := range eligible {
			if !candidate.Time.Before(cutoff) {
				byNode[candidate.Node] = append(byNode[candidate.Node], candidate)
			}
		}
		if len(byNode) > 1 {
			nodes := make([]string, 0, len(byNode))
			for node := range byNode {
				nodes = append(nodes, node)
			}
			sort.Strings(nodes)
			var details []string
			for _, node := range nodes {
				sort.Slice(byNode[node], func(i, j int) bool {
					return restoreSnapshotNewer(byNode[node][i], byNode[node][j])
				})
				details = append(details, fmt.Sprintf("%s:%s", node, joinSnapshotIDs(byNode[node])))
			}
			return SnapshotInfo{}, fmt.Errorf("%w: %s", ErrRestoreAmbiguous, strings.Join(details, "; "))
		}
	}
	sort.Slice(eligible, func(i, j int) bool {
		return restoreSnapshotNewer(eligible[i], eligible[j])
	})
	return eligible[0], nil
}

func restoreSnapshotNewer(left, right SnapshotInfo) bool {
	if left.Time.Equal(right.Time) {
		return left.ID > right.ID
	}
	return left.Time.After(right.Time)
}

func joinSnapshotIDs(snapshots []SnapshotInfo) string {
	ids := make([]string, len(snapshots))
	for index, candidate := range snapshots {
		ids[index] = candidate.ID
	}
	return strings.Join(ids, ",")
}

func ApplyRootMetadata(root string, metadata *snapshot.RootMetadata) error {
	if metadata == nil {
		return errors.New("snapshot does not contain volume-root metadata")
	}
	if !filepath.IsAbs(root) {
		return errors.New("restore root path must be absolute")
	}
	info, err := os.Lstat(root)
	if err != nil {
		return fmt.Errorf("inspect restore root: %w", err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return errors.New("restore root must be a real directory")
	}
	if err := os.Chown(root, int(metadata.UID), int(metadata.GID)); err != nil {
		return fmt.Errorf("restore root ownership: %w", err)
	}
	mode := os.FileMode(metadata.Mode)
	permissions := mode.Perm() | mode&(os.ModeSetuid|os.ModeSetgid|os.ModeSticky)
	if err := os.Chmod(root, permissions); err != nil {
		return fmt.Errorf("restore root mode: %w", err)
	}
	if err := os.Chtimes(root, metadata.ModTime, metadata.ModTime); err != nil {
		return fmt.Errorf("restore root modification time: %w", err)
	}
	return verifyRootMetadata(root, metadata)
}

func verifyRootMetadata(root string, metadata *snapshot.RootMetadata) error {
	actual, err := readRestoredRootMetadata(root)
	if err != nil {
		return err
	}
	if actual.UID != metadata.UID || actual.GID != metadata.GID ||
		actual.Mode != metadata.Mode || !actual.ModTime.Equal(metadata.ModTime) {
		return errors.New("restored volume-root metadata does not match the snapshot")
	}
	return nil
}
