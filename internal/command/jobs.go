package command

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"text/tabwriter"
	"time"

	"github.com/pheelee/swarm-backup/internal/jobs"
)

var ErrJobCommandUsage = errors.New("invalid jobs command usage")

func runJobs(ctx context.Context, args []string) int {
	if _, err := parseGCArgs(args); err != nil {
		if _, writeErr := fmt.Fprintf(os.Stderr, "sb jobs: %s\n", err); writeErr != nil {
			return 1
		}
		return 2
	}
	runner, err := jobs.NewRunnerFromEnvironment()
	if err != nil {
		if _, writeErr := fmt.Fprintf(os.Stderr, "sb jobs: %s\n", err); writeErr != nil {
			return 1
		}
		return 1
	}
	if err := RunJobsGC(ctx, args, runner, os.Stdout); err != nil {
		if _, writeErr := fmt.Fprintf(os.Stderr, "sb jobs: %s\n", err); writeErr != nil {
			return 1
		}
		if errors.Is(err, ErrJobCommandUsage) {
			return 2
		}
		return 1
	}
	return 0
}

func RunJobsGC(ctx context.Context, args []string, runner *jobs.Runner, output io.Writer) error {
	dryRun, err := parseGCArgs(args)
	if err != nil {
		return err
	}
	if runner == nil {
		return errors.New("job garbage collector is required")
	}
	if output == nil {
		return errors.New("job garbage-collection output is required")
	}
	entries, err := runner.GarbageCollect(ctx, time.Now(), 24*time.Hour, dryRun)
	if writeErr := writeGCEntries(output, entries, dryRun); writeErr != nil {
		return errors.Join(err, writeErr)
	}
	return err
}

func parseGCArgs(args []string) (bool, error) {
	if len(args) == 1 && args[0] == "gc" {
		return false, nil
	}
	if len(args) == 2 && args[0] == "gc" && args[1] == "--dry-run" {
		return true, nil
	}
	return false, fmt.Errorf("%w: expected gc [--dry-run]", ErrJobCommandUsage)
}

func writeGCEntries(output io.Writer, entries []jobs.GCEntry, dryRun bool) error {
	if len(entries) == 0 {
		_, err := fmt.Fprintln(output, "No eligible finished jobs.")
		return err
	}
	writer := tabwriter.NewWriter(output, 0, 4, 2, ' ', 0)
	if _, err := fmt.Fprintln(writer, "NAME\tID\tACTION"); err != nil {
		return err
	}
	for _, entry := range entries {
		action := "removed"
		if dryRun || !entry.Removed {
			action = "eligible"
		}
		if _, err := fmt.Fprintf(writer, "%s\t%s\t%s\n",
			entry.Name, entry.ID, action); err != nil {
			return err
		}
	}
	return writer.Flush()
}
