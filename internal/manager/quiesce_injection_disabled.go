//go:build !integration

package manager

import "context"

func afterQuiesceRecord(context.Context, string) error {
	return nil
}
