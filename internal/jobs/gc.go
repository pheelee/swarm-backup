package jobs

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/docker/docker/api/types/filters"
	"github.com/docker/docker/api/types/mount"
	"github.com/docker/docker/api/types/swarm"
	"github.com/pheelee/swarm-backup/internal/resilience"
)

type GCEntry struct {
	ID      string
	Name    string
	Removed bool
}

func (r *Runner) GarbageCollect(
	ctx context.Context,
	now time.Time,
	maxAge time.Duration,
	dryRun bool,
) ([]GCEntry, error) {
	if r == nil || r.Client == nil {
		return nil, errors.New("job garbage collector is not initialized")
	}
	if ctx == nil {
		return nil, errors.New("job garbage-collection context is required")
	}
	if maxAge <= 0 {
		return nil, errors.New("job garbage-collection age must be positive")
	}
	if r.APITimeout <= 0 || r.CleanupTimeout <= 0 {
		return nil, errors.New("job garbage-collection timeouts must be positive")
	}
	cutoff := now.Add(-maxAge)
	callCtx, cancel, err := resilience.WithTimeout(ctx, r.APITimeout)
	if err != nil {
		return nil, err
	}
	query := filters.NewArgs()
	query.Add("label", ComponentLabel+"="+jobComponent)
	services, listErr := r.Client.ServiceList(callCtx, swarm.ServiceListOptions{Filters: query})
	cancel()
	if listErr != nil {
		return nil, fmt.Errorf("list candidate job services: %w", listErr)
	}
	entries := make([]GCEntry, 0)
	var failures []error
	for _, service := range services {
		if !recognizedJob(service) || service.ID == "" {
			continue
		}
		tasks, err := r.listTasks(ctx, service.ID)
		if err != nil {
			failures = append(failures, fmt.Errorf("list tasks for service %s: %w", service.ID, err))
			continue
		}
		if len(tasks) != 1 || !terminalTaskState(tasks[0].Status.State) ||
			tasks[0].Status.Timestamp.IsZero() || tasks[0].Status.Timestamp.After(cutoff) {
			continue
		}
		ids := taskIDs(tasks)
		checked, err := r.inspectGarbageCandidate(ctx, service.ID, service.Spec.Name, service.Version.Index)
		if err != nil {
			failures = append(failures, fmt.Errorf("recheck job service %s: %w", service.ID, err))
			continue
		}
		if !checked {
			continue
		}
		currentTasks, err := r.listTasks(ctx, service.ID)
		if err != nil {
			failures = append(failures, fmt.Errorf("recheck tasks for service %s: %w", service.ID, err))
			continue
		}
		if !sameStrings(taskIDs(currentTasks), ids) || len(currentTasks) != 1 ||
			!terminalTaskState(currentTasks[0].Status.State) ||
			currentTasks[0].Status.Timestamp.After(cutoff) {
			continue
		}
		entry := GCEntry{ID: service.ID, Name: service.Spec.Name}
		if !dryRun {
			removeCtx, removeCancel, err := resilience.WithTimeout(ctx, r.APITimeout)
			if err != nil {
				failures = append(failures, fmt.Errorf("remove job service %s: %w", service.ID, err))
				continue
			}
			err = r.Client.ServiceRemove(removeCtx, service.ID)
			removeCancel()
			if err != nil {
				failures = append(failures, fmt.Errorf("remove job service %s: %w", service.ID, err))
				continue
			}
			entry.Removed = true
		}
		entries = append(entries, entry)
	}
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].Name == entries[j].Name {
			return entries[i].ID < entries[j].ID
		}
		return entries[i].Name < entries[j].Name
	})
	return entries, errors.Join(failures...)
}

func (r *Runner) inspectGarbageCandidate(ctx context.Context, id, name string, version uint64) (bool, error) {
	callCtx, cancel, err := resilience.WithTimeout(ctx, r.APITimeout)
	if err != nil {
		return false, err
	}
	defer cancel()
	service, _, err := r.Client.ServiceInspectWithRaw(callCtx, id, swarm.ServiceInspectOptions{})
	if err != nil {
		return false, err
	}
	if service.ID != id || service.Spec.Name != name ||
		service.Version.Index != version || !recognizedJob(service) {
		return false, nil
	}
	return true, nil
}

func recognizedJob(service swarm.Service) bool {
	container := service.Spec.TaskTemplate.ContainerSpec
	return service.Spec.Name != "" &&
		validServiceName(service.Spec.Name) &&
		service.Spec.Labels[ComponentLabel] == jobComponent &&
		service.Spec.Labels[JobLabel] == service.Spec.Name &&
		container != nil &&
		container.Labels[ComponentLabel] == jobComponent &&
		container.Labels[JobLabel] == service.Spec.Name &&
		container.ReadOnly &&
		sameStrings(container.CapabilityDrop, []string{"ALL"}) &&
		recognizedJobCapabilities(container) &&
		service.Spec.TaskTemplate.RestartPolicy != nil &&
		service.Spec.TaskTemplate.RestartPolicy.Condition == swarm.RestartPolicyConditionNone &&
		service.Spec.Mode.Replicated != nil &&
		service.Spec.Mode.Replicated.Replicas != nil &&
		*service.Spec.Mode.Replicated.Replicas == 1
}

func recognizedJobCapabilities(container *swarm.ContainerSpec) bool {
	if len(container.CapabilityAdd) == 0 {
		return true
	}
	if sameStrings(container.CapabilityAdd, []string{"DAC_READ_SEARCH"}) &&
		len(container.Args) >= 3 && container.Args[0] == "_job" &&
		container.Args[1] == "backup" && container.Args[2] == "now" {
		for _, mounted := range container.Mounts {
			if mounted.Type == mount.TypeBind && mounted.Target == "/source/volumes" && mounted.ReadOnly {
				return true
			}
		}
	}
	if !sameStrings(container.CapabilityAdd, restoreCapabilities) {
		return false
	}
	for _, mounted := range container.Mounts {
		if mounted.Type == mount.TypeVolume && mounted.Target == "/restore" &&
			mounted.VolumeOptions != nil && mounted.VolumeOptions.DriverConfig != nil &&
			mounted.VolumeOptions.DriverConfig.Name == "local" {
			return true
		}
		if mounted.Type == mount.TypeBind && mounted.Target == "/source/volumes" &&
			!mounted.ReadOnly && len(container.Args) >= 5 &&
			container.Args[0] == "_job" && container.Args[1] == "relabel" {
			return true
		}
	}
	return false
}
