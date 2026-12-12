package command

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"github.com/docker/docker/api/types/mount"
	"github.com/docker/docker/api/types/swarm"
	dockerclient "github.com/docker/docker/client"
	"github.com/pheelee/swarm-backup/internal/config"
	"github.com/pheelee/swarm-backup/internal/jobs"
)

type restoreCommandDocker struct {
	dockerclient.APIClient
	nodes    []swarm.Node
	services []swarm.Service
}

func (d restoreCommandDocker) NodeList(context.Context, swarm.NodeListOptions) ([]swarm.Node, error) {
	return d.nodes, nil
}

func (d restoreCommandDocker) ServiceList(context.Context, swarm.ServiceListOptions) ([]swarm.Service, error) {
	return d.services, nil
}

func TestRestoreDryRunReportsPlanWithoutDestinationMount(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	api := &repositoryJobDocker{
		task: swarm.Task{
			ID: "task-1",
			Status: swarm.TaskStatus{
				State:           swarm.TaskStateComplete,
				ContainerStatus: &swarm.ContainerStatus{ContainerID: "container-1", ExitCode: 0},
			},
		},
		responses: [][]byte{protocolLogFrame([]byte(
			"{\"type\":\"result\",\"task\":\"snapshots\",\"exit_code\":0,\"data\":[" +
				"{\"id\":\"0123456789abcdef\",\"time\":\"" + now.Format(time.RFC3339) +
				"\",\"node\":\"worker-a\",\"kind\":\"backup\",\"size\":42," +
				"\"root\":{\"uid\":1000,\"gid\":1000,\"mode\":2147484141,\"mtime\":\"" +
				now.Format(time.RFC3339) + "\"}}]}\n",
		)), protocolLogFrame([]byte(
			"{\"type\":\"result\",\"task\":\"restore-preflight\",\"exit_code\":0," +
				"\"data\":{\"destination\":\"db\",\"volume_exists\":false," +
				"\"destination_empty\":true,\"source_verified\":false,\"local_consumers\":[]}}\n",
		))},
	}
	runner, err := jobs.NewRunner(api)
	if err != nil {
		t.Fatal(err)
	}
	runtime := swarmJobRuntime{
		config: config.Config{
			Repository: "s3:https://s3.example/repo",
			LockWait:   30 * time.Minute,
			StaleAfter: 24 * time.Hour,
			VolumeRoot: "/var/lib/docker/volumes",
		},
		image:   "ghcr.io/example/swarm-backup:v1.2.3",
		secrets: []jobs.Secret{{ID: "repo", Name: "sb_repo_password"}},
		runner:  runner,
		docker: restoreCommandDocker{nodes: []swarm.Node{{
			Description: swarm.NodeDescription{Hostname: "worker-a"},
			Status:      swarm.NodeStatus{State: swarm.NodeStateReady},
		}}},
	}
	var output bytes.Buffer
	if err := executeRestoreCommand(context.Background(), restoreOptions{
		Target: "volume:db", Node: "worker-a", DryRun: true,
	}, runtime, &output); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(output.String(), "snapshot=0123456789abcdef size=42 service_references=none") ||
		!strings.Contains(output.String(), "volume_exists=false volume_empty=true") ||
		!strings.Contains(output.String(), "preconditions=ready") {
		t.Fatalf("dry-run omitted plan details: %q", output.String())
	}
	if len(api.createdSpecs) != 2 {
		t.Fatalf("dry-run created %d jobs, want snapshot and preflight", len(api.createdSpecs))
	}
	if got := strings.Join(api.createdSpecs[0].TaskTemplate.ContainerSpec.Args, "|"); got != "_job|snapshots|volume:db" {
		t.Fatalf("dry-run snapshot query args = %s", got)
	}
	preflight := api.createdSpecs[1].TaskTemplate.ContainerSpec
	if got := strings.Join(preflight.Args, "|"); got != "_job|restore-preflight|db" {
		t.Fatalf("dry-run preflight args = %s", got)
	}
	if len(preflight.Secrets) != 0 || len(preflight.Mounts) != 5 ||
		preflight.Mounts[3].Target != "/source/volumes" || !preflight.Mounts[3].ReadOnly {
		t.Fatalf("dry-run preflight was not secretless and read-only: %+v", preflight)
	}
	if !api.removed {
		t.Fatal("snapshot query job was not cleaned up")
	}
}

func TestRestoreDryRunRefusesActiveServiceReference(t *testing.T) {
	replicas := uint64(1)
	err := checkRestoreServiceReferences("db", []swarm.Service{{
		Spec: swarm.ServiceSpec{
			Annotations: swarm.Annotations{Name: "app"},
			Mode:        swarm.ServiceMode{Replicated: &swarm.ReplicatedService{Replicas: &replicas}},
			TaskTemplate: swarm.TaskSpec{ContainerSpec: &swarm.ContainerSpec{
				Mounts: []mount.Mount{{Type: mount.TypeVolume, Source: "db"}},
			}},
		},
	}}, false, false)
	if err == nil {
		t.Fatal("dry-run preflight accepted an active service reference")
	}
}

func TestExecuteRestoreCommandBuildsPinnedRestrictedRestoreJob(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	api := &repositoryJobDocker{
		task: swarm.Task{
			ID: "task-1",
			Status: swarm.TaskStatus{
				State:           swarm.TaskStateComplete,
				ContainerStatus: &swarm.ContainerStatus{ContainerID: "container-1", ExitCode: 0},
			},
		},
		responses: [][]byte{
			protocolLogFrame([]byte(
				"{\"type\":\"result\",\"task\":\"snapshots\",\"exit_code\":0,\"data\":[" +
					"{\"id\":\"0123456789abcdef\",\"time\":\"" + now.Format(time.RFC3339) +
					"\",\"node\":\"source-node\",\"kind\":\"backup\",\"size\":42," +
					"\"labels\":{\"backup.enable\":\"true\"}," +
					"\"root\":{\"uid\":1000,\"gid\":1000,\"mode\":2147484141,\"mtime\":\"" +
					now.Format(time.RFC3339) + "\"}}]}\n",
			)),
			protocolLogFrame([]byte(
				"{\"type\":\"result\",\"task\":\"restore\",\"exit_code\":0,\"data\":" +
					"{\"target\":\"volume:db\",\"destination\":\"db\",\"snapshot_id\":\"0123456789abcdef\"," +
					"\"content_verified\":true,\"metadata_verified\":true}}\n",
			)),
		},
	}
	runner, err := jobs.NewRunner(api)
	if err != nil {
		t.Fatal(err)
	}
	runtime := swarmJobRuntime{
		config: config.Config{
			Repository: "s3:https://s3.example/repo",
			LockWait:   30 * time.Minute,
			StaleAfter: 24 * time.Hour,
		},
		image:   "ghcr.io/example/swarm-backup:v1.2.3",
		secrets: []jobs.Secret{{ID: "repo", Name: "sb_repo_password"}},
		runner:  runner,
		docker: restoreCommandDocker{nodes: []swarm.Node{{
			Description: swarm.NodeDescription{Hostname: "worker-a"},
			Status:      swarm.NodeStatus{State: swarm.NodeStateReady},
		}}},
	}
	options, err := parseRestoreArgs([]string{
		"restore", "volume:db", "--node", "worker-a", "--overwrite", "--safety-copy", "--force",
	})
	if err != nil {
		t.Fatal(err)
	}
	var output bytes.Buffer
	if err := executeRestoreCommand(context.Background(), options, runtime, &output); err != nil {
		t.Fatal(err)
	}
	if len(api.createdSpecs) != 2 {
		t.Fatalf("restore launched %d jobs, want query and restore", len(api.createdSpecs))
	}
	spec := api.createdSpecs[1]
	container := spec.TaskTemplate.ContainerSpec
	if strings.Join(spec.TaskTemplate.Placement.Constraints, "|") != "node.hostname==worker-a" ||
		strings.Join(container.Args, "|") !=
			"_job|restore|volume:db|0123456789abcdef|db|--overwrite|--safety-copy|--force" {
		t.Fatalf("restore job is not pinned or its arguments are wrong: %+v", spec)
	}
	var restoreMount bool
	for _, mounted := range container.Mounts {
		if mounted.Target == "/restore" && mounted.Source == "db" &&
			mounted.VolumeOptions != nil && mounted.VolumeOptions.Labels["backup.enable"] == "true" {
			restoreMount = true
		}
	}
	if !restoreMount || len(container.Secrets) != 1 {
		t.Fatalf("restore job mount or secret policy is wrong: %+v", container)
	}
	if !strings.Contains(output.String(), "content_verified=true metadata_verified=true") ||
		!strings.Contains(output.String(), "source-node") {
		t.Fatalf("restore result or move reminder missing: %q", output.String())
	}
}
