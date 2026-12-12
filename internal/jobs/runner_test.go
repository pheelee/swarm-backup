package jobs

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/mount"
	"github.com/docker/docker/api/types/swarm"
)

func TestRunnerReadsTaskProtocolAndRemovesOwnedService(t *testing.T) {
	api := newFakeSwarm()
	api.tasks = [][]swarm.Task{{completedTask("task-1", "container-1", 0)}}
	api.logs = dockerLogFrame([]byte(
		"{\"type\":\"progress\",\"message\":\"starting snapshots\"}\n" +
			"{\"type\":\"result\",\"task\":\"snapshots\",\"exit_code\":0,\"data\":[]}\n",
	))
	runner := testRunner(api)
	var progress bytes.Buffer
	runner.LogOutput = &progress
	config := validServiceConfig()
	config.Args = []string{"snapshots"}

	result, err := runner.Run(context.Background(), config)
	if err != nil {
		t.Fatal(err)
	}
	snapshots, err := result.Snapshots()
	if err != nil || snapshots == nil || len(snapshots) != 0 {
		t.Fatalf("unexpected snapshots result: %#v, %v", snapshots, err)
	}
	if !api.removed || api.removedID != "service-1" {
		t.Fatalf("owned service was not removed: %+v", api)
	}
	if api.createdSpec.TaskTemplate.ContainerSpec.Labels[ComponentLabel] != jobComponent {
		t.Fatal("runner created a service without its ownership labels")
	}
	if !strings.Contains(progress.String(), "job: starting snapshots") {
		t.Fatalf("runner did not forward live progress: %q", progress.String())
	}
	if len(api.logOptions) != 2 || !api.logOptions[0].Follow || api.logOptions[1].Follow {
		t.Fatalf("runner did not follow then fetch completed task logs: %+v", api.logOptions)
	}
	if api.logTaskID != "task-1" {
		t.Fatalf("runner followed task %q, want task-1", api.logTaskID)
	}
}

func TestRunnerRefusesCleanupAfterServiceMutation(t *testing.T) {
	api := newFakeSwarm()
	api.tasks = [][]swarm.Task{{completedTask("task-1", "container-1", 0)}}
	api.logs = dockerLogFrame([]byte(
		"{\"type\":\"result\",\"task\":\"restore\",\"exit_code\":0}\n",
	))
	api.changeVersionAtInspect = 3
	runner := testRunner(api)
	config := validServiceConfig()
	config.Args = []string{"restore", "volume:db"}
	if _, err := runner.Run(context.Background(), config); err == nil ||
		!strings.Contains(err.Error(), "changed before cleanup") {
		t.Fatalf("Run error = %v, want refusal after mutation", err)
	}
	if api.removed {
		t.Fatal("runner removed a modified service")
	}
}

func TestRunnerRejectsMultipleTasks(t *testing.T) {
	api := newFakeSwarm()
	tasks := []swarm.Task{
		completedTask("task-1", "container-1", 0),
		completedTask("task-2", "container-2", 0),
	}
	api.tasks = [][]swarm.Task{tasks}
	runner := testRunner(api)
	if _, err := runner.Run(context.Background(), validServiceConfig()); err == nil ||
		!strings.Contains(err.Error(), "expected at most one") {
		t.Fatalf("Run error = %v, want multiple-task refusal", err)
	}
	if !api.removed {
		t.Fatal("stable, owned job service was not cleaned up")
	}
}

func TestRunnerResolvesAndCleansUpServiceAfterAmbiguousCreate(t *testing.T) {
	api := newFakeSwarm()
	api.createErr = errors.New("connection dropped after create")
	runner := testRunner(api)
	if _, err := runner.Run(context.Background(), validServiceConfig()); err == nil ||
		!strings.Contains(err.Error(), "connection dropped after create") {
		t.Fatalf("Run error = %v, want original create failure", err)
	}
	if !api.removed || api.removedID != "service-1" {
		t.Fatalf("resolved service was not removed by immutable ID: %+v", api)
	}
}

func TestRunnerDoesNotRemoveServiceWithUnrecognizedOwnership(t *testing.T) {
	api := newFakeSwarm()
	api.corruptOwnership = true
	runner := testRunner(api)
	if _, err := runner.Run(context.Background(), validServiceConfig()); err == nil {
		t.Fatal("Run accepted an unrecognized service")
	}
	if api.removed {
		t.Fatal("runner removed a service without valid ownership labels")
	}
}

func TestRunnerDoesNotRemoveServiceWithChangedSpec(t *testing.T) {
	api := newFakeSwarm()
	api.corruptSpec = true
	runner := testRunner(api)
	if _, err := runner.Run(context.Background(), validServiceConfig()); err == nil ||
		!strings.Contains(err.Error(), "restricted spec") {
		t.Fatalf("Run error = %v, want restricted-spec refusal", err)
	}
	if api.removed {
		t.Fatal("runner removed a service with a changed spec")
	}
}

func TestSameMountsDetectsChangedMountOptions(t *testing.T) {
	expected := []mount.Mount{{
		Type: mount.TypeVolume,
		VolumeOptions: &mount.VolumeOptions{
			NoCopy: true,
			Labels: map[string]string{"backup.enable": "true"},
		},
	}}
	actual := []mount.Mount{{
		Type: mount.TypeVolume,
		VolumeOptions: &mount.VolumeOptions{
			NoCopy: false,
			Labels: map[string]string{"backup.enable": "true"},
		},
	}}
	if sameMounts(expected, actual) {
		t.Fatal("sameMounts accepted a changed volume mount option")
	}
}

func TestRunnerRejectsProtocolContainerExitCodeMismatch(t *testing.T) {
	api := newFakeSwarm()
	api.tasks = [][]swarm.Task{{completedTask("task-1", "container-1", 1)}}
	api.logs = dockerLogFrame([]byte(
		"{\"type\":\"result\",\"task\":\"restore\",\"exit_code\":0}\n",
	))
	runner := testRunner(api)
	if _, err := runner.Run(context.Background(), validServiceConfig()); err == nil ||
		!strings.Contains(err.Error(), "does not match container exit code") {
		t.Fatalf("Run error = %v, want exit-code mismatch", err)
	}
	if !api.removed {
		t.Fatal("stable owned service was not removed after protocol failure")
	}
}

type fakeSwarm struct {
	service                swarm.Service
	createdSpec            swarm.ServiceSpec
	createErr              error
	tasks                  [][]swarm.Task
	taskCalls              int
	logs                   []byte
	logOptions             []container.LogsOptions
	logTaskID              string
	removed                bool
	removedID              string
	inspectCalls           int
	changeVersionAtInspect int
	corruptOwnership       bool
	corruptSpec            bool
}

func newFakeSwarm() *fakeSwarm {
	return &fakeSwarm{}
}

func (f *fakeSwarm) ServiceCreate(
	_ context.Context,
	spec swarm.ServiceSpec,
	_ swarm.ServiceCreateOptions,
) (swarm.ServiceCreateResponse, error) {
	f.createdSpec = spec
	serviceSpec := spec
	serviceSpec.Labels = cloneLabels(spec.Labels)
	containerSpec := *spec.TaskTemplate.ContainerSpec
	containerSpec.Args = append([]string(nil), containerSpec.Args...)
	containerSpec.Labels = cloneLabels(containerSpec.Labels)
	serviceSpec.TaskTemplate.ContainerSpec = &containerSpec
	f.service = swarm.Service{
		ID:   "service-1",
		Meta: swarm.Meta{Version: swarm.Version{Index: 7}},
		Spec: serviceSpec,
	}
	if f.corruptOwnership {
		f.service.Spec.Labels[ComponentLabel] = "other"
	}
	if f.corruptSpec {
		f.service.Spec.TaskTemplate.ContainerSpec.Args = []string{"unexpected"}
	}
	if f.createErr != nil {
		return swarm.ServiceCreateResponse{}, f.createErr
	}
	return swarm.ServiceCreateResponse{ID: f.service.ID}, nil
}

func (f *fakeSwarm) ServiceInspectWithRaw(
	_ context.Context,
	id string,
	_ swarm.ServiceInspectOptions,
) (swarm.Service, []byte, error) {
	f.inspectCalls++
	if f.changeVersionAtInspect == f.inspectCalls {
		f.service.Version.Index++
	}
	if id != f.service.ID {
		return swarm.Service{}, nil, errors.New("service not found")
	}
	return f.service, nil, nil
}

func (f *fakeSwarm) ServiceList(context.Context, swarm.ServiceListOptions) ([]swarm.Service, error) {
	if f.service.ID == "" {
		return nil, nil
	}
	return []swarm.Service{f.service}, nil
}

func (f *fakeSwarm) ServiceRemove(_ context.Context, id string) error {
	f.removed = true
	f.removedID = id
	return nil
}

func (f *fakeSwarm) TaskList(context.Context, swarm.TaskListOptions) ([]swarm.Task, error) {
	if len(f.tasks) == 0 {
		return nil, nil
	}
	index := f.taskCalls
	if index >= len(f.tasks) {
		index = len(f.tasks) - 1
	}
	f.taskCalls++
	return append([]swarm.Task(nil), f.tasks[index]...), nil
}

func (f *fakeSwarm) TaskLogs(
	_ context.Context,
	id string,
	options container.LogsOptions,
) (io.ReadCloser, error) {
	f.logTaskID = id
	f.logOptions = append(f.logOptions, options)
	return io.NopCloser(bytes.NewReader(f.logs)), nil
}

func testRunner(api SwarmClient) *Runner {
	return &Runner{
		Client:         api,
		APITimeout:     time.Second,
		JobTimeout:     time.Second,
		PollInterval:   time.Millisecond,
		CleanupTimeout: time.Second,
	}
}

func completedTask(id, containerID string, exitCode int) swarm.Task {
	return swarm.Task{
		ID: id,
		Status: swarm.TaskStatus{
			State: swarm.TaskStateComplete,
			ContainerStatus: &swarm.ContainerStatus{
				ContainerID: containerID,
				ExitCode:    exitCode,
			},
		},
	}
}

func dockerLogFrame(message []byte) []byte {
	frame := make([]byte, 8+len(message))
	frame[0] = 1
	binary.BigEndian.PutUint32(frame[4:8], uint32(len(message)))
	copy(frame[8:], message)
	return frame
}
