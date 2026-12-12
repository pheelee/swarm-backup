//go:build integration

package integrationtest

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func verifyStackDeployment(
	t *testing.T, ctx context.Context, h *Harness, repository, nodeName string,
	runSwarm, runDirect func(...string) string,
) {
	t.Helper()
	deadline := time.Now().Add(45 * time.Second)
	for {
		output, err := h.execNode(ctx, h.Manager(), "docker", "network", "rm", "sb-control")
		if err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("remove temporary job network: %v: %s", err, output)
		}
		time.Sleep(time.Second)
	}
	config := "SB_REPOSITORY=" + repository + "\n" +
		"SB_S3_BUCKET_LOOKUP=path\nSB_VOLUME_ROOT=/var/lib/docker/volumes\n" +
		"SB_SCHEDULE=* * * * *\nSB_JITTER=0s\n"
	if output, err := h.execNode(ctx, h.Manager(), "sh", "-c",
		"printf '%s' \"$1\" | docker config create sb_runtime_env -", "sh", config); err != nil {
		t.Fatalf("create runtime config: %v: %s", err, output)
	}
	gid, err := h.execNode(ctx, h.Manager(), "stat", "-c", "%g", "/var/run/docker.sock")
	if err != nil {
		t.Fatalf("inspect manager socket group: %v", err)
	}
	env := map[string]string{
		"SB_IMAGE":             testRuntimeImage,
		"SB_MANAGER_IMAGE":     testManagerImage,
		"SB_HOST_VOLUME_ROOT":  "/var/lib/docker/volumes",
		"SB_DOCKER_SOCKET_GID": strings.TrimSpace(string(gid)),
	}
	if err := h.DeployStack(ctx, "deployment", "../../backup-stack.yml", env); err != nil {
		t.Fatal(err)
	}
	stackName := h.runID + "-deployment"
	deadline = time.Now().Add(3 * time.Minute)
	for {
		output, err := h.execNode(ctx, h.Manager(), "docker", "service", "ls", "--format", "{{.Name}} {{.Replicas}}")
		if err == nil && strings.Contains(string(output), stackName+"_agent 3/3") &&
			strings.Contains(string(output), stackName+"_prune 1/1") &&
			strings.Contains(string(output), stackName+"_manager 1/1") {
			break
		}
		if time.Now().After(deadline) {
			details, _ := h.execNode(ctx, h.Manager(), "docker", "stack", "ps", stackName, "--no-trunc")
			logs, _ := h.execNode(ctx, h.Manager(), "docker", "service", "logs", "--tail", "30", stackName+"_agent")
			t.Fatalf("stack did not become ready: %v: %s\n%s\n%s", err, output, details, logs)
		}
		time.Sleep(time.Second)
	}
	containerID, err := h.execNode(ctx, h.Manager(), "docker", "ps", "-q",
		"--filter", "label=com.docker.swarm.service.name="+stackName+"_manager")
	if err != nil || len(strings.Fields(string(containerID))) != 1 {
		t.Fatalf("locate manager container: %v: %s", err, containerID)
	}
	id := strings.TrimSpace(string(containerID))
	inspect, err := h.execNode(ctx, h.Manager(), "docker", "inspect", id)
	if err != nil {
		t.Fatalf("inspect manager container: %v", err)
	}
	var containers []struct {
		Config struct {
			User string
		}
		HostConfig struct {
			CapDrop        []string
			ReadonlyRootfs bool
		}
		NetworkSettings struct {
			Networks map[string]json.RawMessage
		}
	}
	if err := json.Unmarshal(inspect, &containers); err != nil || len(containers) != 1 {
		t.Fatalf("decode manager inspect: %v", err)
	}
	manager := containers[0]
	if manager.Config.User != "65532:"+strings.TrimSpace(string(gid)) ||
		!manager.HostConfig.ReadonlyRootfs ||
		len(manager.HostConfig.CapDrop) != 1 || manager.HostConfig.CapDrop[0] != "ALL" {
		t.Fatalf("unexpected manager isolation: %+v", manager)
	}
	if _, ok := manager.NetworkSettings.Networks["sb-control"]; !ok || len(manager.NetworkSettings.Networks) != 1 {
		t.Fatalf("unexpected manager networks: %v", manager.NetworkSettings.Networks)
	}
	if output, err := h.execNode(ctx, h.Manager(), "docker", "exec", id, "/usr/local/bin/sb-manager", "health"); err != nil {
		t.Fatalf("manager health check: %v: %s", err, output)
	}
	alertService := h.runID + "-alerts"
	if output, err := h.execNode(ctx, h.Manager(), "docker", "service", "create",
		"--name", alertService, "--network", "sb-control", "--replicas", "1",
		"--entrypoint", "/usr/local/bin/sb-fixture", testJobImage, "alerts", "/unused"); err != nil {
		t.Fatalf("create test alert receiver: %v: %s", err, output)
	}
	deadline = time.Now().Add(60 * time.Second)
	for {
		output, err := h.execNode(ctx, h.Manager(), "docker", "service", "ps", alertService,
			"--filter", "desired-state=running", "--format", "{{.CurrentState}}")
		if err == nil && strings.HasPrefix(strings.TrimSpace(string(output)), "Running") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("test alert receiver did not start: %v: %s", err, output)
		}
		time.Sleep(time.Second)
	}
	if output, err := h.execNode(ctx, h.Manager(), "docker", "volume", "create",
		"--label", "backup.enable=true", "--label", "backup.consistency=stop", "stack-stop-volume"); err != nil {
		t.Fatalf("create stop-mode volume: %v: %s", err, output)
	}
	if output, err := h.execNode(ctx, h.Manager(), "sh", "-c",
		"printf stack-stop > /var/lib/docker/volumes/stack-stop-volume/_data/data"); err != nil {
		t.Fatalf("write stop-mode volume: %v: %s", err, output)
	}
	if got := runSwarm("backup", "now", "--node", nodeName,
		"--target", "volume:stack-stop-volume", "--include-inactive"); !strings.Contains(got, "succeeded=1") {
		t.Fatalf("stop-mode backup through manager = %q", got)
	}
	before := runDirect("snapshots", "volume:stack-stop-volume")
	backupSnapshot := strings.Fields(strings.Split(before, "\n")[1])[0]
	workload := h.runID + "-workload"
	if output, err := h.execNode(ctx, h.Manager(), "docker", "service", "create",
		"--name", workload, "--replicas", "1",
		"--constraint", "node.hostname=="+nodeName,
		"--mount", "type=volume,source=stack-stop-volume,target=/data",
		"--entrypoint", "/usr/local/bin/sb-fixture", testJobImage, "hold", "/data"); err != nil {
		t.Fatalf("create stop-mode workload: %v: %s", err, output)
	}
	deadline = time.Now().Add(3 * time.Minute)
	var initialTask string
	for {
		output, err := h.execNode(ctx, h.Manager(), "docker", "service", "ps", workload,
			"--filter", "desired-state=running", "--format", "{{.ID}} {{.CurrentState}}")
		fields := strings.Fields(string(output))
		if err == nil && len(fields) >= 2 && fields[1] == "Running" {
			initialTask = fields[0]
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("stop-mode workload did not start: %v: %s", err, output)
		}
		time.Sleep(time.Second)
	}
	for {
		if got := runDirect("snapshots", "volume:stack-stop-volume"); len(strings.Split(got, "\n")) > len(strings.Split(before, "\n")) {
			break
		}
		if time.Now().After(deadline) {
			logs, _ := h.execNode(ctx, h.Manager(), "docker", "service", "logs", "--tail", "60", stackName+"_agent")
			managerLogs, _ := h.execNode(ctx, h.Manager(), "docker", "service", "logs", "--tail", "60", stackName+"_manager")
			t.Fatalf("scheduled stop-mode backup did not complete:\n%s\n%s", logs, managerLogs)
		}
		time.Sleep(5 * time.Second)
	}
	for {
		output, err := h.execNode(ctx, h.Manager(), "docker", "service", "ps", workload,
			"--filter", "desired-state=running", "--format", "{{.ID}} {{.CurrentState}}")
		fields := strings.Fields(string(output))
		if err == nil && len(fields) >= 2 && fields[0] != initialTask && fields[1] == "Running" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("quiesced workload did not resume with a new task: %v: %s", err, output)
		}
		time.Sleep(time.Second)
	}
	verifyBackupWaitsForPrune(t, ctx, h, repository, stackName, runDirect)
	restoreAgent := verifyAgentLeaseExpiry(t, ctx, h, stackName, workload, nodeName, runDirect)
	deadline = time.Now().Add(60 * time.Second)
	var backedUpTask string
	for {
		output, err := h.execNode(ctx, h.Manager(), "docker", "service", "ps", workload,
			"--filter", "desired-state=running", "--format", "{{.ID}} {{.CurrentState}}")
		fields := strings.Fields(string(output))
		if err == nil && len(fields) >= 2 && fields[1] == "Running" {
			backedUpTask = fields[0]
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("workload did not resume after prune: %v: %s", err, output)
		}
		time.Sleep(time.Second)
	}
	output, err := h.RunSBWithDockerSocket(ctx, h.Manager(), testRuntimeImage, map[string]string{
		"DOCKER_HOST": "unix:///var/run/docker.sock", "SB_REPOSITORY": repository,
		"SB_S3_BUCKET_LOOKUP": "path", "SB_JOB_IMAGE": testRuntimeImage,
	}, "restore", "volume:stack-stop-volume", "--node", nodeName, "--snapshot", backupSnapshot, "--overwrite")
	if err == nil || !strings.Contains(string(output), "referenced by an active Swarm service") {
		t.Fatalf("active service restore was not refused: %v: %s", err, output)
	}
	if output, err := h.execNode(ctx, h.Manager(), "sh", "-c",
		"printf before-safety > /var/lib/docker/volumes/stack-stop-volume/_data/data && "+
			"printf extra > /var/lib/docker/volumes/stack-stop-volume/_data/remove-me"); err != nil {
		t.Fatalf("change restore destination: %v: %s", err, output)
	}
	restored := runSwarm("restore", "volume:stack-stop-volume", "--node", nodeName,
		"--snapshot", backupSnapshot, "--overwrite", "--safety-copy", "--quiesce")
	var safetyID string
	for _, field := range strings.Fields(restored) {
		if strings.HasPrefix(field, "safety_copy=") {
			safetyID = strings.TrimPrefix(field, "safety_copy=")
		}
	}
	if safetyID == "" {
		t.Fatalf("restore did not report its safety snapshot: %q", restored)
	}
	deadline = time.Now().Add(60 * time.Second)
	for {
		output, err := h.execNode(ctx, h.Manager(), "docker", "service", "ps", workload,
			"--filter", "desired-state=running", "--format", "{{.ID}} {{.CurrentState}}")
		fields := strings.Fields(string(output))
		if err == nil && len(fields) >= 2 && fields[0] != backedUpTask && fields[1] == "Running" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("restore did not resume the quiesced workload: %v: %s", err, output)
		}
		time.Sleep(time.Second)
	}
	output, err = h.execNode(ctx, h.Manager(), "sh", "-c",
		"test ! -e /var/lib/docker/volumes/stack-stop-volume/_data/remove-me && "+
			"cat /var/lib/docker/volumes/stack-stop-volume/_data/data")
	if err != nil || string(output) != "stack-stop" {
		t.Fatalf("quiesced overwrite did not restore original data: %v: %s", err, output)
	}
	runSwarm("restore", "volume:stack-stop-volume", "--node", nodeName,
		"--snapshot", safetyID, "--as", "safety-restored")
	output, err = h.execNode(ctx, h.Manager(), "sh", "-c",
		"cat /var/lib/docker/volumes/safety-restored/_data/data && "+
			"test -f /var/lib/docker/volumes/safety-restored/_data/remove-me")
	if err != nil || string(output) != "before-safety" {
		t.Fatalf("restored safety copy differs from overwritten data: %v: %s", err, output)
	}
	restoreAgent()
	verifyScheduledMove(t, ctx, h, repository, stackName, nodeName)
	if output, err := h.execNode(ctx, h.Manager(), "docker", "service", "rm", stackName+"_agent"); err != nil {
		t.Fatalf("stop scheduled agents before global workload test: %v: %s", err, output)
	}
	verifyScheduledSourceIdentity(t, ctx, h, repository, runDirect)
	verifyManagerRestartDuringQuiesce(t, ctx, h, stackName, workload, nodeName)
	deadline = time.Now().Add(45 * time.Second)
	for {
		output, err := h.execNode(ctx, h.Manager(), "docker", "ps", "-aq",
			"--filter", "volume=stack-stop-volume", "--filter", "status=exited")
		if err != nil {
			t.Fatalf("inspect completed volume consumers: %v", err)
		}
		if strings.TrimSpace(string(output)) == "" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("completed jobs did not release the volume: %s", output)
		}
		time.Sleep(time.Second)
	}
	global := h.runID + "-global"
	if output, err := h.execNode(ctx, h.Manager(), "docker", "service", "create",
		"--name", global, "--mode", "global",
		"--mount", "type=volume,source=stack-stop-volume,target=/data",
		"--entrypoint", "/usr/local/bin/sb-fixture", testJobImage, "hold", "/data"); err != nil {
		t.Fatalf("create global workload: %v: %s", err, output)
	}
	globalTasks := func() (map[string]string, error) {
		output, err := h.execNode(ctx, h.Manager(), "docker", "service", "ps", global,
			"--filter", "desired-state=running", "--format", "{{.Node}} {{.ID}} {{.CurrentState}}")
		if err != nil {
			return nil, err
		}
		tasks := make(map[string]string)
		for _, line := range strings.Split(strings.TrimSpace(string(output)), "\n") {
			fields := strings.Fields(line)
			if len(fields) >= 3 && fields[2] == "Running" {
				tasks[fields[0]] = fields[1]
			}
		}
		return tasks, nil
	}
	deadline = time.Now().Add(60 * time.Second)
	var beforeGlobal map[string]string
	for {
		tasks, err := globalTasks()
		if err == nil && len(tasks) == 3 && tasks[nodeName] != "" {
			beforeGlobal = tasks
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("global workload did not start on all nodes: %v: %v", err, tasks)
		}
		time.Sleep(time.Second)
	}
	nodeID, err := h.execNode(ctx, h.Manager(), "docker", "info", "--format", "{{.Swarm.NodeID}}")
	if err != nil {
		t.Fatalf("inspect manager node ID: %v", err)
	}
	leaseService := h.runID + "-lease"
	if output, err := h.execNode(ctx, h.Manager(), "docker", "service", "create",
		"--name", leaseService, "--restart-condition", "none",
		"--constraint", "node.hostname=="+nodeName, "--network", "sb-control",
		"--env", "SB_TEST_MANAGER_TOKEN=integration-token",
		"--env", "SB_TEST_NODE_ID="+strings.TrimSpace(string(nodeID)),
		"--entrypoint", "/usr/local/bin/sb-fixture", testJobImage, "lease", "volume:stack-stop-volume"); err != nil {
		t.Fatalf("create global lease client: %v: %s", err, output)
	}
	deadline = time.Now().Add(60 * time.Second)
	for {
		logs, err := h.execNode(ctx, h.Manager(), "docker", "service", "logs", "--raw", leaseService)
		if err == nil && strings.Contains(string(logs), "lease-acquired") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("global quiesce lease was not acquired: %v: %s", err, logs)
		}
		time.Sleep(time.Second)
	}
	tasksDuringLease, err := globalTasks()
	if err != nil || len(tasksDuringLease) != 2 || tasksDuringLease[nodeName] != "" {
		t.Fatalf("global workload was not excluded from target node: %v: %v", err, tasksDuringLease)
	}
	for node, id := range beforeGlobal {
		if node != nodeName && tasksDuringLease[node] != id {
			t.Fatalf("global task on other node %s changed during lease: before %s, after %s",
				node, id, tasksDuringLease[node])
		}
	}
	replicas, err := h.execNode(ctx, h.Manager(), "docker", "service", "inspect",
		"--format", "{{.Spec.Mode.Replicated.Replicas}}", workload)
	if err != nil || strings.TrimSpace(string(replicas)) != "0" {
		t.Fatalf("replicated workload was not stopped during lease: %v: %s", err, replicas)
	}
	deadline = time.Now().Add(60 * time.Second)
	for {
		tasks, err := globalTasks()
		if err == nil && len(tasks) == 3 && tasks[nodeName] != "" && tasks[nodeName] != beforeGlobal[nodeName] {
			for node, id := range beforeGlobal {
				if node != nodeName && tasks[node] != id {
					t.Fatalf("global task on other node %s restarted: before %s, after %s", node, id, tasks[node])
				}
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("global workload was not restored: %v: before %v, after %v", err, beforeGlobal, tasks)
		}
		time.Sleep(time.Second)
	}
	replicas, err = h.execNode(ctx, h.Manager(), "docker", "service", "inspect",
		"--format", "{{.Spec.Mode.Replicated.Replicas}}", workload)
	if err != nil || strings.TrimSpace(string(replicas)) != "1" {
		t.Fatalf("replicated workload was not restored after lease: %v: %s", err, replicas)
	}
	if output, err := h.execNode(ctx, h.Manager(), "docker", "service", "rm", global); err != nil {
		t.Fatalf("remove global workload: %v: %s", err, output)
	}
	if output, err := h.execNode(ctx, h.Manager(), "docker", "service", "rm", leaseService); err != nil {
		t.Fatalf("remove global lease client: %v: %s", err, output)
	}
	if output, err := h.execNode(ctx, h.Manager(), "docker", "service", "scale", stackName+"_manager=0"); err != nil {
		t.Fatalf("stop manager for fail-closed check: %v: %s", err, output)
	}
	deadline = time.Now().Add(60 * time.Second)
	for {
		output, err := h.execNode(ctx, h.Manager(), "docker", "ps", "-q",
			"--filter", "label=com.docker.swarm.service.name="+stackName+"_manager")
		if err == nil && strings.TrimSpace(string(output)) == "" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("manager did not stop: %v: %s", err, output)
		}
		time.Sleep(time.Second)
	}
	beforeFailure := runDirect("snapshots", "volume:stack-stop-volume")
	output, err = h.RunSBWithDockerSocket(ctx, h.Manager(), testRuntimeImage, map[string]string{
		"DOCKER_HOST": "unix:///var/run/docker.sock", "SB_REPOSITORY": repository,
		"SB_S3_BUCKET_LOOKUP": "path", "SB_JOB_IMAGE": testRuntimeImage,
	}, "backup", "now", "--node", nodeName, "--target", "volume:stack-stop-volume")
	if err == nil || !strings.Contains(string(output), "skipped_stop=1") {
		t.Fatalf("unavailable manager did not fail closed: %v: %s", err, output)
	}
	if afterFailure := runDirect("snapshots", "volume:stack-stop-volume"); beforeFailure != afterFailure {
		t.Fatalf("unavailable manager created a snapshot: before %q, after %q", beforeFailure, afterFailure)
	}
	deadline = time.Now().Add(30 * time.Second)
	for {
		alerts, err := h.execNode(ctx, h.Manager(), "docker", "service", "logs", "--raw", alertService)
		if err == nil && strings.Contains(string(alerts), "stop_target_skipped") &&
			strings.Contains(string(alerts), "stack-stop-volume") && strings.Contains(string(alerts), nodeName) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("manager failure alert was not delivered: %v: %s", err, alerts)
		}
		time.Sleep(time.Second)
	}
	replicas, err = h.execNode(ctx, h.Manager(), "docker", "service", "inspect",
		"--format", "{{.Spec.Mode.Replicated.Replicas}}", workload)
	if err != nil || strings.TrimSpace(string(replicas)) != "1" {
		t.Fatalf("unavailable manager changed workload replicas: %v: %s", err, replicas)
	}
	if output, err := h.execNode(ctx, h.Manager(), "docker", "service", "rm", workload); err != nil {
		t.Fatalf("remove stop-mode workload: %v: %s", err, output)
	}
	if output, err := h.execNode(ctx, h.Manager(), "docker", "service", "rm", alertService); err != nil {
		t.Fatalf("remove test alert receiver: %v: %s", err, output)
	}
	if err := h.RemoveStack(ctx, "deployment"); err != nil {
		t.Fatal(err)
	}
	t.Logf("deployed %s and completed an authenticated stop-mode backup", stackName)
}
