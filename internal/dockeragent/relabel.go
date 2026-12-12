package dockeragent

import (
	"context"
	"fmt"
	"time"

	"github.com/docker/docker/api/types/volume"
	"github.com/pheelee/swarm-backup/internal/resilience"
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
