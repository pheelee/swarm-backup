package command

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/swarm"
	"github.com/pheelee/swarm-backup/internal/config"
	"github.com/pheelee/swarm-backup/internal/jobs"
	"github.com/pheelee/swarm-backup/internal/repository"
)

func TestValidateRepositoryCommand(t *testing.T) {
	for _, args := range [][]string{
		{"init"}, {"ls"}, {"status"}, {"snapshots", "volume:db"},
		{"forget-target", "volume:db", "--yes"},
	} {
		if err := validateRepositoryCommand(args); err != nil {
			t.Errorf("validateRepositoryCommand(%v) = %v", args, err)
		}
	}
	for _, args := range [][]string{
		nil, {"init", "extra"}, {"snapshots"}, {"snapshots", " "}, {"restore"},
		{"forget-target", "volume:db"}, {"forget-target", "volume:db", "--no"},
	} {
		if err := validateRepositoryCommand(args); !errors.Is(err, repository.ErrUsage) {
			t.Errorf("validateRepositoryCommand(%v) = %v, want usage error", args, err)
		}
	}
}

func TestWriteRepositoryForgetResult(t *testing.T) {
	var output bytes.Buffer
	if err := writeRepositoryJobResult(&output, "forget-target", "volume:db",
		json.RawMessage(`{"forgotten":3}`)); err != nil {
		t.Fatal(err)
	}
	if output.String() != "Forgot 3 snapshots for volume:db.\n" {
		t.Fatalf("forget output = %q", output.String())
	}
}

func TestResolveSecretRequiresExactlyOneMatchingSecret(t *testing.T) {
	tests := []struct {
		name    string
		secrets []swarm.Secret
		wantErr bool
		wantID  string
	}{
		{
			name: "manager token",
			secrets: []swarm.Secret{{
				ID:   "manager-token-id",
				Spec: swarm.SecretSpec{Annotations: swarm.Annotations{Name: "sb_manager_token"}},
			}},
			wantID: "manager-token-id",
		},
		{name: "missing", wantErr: true},
		{
			name: "duplicate",
			secrets: []swarm.Secret{
				{ID: "one", Spec: swarm.SecretSpec{Annotations: swarm.Annotations{Name: "sb_manager_token"}}},
				{ID: "two", Spec: swarm.SecretSpec{Annotations: swarm.Annotations{Name: "sb_manager_token"}}},
			},
			wantErr: true,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			secret, err := resolveSecret(context.Background(), fakeSecretLister{secrets: test.secrets}, "sb_manager_token")
			if (err != nil) != test.wantErr {
				t.Fatalf("resolveSecret() error = %v, wantErr %v", err, test.wantErr)
			}
			if err == nil && secret.ID != test.wantID {
				t.Fatalf("resolved secret ID = %q, want %q", secret.ID, test.wantID)
			}
		})
	}
}

type fakeSecretLister struct {
	secrets []swarm.Secret
}

func (l fakeSecretLister) SecretList(
	_ context.Context,
	options swarm.SecretListOptions,
) ([]swarm.Secret, error) {
	names := options.Filters.Get("name")
	if len(names) != 1 {
		return nil, errors.New("expected exact secret name filter")
	}
	var result []swarm.Secret
	for _, secret := range l.secrets {
		if secret.Spec.Name == names[0] {
			result = append(result, secret)
		}
	}
	return result, nil
}

func TestExecuteRepositoryJobBuildsAndDisplaysSnapshotsResult(t *testing.T) {
	api := &repositoryJobDocker{
		task: swarm.Task{
			ID: "task-1",
			Status: swarm.TaskStatus{
				State: swarm.TaskStateComplete,
				ContainerStatus: &swarm.ContainerStatus{
					ContainerID: "container-1",
					ExitCode:    0,
				},
			},
		},
		logs: protocolLogFrame([]byte(
			"{\"type\":\"result\",\"task\":\"snapshots\",\"exit_code\":0,\"data\":[]}\n",
		)),
	}
	runner, err := jobs.NewRunner(api)
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.Config{
		Repository:     "s3:https://s3.example/repo",
		LockWait:       30 * time.Minute,
		S3Region:       "us-east-1",
		S3BucketLookup: "path",
	}
	secretRefs := []jobs.Secret{
		{ID: "repo-secret-id", Name: "sb_repo_password"},
		{ID: "access-secret-id", Name: "sb_s3_access_key"},
		{ID: "secret-secret-id", Name: "sb_s3_secret_key"},
	}
	var output bytes.Buffer
	if err := executeRepositoryJob(
		context.Background(),
		[]string{"snapshots", "volume:db"},
		cfg,
		"ghcr.io/example/swarm-backup:v1.2.3",
		secretRefs,
		[]string{"control-id"},
		runner,
		&output,
	); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(output.String(), "ID") || !strings.Contains(output.String(), "TIME") {
		t.Fatalf("snapshot result was not rendered: %q", output.String())
	}
	if !api.removed {
		t.Fatal("repository command left its service behind")
	}
	spec := api.createdSpec
	if spec.Name == "" || spec.TaskTemplate.ContainerSpec.Image != "ghcr.io/example/swarm-backup:v1.2.3" ||
		strings.Join(spec.TaskTemplate.ContainerSpec.Args, "|") != "_job|snapshots|volume:db" ||
		spec.TaskTemplate.Networks[0].Target != "control-id" {
		t.Fatalf("unexpected repository job service spec: %+v", spec)
	}
}

func TestExecuteForgetTargetDoesNotForwardConfirmationToWorker(t *testing.T) {
	api := &repositoryJobDocker{
		task: swarm.Task{ID: "task-1", Status: swarm.TaskStatus{
			State: swarm.TaskStateComplete, ContainerStatus: &swarm.ContainerStatus{ContainerID: "container-1"},
		}},
		logs: protocolLogFrame([]byte(
			"{\"type\":\"result\",\"task\":\"forget-target\",\"exit_code\":0,\"data\":{\"forgotten\":1}}\n",
		)),
	}
	runner, err := jobs.NewRunner(api)
	if err != nil {
		t.Fatal(err)
	}
	var output bytes.Buffer
	if err := executeRepositoryJob(context.Background(), []string{"forget-target", "volume:db", "--yes"},
		config.Config{Repository: "s3:https://s3.example/repo", LockWait: time.Minute},
		"ghcr.io/example/swarm-backup:v1", []jobs.Secret{{ID: "secret-id", Name: "sb_repo_password"}},
		nil, runner, &output); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(api.createdSpec.TaskTemplate.ContainerSpec.Args, "|"); got != "_job|forget-target|volume:db" {
		t.Fatalf("unexpected worker arguments: %q", got)
	}
}

type repositoryJobDocker struct {
	service      swarm.Service
	createdSpec  swarm.ServiceSpec
	createdSpecs []swarm.ServiceSpec
	task         swarm.Task
	logs         []byte
	responses    [][]byte
	createCount  int
	removed      bool
}

func (d *repositoryJobDocker) ServiceCreate(
	_ context.Context,
	spec swarm.ServiceSpec,
	_ swarm.ServiceCreateOptions,
) (swarm.ServiceCreateResponse, error) {
	d.createdSpec = spec
	d.createdSpecs = append(d.createdSpecs, spec)
	if d.createCount < len(d.responses) {
		d.logs = d.responses[d.createCount]
	}
	d.createCount++
	d.service = swarm.Service{
		ID:   "service-id",
		Meta: swarm.Meta{Version: swarm.Version{Index: 1}},
		Spec: spec,
	}
	return swarm.ServiceCreateResponse{ID: d.service.ID}, nil
}

func (d *repositoryJobDocker) ServiceInspectWithRaw(
	_ context.Context,
	id string,
	_ swarm.ServiceInspectOptions,
) (swarm.Service, []byte, error) {
	if id != d.service.ID {
		return swarm.Service{}, nil, errors.New("unknown service")
	}
	return d.service, nil, nil
}

func (d *repositoryJobDocker) ServiceList(context.Context, swarm.ServiceListOptions) ([]swarm.Service, error) {
	return []swarm.Service{d.service}, nil
}

func (d *repositoryJobDocker) ServiceRemove(context.Context, string) error {
	d.removed = true
	return nil
}

func (d *repositoryJobDocker) TaskList(context.Context, swarm.TaskListOptions) ([]swarm.Task, error) {
	return []swarm.Task{d.task}, nil
}

func (d *repositoryJobDocker) TaskLogs(context.Context, string, container.LogsOptions) (io.ReadCloser, error) {
	return io.NopCloser(bytes.NewReader(d.logs)), nil
}

func protocolLogFrame(message []byte) []byte {
	frame := make([]byte, 8+len(message))
	frame[0] = 1
	binary.BigEndian.PutUint32(frame[4:8], uint32(len(message)))
	copy(frame[8:], message)
	return frame
}
