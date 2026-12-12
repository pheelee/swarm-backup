package command

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/pheelee/swarm-backup/internal/jobs"
)

func TestRunJobsGCReturnsUsageForUnsupportedArguments(t *testing.T) {
	if err := RunJobsGC(context.Background(), nil, nil, &bytes.Buffer{}); !errors.Is(err, ErrJobCommandUsage) {
		t.Fatalf("RunJobsGC error = %v, want usage error", err)
	}
	if err := RunJobsGC(context.Background(), []string{"prune"}, nil, &bytes.Buffer{}); !errors.Is(err, ErrJobCommandUsage) {
		t.Fatalf("RunJobsGC error = %v, want usage error", err)
	}
}

func TestWriteGCEntriesShowsDryRunEligibility(t *testing.T) {
	var output bytes.Buffer
	if err := writeGCEntries(&output, []jobs.GCEntry{{
		Name: "sb-job-1",
		ID:   "service-id",
	}}, true); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(output.String(), "sb-job-1") ||
		!strings.Contains(output.String(), "service-id") ||
		!strings.Contains(output.String(), "eligible") {
		t.Fatalf("unexpected dry-run output: %q", output.String())
	}
}
