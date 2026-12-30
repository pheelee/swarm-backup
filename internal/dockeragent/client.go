package dockeragent

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/filters"
	"github.com/docker/docker/api/types/system"
	"github.com/docker/docker/api/types/volume"
	dockerclient "github.com/docker/docker/client"
	"github.com/pheelee/swarm-backup/internal/resilience"
)

const defaultAPITimeout = 30 * time.Second

type Info struct {
	ID          string
	Name        string
	SwarmNodeID string
}

type Volume struct {
	Name       string
	Driver     string
	Mountpoint string
	Options    map[string]string
	Labels     map[string]string
	CreatedAt  string
}

type Mount struct {
	Type        string
	Name        string
	Source      string
	Destination string
}

type Container struct {
	ID       string
	Hostname string
	State    string
	Running  bool
	Labels   map[string]string
	Mounts   []Mount
}

type AgentClient interface {
	Info(context.Context) (Info, error)
	VolumeList(context.Context, map[string][]string) ([]Volume, error)
	VolumeInspect(context.Context, string) (Volume, error)
	ContainerList(context.Context, map[string][]string) ([]Container, error)
	ContainerInspect(context.Context, string) (Container, error)
}

type JobClient interface {
	Info(context.Context) (Info, error)
	VolumeInspect(context.Context, string) (Volume, error)
	ContainerList(context.Context, map[string][]string) ([]Container, error)
	ContainerInspect(context.Context, string) (Container, error)
}

type RelabelClient interface {
	AgentClient
	VolumeRemove(context.Context, string) error
	VolumeCreate(context.Context, VolumeCreateOptions) error
	RemoveExitedLeasedContainer(ctx context.Context, containerID, expectedServiceID, expectedTaskID string) error
}

type VolumeCreateOptions struct {
	Name    string
	Driver  string
	Options map[string]string
	Labels  map[string]string
}

type engineClient interface {
	Info(context.Context) (system.Info, error)
	VolumeList(context.Context, volume.ListOptions) (volume.ListResponse, error)
	VolumeInspect(context.Context, string) (volume.Volume, error)
	ContainerList(context.Context, container.ListOptions) ([]container.Summary, error)
	ContainerInspect(context.Context, string) (container.InspectResponse, error)
}

type relabelEngineClient interface {
	engineClient
	VolumeRemove(context.Context, string, bool) error
	VolumeCreate(context.Context, volume.CreateOptions) (volume.Volume, error)
	ContainerRemove(context.Context, string, container.RemoveOptions) error
}

type dockerAgent struct {
	raw     engineClient
	timeout time.Duration
}

func NewLocalAgentClient() (AgentClient, error) {
	return NewLocalAgentClientWithTimeout(defaultAPITimeout)
}

func NewLocalAgentClientWithTimeout(timeout time.Duration) (AgentClient, error) {
	client, err := newLocalClient(timeout)
	if err != nil {
		return nil, err
	}
	return client, nil
}

func NewLocalJobClient() (JobClient, error) {
	return NewLocalJobClientWithTimeout(defaultAPITimeout)
}

func NewLocalJobClientWithTimeout(timeout time.Duration) (JobClient, error) {
	client, err := newLocalClient(timeout)
	if err != nil {
		return nil, err
	}
	return client, nil
}

func NewLocalRelabelClientWithTimeout(timeout time.Duration) (RelabelClient, error) {
	if timeout <= 0 {
		return nil, errors.New("docker API timeout must be positive")
	}
	raw, err := dockerclient.NewClientWithOpts(
		dockerclient.WithHost(dockerclient.DefaultDockerHost),
		dockerclient.WithAPIVersionNegotiation(),
	)
	if err != nil {
		return nil, fmt.Errorf("create node-local Docker client: %w", err)
	}
	return relabelDocker{
		AgentClient: dockerAgent{raw: raw, timeout: timeout},
		raw:         raw,
		timeout:     timeout,
	}, nil
}

func newLocalClient(timeout time.Duration) (dockerAgent, error) {
	if timeout <= 0 {
		return dockerAgent{}, errors.New("docker API timeout must be positive")
	}
	raw, err := dockerclient.NewClientWithOpts(
		dockerclient.WithHost(dockerclient.DefaultDockerHost),
		dockerclient.WithAPIVersionNegotiation(),
	)
	if err != nil {
		return dockerAgent{}, fmt.Errorf("create node-local Docker client: %w", err)
	}
	return dockerAgent{raw: raw, timeout: timeout}, nil
}

func (c dockerAgent) Info(ctx context.Context) (Info, error) {
	callCtx, cancel, err := c.callContext(ctx)
	if err != nil {
		return Info{}, err
	}
	defer cancel()
	value, err := c.raw.Info(callCtx)
	if err != nil {
		return Info{}, err
	}
	return Info{ID: value.ID, Name: value.Name, SwarmNodeID: value.Swarm.NodeID}, nil
}

func (c dockerAgent) VolumeList(ctx context.Context, query map[string][]string) ([]Volume, error) {
	callCtx, cancel, err := c.callContext(ctx)
	if err != nil {
		return nil, err
	}
	defer cancel()
	response, err := c.raw.VolumeList(callCtx, volume.ListOptions{Filters: makeFilters(query)})
	if err != nil {
		return nil, err
	}
	result := make([]Volume, 0, len(response.Volumes))
	for _, item := range response.Volumes {
		if item == nil {
			continue
		}
		result = append(result, fromVolume(*item))
	}
	return result, nil
}

func (c dockerAgent) VolumeInspect(ctx context.Context, name string) (Volume, error) {
	callCtx, cancel, err := c.callContext(ctx)
	if err != nil {
		return Volume{}, err
	}
	defer cancel()
	value, err := c.raw.VolumeInspect(callCtx, name)
	if err != nil {
		return Volume{}, err
	}
	return fromVolume(value), nil
}

func (c dockerAgent) ContainerList(ctx context.Context, query map[string][]string) ([]Container, error) {
	callCtx, cancel, err := c.callContext(ctx)
	if err != nil {
		return nil, err
	}
	defer cancel()
	values, err := c.raw.ContainerList(callCtx, container.ListOptions{
		All:     true,
		Filters: makeFilters(query),
	})
	if err != nil {
		return nil, err
	}
	result := make([]Container, 0, len(values))
	for _, value := range values {
		result = append(result, Container{
			ID:     value.ID,
			State:  string(value.State),
			Labels: value.Labels,
			Mounts: fromMounts(value.Mounts),
		})
	}
	return result, nil
}

func (c dockerAgent) ContainerInspect(ctx context.Context, id string) (Container, error) {
	callCtx, cancel, err := c.callContext(ctx)
	if err != nil {
		return Container{}, err
	}
	defer cancel()
	value, err := c.raw.ContainerInspect(callCtx, id)
	if err != nil {
		return Container{}, err
	}
	result := Container{ID: id, Mounts: fromMounts(value.Mounts)}
	if base := value.ContainerJSONBase; base != nil {
		if base.ID != "" {
			result.ID = base.ID
		}
		if base.State != nil {
			result.State = string(base.State.Status)
			result.Running = base.State.Running
		}
	}
	if value.Config != nil {
		result.Hostname = value.Config.Hostname
		result.Labels = value.Config.Labels
	}
	return result, nil
}

func (c dockerAgent) callContext(parent context.Context) (context.Context, context.CancelFunc, error) {
	return resilience.WithTimeout(parent, c.timeout)
}

func fromVolume(value volume.Volume) Volume {
	return Volume{
		Name:       value.Name,
		Driver:     value.Driver,
		Mountpoint: value.Mountpoint,
		Options:    value.Options,
		Labels:     value.Labels,
		CreatedAt:  value.CreatedAt,
	}
}

func fromMounts(mounts []container.MountPoint) []Mount {
	result := make([]Mount, 0, len(mounts))
	for _, mount := range mounts {
		result = append(result, Mount{
			Type:        string(mount.Type),
			Name:        mount.Name,
			Source:      mount.Source,
			Destination: mount.Destination,
		})
	}
	return result
}

func makeFilters(values map[string][]string) filters.Args {
	result := filters.NewArgs()
	for key, entries := range values {
		for _, value := range entries {
			result.Add(key, value)
		}
	}
	return result
}
