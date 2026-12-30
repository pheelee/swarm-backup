package dockermanager

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/containerd/errdefs"
	"github.com/docker/docker/api/types/swarm"
	"github.com/docker/docker/api/types/system"
	dockerclient "github.com/docker/docker/client"
	"github.com/pheelee/swarm-backup/internal/resilience"
)

var ErrServiceVersionConflict = errors.New("service version conflict")

const (
	defaultAPITimeout  = 30 * time.Second
	quiesceLabelPrefix = "swarm-backup.quiesce."
)

type ManagerClient interface {
	Info(context.Context) (system.Info, error)
	NodeList(context.Context, swarm.NodeListOptions) ([]swarm.Node, error)
	ServiceList(context.Context, swarm.ServiceListOptions) ([]swarm.Service, error)
	ServiceInspect(context.Context, string) (swarm.Service, error)
	ServiceUpdate(context.Context, string, uint64, ServicePatch) ([]string, error)
	TaskList(context.Context, swarm.TaskListOptions) ([]swarm.Task, error)
	NodeInspect(context.Context, string) (swarm.Node, error)
}

type ServicePatch struct {
	Replicas             *uint64
	PlacementConstraints *[]string
	SetLabels            map[string]string
	RemoveLabels         []string
}

type engineClient interface {
	Info(context.Context) (system.Info, error)
	NodeList(context.Context, swarm.NodeListOptions) ([]swarm.Node, error)
	ServiceList(context.Context, swarm.ServiceListOptions) ([]swarm.Service, error)
	ServiceInspectWithRaw(context.Context, string, swarm.ServiceInspectOptions) (swarm.Service, []byte, error)
	ServiceUpdate(context.Context, string, swarm.Version, swarm.ServiceSpec, swarm.ServiceUpdateOptions) (swarm.ServiceUpdateResponse, error)
	TaskList(context.Context, swarm.TaskListOptions) ([]swarm.Task, error)
	NodeInspectWithRaw(context.Context, string) (swarm.Node, []byte, error)
}

type client struct {
	raw     engineClient
	timeout time.Duration
}

func NewLocalManagerClient() (ManagerClient, error) {
	return NewLocalManagerClientWithTimeout(defaultAPITimeout)
}

func NewLocalManagerClientWithTimeout(timeout time.Duration) (ManagerClient, error) {
	if timeout <= 0 {
		return nil, errors.New("manager Docker API timeout must be positive")
	}
	raw, err := dockerclient.NewClientWithOpts(
		dockerclient.WithHost(dockerclient.DefaultDockerHost),
		dockerclient.WithAPIVersionNegotiation(),
	)
	if err != nil {
		return nil, fmt.Errorf("create manager Docker client: %w", err)
	}
	return client{raw: raw, timeout: timeout}, nil
}

func newClient(raw engineClient, timeout time.Duration) (ManagerClient, error) {
	if raw == nil {
		return nil, errors.New("manager Docker API client is required")
	}
	if timeout <= 0 {
		return nil, errors.New("manager Docker API timeout must be positive")
	}
	return client{raw: raw, timeout: timeout}, nil
}

func (c client) Info(ctx context.Context) (system.Info, error) {
	callCtx, cancel, err := c.callContext(ctx)
	if err != nil {
		return system.Info{}, err
	}
	defer cancel()
	return c.raw.Info(callCtx)
}

func (c client) ServiceList(ctx context.Context, options swarm.ServiceListOptions) ([]swarm.Service, error) {
	callCtx, cancel, err := c.callContext(ctx)
	if err != nil {
		return nil, err
	}
	defer cancel()
	return c.raw.ServiceList(callCtx, options)
}

func (c client) ServiceInspect(ctx context.Context, id string) (swarm.Service, error) {
	callCtx, cancel, err := c.callContext(ctx)
	if err != nil {
		return swarm.Service{}, err
	}
	defer cancel()
	service, _, err := c.raw.ServiceInspectWithRaw(callCtx, id, swarm.ServiceInspectOptions{})
	return service, err
}

func (c client) ServiceUpdate(
	ctx context.Context,
	id string,
	version uint64,
	patch ServicePatch,
) ([]string, error) {
	if err := validatePatch(patch); err != nil {
		return nil, err
	}
	callCtx, cancel, err := c.callContext(ctx)
	if err != nil {
		return nil, err
	}
	service, _, err := c.raw.ServiceInspectWithRaw(callCtx, id, swarm.ServiceInspectOptions{})
	cancel()
	if err != nil {
		return nil, fmt.Errorf("inspect service before update: %w", err)
	}
	if service.Version.Index != version {
		return nil, fmt.Errorf("%w: service %s version changed: got %d, expected %d",
			ErrServiceVersionConflict, id, service.Version.Index, version)
	}
	spec, err := ApplyPatch(service.Spec, patch)
	if err != nil {
		return nil, err
	}
	updateCtx, updateCancel, err := c.callContext(ctx)
	if err != nil {
		return nil, err
	}
	defer updateCancel()
	response, err := c.raw.ServiceUpdate(
		updateCtx,
		id,
		swarm.Version{Index: version},
		spec,
		swarm.ServiceUpdateOptions{},
	)
	if err != nil {
		if errdefs.IsConflict(err) || strings.Contains(err.Error(), "update out of sequence") {
			err = errors.Join(ErrServiceVersionConflict, err)
		}
		return nil, fmt.Errorf("update quiesce service %s: %w", id, err)
	}
	return append([]string(nil), response.Warnings...), nil
}

func (c client) TaskList(ctx context.Context, options swarm.TaskListOptions) ([]swarm.Task, error) {
	callCtx, cancel, err := c.callContext(ctx)
	if err != nil {
		return nil, err
	}
	defer cancel()
	return c.raw.TaskList(callCtx, options)
}

func (c client) NodeList(ctx context.Context, options swarm.NodeListOptions) ([]swarm.Node, error) {
	callCtx, cancel, err := c.callContext(ctx)
	if err != nil {
		return nil, err
	}
	defer cancel()
	return c.raw.NodeList(callCtx, options)
}

func (c client) NodeInspect(ctx context.Context, id string) (swarm.Node, error) {
	callCtx, cancel, err := c.callContext(ctx)
	if err != nil {
		return swarm.Node{}, err
	}
	defer cancel()
	node, _, err := c.raw.NodeInspectWithRaw(callCtx, id)
	return node, err
}

func (c client) callContext(parent context.Context) (context.Context, context.CancelFunc, error) {
	return resilience.WithTimeout(parent, c.timeout)
}

func validatePatch(patch ServicePatch) error {
	if patch.Replicas == nil && patch.PlacementConstraints == nil &&
		len(patch.SetLabels) == 0 && len(patch.RemoveLabels) == 0 {
		return errors.New("service patch is empty")
	}
	for key := range patch.SetLabels {
		if !strings.HasPrefix(key, quiesceLabelPrefix) {
			return fmt.Errorf("service patch label %q is outside the quiesce namespace", key)
		}
	}
	for _, key := range patch.RemoveLabels {
		if !strings.HasPrefix(key, quiesceLabelPrefix) {
			return fmt.Errorf("service patch label %q is outside the quiesce namespace", key)
		}
	}
	return nil
}

func ApplyPatch(spec swarm.ServiceSpec, patch ServicePatch) (swarm.ServiceSpec, error) {
	if patch.Replicas != nil {
		if spec.Mode.Replicated == nil {
			return swarm.ServiceSpec{}, errors.New("cannot change replica count on a non-replicated service")
		}
		replicas := *patch.Replicas
		replicated := *spec.Mode.Replicated
		replicated.Replicas = &replicas
		spec.Mode.Replicated = &replicated
	}
	if patch.PlacementConstraints != nil {
		var placement swarm.Placement
		if spec.TaskTemplate.Placement == nil {
			placement = swarm.Placement{}
		} else {
			placement = *spec.TaskTemplate.Placement
		}
		placement.Constraints = append([]string(nil), (*patch.PlacementConstraints)...)
		spec.TaskTemplate.Placement = &placement
	}
	if len(patch.SetLabels) > 0 || len(patch.RemoveLabels) > 0 {
		labels := make(map[string]string, len(spec.Labels)+len(patch.SetLabels))
		for key, value := range spec.Labels {
			labels[key] = value
		}
		for _, key := range patch.RemoveLabels {
			delete(labels, key)
		}
		for key, value := range patch.SetLabels {
			labels[key] = value
		}
		spec.Labels = labels
	}
	return spec, nil
}
