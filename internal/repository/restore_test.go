package repository

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/pheelee/swarm-backup/internal/snapshot"
)

func TestSelectRestoreSnapshotChoosesNewestBackupAndIgnoresSafety(t *testing.T) {
	now := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	candidates := []SnapshotInfo{
		{ID: "older", Time: now.Add(-48 * time.Hour), Node: "worker-a", Kind: snapshot.KindBackup},
		{ID: "latest", Time: now.Add(-47 * time.Hour), Node: "worker-a", Kind: snapshot.KindBackup},
		{ID: "safety", Time: now, Node: "worker-a", Kind: snapshot.KindSafety},
	}
	got, err := SelectRestoreSnapshot(candidates, "", "", now, 36*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if got.ID != "latest" {
		t.Fatalf("selected snapshot %q, want latest backup", got.ID)
	}
}

func TestSelectRestoreSnapshotRefusesRecentCrossNodeAmbiguity(t *testing.T) {
	now := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	candidates := []SnapshotInfo{
		{ID: "a1", Time: now.Add(-time.Hour), Node: "worker-a", Kind: snapshot.KindBackup},
		{ID: "b1", Time: now.Add(-2 * time.Hour), Node: "worker-b", Kind: snapshot.KindBackup},
	}
	_, err := SelectRestoreSnapshot(candidates, "", "", now, 36*time.Hour)
	if !errors.Is(err, ErrRestoreAmbiguous) || err == nil {
		t.Fatalf("selection error = %v, want cross-node ambiguity", err)
	}
	if !strings.Contains(err.Error(), "worker-a:a1") || !strings.Contains(err.Error(), "worker-b:b1") {
		t.Fatalf("ambiguity omitted candidates: %v", err)
	}
	got, err := SelectRestoreSnapshot(candidates, "", "worker-a", now, 36*time.Hour)
	if err != nil || got.ID != "a1" {
		t.Fatalf("selection with node = %+v, %v; want a1", got, err)
	}
}

func TestSelectRestoreSnapshotRefusesAmbiguousIDPrefix(t *testing.T) {
	now := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	candidates := []SnapshotInfo{
		{ID: "abcdef001", Time: now, Node: "worker-a", Kind: snapshot.KindBackup},
		{ID: "abcdef002", Time: now.Add(-time.Hour), Node: "worker-a", Kind: snapshot.KindBackup},
	}
	_, err := SelectRestoreSnapshot(candidates, "abcdef00", "", now, 36*time.Hour)
	if !errors.Is(err, ErrRestoreIDAmbiguous) {
		t.Fatalf("selection error = %v, want ambiguous ID prefix", err)
	}
}

func TestSelectRestoreSnapshotRequestedIDIncludesSafetyAndMustMatchNode(t *testing.T) {
	now := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	candidates := []SnapshotInfo{
		{ID: "backup", Time: now, Node: "worker-a", Kind: snapshot.KindBackup},
		{ID: "safety", Time: now, Node: "worker-a", Kind: snapshot.KindSafety},
	}

	if got, err := SelectRestoreSnapshot(candidates, "backup", "", now, time.Hour); err != nil || got.ID != "backup" {
		t.Fatalf("explicit backup = %+v, %v", got, err)
	}
	if got, err := SelectRestoreSnapshot(candidates, "safety", "", now, time.Hour); err != nil || got.ID != "safety" {
		t.Fatalf("explicit safety snapshot = %+v, error = %v", got, err)
	}
	if _, err := SelectRestoreSnapshot(candidates, "backup", "worker-b", now, time.Hour); !errors.Is(err, ErrRestoreSnapshotNotFound) {
		t.Fatalf("mismatched node error = %v", err)
	}
}

func TestApplyRootMetadataRestoresOwnerModeAndMtime(t *testing.T) {
	root := filepath.Join(t.TempDir(), "volume")
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	modTime := time.Date(2026, 12, 11, 12, 30, 45, 0, time.UTC)
	metadata := &snapshot.RootMetadata{
		UID:     uint32(os.Getuid()),
		GID:     uint32(os.Getgid()),
		Mode:    uint32(os.ModeDir | 0o750 | os.ModeSetgid | os.ModeSticky),
		ModTime: modTime,
	}
	if err := ApplyRootMetadata(root, metadata); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(root)
	if err != nil {
		t.Fatal(err)
	}
	wantMode := os.ModeDir | 0o750 | os.ModeSetgid | os.ModeSticky
	if info.Mode() != wantMode || !info.ModTime().Equal(modTime) {
		t.Fatalf("restored root mode/time = %v %s; want %v %s",
			info.Mode(), info.ModTime(), wantMode, modTime)
	}
}

func TestApplyRootMetadataRejectsUnsafeTargetsAndMissingMetadata(t *testing.T) {
	root := t.TempDir()
	link := filepath.Join(root, "link")
	if err := os.Symlink(root, link); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name     string
		path     string
		metadata *snapshot.RootMetadata
	}{
		{name: "missing metadata", path: root},
		{name: "relative path", path: "relative", metadata: &snapshot.RootMetadata{}},
		{name: "symlink", path: link, metadata: &snapshot.RootMetadata{}},
	} {
		t.Run(test.name, func(t *testing.T) {
			if err := ApplyRootMetadata(test.path, test.metadata); err == nil {
				t.Fatal("ApplyRootMetadata accepted unsafe input")
			}
		})
	}
}
