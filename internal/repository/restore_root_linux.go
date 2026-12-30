//go:build linux

package repository

import (
	"errors"
	"fmt"
	"os"
	"syscall"

	"github.com/pheelee/swarm-backup/internal/snapshot"
)

func readRestoredRootMetadata(root string) (*snapshot.RootMetadata, error) {
	info, err := os.Lstat(root)
	if err != nil {
		return nil, fmt.Errorf("inspect restored volume root: %w", err)
	}

	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return nil, errors.New("restored volume root is not a real directory")
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return nil, errors.New("restored volume root stat does not expose numeric UID and GID")
	}
	return &snapshot.RootMetadata{
		UID:     stat.Uid,
		GID:     stat.Gid,
		Mode:    uint32(info.Mode()),
		ModTime: info.ModTime(),
	}, nil
}

func restoredEntryOwnership(info os.FileInfo) (uint32, uint32, error) {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, 0, errors.New("restored entry stat does not expose numeric UID and GID")
	}
	return stat.Uid, stat.Gid, nil
}
