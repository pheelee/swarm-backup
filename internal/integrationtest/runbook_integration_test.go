//go:build integration

package integrationtest

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestRecoveryRunbooks(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
	defer cancel()
	h, err := NewHarness(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		cleanup, stop := context.WithTimeout(context.Background(), time.Minute)
		defer stop()
		if err := h.Close(cleanup); err != nil {
			t.Errorf("clean up runbook cluster: %v", err)
		}
	}()
	rustfsLocalImage := h.runID + "-rustfs:integration"
	if output, err := h.outer(ctx, "tag", rustfsImage, rustfsLocalImage); err != nil {
		t.Fatalf("tag pinned RustFS image for test nodes: %v: %s", err, output)
	}
	defer func() {
		cleanup, stop := context.WithTimeout(context.Background(), time.Minute)
		defer stop()
		if output, err := h.outer(cleanup, "image", "rm", rustfsLocalImage); err != nil {
			t.Errorf("remove temporary RustFS image tag: %v: %s", err, output)
		}
	}()
	if err := h.LoadImages(ctx, rustfsLocalImage); err != nil {
		t.Fatal(err)
	}
	manager := h.Manager()
	worker := h.Workers()[0]
	run := func(node string, args ...string) string {
		t.Helper()
		output, err := h.execNode(ctx, node, args...)
		if err != nil {
			t.Fatalf("%s %v: %v: %s", node, args, err, output)
		}
		return strings.TrimSpace(string(output))
	}
	managerName := run(manager, "docker", "info", "--format", "{{.Name}}")
	workerName := run(worker, "docker", "info", "--format", "{{.Name}}")
	managerIP, err := h.containerIP(ctx, manager)
	if err != nil {
		t.Fatal(err)
	}
	const (
		volume    = "runbook-data"
		s3volume  = "runbook-s3"
		s3service = "runbook-rustfs"
		workload  = "runbook-app"
	)
	endpoint := "http://" + managerIP + ":19000"
	repository := "s3:" + endpoint + "/runbook/repo"
	accessKey, secretKey := h.S3Credentials()
	startS3 := func() {
		t.Helper()
		run(manager, "docker", "service", "create", "--name", s3service, "--no-resolve-image",
			"--constraint", "node.hostname=="+managerName, "--publish", "19000:9000",
			"--mount", "type=volume,source="+s3volume+",target=/data",
			"--env", "RUSTFS_ACCESS_KEY="+accessKey, "--env", "RUSTFS_SECRET_KEY="+secretKey,
			rustfsLocalImage)
		output, err := h.outer(ctx, "run", "--rm", "--label", testLabel+"=true", "--label", runLabel+"="+h.runID,
			"--network", h.network, curlImage, "--fail", "--silent", "--show-error",
			"--retry", "60", "--retry-connrefused", "--retry-delay", "1", endpoint+"/health")
		if err != nil {
			t.Fatalf("runbook S3 did not become ready: %v: %s", err, output)
		}
	}
	startS3()
	if output, err := h.outer(ctx, "run", "--rm", "--label", testLabel+"=true", "--label", runLabel+"="+h.runID,
		"--network", h.network, curlImage, "--fail", "--silent", "--show-error",
		"--aws-sigv4", "aws:amz:us-east-1:s3", "--user", accessKey+":"+secretKey,
		"-X", "PUT", endpoint+"/runbook"); err != nil {
		t.Fatalf("create runbook repository bucket: %v: %s", err, output)
	}
	swarmEnv := map[string]string{
		"DOCKER_HOST": "unix:///var/run/docker.sock", "SB_REPOSITORY": repository,
		"SB_S3_BUCKET_LOOKUP": "path", "SB_JOB_IMAGE": testRuntimeImage,
	}
	deployBackup := func() {
		t.Helper()
		for _, command := range []string{
			"printf disposable-repository-password | docker secret create sb_repo_password -",
			"printf sb-integration-access-id | docker secret create sb_s3_access_key -",
			"printf sbtest-password-for-disposable-tests | docker secret create sb_s3_secret_key -",
			"printf generic+http://unused:8081/alerts | docker secret create sb_shoutrrr_url -",
			"printf integration-token | docker secret create sb_manager_token -",
		} {
			run(manager, "sh", "-c", command)
		}
		config := "SB_REPOSITORY=" + repository + "\nSB_S3_BUCKET_LOOKUP=path\n" +
			"SB_VOLUME_ROOT=/var/lib/docker/volumes\nSB_SCHEDULE=0 0 1 1 *\nSB_JITTER=0s\n"
		run(manager, "sh", "-c", "printf '%s' \"$1\" | docker config create sb_runtime_env -", "sh", config)
		gid := run(manager, "stat", "-c", "%g", "/var/run/docker.sock")
		if err := h.DeployStack(ctx, "runbook", "../../backup-stack.yml", map[string]string{
			"SB_IMAGE": testRuntimeImage, "SB_MANAGER_IMAGE": testManagerImage,
			"SB_HOST_VOLUME_ROOT": "/var/lib/docker/volumes", "SB_DOCKER_SOCKET_GID": gid,
		}); err != nil {
			t.Fatal(err)
		}
		deadline := time.Now().Add(2 * time.Minute)
		for {
			services := run(manager, "docker", "service", "ls", "--format", "{{.Name}} {{.Replicas}}")
			if strings.Contains(services, h.runID+"-runbook_agent 3/3") &&
				strings.Contains(services, h.runID+"-runbook_manager 1/1") {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("runbook backup stack did not start: %s", services)
			}
			time.Sleep(time.Second)
		}
	}
	runSB := func(args ...string) string {
		t.Helper()
		output, err := h.RunSBWithDockerSocket(ctx, manager, testRuntimeImage, swarmEnv, args...)
		if err != nil {
			t.Fatalf("runbook sb %v: %v: %s", args, err, output)
		}
		return strings.TrimSpace(string(output))
	}
	snapshotID := func() string {
		t.Helper()
		output := runSB("snapshots", "volume:"+volume)
		for _, line := range strings.Split(output, "\n") {
			if strings.HasPrefix(line, "job: ") || strings.HasPrefix(line, "ID") || strings.TrimSpace(line) == "" {
				continue
			}
			return strings.Fields(line)[0]
		}
		t.Fatalf("runbook snapshot not found: %s", output)
		return ""
	}
	deployBackup()
	runSB("init")
	run(manager, "docker", "volume", "create", "--label", "backup.enable=true", volume)
	run(manager, "sh", "-c",
		"printf runbook-original > /var/lib/docker/volumes/runbook-data/_data/data && chmod 640 /var/lib/docker/volumes/runbook-data/_data/data")
	run(manager, "docker", "service", "create", "--name", workload, "--replicas", "1",
		"--constraint", "node.hostname=="+managerName, "--mount", "type=volume,source="+volume+",target=/data",
		"--entrypoint", "/usr/local/bin/sb-fixture", testJobImage, "hold", "/data")
	waitForWorkload := func() {
		t.Helper()
		deadline := time.Now().Add(time.Minute)
		for {
			state := run(manager, "docker", "service", "ls", "--format", "{{.Name}} {{.Replicas}}")
			if strings.Contains(state, workload+" 1/1") {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("runbook application did not start: %s", state)
			}
			time.Sleep(time.Second)
		}
	}
	waitForWorkload()
	run(manager, "docker", "service", "scale", workload+"=0")
	if output := runSB("backup", "now", "--node", managerName, "--target", "volume:"+volume, "--include-inactive"); !strings.Contains(output, "succeeded=1") {
		t.Fatalf("runbook source backup did not succeed: %s", output)
	}
	id := snapshotID()
	runSB("restore", "volume:"+volume, "--node", workerName, "--snapshot", id)
	if data := run(worker, "cat", "/var/lib/docker/volumes/runbook-data/_data/data"); data != "runbook-original" {
		t.Fatalf("new-node restore data = %q", data)
	}
	if mode := run(worker, "stat", "-c", "%a", "/var/lib/docker/volumes/runbook-data/_data/data"); mode != "640" {
		t.Fatalf("new-node restore mode = %q", mode)
	}
	run(manager, "docker", "service", "update", "--constraint-rm", "node.hostname=="+managerName,
		"--constraint-add", "node.hostname=="+workerName, workload)
	run(manager, "docker", "service", "scale", workload+"=1")
	waitForWorkload()
	if output := runSB("backup", "now", "--node", workerName, "--target", "volume:"+volume); !strings.Contains(output, "succeeded=1") {
		t.Fatalf("runbook destination backup did not succeed: %s", output)
	}
	sourceID := id
	id = snapshotID()
	client := integrationRestic{h: h, repository: repository}
	messages, err := client.RunJSON(ctx, "snapshots", "--tag", "sb,target=volume:"+volume+",kind=backup", "--json")
	if err != nil {
		t.Fatalf("inspect runbook snapshot continuity: %v", err)
	}
	var continued bool
	for _, message := range messages {
		var item movedSnapshot
		if err := json.Unmarshal(message, &item); err != nil {
			t.Fatal(err)
		}
		if strings.HasPrefix(item.ID, id) && strings.HasPrefix(item.Parent, sourceID) {
			continued = true
		}
	}
	if !continued {
		t.Fatalf("destination snapshot %s did not continue source %s", id, sourceID)
	}

	// Copy the stopped S3 data outside the nodes before simulating their loss.
	if err := h.RemoveStack(ctx, "runbook"); err != nil {
		t.Fatal(err)
	}
	run(manager, "docker", "service", "rm", workload, s3service)
	deadline := time.Now().Add(time.Minute)
	for {
		containers := run(manager, "docker", "ps", "-q", "--filter", "label=com.docker.swarm.service.name="+s3service)
		if containers == "" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("runbook S3 did not stop")
		}
		time.Sleep(time.Second)
	}
	run(manager, "tar", "-C", "/var/lib/docker/volumes/"+s3volume+"/_data", "-cf", "/tmp/runbook-s3.tar", ".")
	archive := filepath.Join(t.TempDir(), "runbook-s3.tar")
	if output, err := h.outer(ctx, "cp", manager+":/tmp/runbook-s3.tar", archive); err != nil {
		t.Fatalf("copy independent S3 backup: %v: %s", err, output)
	}
	run(manager, "rm", "/tmp/runbook-s3.tar")
	for _, node := range h.Workers() {
		run(node, "docker", "swarm", "leave", "--force")
	}
	run(manager, "docker", "swarm", "leave", "--force")
	run(manager, "docker", "volume", "rm", volume, s3volume)
	run(worker, "docker", "volume", "rm", volume)

	run(manager, "docker", "swarm", "init", "--advertise-addr", managerIP,
		"--listen-addr", managerIP+":2377", "--default-addr-pool", "10.221.0.0/16", "--default-addr-pool-mask-length", "24")
	token := run(manager, "docker", "swarm", "join-token", "-q", "worker")
	for _, node := range h.Workers() {
		run(node, "docker", "swarm", "join", "--token", token, managerIP+":2377")
	}
	if err := h.waitForSwarm(ctx); err != nil {
		t.Fatal(err)
	}
	run(manager, "docker", "volume", "create", s3volume)
	if output, err := h.outer(ctx, "cp", archive, manager+":/tmp/runbook-s3.tar"); err != nil {
		t.Fatalf("restore independent S3 backup: %v: %s", err, output)
	}
	run(manager, "tar", "-C", "/var/lib/docker/volumes/"+s3volume+"/_data", "-xf", "/tmp/runbook-s3.tar")
	run(manager, "rm", "/tmp/runbook-s3.tar")
	startS3()
	deployBackup()
	runSB("ls")
	runSB("restore", "volume:"+volume, "--node", workerName, "--snapshot", id)
	if data := run(worker, "cat", "/var/lib/docker/volumes/runbook-data/_data/data"); data != "runbook-original" {
		t.Fatalf("whole-Swarm recovery data = %q", data)
	}
	if mode := run(worker, "stat", "-c", "%a", "/var/lib/docker/volumes/runbook-data/_data/data"); mode != "640" {
		t.Fatalf("whole-Swarm recovery mode = %q", mode)
	}
	run(manager, "docker", "service", "create", "--name", workload, "--replicas", "1",
		"--constraint", "node.hostname=="+workerName, "--mount", "type=volume,source="+volume+",target=/data",
		"--entrypoint", "/usr/local/bin/sb-fixture", testJobImage, "hold", "/data")
	waitForWorkload()
}
