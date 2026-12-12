package command

import (
	"errors"
	"strings"
	"testing"

	"github.com/docker/docker/api/types/mount"
	"github.com/docker/docker/api/types/swarm"
)

func TestCheckRestoreServiceReferences(t *testing.T) {
	replicas := uint64(2)
	zero := uint64(0)
	services := []swarm.Service{
		{
			Spec: swarm.ServiceSpec{
				Annotations: swarm.Annotations{Name: "active-app"},
				Mode:        swarm.ServiceMode{Replicated: &swarm.ReplicatedService{Replicas: &replicas}},
				TaskTemplate: swarm.TaskSpec{ContainerSpec: &swarm.ContainerSpec{
					Mounts: []mount.Mount{{Type: mount.TypeVolume, Source: "db"}},
				}},
			},
		},
		{
			Spec: swarm.ServiceSpec{
				Annotations: swarm.Annotations{Name: "scaled-down"},
				Mode:        swarm.ServiceMode{Replicated: &swarm.ReplicatedService{Replicas: &zero}},
				TaskTemplate: swarm.TaskSpec{ContainerSpec: &swarm.ContainerSpec{
					Mounts: []mount.Mount{{Type: mount.TypeVolume, Source: "db"}},
				}},
			},
		},
		{
			Spec: swarm.ServiceSpec{
				Annotations: swarm.Annotations{Name: "global-app"},
				Mode:        swarm.ServiceMode{Global: &swarm.GlobalService{}},
				TaskTemplate: swarm.TaskSpec{ContainerSpec: &swarm.ContainerSpec{
					Mounts: []mount.Mount{{Type: mount.TypeVolume, Source: "db"}},
				}},
			},
		},
	}
	err := checkRestoreServiceReferences("db", services, false, false)
	if !errors.Is(err, ErrRestoreServiceInUse) ||
		!strings.Contains(err.Error(), "active-app") || !strings.Contains(err.Error(), "global-app") ||
		strings.Contains(err.Error(), "scaled-down") {
		t.Fatalf("preflight error = %v, want active and global references only", err)
	}
	if err := checkRestoreServiceReferences("db", services, true, false); err != nil {
		t.Fatalf("force did not bypass service-reference refusal: %v", err)
	}
	if err := checkRestoreServiceReferences("db", services, false, true); err != nil {
		t.Fatalf("quiesce did not bypass service-reference refusal: %v", err)
	}
	if err := checkRestoreServiceReferences("../db", services, true, false); err == nil {
		t.Fatal("preflight accepted an invalid destination volume")
	}
}
