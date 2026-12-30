//go:build integration

package agent

import (
	"context"
	"errors"
	"os"
	"strings"
	"time"
)

func backupAfterSnapshot(ctx context.Context, volume string) error {
	const marker = "/source/volumes/.swarm-backup-test-pause-backup"
	for {
		data, err := os.ReadFile(marker)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if strings.TrimSpace(string(data)) != volume {
			return nil
		}
		timer := time.NewTimer(100 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}
