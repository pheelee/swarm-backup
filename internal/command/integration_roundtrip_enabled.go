//go:build integration

package command

import (
	"context"
	"fmt"
	"os"
	"time"

	"github.com/pheelee/swarm-backup/internal/dockeroperator"
	"github.com/pheelee/swarm-backup/internal/jobs"
)

func runIntegrationJobRoundTrip() int {
	image := os.Getenv("SB_JOB_IMAGE")
	name, err := newJobServiceName()
	if err != nil {
		return writeIntegrationJobError(err)
	}
	docker, err := dockeroperator.NewClient()
	if err != nil {
		return writeIntegrationJobError(err)
	}
	defer func() { _ = docker.Close() }()
	runner, err := jobs.NewRunner(docker)
	if err != nil {
		return writeIntegrationJobError(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	result, err := runner.Run(ctx, jobs.ServiceConfig{
		Name:       name,
		Image:      image,
		Args:       []string{"_job", "noop"},
		TaskName:   "noop",
		Node:       os.Getenv("SB_TEST_NODE"),
		Secrets:    []jobs.Secret{{ID: os.Getenv("SB_TEST_SECRET_ID"), Name: "sb-integration-secret"}},
		Repository: "noop://integration",
		LockWait:   time.Minute,
	})
	if err != nil {
		return writeIntegrationJobError(err)
	}
	if result.Task != "noop" || string(result.Data) != `{"ok":true}` || result.ExitCode != 0 {
		return writeIntegrationJobError(fmt.Errorf("unexpected no-op job result: %#v", result))
	}
	if _, err := fmt.Fprintln(os.Stdout, "no-op Swarm job round-trip completed"); err != nil {
		return 1
	}
	return 0
}

func writeIntegrationJobError(err error) int {
	if _, writeErr := fmt.Fprintf(os.Stderr, "integration job round-trip: %s\n", err); writeErr != nil {
		return 1
	}
	return 1
}
