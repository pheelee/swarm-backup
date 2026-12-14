package agent

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/containerd/errdefs"
	"github.com/pheelee/swarm-backup/internal/dockeragent"
)

type selfContainerDocker struct {
	candidates []dockeragent.Container
	inspected  map[string]dockeragent.Container
	inspectErr error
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
	return d.inspected[id], d.inspectErr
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

type removingConsumerDocker struct {
	selfContainerDocker
	lists     int
	onList    func()
	onInspect func()
	afterList []dockeragent.Container
}

func (d *removingConsumerDocker) ContainerList(context.Context, map[string][]string) ([]dockeragent.Container, error) {
	d.lists++
	if d.onList != nil {
		d.onList()
	}
	if d.lists == 1 {
		return d.candidates, nil
	}
	return d.afterList, nil
}

func (d *removingConsumerDocker) ContainerInspect(ctx context.Context, id string) (dockeragent.Container, error) {
	if d.onInspect != nil {
		d.onInspect()
	}
	return d.selfContainerDocker.ContainerInspect(ctx, id)
}

func leasedVolumeConsumer(state string) dockeragent.Container {
	return dockeragent.Container{
		ID: "task-container", State: state,
		Labels: map[string]string{
			"com.docker.swarm.service.id": "service-id",
			"com.docker.swarm.task.id":    "task-id",
		},
		Mounts: []dockeragent.Mount{{Type: "volume", Name: "db"}},
	}
}

func TestWaitForNoLocalVolumeConsumerWaitsForLeasedTaskRemoval(t *testing.T) {
	for _, state := range []string{"running", "exited", "removing"} {
		t.Run(state, func(t *testing.T) {
			docker := &removingConsumerDocker{selfContainerDocker: selfContainerDocker{
				candidates: []dockeragent.Container{leasedVolumeConsumer(state)},
			}}
			if err := WaitForNoLocalVolumeConsumer(
				context.Background(), docker, "db", "job", []string{"service-id"},
			); err != nil {
				t.Fatal(err)
			}
			if docker.lists != 2 {
				t.Fatalf("consumer was not rechecked before proceeding: %d lists", docker.lists)
			}
		})
	}
}

func TestWaitForNoLocalVolumeConsumerRefusesUnleasedContainers(t *testing.T) {
	for _, state := range []string{"running", "exited"} {
		for _, labels := range []map[string]string{
			nil,
			{"com.docker.swarm.service.id": "other-service", "com.docker.swarm.task.id": "task-id"},
			{"com.docker.swarm.service.id": "service-id"},
		} {
			consumer := leasedVolumeConsumer(state)
			consumer.Labels = labels
			leased := leasedVolumeConsumer("exited")
			leased.ID = "a-leased-task"
			docker := &removingConsumerDocker{selfContainerDocker: selfContainerDocker{
				candidates: []dockeragent.Container{leased, consumer},
			}}
			err := WaitForNoLocalVolumeConsumer(context.Background(), docker, "db", "job", []string{"service-id"})
			if err == nil || !strings.Contains(err.Error(), "task-container") || docker.lists != 1 {
				t.Fatalf("unleased consumer was not refused immediately: err=%v lists=%d", err, docker.lists)
			}
		}
	}
}

func TestWaitForNoLocalVolumeConsumerTimesOutWithConsumerDetails(t *testing.T) {
	for _, state := range []string{"running", "exited"} {
		t.Run(state, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
			defer cancel()
			docker := selfContainerDocker{candidates: []dockeragent.Container{leasedVolumeConsumer(state)}}
			err := WaitForNoLocalVolumeConsumer(ctx, docker, "db", "job", []string{"service-id"})
			if !errors.Is(err, context.DeadlineExceeded) ||
				!strings.Contains(err.Error(), "task-container") || !strings.Contains(err.Error(), "volume db") {
				t.Fatalf("wait timeout did not preserve consumer details: %v", err)
			}
		})
	}
}

func TestWaitForNoLocalVolumeConsumerHonorsCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	docker := &removingConsumerDocker{
		selfContainerDocker: selfContainerDocker{candidates: []dockeragent.Container{leasedVolumeConsumer("exited")}},
		onList:              cancel,
	}
	err := WaitForNoLocalVolumeConsumer(ctx, docker, "db", "job", []string{"service-id"})
	if !errors.Is(err, context.Canceled) || docker.lists != 1 {
		t.Fatalf("wait ignored cancellation: err=%v lists=%d", err, docker.lists)
	}
}

func TestWaitForNoActiveLocalVolumeConsumerRequiresConfirmedStoppedTask(t *testing.T) {
	stopped := leasedVolumeConsumer("exited")
	inspectErr := errors.New("inspect unavailable")
	for _, test := range []struct {
		name       string
		state      string
		running    bool
		serviceID  string
		taskID     string
		id         string
		inspectErr error
		accepted   bool
	}{
		{name: "retained stopped task", state: "exited", serviceID: "service-id", taskID: "task-id", id: stopped.ID, accepted: true},
		{name: "removed between list and inspect", inspectErr: errdefs.ErrNotFound, accepted: true},
		{name: "restarted since listing", state: "running", running: true, serviceID: "service-id", taskID: "task-id", id: stopped.ID},
		{name: "inconsistent running flag", state: "exited", running: true, serviceID: "service-id", taskID: "task-id", id: stopped.ID},
		{name: "missing state", serviceID: "service-id", taskID: "task-id", id: stopped.ID},
		{name: "wrong service", state: "exited", serviceID: "other-service", taskID: "task-id", id: stopped.ID},
		{name: "wrong task", state: "exited", serviceID: "service-id", taskID: "other-task", id: stopped.ID},
		{name: "missing identity", state: "exited", serviceID: "service-id", taskID: "task-id"},
		{name: "inspect failure", inspectErr: inspectErr},
	} {
		t.Run(test.name, func(t *testing.T) {
			inspected := leasedVolumeConsumer(test.state)
			inspected.ID = test.id
			inspected.Running = test.running
			inspected.Labels["com.docker.swarm.service.id"] = test.serviceID
			inspected.Labels["com.docker.swarm.task.id"] = test.taskID
			docker := selfContainerDocker{
				candidates: []dockeragent.Container{stopped},
				inspected:  map[string]dockeragent.Container{stopped.ID: inspected},
				inspectErr: test.inspectErr,
			}
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
			defer cancel()
			err := WaitForNoActiveLocalVolumeConsumer(ctx, docker, "db", "job", []string{"service-id"})
			switch {
			case test.accepted:
				if err != nil {
					t.Fatalf("confirmed stopped task blocked backup: %v", err)
				}
				if err := CheckNoLocalVolumeConsumer(context.Background(), docker, "db", "job"); err == nil {
					t.Fatal("strict volume removal guard accepted a retained container")
				}
			case test.inspectErr != nil:
				if !errors.Is(err, inspectErr) {
					t.Fatalf("inspect failure was not preserved: %v", err)
				}
			default:
				if !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("unconfirmed consumer was not blocked: %v", err)
				}
			}
		})
	}
}

func TestWaitForNoActiveLocalVolumeConsumerBlocksActiveAndUnleasedContainers(t *testing.T) {
	for _, state := range []string{"running", "paused", "restarting", "removing", "dead", "created", ""} {
		t.Run(state, func(t *testing.T) {
			stopped := leasedVolumeConsumer("exited")
			stopped.ID = "historical-task"
			docker := selfContainerDocker{
				candidates: []dockeragent.Container{stopped, leasedVolumeConsumer(state)},
				inspected:  map[string]dockeragent.Container{stopped.ID: stopped},
			}
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
			defer cancel()
			if err := WaitForNoActiveLocalVolumeConsumer(ctx, docker, "db", "job", []string{"service-id"}); !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("potentially active consumer was not blocked: %v", err)
			}
		})
	}
	for _, labels := range []map[string]string{
		nil,
		{"com.docker.swarm.service.id": "other-service", "com.docker.swarm.task.id": "task-id"},
		{"com.docker.swarm.service.id": "service-id"},
	} {
		unleased := leasedVolumeConsumer("exited")
		unleased.Labels = labels
		docker := &removingConsumerDocker{selfContainerDocker: selfContainerDocker{
			candidates: []dockeragent.Container{unleased},
		}}
		err := WaitForNoActiveLocalVolumeConsumer(context.Background(), docker, "db", "job", []string{"service-id"})
		if err == nil || docker.lists != 1 {
			t.Fatalf("unleased stopped consumer was not refused immediately: err=%v lists=%d", err, docker.lists)
		}
	}
}
