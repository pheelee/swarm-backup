//go:build !linux

package repository

import (
	"errors"
	"os"

	"github.com/pheelee/swarm-backup/internal/snapshot"
)

func readRestoredRootMetadata(string) (*snapshot.RootMetadata, error) {
	return nil, errors.New("restoring volume-root metadata is supported only on Linux")
}

func restoredEntryOwnership(os.FileInfo) (uint32, uint32, error) {
	return 0, 0, errors.New("restore entry metadata verification is supported only on Linux")
}
