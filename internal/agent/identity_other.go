//go:build !linux

package agent

import (
	"errors"
	"os"

	"github.com/pheelee/swarm-backup/internal/snapshot"
)

func readMountInfo() ([]byte, error) {
	return nil, errors.New("source filesystem identity proof is supported only on Linux")
}

func readHostMountInfo() ([]byte, error) {
	return nil, errors.New("source filesystem identity proof is supported only on Linux")
}

func verifyMountIdentity(string, string, func() ([]byte, error), func() ([]byte, error)) error {
	return errors.New("source filesystem identity proof is supported only on Linux")
}

func sourceRootMetadata(os.FileInfo) (*snapshot.RootMetadata, error) {
	return nil, errors.New("source root metadata is supported only on Linux")
}
