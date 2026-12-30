package repository

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"github.com/pheelee/swarm-backup/internal/agent"
	"github.com/pheelee/swarm-backup/internal/dockeragent"
	"github.com/pheelee/swarm-backup/internal/snapshot"
)

type restorePreflightResult struct {
	Destination      string   `json:"destination"`
	VolumeExists     bool     `json:"volume_exists"`
	DestinationEmpty bool     `json:"destination_empty"`
	SourceVerified   bool     `json:"source_verified"`
	LocalConsumers   []string `json:"local_consumers"`
}

func runRestorePreflightWorker(
	ctx context.Context,
	destination string,
) (restorePreflightResult, error) {
	if _, err := snapshot.PathForTarget("volume:" + destination); err != nil {
		return restorePreflightResult{}, fmt.Errorf("invalid restore destination: %w", err)
	}
	docker, err := dockeragent.NewLocalAgentClientWithTimeout(workerDockerTO)
	if err != nil {
		return restorePreflightResult{}, err
	}
	if _, err := agent.ResolveJobContainerID(ctx, docker); err != nil {
		return restorePreflightResult{}, err
	}
	volumes, err := docker.VolumeList(ctx, map[string][]string{"name": {destination}})
	if err != nil {
		return restorePreflightResult{}, fmt.Errorf("list local destination volumes: %w", err)
	}
	var volume *dockeragent.Volume
	for index := range volumes {
		if volumes[index].Name != destination {
			continue
		}
		if volume != nil {
			return restorePreflightResult{}, fmt.Errorf("multiple local volumes match %q", destination)
		}
		volume = &volumes[index]
	}
	result := restorePreflightResult{
		Destination: destination, DestinationEmpty: true, LocalConsumers: []string{},
	}
	if volume == nil {
		return result, nil
	}
	result.VolumeExists = true
	verifier := &agent.FilesystemVerifier{Docker: docker, VolumeRoot: workerSourceRoot}
	if _, err := verifier.Verify(ctx, agent.Target{
		Name: destination, Identity: "volume:" + destination,
	}); err != nil {
		return restorePreflightResult{}, fmt.Errorf("verify local restore destination: %w", err)
	}
	result.SourceVerified = true
	consumers, err := agent.LocalVolumeConsumers(ctx, docker, destination, "")
	if err != nil {
		return restorePreflightResult{}, err
	}
	result.LocalConsumers = consumers
	root := filepath.Join(workerSourceRoot, destination, "_data")
	entries, err := os.ReadDir(root)
	if err != nil {
		return restorePreflightResult{}, fmt.Errorf("read local restore destination: %w", err)
	}
	result.DestinationEmpty = len(entries) == 0
	return result, nil
}
