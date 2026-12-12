package agent

import (
	"context"
	"os"
	"testing"

	"github.com/pheelee/swarm-backup/internal/dockeragent"
)

type selfContainerDocker struct {
	candidates []dockeragent.Container
	inspected  map[string]dockeragent.Container
}

type delayedSelfContainerDocker struct {
	selfContainerDocker
	lists int
}

func (d *delayedSelfContainerDocker) ContainerList(ctx context.Context, filters map[string][]string) ([]dockeragent.Container, error) {
	d.lists++
	if d.lists == 1 {
		return nil, nil
	}
	return d.selfContainerDocker.ContainerList(ctx, filters)
}

func (d selfContainerDocker) Info(context.Context) (dockeragent.Info, error) {
	return dockeragent.Info{}, nil
}

func (d selfContainerDocker) VolumeList(context.Context, map[string][]string) ([]dockeragent.Volume, error) {
	return nil, nil
}

func (d selfContainerDocker) VolumeInspect(context.Context, string) (dockeragent.Volume, error) {
	return dockeragent.Volume{}, nil
}

func (d selfContainerDocker) ContainerList(context.Context, map[string][]string) ([]dockeragent.Container, error) {
	return d.candidates, nil
}

func (d selfContainerDocker) ContainerInspect(_ context.Context, id string) (dockeragent.Container, error) {
	return d.inspected[id], nil
}

func TestResolveSelfContainerIDFromExactDockerHostname(t *testing.T) {
	hostname, err := os.Hostname()
	if err != nil {
		t.Fatal(err)
	}
	docker := selfContainerDocker{
		candidates: []dockeragent.Container{
			{ID: "other", State: "running", Labels: map[string]string{"swarm-backup.component": "agent"}},
			{ID: "self-id", State: "running", Labels: map[string]string{"swarm-backup.component": "agent"}},
		},
		inspected: map[string]dockeragent.Container{
			"other":   {ID: "other", Hostname: "another-host"},
			"self-id": {ID: "self-id", Hostname: hostname},
		},
	}
	got, err := ResolveSelfContainerID(context.Background(), docker)
	if err != nil || got != "self-id" {
		t.Fatalf("ResolveSelfContainerID() = %q, %v", got, err)
	}
}

func TestResolveSelfContainerIDRefusesAmbiguousMatches(t *testing.T) {
	hostname, err := os.Hostname()
	if err != nil {
		t.Fatal(err)
	}
	docker := selfContainerDocker{
		candidates: []dockeragent.Container{
			{ID: "one", State: "running", Labels: map[string]string{"swarm-backup.component": "agent"}},
			{ID: "two", State: "running", Labels: map[string]string{"swarm-backup.component": "agent"}},
		},
		inspected: map[string]dockeragent.Container{
			"one": {ID: "one", Hostname: hostname},
			"two": {ID: "two", Hostname: hostname},
		},
	}
	if _, err := ResolveSelfContainerID(context.Background(), docker); err == nil {
		t.Fatal("ResolveSelfContainerID() accepted ambiguous matches")
	}
}

func TestResolveJobContainerIDUsesJobOwnershipLabel(t *testing.T) {
	hostname, err := os.Hostname()
	if err != nil {
		t.Fatal(err)
	}
	docker := selfContainerDocker{
		candidates: []dockeragent.Container{
			{ID: "agent", State: "running", Labels: map[string]string{"swarm-backup.component": "agent"}},
			{ID: "job", State: "running", Labels: map[string]string{"swarm-backup.component": "job"}},
		},
		inspected: map[string]dockeragent.Container{
			"agent": {ID: "agent", Hostname: hostname},
			"job":   {ID: "job", Hostname: hostname},
		},
	}
	got, err := ResolveJobContainerID(context.Background(), docker)
	if err != nil || got != "job" {
		t.Fatalf("ResolveJobContainerID() = %q, %v", got, err)
	}
}

func TestResolveJobContainerIDRetriesMissingRunningContainer(t *testing.T) {
	hostname, err := os.Hostname()
	if err != nil {
		t.Fatal(err)
	}
	docker := &delayedSelfContainerDocker{selfContainerDocker: selfContainerDocker{
		candidates: []dockeragent.Container{
			{ID: "job", State: "running", Labels: map[string]string{"swarm-backup.component": "job"}},
		},
		inspected: map[string]dockeragent.Container{"job": {ID: "job", Hostname: hostname}},
	}}
	got, err := ResolveJobContainerID(context.Background(), docker)
	if err != nil || got != "job" || docker.lists != 2 {
		t.Fatalf("ResolveJobContainerID() = %q, %v after %d lists", got, err, docker.lists)
	}
}

func TestResolveJobContainerIDRetryHonorsCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := ResolveJobContainerID(ctx, selfContainerDocker{}); err != context.Canceled {
		t.Fatalf("ResolveJobContainerID() error = %v, want context cancellation", err)
	}
}

func TestLocalVolumeConsumersIgnoresBackupContainers(t *testing.T) {
	docker := selfContainerDocker{candidates: []dockeragent.Container{
		{ID: "app-b", Mounts: []dockeragent.Mount{{Type: "volume", Name: "db"}}},
		{ID: "agent", Labels: map[string]string{"swarm-backup.component": "agent"},
			Mounts: []dockeragent.Mount{{Type: "volume", Name: "db"}}},
		{ID: "job", Labels: map[string]string{"swarm-backup.component": "job"},
			Mounts: []dockeragent.Mount{{Type: "volume", Name: "db"}}},
		{ID: "other-job", Labels: map[string]string{"swarm-backup.component": "job"},
			Mounts: []dockeragent.Mount{{Type: "volume", Name: "db"}}},
		{ID: "app-a", Mounts: []dockeragent.Mount{{Type: "volume", Name: "db"}}},
	}}
	consumers, err := LocalVolumeConsumers(context.Background(), docker, "db", "job")
	if err != nil {
		t.Fatal(err)
	}
	if len(consumers) != 3 || consumers[0] != "app-a" ||
		consumers[1] != "app-b" || consumers[2] != "other-job" {
		t.Fatalf("local volume consumers = %v", consumers)
	}
}
