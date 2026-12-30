package manager

import (
	"testing"

	"github.com/docker/docker/api/types/mount"
	"github.com/docker/docker/api/types/swarm"
)

func TestQuiesceRequestRequiresNamedTargetStopConsistencyAndSupportedPurpose(t *testing.T) {
	for _, valid := range []QuiesceRequest{
		{Target: "volume:db", NodeID: "node-1", Purpose: "backup", Consistency: "stop", RequestID: "request-1"},
		{Target: "volume:db", NodeID: "node-1", Purpose: "restore", Consistency: "crash", RequestID: "request-2"},
		{Target: "volume:db", NodeID: "node-1", Purpose: "relabel", Consistency: "", RequestID: "request-3"},
		{Target: "volume:db", NodeID: "node-1", Purpose: "relabel", Consistency: "stop", RequestID: "request-4"},
	} {
		if err := valid.Validate(); err != nil {
			t.Fatalf("Validate(%+v) = %v, want nil", valid, err)
		}
	}
	tests := []QuiesceRequest{
		{Target: "container:db", NodeID: "node-1", Purpose: "backup", Consistency: "stop", RequestID: "r1"},
		{Target: "volume:db", Purpose: "backup", Consistency: "stop", RequestID: "r1"},
		{Target: "volume:db", NodeID: "node-1", Purpose: "prune", Consistency: "stop", RequestID: "r1"},
		{Target: "volume:db", NodeID: "node-1", Purpose: "backup", Consistency: "crash", RequestID: "r1"},
		{Target: "volume:db", NodeID: "node-1", Purpose: "relabel", Consistency: "live", RequestID: "r1"},
		{Target: "volume:db", NodeID: "node-1", Purpose: "backup", Consistency: "stop", RequestID: "bad\nid"},
	}
	for _, request := range tests {
		if err := request.Validate(); err == nil {
			t.Errorf("Validate(%+v) returned no error", request)
		}
	}
}

func TestFindConsumingServicesMatchesExactVolumeAndExcludesOwnedServices(t *testing.T) {
	service := func(name, component, mountName string, mountType mount.Type) swarm.Service {
		labels := map[string]string{}
		if component != "" {
			labels[swarmBackupComponentLabel] = component
		}
		return swarm.Service{
			Spec: swarm.ServiceSpec{
				Name: name,
				TaskTemplate: swarm.TaskSpec{ContainerSpec: &swarm.ContainerSpec{
					Labels: labels,
					Mounts: []mount.Mount{{Type: mountType, Source: mountName}},
				}},
			},
		}
	}
	services := []swarm.Service{
		service("database", "", "db", mount.TypeVolume),
		service("lookalike", "", "db-old", mount.TypeVolume),
		service("bind-mount", "", "db", mount.TypeBind),
		service("own-job", "job", "db", mount.TypeVolume),
	}
	got := FindConsumingServices(services, "db")
	if len(got) != 1 || got[0].Spec.Name != "database" {
		t.Fatalf("FindConsumingServices() = %v, want only database", got)
	}
}

func TestFindConsumingServicesExcludesOwnedContainerLabel(t *testing.T) {
	service := swarm.Service{
		Spec: swarm.ServiceSpec{
			TaskTemplate: swarm.TaskSpec{ContainerSpec: &swarm.ContainerSpec{
				Labels: map[string]string{swarmBackupComponentLabel: "agent"},
				Mounts: []mount.Mount{{Type: mount.TypeVolume, Source: "db"}},
			}},
		},
	}
	if got := FindConsumingServices([]swarm.Service{service}, "db"); len(got) != 0 {
		t.Fatalf("FindConsumingServices() included an owned container service: %v", got)
	}
}

func TestFindConsumingServicesExcludesOwnedServiceEvenWithEmptyLabel(t *testing.T) {
	service := swarm.Service{
		Spec: swarm.ServiceSpec{
			Labels: map[string]string{swarmBackupComponentLabel: ""},
			TaskTemplate: swarm.TaskSpec{ContainerSpec: &swarm.ContainerSpec{
				Mounts: []mount.Mount{{Type: mount.TypeVolume, Source: "db"}},
			}},
		},
	}
	if got := FindConsumingServices([]swarm.Service{service}, "db"); len(got) != 0 {
		t.Fatalf("FindConsumingServices() included an owned service: %v", got)
	}
}
