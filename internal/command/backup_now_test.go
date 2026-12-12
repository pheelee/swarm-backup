package command

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"github.com/docker/docker/api/types/swarm"
	"github.com/pheelee/swarm-backup/internal/config"
	"github.com/pheelee/swarm-backup/internal/jobs"
)

func TestParseBackupNowArgs(t *testing.T) {
	tests := []struct {
		name    string
		args    []string
		wantErr bool
	}{
		{name: "all nodes", args: []string{"backup", "now"}},
		{name: "selected nodes and targets", args: []string{"backup", "now", "--node", "worker-a", "--target", "volume:db"}},
		{name: "inactive target", args: []string{"backup", "now", "--node", "worker-a", "--target", "volume:db", "--include-inactive"}},
		{name: "missing node value", args: []string{"backup", "now", "--node"}, wantErr: true},
		{name: "duplicate target", args: []string{"backup", "now", "--target", "volume:db", "--target", "volume:db"}, wantErr: true},
		{name: "unknown option", args: []string{"backup", "now", "--force"}, wantErr: true},
		{name: "inactive without explicit node", args: []string{"backup", "now", "--target", "volume:db", "--include-inactive"}, wantErr: true},
		{name: "inactive without target", args: []string{"backup", "now", "--node", "worker-a", "--include-inactive"}, wantErr: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, err := parseBackupNowArgs(test.args)
			if (err != nil) != test.wantErr {
				t.Fatalf("parseBackupNowArgs(%v) error = %v, wantErr %t", test.args, err, test.wantErr)
			}
		})
	}
}

func TestSelectActiveNodesDefaultsToSortedReadyNodes(t *testing.T) {
	nodes := []swarm.Node{
		{Description: swarm.NodeDescription{Hostname: "worker-b"}, Status: swarm.NodeStatus{State: swarm.NodeStateReady}},
		{Description: swarm.NodeDescription{Hostname: "worker-down"}, Status: swarm.NodeStatus{State: swarm.NodeStateDown}},
		{Description: swarm.NodeDescription{Hostname: "worker-a"}, Status: swarm.NodeStatus{State: swarm.NodeStateReady}},
	}
	got, err := selectActiveNodes(nodes, nil)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(got, "|") != "worker-a|worker-b" {
		t.Fatalf("selected nodes = %v", got)
	}
	if _, err := selectActiveNodes(nodes, []string{"missing"}); err == nil {
		t.Fatal("selected a nonexistent node")
	}
}

func TestExecuteBackupJobsPinsNodeAndMountsSourceReadOnly(t *testing.T) {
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
			"{\"type\":\"result\",\"task\":\"backup\",\"exit_code\":0,\"data\":{\"node\":\"worker-a\",\"processed\":1,\"succeeded\":1,\"failed\":0,\"skipped_stop\":0,\"inactive\":2,\"succeeded_targets\":[\"volume:db\"]}}\n",
		)),
	}
	runner, err := jobs.NewRunner(api)
	if err != nil {
		t.Fatal(err)
	}
	var output bytes.Buffer
	err = executeBackupJobs(
		context.Background(),
		backupNowOptions{Targets: []string{"volume:db"}},
		[]string{"worker-a"},
		config.Config{
			Repository: "s3:https://s3.example/repo",
			VolumeRoot: "/var/lib/docker/volumes",
			LockWait:   30 * time.Minute,
		},
		"ghcr.io/example/swarm-backup:v1.2.3",
		[]jobs.Secret{
			{ID: "repo", Name: "sb_repo_password"},
			{ID: "access", Name: "sb_s3_access_key"},
			{ID: "secret", Name: "sb_s3_secret_key"},
			{ID: "alert", Name: "sb_shoutrrr_url"},
		},
		[]string{"control-id"},
		runner,
		&output,
	)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(output.String(), "node=worker-a processed=1 succeeded=1") {
		t.Fatalf("unexpected backup summary: %q", output.String())
	}
	spec := api.createdSpec
	if strings.Join(spec.TaskTemplate.Placement.Constraints, "|") != "node.hostname==worker-a" {
		t.Fatalf("job was not pinned to requested node: %+v", spec.TaskTemplate.Placement)
	}
	mounts := spec.TaskTemplate.ContainerSpec.Mounts
	if len(mounts) != 5 || mounts[2].Source != "/var/run/docker.sock" ||
		mounts[3].Source != "/var/lib/docker/volumes" ||
		mounts[3].Target != "/source/volumes" || !mounts[3].ReadOnly {
		t.Fatalf("backup job mounts are unsafe: %+v", mounts)
	}
}

func TestExecuteBackupJobsRejectsUnknownTargetAcrossSelectedNodes(t *testing.T) {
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
			"{\"type\":\"result\",\"task\":\"backup\",\"exit_code\":0,\"data\":{\"node\":\"worker-a\",\"processed\":0,\"succeeded\":0,\"failed\":0,\"skipped_stop\":0,\"inactive\":0,\"missing_targets\":[\"volume:missing\"]}}\n",
		)),
	}
	runner, err := jobs.NewRunner(api)
	if err != nil {
		t.Fatal(err)
	}
	var output bytes.Buffer
	err = executeBackupJobs(
		context.Background(),
		backupNowOptions{Targets: []string{"volume:missing"}},
		[]string{"worker-a"},
		config.Config{
			Repository: "s3:https://s3.example/repo",
			VolumeRoot: "/var/lib/docker/volumes",
			LockWait:   30 * time.Minute,
		},
		"ghcr.io/example/swarm-backup:v1.2.3",
		[]jobs.Secret{
			{ID: "repo", Name: "sb_repo_password"},
			{ID: "access", Name: "sb_s3_access_key"},
			{ID: "secret", Name: "sb_s3_secret_key"},
			{ID: "alert", Name: "sb_shoutrrr_url"},
		},
		[]string{"control-id"},
		runner,
		&output,
	)
	if err == nil || !strings.Contains(err.Error(), "not found on any selected ready node") {
		t.Fatalf("unknown target error = %v", err)
	}
	if !strings.Contains(output.String(), "missing target=volume:missing") {
		t.Fatalf("missing-target detail omitted: %q", output.String())
	}
}

func TestWriteBackupJobResultValidatesSummary(t *testing.T) {
	var output bytes.Buffer
	if err := writeBackupJobResult(&output, []byte(
		`{"node":"worker-a","processed":1,"succeeded":0,"failed":1,"skipped_stop":0,"inactive":0,"failures":[{"target":"volume:db","error":"failed"}]}`,
	)); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(output.String(), "failed target=volume:db error=failed") {
		t.Fatalf("failure details omitted: %q", output.String())
	}
	if err := writeBackupJobResult(&output, []byte(`null`)); err == nil {
		t.Fatal("accepted null backup summary")
	}
	if err := writeBackupJobResult(&output, []byte(`{"node":"worker-a","processed":-1}`)); err == nil {
		t.Fatal("accepted negative backup counters")
	}
}
