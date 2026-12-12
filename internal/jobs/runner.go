package jobs

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"reflect"
	"sort"
	"time"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/filters"
	"github.com/docker/docker/api/types/mount"
	"github.com/docker/docker/api/types/swarm"
	"github.com/docker/docker/client"
	"github.com/docker/docker/pkg/stdcopy"
	"github.com/pheelee/swarm-backup/internal/dockeroperator"
	"github.com/pheelee/swarm-backup/internal/resilience"
)

const (
	defaultAPITimeout = 30 * time.Second
	defaultJobTimeout = 24 * time.Hour
	defaultPollPeriod = time.Second
	defaultCleanupTTL = 30 * time.Second
	maxJobLogBytes    = 32 << 20
)

type SwarmClient interface {
	ServiceCreate(context.Context, swarm.ServiceSpec, swarm.ServiceCreateOptions) (swarm.ServiceCreateResponse, error)
	ServiceInspectWithRaw(context.Context, string, swarm.ServiceInspectOptions) (swarm.Service, []byte, error)
	ServiceList(context.Context, swarm.ServiceListOptions) ([]swarm.Service, error)
	ServiceRemove(context.Context, string) error
	TaskList(context.Context, swarm.TaskListOptions) ([]swarm.Task, error)
	TaskLogs(context.Context, string, container.LogsOptions) (io.ReadCloser, error)
}

type Runner struct {
	Client         SwarmClient
	LogOutput      io.Writer
	APITimeout     time.Duration
	JobTimeout     time.Duration
	PollInterval   time.Duration
	CleanupTimeout time.Duration
}

type ExitError struct {
	Task     string
	ExitCode int
	Message  string
}

func (e *ExitError) Error() string {
	if e.Message != "" {
		return fmt.Sprintf("job %s exited with code %d: %s", e.Task, e.ExitCode, e.Message)
	}
	return fmt.Sprintf("job %s exited with code %d", e.Task, e.ExitCode)
}

func NewLocalRunner() (*Runner, error) {
	docker, err := client.NewClientWithOpts(
		client.WithHost(client.DefaultDockerHost),
		client.WithAPIVersionNegotiation(),
	)
	if err != nil {
		return nil, fmt.Errorf("create Swarm manager Docker client: %w", err)
	}
	return NewRunner(docker)
}

func NewRunnerFromEnvironment() (*Runner, error) {
	docker, err := dockeroperator.NewClient()
	if err != nil {
		return nil, fmt.Errorf("create Swarm manager Docker client from environment: %w", err)
	}
	return NewRunner(docker)
}

func NewRunner(docker SwarmClient) (*Runner, error) {
	if docker == nil {
		return nil, errors.New("swarm manager Docker client is required")
	}
	return &Runner{
		Client:         docker,
		APITimeout:     defaultAPITimeout,
		JobTimeout:     defaultJobTimeout,
		PollInterval:   defaultPollPeriod,
		CleanupTimeout: defaultCleanupTTL,
	}, nil
}

func (r *Runner) Run(ctx context.Context, config ServiceConfig) (JobResult, error) {
	if r == nil || r.Client == nil {
		return JobResult{}, errors.New("swarm job runner is not initialized")
	}
	if ctx == nil {
		return JobResult{}, errors.New("swarm job context is required")
	}
	if r.APITimeout <= 0 || r.JobTimeout <= 0 || r.PollInterval <= 0 || r.CleanupTimeout <= 0 {
		return JobResult{}, errors.New("swarm job timeouts and polling interval must be positive")
	}
	spec, err := BuildServiceSpec(config)
	if err != nil {
		return JobResult{}, err
	}
	createCtx, cancel, err := resilience.WithTimeout(ctx, r.APITimeout)
	if err != nil {
		return JobResult{}, err
	}
	created, createErr := r.Client.ServiceCreate(createCtx, spec, swarm.ServiceCreateOptions{})
	cancel()
	if createErr != nil {
		cleanupErr := r.resolveCreateFailure(config.Name, spec)
		return JobResult{}, errors.Join(fmt.Errorf("create Swarm job service: %w", createErr), cleanupErr)
	}
	if created.ID == "" {
		cleanupErr := r.resolveCreateFailure(config.Name, spec)
		return JobResult{}, errors.Join(errors.New("docker returned an empty job service ID"), cleanupErr)
	}

	service, err := r.inspectOwned(ctx, created.ID, config.Name, spec)
	if err != nil {
		return JobResult{}, fmt.Errorf("inspect created job service: %w", err)
	}
	version := service.Version.Index
	taskIDs := []string(nil)
	expectedTask := config.TaskName
	if expectedTask == "" {
		expectedTask = config.Args[0]
	}
	result, runErr := r.monitor(ctx, created.ID, config.Name, expectedTask, version, spec, &taskIDs)
	cleanupErr := r.cleanupOwned(created.ID, config.Name, version, spec, taskIDs)
	return result, errors.Join(runErr, cleanupErr)
}

func (r *Runner) monitor(
	parent context.Context,
	serviceID, serviceName, expectedTask string,
	expectedVersion uint64,
	expectedSpec swarm.ServiceSpec,
	observedTaskIDs *[]string,
) (JobResult, error) {
	ctx, cancel, err := resilience.WithTimeout(parent, r.JobTimeout)
	if err != nil {
		return JobResult{}, err
	}
	defer cancel()
	ticker := time.NewTicker(r.PollInterval)
	defer ticker.Stop()
	var follower *taskLogFollower
	defer func() {
		if follower != nil {
			follower.cancel()
			select {
			case <-follower.done:
			case <-ctx.Done():
			}
		}
	}()
	for {
		if err := ctx.Err(); err != nil {
			return JobResult{}, fmt.Errorf("wait for Swarm job: %w", err)
		}
		service, err := r.inspectOwned(ctx, serviceID, serviceName, expectedSpec)
		if err != nil {
			return JobResult{}, fmt.Errorf("verify job service while waiting: %w", err)
		}
		if service.Version.Index != expectedVersion {
			return JobResult{}, errors.New("job service specification changed while running")
		}
		tasks, err := r.listTasks(ctx, serviceID)
		if err != nil {
			return JobResult{}, fmt.Errorf("list job tasks: %w", err)
		}
		*observedTaskIDs = taskIDs(tasks)
		if len(tasks) > 1 {
			if follower != nil {
				follower.cancel()
			}
			return JobResult{}, fmt.Errorf("job service has %d tasks; expected at most one", len(tasks))
		}
		if len(tasks) == 1 && tasks[0].Status.ContainerStatus != nil &&
			tasks[0].Status.ContainerStatus.ContainerID != "" {
			containerID := tasks[0].Status.ContainerStatus.ContainerID
			if follower == nil {
				follower = r.followTaskLogs(ctx, tasks[0].ID, containerID)
			} else if follower.taskID != tasks[0].ID || follower.containerID != containerID {
				follower.cancel()
				return JobResult{}, errors.New("job task container identity changed while running")
			}
		}
		if len(tasks) == 1 && terminalTaskState(tasks[0].Status.State) {
			if follower != nil {
				follower.cancel()
				select {
				case <-follower.done:
					follower = nil
				case <-ctx.Done():
					return JobResult{}, fmt.Errorf("stop following job task logs: %w", ctx.Err())
				}
			}
			result, err := r.readTaskResult(ctx, tasks[0], expectedTask)
			if err != nil {
				return JobResult{}, err
			}
			exitCode := tasks[0].Status.ContainerStatus.ExitCode
			if result.ExitCode != exitCode {
				return result, fmt.Errorf("job result exit code %d does not match container exit code %d",
					result.ExitCode, exitCode)
			}
			if tasks[0].Status.State != swarm.TaskStateComplete && result.ExitCode == 0 {
				return result, fmt.Errorf("job task ended in state %q with a successful result",
					tasks[0].Status.State)
			}
			if result.ExitCode != 0 {
				return result, &ExitError{Task: result.Task, ExitCode: result.ExitCode, Message: result.Error}
			}
			if tasks[0].Status.State != swarm.TaskStateComplete {
				return result, fmt.Errorf("job task ended in state %q", tasks[0].Status.State)
			}
			return result, nil
		}
		select {
		case <-ctx.Done():
			return JobResult{}, fmt.Errorf("wait for Swarm job: %w", ctx.Err())
		case <-ticker.C:
		}
	}
}

type taskLogResult struct {
	stdout []byte
	err    error
}

type taskLogFollower struct {
	taskID      string
	containerID string
	cancel      context.CancelFunc
	done        chan taskLogResult
}

func (r *Runner) followTaskLogs(parent context.Context, taskID, containerID string) *taskLogFollower {
	ctx, cancel := context.WithCancel(parent)
	follower := &taskLogFollower{
		taskID:      taskID,
		containerID: containerID,
		cancel:      cancel,
		done:        make(chan taskLogResult, 1),
	}
	go func() {
		follower.done <- r.readTaskLogs(ctx, taskID)
	}()
	return follower
}

func (r *Runner) readTaskLogs(ctx context.Context, taskID string) taskLogResult {
	stream, err := r.Client.TaskLogs(ctx, taskID,
		container.LogsOptions{ShowStdout: true, ShowStderr: true, Follow: true})
	if err != nil {
		return taskLogResult{err: fmt.Errorf("follow job task logs: %w", err)}
	}
	stdout := &protocolCapture{output: r.LogOutput}
	_, copyErr := stdcopy.StdCopy(stdout, io.Discard, stream)
	closeErr := stream.Close()
	if copyErr != nil {
		return taskLogResult{err: errors.Join(fmt.Errorf("follow Docker job logs: %w", copyErr), closeErr)}
	}
	if closeErr != nil {
		return taskLogResult{err: fmt.Errorf("close followed job task logs: %w", closeErr)}
	}
	return taskLogResult{stdout: stdout.bytes()}
}

func (r *Runner) readTaskResult(ctx context.Context, task swarm.Task, expectedTask string) (JobResult, error) {
	if task.Status.ContainerStatus == nil || task.Status.ContainerStatus.ContainerID == "" {
		return JobResult{}, fmt.Errorf("terminal task %s has no container ID", task.ID)
	}
	callCtx, cancel, err := resilience.WithTimeout(ctx, r.APITimeout)
	if err != nil {
		return JobResult{}, err
	}
	defer cancel()
	stream, err := r.Client.TaskLogs(callCtx, task.ID,
		container.LogsOptions{ShowStdout: true, ShowStderr: true})
	if err != nil {
		return JobResult{}, fmt.Errorf("read job task logs: %w", err)
	}
	raw, readErr := io.ReadAll(io.LimitReader(stream, maxJobLogBytes+1))
	closeErr := stream.Close()
	if readErr != nil {
		return JobResult{}, errors.Join(fmt.Errorf("read job task logs: %w", readErr), closeErr)
	}
	if closeErr != nil {
		return JobResult{}, fmt.Errorf("close job task logs: %w", closeErr)
	}
	if len(raw) > maxJobLogBytes {
		return JobResult{}, fmt.Errorf("job task logs exceed %d bytes", maxJobLogBytes)
	}
	var stdout, stderr bytes.Buffer
	if _, err := stdcopy.StdCopy(&stdout, &stderr, bytes.NewReader(raw)); err != nil {
		return JobResult{}, fmt.Errorf("decode Docker job logs: %w", err)
	}
	result, err := ParseResult(&stdout, expectedTask)
	if err != nil {
		return JobResult{}, fmt.Errorf("parse job task result: %w", err)
	}
	return result, nil
}

func (r *Runner) inspectOwned(ctx context.Context, id, name string, expected swarm.ServiceSpec) (swarm.Service, error) {
	callCtx, cancel, err := resilience.WithTimeout(ctx, r.APITimeout)
	if err != nil {
		return swarm.Service{}, err
	}
	defer cancel()
	service, _, err := r.Client.ServiceInspectWithRaw(callCtx, id, swarm.ServiceInspectOptions{})
	if err != nil {
		return swarm.Service{}, err
	}
	if service.ID != id || !matchesJobSpec(service, name, expected) {
		return swarm.Service{}, errors.New("job service ID, name, ownership labels, or restricted spec do not match")
	}
	return service, nil
}

func (r *Runner) listTasks(ctx context.Context, serviceID string) ([]swarm.Task, error) {
	callCtx, cancel, err := resilience.WithTimeout(ctx, r.APITimeout)
	if err != nil {
		return nil, err
	}
	defer cancel()
	query := filters.NewArgs()
	query.Add("service", serviceID)
	return r.Client.TaskList(callCtx, swarm.TaskListOptions{Filters: query})
}

func (r *Runner) cleanupOwned(
	serviceID, serviceName string,
	version uint64,
	expectedSpec swarm.ServiceSpec,
	expectedTaskIDs []string,
) error {
	ctx, cancel := context.WithTimeout(context.Background(), r.CleanupTimeout)
	defer cancel()
	service, err := r.inspectOwned(ctx, serviceID, serviceName, expectedSpec)
	if err != nil {
		return fmt.Errorf("verify job before cleanup: %w", err)
	}
	if service.Version.Index != version {
		return errors.New("job service changed before cleanup; refusing to remove it")
	}
	tasks, err := r.listTasks(ctx, serviceID)
	if err != nil {
		return fmt.Errorf("verify job tasks before cleanup: %w", err)
	}
	if !sameStrings(taskIDs(tasks), expectedTaskIDs) {
		return errors.New("job task identity changed before cleanup; refusing to remove it")
	}
	callCtx, callCancel, err := resilience.WithTimeout(ctx, r.APITimeout)
	if err != nil {
		return err
	}
	defer callCancel()
	if err := r.Client.ServiceRemove(callCtx, serviceID); err != nil {
		return fmt.Errorf("remove job service: %w", err)
	}
	return nil
}

func (r *Runner) resolveCreateFailure(name string, expected swarm.ServiceSpec) error {
	ctx, cancel := context.WithTimeout(context.Background(), r.CleanupTimeout)
	defer cancel()
	callCtx, callCancel, err := resilience.WithTimeout(ctx, r.APITimeout)
	if err != nil {
		return err
	}
	query := filters.NewArgs()
	query.Add("name", name)
	services, listErr := r.Client.ServiceList(callCtx, swarm.ServiceListOptions{Filters: query})
	callCancel()
	if listErr != nil {
		return fmt.Errorf("resolve job service after ambiguous create: %w", listErr)
	}
	var matches []swarm.Service
	for _, service := range services {
		if service.Spec.Name == name && matchesJobSpec(service, name, expected) {
			matches = append(matches, service)
		}
	}
	if len(matches) == 0 {
		return nil
	}
	if len(matches) != 1 || matches[0].ID == "" {
		return errors.New("ambiguous job service ownership after create failure; refusing cleanup")
	}
	tasks, err := r.listTasks(ctx, matches[0].ID)
	if err != nil {
		return fmt.Errorf("read tasks before ambiguous-create cleanup: %w", err)
	}
	ids := taskIDs(tasks)
	return r.cleanupOwned(matches[0].ID, name, matches[0].Version.Index, expected, ids)
}

func matchesJobSpec(service swarm.Service, name string, expected swarm.ServiceSpec) bool {
	actualContainer := service.Spec.TaskTemplate.ContainerSpec
	expectedContainer := expected.TaskTemplate.ContainerSpec
	actualPlacement := service.Spec.TaskTemplate.Placement
	expectedPlacement := expected.TaskTemplate.Placement
	if service.Spec.Name != name ||
		!jobLabelsMatch(service.Spec.Labels, name) ||
		actualContainer == nil || expectedContainer == nil ||
		actualPlacement == nil || expectedPlacement == nil ||
		service.Spec.EndpointSpec == nil || expected.EndpointSpec == nil ||
		service.Spec.EndpointSpec.Mode != expected.EndpointSpec.Mode ||
		len(service.Spec.EndpointSpec.Ports) != 0 ||
		service.Spec.Mode.Replicated == nil || service.Spec.Mode.Replicated.Replicas == nil ||
		expected.Mode.Replicated == nil || expected.Mode.Replicated.Replicas == nil ||
		*service.Spec.Mode.Replicated.Replicas != 1 ||
		*service.Spec.Mode.Replicated.Replicas != *expected.Mode.Replicated.Replicas ||
		service.Spec.TaskTemplate.RestartPolicy == nil ||
		service.Spec.TaskTemplate.RestartPolicy.Condition != swarm.RestartPolicyConditionNone ||
		expected.TaskTemplate.RestartPolicy == nil ||
		actualContainer.Image != expectedContainer.Image ||
		!sameStrings(actualContainer.Command, expectedContainer.Command) ||
		!sameStrings(actualContainer.Args, expectedContainer.Args) ||
		!sameStrings(actualContainer.Env, expectedContainer.Env) ||
		!actualContainer.ReadOnly ||
		!sameStrings(actualContainer.CapabilityDrop, []string{"ALL"}) ||
		!sameStrings(actualContainer.CapabilityAdd, expectedContainer.CapabilityAdd) ||
		!sameNetworks(service.Spec.TaskTemplate.Networks, expected.TaskTemplate.Networks) ||
		!sameStrings(actualPlacement.Constraints, expectedPlacement.Constraints) ||
		!sameSecrets(actualContainer.Secrets, expectedContainer.Secrets) ||
		!sameMounts(actualContainer.Mounts, expectedContainer.Mounts) {
		return false
	}
	labels := actualContainer.Labels
	return jobLabelsMatch(labels, name)
}

func jobLabelsMatch(labels map[string]string, name string) bool {
	return labels[ComponentLabel] == jobComponent && labels[JobLabel] == name
}

func sameNetworks(left, right []swarm.NetworkAttachmentConfig) bool {
	if len(left) != len(right) {
		return false
	}
	for i := range left {
		if left[i].Target != right[i].Target {
			return false
		}
	}
	return true
}

func sameSecrets(left, right []*swarm.SecretReference) bool {
	if len(left) != len(right) {
		return false
	}
	for i := range left {
		if left[i] == nil || right[i] == nil || left[i].SecretID != right[i].SecretID ||
			left[i].SecretName != right[i].SecretName || left[i].File == nil || right[i].File == nil ||
			left[i].File.Name != right[i].File.Name || left[i].File.UID != right[i].File.UID ||
			left[i].File.GID != right[i].File.GID || left[i].File.Mode != right[i].File.Mode {
			return false
		}
	}
	return true
}

func sameMounts(left, right []mount.Mount) bool {
	return reflect.DeepEqual(left, right)
}

func terminalTaskState(state swarm.TaskState) bool {
	switch state {
	case swarm.TaskStateComplete, swarm.TaskStateFailed, swarm.TaskStateRejected,
		swarm.TaskStateShutdown, swarm.TaskStateOrphaned, swarm.TaskStateRemove:
		return true
	default:
		return false
	}
}

func taskIDs(tasks []swarm.Task) []string {
	ids := make([]string, 0, len(tasks))
	for _, task := range tasks {
		ids = append(ids, task.ID)
	}
	sort.Strings(ids)
	return ids
}

func sameStrings(left, right []string) bool {
	if len(left) != len(right) {
		return false
	}
	for i := range left {
		if left[i] != right[i] {
			return false
		}
	}
	return true
}
