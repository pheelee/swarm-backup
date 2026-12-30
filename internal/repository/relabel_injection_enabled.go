//go:build integration

package repository

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
)

func relabelAfterVolumeRemoved(volumeRoot, volume string) error {
	data, err := os.ReadFile(filepath.Join(volumeRoot, ".swarm-backup-test-fail-relabel"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if strings.TrimSpace(string(data)) == volume {
		return errors.New("injected failure after relabel volume removal")
	}
	return nil
}
