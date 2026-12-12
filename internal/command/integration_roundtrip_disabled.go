//go:build !integration

package command

import (
	"fmt"
	"os"
)

func runIntegrationJobRoundTrip() int {
	_, _ = fmt.Fprintln(os.Stderr, "integration-only command is unavailable in this build")
	return 2
}
