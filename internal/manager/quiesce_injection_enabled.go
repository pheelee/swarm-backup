//go:build integration

package manager

import (
	"context"
	"errors"
	"os"
	"strings"
	"time"
)

func afterQuiesceRecord(ctx context.Context, serviceID string) error {
	const marker = "/tmp/.swarm-backup-test-pause-quiesce"
	for {
		data, err := os.ReadFile(marker)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if strings.TrimSpace(string(data)) != serviceID {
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
