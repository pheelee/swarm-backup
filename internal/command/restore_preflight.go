package command

import (
	"errors"
	"fmt"
	"sort"

	"github.com/docker/docker/api/types/mount"
	"github.com/docker/docker/api/types/swarm"
	"github.com/pheelee/swarm-backup/internal/snapshot"
)

var ErrRestoreServiceInUse = errors.New("restore destination is referenced by an active Swarm service")

func checkRestoreServiceReferences(
	volume string,
	services []swarm.Service,
	force, quiesce bool,
) error {
	if _, err := snapshot.PathForTarget("volume:" + volume); err != nil {
		return fmt.Errorf("invalid restore volume: %w", err)
	}
	if force || quiesce {
		return nil
	}
	references := restoreServiceReferences(volume, services)
	if len(references) == 0 {
		return nil
	}
	sort.Strings(references)
	return fmt.Errorf("%w: %v", ErrRestoreServiceInUse, references)
}

func restoreServiceReferences(volume string, services []swarm.Service) []string {
	var references []string
	for _, service := range services {
		if !serviceHasActiveReplicas(service.Spec.Mode) || !serviceMountsVolume(service.Spec, volume) {
			continue
		}
		name := service.Spec.Name
		if name == "" {
			name = service.ID
		}
		references = append(references, name)
	}
	sort.Strings(references)
	return references
}

func serviceHasActiveReplicas(mode swarm.ServiceMode) bool {
	if mode.Global != nil {
		return true
	}
	return mode.Replicated != nil && (mode.Replicated.Replicas == nil || *mode.Replicated.Replicas > 0)
}

func serviceMountsVolume(spec swarm.ServiceSpec, volume string) bool {
	container := spec.TaskTemplate.ContainerSpec
	if container == nil {
		return false
	}
	for _, serviceMount := range container.Mounts {
		if serviceMount.Type == mount.TypeVolume && serviceMount.Source == volume {
			return true
		}
	}
	return false
}
