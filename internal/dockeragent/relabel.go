package dockeragent

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/volume"
	"github.com/pheelee/swarm-backup/internal/resilience"
)

const (
	swarmServiceIDLabel = "com.docker.swarm.service.id"
	swarmTaskIDLabel    = "com.docker.swarm.task.id"
)

type relabelDocker struct {
	AgentClient
	raw     relabelEngineClient
	timeout time.Duration
}

func (c relabelDocker) VolumeRemove(ctx context.Context, name string) error {
	callCtx, cancel, err := resilience.WithTimeout(ctx, c.timeout)
	if err != nil {
		return err
	}
	defer cancel()
	return c.raw.VolumeRemove(callCtx, name, false)
}

func (c relabelDocker) VolumeCreate(ctx context.Context, options VolumeCreateOptions) error {
	callCtx, cancel, err := resilience.WithTimeout(ctx, c.timeout)
	if err != nil {
		return err
	}
	defer cancel()
	created, err := c.raw.VolumeCreate(callCtx, volume.CreateOptions{
		Name:       options.Name,
		Driver:     options.Driver,
		DriverOpts: cloneStringMap(options.Options),
		Labels:     cloneStringMap(options.Labels),
	})
	if err != nil {
		return err
	}
	if created.Name != options.Name {
		return fmt.Errorf("docker created volume %q, want %q", created.Name, options.Name)
	}
	return nil
}

// RemoveExitedLeasedContainer re-inspects the container immediately before
// removal and refuses unless it is exited (not running) and its Swarm labels
// match the expected leased service ID and task ID.
func (c relabelDocker) RemoveExitedLeasedContainer(
	ctx context.Context,
	containerID, expectedServiceID, expectedTaskID string,
) error {
	if containerID == "" || expectedServiceID == "" || expectedTaskID == "" {
		return errors.New("container ID, service ID, and task ID are required to remove an exited leased container")
	}
	inspected, err := c.ContainerInspect(ctx, containerID)
	if err != nil {
		return fmt.Errorf("inspect container %s before removal: %w", containerID, err)
	}
	if inspected.ID != containerID {
		return fmt.Errorf("container inspect ID mismatch: got %q, want %q", inspected.ID, containerID)
	}
	if inspected.Running || inspected.State != "exited" {
		return fmt.Errorf("refusing to remove container %s: state=%q running=%t", containerID, inspected.State, inspected.Running)
	}
	if inspected.Labels[swarmServiceIDLabel] != expectedServiceID ||
		inspected.Labels[swarmTaskIDLabel] != expectedTaskID {
		return fmt.Errorf("refusing to remove container %s: swarm lease identity mismatch", containerID)
	}
	callCtx, cancel, err := resilience.WithTimeout(ctx, c.timeout)
	if err != nil {
		return err
	}
	defer cancel()
	return c.raw.ContainerRemove(callCtx, containerID, container.RemoveOptions{
		Force:         false,
		RemoveVolumes: false,
	})
}

func cloneStringMap(values map[string]string) map[string]string {
	if values == nil {
		return nil
	}
	result := make(map[string]string, len(values))
	for key, value := range values {
		result[key] = value
	}
	return result
}
