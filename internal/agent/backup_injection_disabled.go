//go:build !integration

package agent

import "context"

func backupAfterSnapshot(_ context.Context, _ string) error {
	return nil
}
