package manager

import (
	"errors"
	"strings"

	"github.com/docker/docker/api/types/swarm"
	"github.com/pheelee/swarm-backup/internal/snapshot"
)

const swarmBackupComponentLabel = "swarm-backup.component"

type QuiesceRequest struct {
	Target      string `json:"target"`
	NodeID      string `json:"node_id"`
	Purpose     string `json:"purpose"`
	Consistency string `json:"consistency"`
	RequestID   string `json:"request_id"`
}

func (request QuiesceRequest) Validate() error {
	if _, err := snapshot.PathForTarget(request.Target); err != nil {
		return err
	}
	if !strings.HasPrefix(request.Target, "volume:") {
		return errors.New("quiesce target must be a named volume")
	}
	if request.NodeID == "" || !validNodeID(request.NodeID) {
		return errors.New("quiesce node ID is required and must contain only letters, digits, dot, underscore or hyphen")
	}
	if request.Purpose != "backup" && request.Purpose != "restore" && request.Purpose != "relabel" {
		return errors.New("quiesce purpose must be backup, restore, or relabel")
	}
	if request.Purpose == "backup" && request.Consistency != "stop" {
		return errors.New("quiesce backup requires stop consistency")
	}
	if request.Consistency != "" && request.Consistency != "stop" && request.Consistency != "crash" {
		return errors.New("quiesce consistency must be stop, crash, or empty")
	}
	if request.RequestID == "" || len(request.RequestID) > 128 ||
		strings.ContainsAny(request.RequestID, "\x00\r\n") {
		return errors.New("quiesce request ID is required and must be a single line")
	}
	return nil
}

func validNodeID(value string) bool {
	for _, character := range value {
		if (character < 'a' || character > 'z') &&
			(character < 'A' || character > 'Z') &&
			(character < '0' || character > '9') &&
			character != '_' && character != '-' && character != '.' {
			return false
		}
	}
	return true
}

func FindConsumingServices(services []swarm.Service, volumeName string) []swarm.Service {
	if volumeName == "" {
		return nil
	}
	var result []swarm.Service
	for _, service := range services {
		if hasBackupComponent(service.Spec.Labels) {
			continue
		}
		container := service.Spec.TaskTemplate.ContainerSpec
		if container == nil || hasBackupComponent(container.Labels) {
			continue
		}
		if consumesVolume(service, volumeName) {
			result = append(result, service)
		}
	}
	return result
}

func hasBackupComponent(labels map[string]string) bool {
	_, exists := labels[swarmBackupComponentLabel]
	return exists
}
