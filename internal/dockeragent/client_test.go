package dockeragent

import (
	"context"
	"testing"
	"time"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/swarm"
	"github.com/docker/docker/api/types/system"
	"github.com/docker/docker/api/types/volume"
)

type fakeEngine struct {
	info             system.Info
	volumeList       volume.ListResponse
	volumeInspect    volume.Volume
	containerList    []container.Summary
	containerInspect container.InspectResponse
	listOptions      volume.ListOptions
	removedVolume     string
	removeForce       bool
	removedContainer  string
	removeContainerOp container.RemoveOptions
	createdVolume     volume.CreateOptions
	createResult      volume.Volume
	deadlinedCalls    int
}

func (f *fakeEngine) Info(ctx context.Context) (system.Info, error) {
	f.recordDeadline(ctx)
	return f.info, nil
}

func (f *fakeEngine) VolumeList(ctx context.Context, options volume.ListOptions) (volume.ListResponse, error) {
	f.recordDeadline(ctx)
	f.listOptions = options
	return f.volumeList, nil
}

func (f *fakeEngine) VolumeInspect(ctx context.Context, _ string) (volume.Volume, error) {
	f.recordDeadline(ctx)
	return f.volumeInspect, nil
}

func (f *fakeEngine) ContainerList(ctx context.Context, _ container.ListOptions) ([]container.Summary, error) {
	f.recordDeadline(ctx)
	return f.containerList, nil
}

func (f *fakeEngine) ContainerInspect(ctx context.Context, _ string) (container.InspectResponse, error) {
	f.recordDeadline(ctx)
	return f.containerInspect, nil
}

func (f *fakeEngine) VolumeRemove(ctx context.Context, name string, force bool) error {
	f.recordDeadline(ctx)
	f.removedVolume = name
	f.removeForce = force
	return nil
}

func (f *fakeEngine) VolumeCreate(ctx context.Context, options volume.CreateOptions) (volume.Volume, error) {
	f.recordDeadline(ctx)
	f.createdVolume = options
	return f.createResult, nil
}

func (f *fakeEngine) ContainerRemove(ctx context.Context, id string, options container.RemoveOptions) error {
	f.recordDeadline(ctx)
	f.removedContainer = id
	f.removeContainerOp = options
	return nil
}

func (f *fakeEngine) recordDeadline(ctx context.Context) {
	if _, ok := ctx.Deadline(); ok {
		f.deadlinedCalls++
	}
}

func TestAgentAdapterMapsReadOnlyData(t *testing.T) {
	raw := &fakeEngine{
		info: system.Info{
			ID: "node-1", Name: "worker",
			Swarm: swarm.Info{NodeID: "swarm-node-1"},
		},
		volumeList: volume.ListResponse{Volumes: []*volume.Volume{
			{Name: "db", Driver: "local", Labels: map[string]string{"backup.enable": "true"}},
			nil,
		}},
		volumeInspect: volume.Volume{Name: "db", CreatedAt: "2026-01-01T00:00:00Z"},
		containerList: []container.Summary{{
			ID: "container-1",
			Mounts: []container.MountPoint{{
				Name: "db", Destination: "/var/lib/db",
			}},
		}},
		containerInspect: container.InspectResponse{
			ContainerJSONBase: &container.ContainerJSONBase{
				State: &container.State{Status: "running", Running: true},
			},
			Config: &container.Config{Labels: map[string]string{"app": "database"}},
		},
	}
	client := dockerAgent{raw: raw, timeout: time.Second}
	info, err := client.Info(context.Background())
	if err != nil || info.ID != "node-1" || info.Name != "worker" || info.SwarmNodeID != "swarm-node-1" {
		t.Fatalf("Info() = %+v, %v", info, err)
	}
	volumes, err := client.VolumeList(context.Background(), map[string][]string{"driver": {"local"}})
	if err != nil || len(volumes) != 1 || volumes[0].Name != "db" {
		t.Fatalf("VolumeList() = %+v, %v", volumes, err)
	}
	driverFilter := raw.listOptions.Filters.Get("driver")
	if len(driverFilter) != 1 || driverFilter[0] != "local" {
		t.Fatalf("volume filters were not forwarded: %+v", raw.listOptions.Filters)
	}
	volumeValue, err := client.VolumeInspect(context.Background(), "db")
	if err != nil || volumeValue.Name != "db" {
		t.Fatalf("VolumeInspect() = %+v, %v", volumeValue, err)
	}
	containers, err := client.ContainerList(context.Background(), map[string][]string{"volume": {"db"}})
	if err != nil || len(containers) != 1 || containers[0].ID != "container-1" {
		t.Fatalf("ContainerList() = %+v, %v", containers, err)
	}
	inspected, err := client.ContainerInspect(context.Background(), "container-1")
	if err != nil || inspected.Labels["app"] != "database" || inspected.State != "running" || !inspected.Running {
		t.Fatalf("ContainerInspect() = %+v, %v", inspected, err)
	}
	if raw.deadlinedCalls != 5 {
		t.Fatalf("only %d Docker calls received a deadline, want 5", raw.deadlinedCalls)
	}
}

func TestLocalClientRejectsInvalidTimeout(t *testing.T) {
	if _, err := NewLocalAgentClientWithTimeout(0); err == nil {
		t.Fatal("NewLocalAgentClientWithTimeout() accepted zero")
	}
}

func TestRelabelClientUsesNonForcedVolumeOperationsWithDeadlines(t *testing.T) {
	raw := &fakeEngine{createResult: volume.Volume{Name: "db"}}
	client := relabelDocker{
		AgentClient: dockerAgent{raw: raw, timeout: time.Second},
		raw:         raw,
		timeout:     time.Second,
	}
	if err := client.VolumeRemove(context.Background(), "db"); err != nil {
		t.Fatal(err)
	}
	options := VolumeCreateOptions{
		Name: "db", Driver: "local",
		Options: map[string]string{"type": "ext4"},
		Labels:  map[string]string{"backup.enable": "true"},
	}
	if err := client.VolumeCreate(context.Background(), options); err != nil {
		t.Fatal(err)
	}
	if raw.removedVolume != "db" || raw.removeForce {
		t.Fatalf("VolumeRemove targeted %q with force=%t", raw.removedVolume, raw.removeForce)
	}
	if raw.createdVolume.Name != "db" || raw.createdVolume.Driver != "local" ||
		raw.createdVolume.DriverOpts["type"] != "ext4" ||
		raw.createdVolume.Labels["backup.enable"] != "true" || raw.deadlinedCalls != 2 {
		t.Fatalf("VolumeCreate options/deadlines incorrect: %+v calls=%d", raw.createdVolume, raw.deadlinedCalls)
	}
}

func TestRemoveExitedLeasedContainerVerifiesIdentityAndState(t *testing.T) {
	makeInspect := func(id, state string, running bool, serviceID, taskID string) container.InspectResponse {
		return container.InspectResponse{
			ContainerJSONBase: &container.ContainerJSONBase{
				ID: id,
				State: &container.State{
					Status:  state,
					Running: running,
				},
			},
			Config: &container.Config{
				Labels: map[string]string{
					swarmServiceIDLabel: serviceID,
					swarmTaskIDLabel:    taskID,
				},
			},
		}
	}

	raw := &fakeEngine{containerInspect: makeInspect("ctr-1", "exited", false, "svc-1", "task-1")}
	client := relabelDocker{
		AgentClient: dockerAgent{raw: raw, timeout: time.Second},
		raw:         raw,
		timeout:     time.Second,
	}
	if err := client.RemoveExitedLeasedContainer(context.Background(), "ctr-1", "svc-1", "task-1"); err != nil {
		t.Fatalf("RemoveExitedLeasedContainer(valid) = %v", err)
	}
	if raw.removedContainer != "ctr-1" || raw.removeContainerOp.Force || raw.removeContainerOp.RemoveVolumes {
		t.Fatalf("unexpected container remove call: id=%q opts=%+v", raw.removedContainer, raw.removeContainerOp)
	}
	if raw.deadlinedCalls != 2 {
		t.Fatalf("deadlinedCalls = %d, want 2", raw.deadlinedCalls)
	}

	for _, tc := range []struct {
		name    string
		inspect container.InspectResponse
	}{
		{name: "running container", inspect: makeInspect("ctr-1", "running", true, "svc-1", "task-1")},
		{name: "exited with running flag", inspect: makeInspect("ctr-1", "exited", true, "svc-1", "task-1")},
		{name: "wrong service", inspect: makeInspect("ctr-1", "exited", false, "svc-other", "task-1")},
		{name: "wrong task", inspect: makeInspect("ctr-1", "exited", false, "svc-1", "task-other")},
		{name: "mismatched ID", inspect: makeInspect("ctr-other", "exited", false, "svc-1", "task-1")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			badRaw := &fakeEngine{containerInspect: tc.inspect}
			badClient := relabelDocker{
				AgentClient: dockerAgent{raw: badRaw, timeout: time.Second},
				raw:         badRaw,
				timeout:     time.Second,
			}
			if err := badClient.RemoveExitedLeasedContainer(context.Background(), "ctr-1", "svc-1", "task-1"); err == nil {
				t.Fatalf("RemoveExitedLeasedContainer(%s) succeeded, want error", tc.name)
			}
			if badRaw.removedContainer != "" {
				t.Fatalf("RemoveExitedLeasedContainer(%s) still called ContainerRemove", tc.name)
			}
		})
	}
}
