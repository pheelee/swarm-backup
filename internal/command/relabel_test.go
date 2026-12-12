package command

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/swarm"
	dockerclient "github.com/docker/docker/client"
	"github.com/pheelee/swarm-backup/internal/config"
	"github.com/pheelee/swarm-backup/internal/jobs"
	"github.com/pheelee/swarm-backup/internal/repository"
)

func TestParseRelabelArgs(t *testing.T) {
	tests := []struct {
		name    string
		args    []string
		wantErr bool
	}{
		{
			name: "set and unset with quiesce",
			args: []string{
				"relabel", "db", "--node", "worker-a", "--set", "backup.enable=true",
				"--unset", "backup.exclude", "--quiesce",
			},
		},
		{name: "force", args: []string{"relabel", "db", "--node", "worker-a", "--set", "backup.retention=7/4", "--force"}},
		{name: "missing node", args: []string{"relabel", "db", "--set", "backup.enable=true"}, wantErr: true},
		{name: "no changes", args: []string{"relabel", "db", "--node", "worker-a"}, wantErr: true},
		{name: "non-backup label", args: []string{"relabel", "db", "--node", "worker-a", "--set", "app.owner=x"}, wantErr: true},
		{name: "duplicate label", args: []string{"relabel", "db", "--node", "worker-a", "--set", "backup.enable=true", "--unset", "backup.enable"}, wantErr: true},
		{name: "invalid unset", args: []string{"relabel", "db", "--node", "worker-a", "--unset", "backup.enable=true"}, wantErr: true},
		{name: "invalid volume", args: []string{"relabel", "../db", "--node", "worker-a", "--set", "backup.enable=true"}, wantErr: true},
		{name: "duplicate force", args: []string{"relabel", "db", "--node", "worker-a", "--set", "backup.enable=true", "--force", "--force"}, wantErr: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, err := parseRelabelArgs(test.args)
			if (err != nil) != test.wantErr {
				t.Fatalf("parseRelabelArgs(%v) error = %v, wantErr %t", test.args, err, test.wantErr)
			}
			if err != nil && !errors.Is(err, repository.ErrUsage) {
				t.Fatalf("parseRelabelArgs() error %v is not a usage error", err)
			}
		})
	}
}

func TestRelabelRecoveryHintOnlyUsesRequestedQuiesce(t *testing.T) {
	for _, quiesce := range []bool{false, true} {
		var output bytes.Buffer
		err := writeRelabelRecoveryHint(&output, relabelOptions{
			Volume: "db", Node: "worker-a", Quiesce: quiesce,
		}, "0123456789abcdef")
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(output.String(), "--quiesce") != quiesce {
			t.Fatalf("quiesce=%t: recovery hint = %q", quiesce, output.String())
		}
	}
}

func TestWriteRelabelRecoveryHintIncludesSnapshotRestoreCommand(t *testing.T) {
	var output bytes.Buffer
	options := relabelOptions{Volume: "db", Node: "worker-a", Quiesce: true}
	if err := writeRelabelRecoveryHint(&output, options, "0123456789abcdef"); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"snapshot=0123456789abcdef",
		"sb restore volume:db --node worker-a --snapshot 0123456789abcdef",
		"--overwrite --safety-copy",
		"--quiesce",
	} {
		if !strings.Contains(output.String(), want) {
			t.Fatalf("recovery hint %q does not contain %q", output.String(), want)
		}
	}
}

type relabelCommandDocker struct {
	dockerclient.APIClient
	*repositoryJobDocker
	nodes   []swarm.Node
	secrets []swarm.Secret
}

func (d *relabelCommandDocker) NodeList(context.Context, swarm.NodeListOptions) ([]swarm.Node, error) {
	return d.nodes, nil
}

func (d *relabelCommandDocker) SecretList(context.Context, swarm.SecretListOptions) ([]swarm.Secret, error) {
	return d.secrets, nil
}

func (d *relabelCommandDocker) ServiceCreate(
	ctx context.Context,
	spec swarm.ServiceSpec,
	options swarm.ServiceCreateOptions,
) (swarm.ServiceCreateResponse, error) {
	return d.repositoryJobDocker.ServiceCreate(ctx, spec, options)
}

func (d *relabelCommandDocker) ServiceInspectWithRaw(
	ctx context.Context,
	id string,
	options swarm.ServiceInspectOptions,
) (swarm.Service, []byte, error) {
	return d.repositoryJobDocker.ServiceInspectWithRaw(ctx, id, options)
}

func (d *relabelCommandDocker) ServiceList(
	ctx context.Context,
	options swarm.ServiceListOptions,
) ([]swarm.Service, error) {
	return d.repositoryJobDocker.ServiceList(ctx, options)
}

func (d *relabelCommandDocker) ServiceRemove(ctx context.Context, id string) error {
	return d.repositoryJobDocker.ServiceRemove(ctx, id)
}

func (d *relabelCommandDocker) TaskList(
	ctx context.Context,
	options swarm.TaskListOptions,
) ([]swarm.Task, error) {
	return d.repositoryJobDocker.TaskList(ctx, options)
}

func (d *relabelCommandDocker) TaskLogs(
	ctx context.Context,
	id string,
	options container.LogsOptions,
) (io.ReadCloser, error) {
	return d.repositoryJobDocker.TaskLogs(ctx, id, options)
}

func TestExecuteRelabelCommandBuildsPinnedWritableJobAndRecoveryHint(t *testing.T) {
	for _, test := range []struct {
		name         string
		exitCode     int
		removed      bool
		wantRecovery bool
	}{
		{name: "verified", exitCode: 0},
		{name: "failure after removal", exitCode: 1, removed: true, wantRecovery: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			removed := "false"
			exitCode := "0"
			message := ""
			if test.removed {
				removed = "true"
			}
			if test.exitCode != 0 {
				exitCode = "1"
				message = `,"error":"simulated failure"`
			}
			data := `{"volume":"db","snapshot_id":"0123456789abcdef","volume_removed":` +
				removed + `,"content_verified":true,"metadata_verified":true}`
			api := &relabelCommandDocker{
				repositoryJobDocker: &repositoryJobDocker{
					task: swarm.Task{
						ID: "task-1",
						Status: swarm.TaskStatus{
							State: swarm.TaskStateComplete,
							ContainerStatus: &swarm.ContainerStatus{
								ContainerID: "container-1", ExitCode: test.exitCode,
							},
						},
					},
					responses: [][]byte{protocolLogFrame([]byte(
						`{"type":"result","task":"relabel","exit_code":` +
							exitCode + `,"data":` + data + message + `}`,
					))},
				},
				nodes: []swarm.Node{{
					Status:      swarm.NodeStatus{State: swarm.NodeStateReady},
					Description: swarm.NodeDescription{Hostname: "worker-a"},
				}},
				secrets: []swarm.Secret{{
					ID: "token-id", Spec: swarm.SecretSpec{
						Annotations: swarm.Annotations{Name: "sb_manager_token"},
					},
				}},
			}
			runner, err := jobs.NewRunner(api)
			if err != nil {
				t.Fatal(err)
			}
			runner.PollInterval = time.Millisecond
			runtime := swarmJobRuntime{
				config: config.Config{
					Repository: "s3:https://s3.example/repo",
					VolumeRoot: "/var/lib/docker/volumes",
					ManagerURL: "http://sb-manager:8080",
					LockWait:   30 * time.Minute,
				},
				image:    "ghcr.io/example/swarm-backup:v1.2.3",
				docker:   api,
				secrets:  []jobs.Secret{{ID: "repo-id", Name: "sb_repo_password"}},
				networks: []string{"control-id"},
				runner:   runner,
			}
			var output bytes.Buffer
			err = executeRelabelCommand(context.Background(), relabelOptions{
				Volume: "db", Node: "worker-a",
				Set: map[string]string{"backup.enable": "true"},
			}, runtime, &output)
			if test.exitCode == 0 && err != nil {
				t.Fatal(err)
			}
			if test.exitCode != 0 && err == nil {
				t.Fatal("relabel failure was not returned")
			}
			if strings.Contains(output.String(), "recovery required") != test.wantRecovery {
				t.Fatalf("recovery hint state mismatch: %q", output.String())
			}
			spec := api.createdSpec
			containerSpec := spec.TaskTemplate.ContainerSpec
			if strings.Join(containerSpec.Args[:3], "|") != "_job|relabel|db" ||
				spec.TaskTemplate.Placement.Constraints[0] != "node.hostname==worker-a" ||
				len(containerSpec.Mounts) != 5 || containerSpec.Mounts[3].ReadOnly {
				t.Fatalf("relabel job was not pinned or writable-root constrained: %+v", spec)
			}
		})
	}
}
