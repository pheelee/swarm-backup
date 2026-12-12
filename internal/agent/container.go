package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sort"
	"time"

	"github.com/pheelee/swarm-backup/internal/dockeragent"
)

func ResolveSelfContainerID(ctx context.Context, docker dockeragent.AgentClient) (string, error) {
	return resolveComponentContainerID(ctx, docker, "agent")
}

func ResolveJobContainerID(ctx context.Context, docker dockeragent.AgentClient) (string, error) {
	return resolveComponentContainerID(ctx, docker, "job")
}

func CheckNoLocalVolumeConsumer(
	ctx context.Context,
	docker dockeragent.JobClient,
	volumeName, selfContainerID string,
) error {
	consumers, err := LocalVolumeConsumers(ctx, docker, volumeName, selfContainerID)
	if err != nil {
		return err
	}
	if len(consumers) > 0 {
		return fmt.Errorf("container %s still mounts volume %s", consumers[0], volumeName)
	}
	return nil
}

func LocalVolumeConsumers(
	ctx context.Context,
	docker dockeragent.JobClient,
	volumeName, selfContainerID string,
) ([]string, error) {
	if docker == nil {
		return nil, errors.New("node-local Docker client is unavailable for volume consumer check")
	}
	containers, err := docker.ContainerList(ctx, map[string][]string{"volume": {volumeName}})
	if err != nil {
		return nil, fmt.Errorf("list local containers mounting volume: %w", err)
	}
	var consumers []string
	for _, container := range containers {
		if container.ID == selfContainerID || container.Labels["swarm-backup.component"] == "agent" {
			continue
		}
		for _, mount := range container.Mounts {
			if mount.Type == "volume" && mount.Name == volumeName {
				consumers = append(consumers, container.ID)
				break
			}
		}
	}
	sort.Strings(consumers)
	return consumers, nil
}

func resolveComponentContainerID(
	ctx context.Context,
	docker dockeragent.AgentClient,
	component string,
) (string, error) {
	if docker == nil {
		return "", errors.New("node-local Docker client is required")
	}
	hostname, err := os.Hostname()
	if err != nil {
		return "", fmt.Errorf("read local container hostname: %w", err)
	}
	// A container can execute before Docker reports it as running.
	for attempt := 0; ; attempt++ {
		match, err := findComponentContainer(ctx, docker, component, hostname)
		if err != nil || match != "" {
			return match, err
		}
		if attempt == 5 {
			return "", fmt.Errorf("no running %s container matches hostname %q", component, hostname)
		}
		timer := time.NewTimer(100 * time.Millisecond << attempt)
		select {
		case <-ctx.Done():
			timer.Stop()
			return "", ctx.Err()
		case <-timer.C:
		}
	}
}

func findComponentContainer(
	ctx context.Context,
	docker dockeragent.AgentClient,
	component, hostname string,
) (string, error) {
	containers, err := docker.ContainerList(ctx, map[string][]string{
		"label":  {"swarm-backup.component=" + component},
		"status": {"running"},
	})
	if err != nil {
		return "", fmt.Errorf("list local %s containers: %w", component, err)
	}
	var match string
	for _, candidate := range containers {
		if candidate.State != "running" || candidate.Labels["swarm-backup.component"] != component {
			continue
		}
		inspected, err := docker.ContainerInspect(ctx, candidate.ID)
		if err != nil {
			return "", fmt.Errorf("inspect candidate %s container: %w", component, err)
		}
		if inspected.Hostname != hostname {
			continue
		}
		if match != "" {
			return "", fmt.Errorf("multiple %s containers match hostname %q", component, hostname)
		}
		match = inspected.ID
		if match == "" {
			match = candidate.ID
		}
	}
	return match, nil
}
