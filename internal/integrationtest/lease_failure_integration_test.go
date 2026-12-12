//go:build integration

package integrationtest

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func verifyAgentLeaseExpiry(
	t *testing.T, parent context.Context, h *Harness, stackName, workload, nodeName string,
	runDirect func(...string) string,
) func() {
	t.Helper()
	ctx, cancel := context.WithTimeout(parent, 12*time.Minute)
	defer cancel()
	agentService := stackName + "_agent"
	marker := "/var/lib/docker/volumes/.swarm-backup-test-pause-backup"
	defer func() {
		cleanup, stop := context.WithTimeout(context.Background(), 20*time.Second)
		defer stop()
		_, _ = h.execNode(cleanup, h.Manager(), "rm", "-f", marker)
	}()
	var restoreOnce sync.Once
	restoreAgent := func() {
		restoreOnce.Do(func() {
			cleanup, stop := context.WithTimeout(context.Background(), 4*time.Minute)
			defer stop()
			output, err := h.execNode(cleanup, h.Manager(), "docker", "service", "update", "--detach=true",
				"--constraint-rm", "node.hostname!="+nodeName, "--image", testRuntimeImage, agentService)
			if err != nil {
				t.Errorf("restore scheduled agent: %v: %s", err, output)
				return
			}
			for {
				output, err := h.execNode(cleanup, h.Manager(), "docker", "service", "ls", "--format", "{{.Name}} {{.Replicas}}")
				containers, containerErr := h.execNode(cleanup, h.Manager(), "docker", "ps", "-q",
					"--filter", "label=com.docker.swarm.service.name="+agentService)
				if err == nil && containerErr == nil && strings.Contains(string(output), agentService+" 3/3") &&
					len(strings.Fields(string(containers))) == 1 {
					return
				}
				if cleanup.Err() != nil {
					t.Errorf("scheduled agent did not recover: %v: %s", cleanup.Err(), output)
					return
				}
				time.Sleep(time.Second)
			}
		})
	}
	t.Cleanup(restoreAgent)
	if output, err := h.execNode(ctx, h.Manager(), "docker", "service", "update",
		"--image", testJobImage, agentService); err != nil {
		t.Fatalf("deploy fault-injection agent image: %v: %s", err, output)
	}
	verifyAgentLeaseExpiryAfterSetup(t, ctx, h, agentService, workload, nodeName, marker, runDirect)
	return restoreAgent
}

func verifyManagerRestartDuringQuiesce(
	t *testing.T, parent context.Context, h *Harness, stackName, workload, nodeName string,
) {
	t.Helper()
	ctx, cancel := context.WithTimeout(parent, 8*time.Minute)
	defer cancel()
	managerService := stackName + "_manager"
	leaseService := h.runID + "-interrupted-lease"
	defer func() {
		cleanup, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		_, _ = h.execNode(cleanup, h.Manager(), "docker", "service", "rm", leaseService)
		_, _ = h.execNode(cleanup, h.Manager(), "docker", "service", "update",
			"--image", testManagerImage, "--entrypoint", "/usr/local/bin/sb-manager", managerService)
	}()
	if output, err := h.execNode(ctx, h.Manager(), "docker", "service", "update",
		"--image", testJobImage, "--entrypoint", "/usr/local/bin/sb-manager", managerService); err != nil {
		t.Fatalf("deploy fault-injection manager: %v: %s", err, output)
	}
	priorAlerts, err := h.execNode(ctx, h.Manager(), "docker", "service", "logs", "--raw", h.runID+"-alerts")
	if err != nil {
		t.Fatalf("read alerts before manager interruption: %v: %s", err, priorAlerts)
	}
	priorRecoveryAlerts := strings.Count(string(priorAlerts), `event="recovery_sweep_failed"`)
	imageID, err := h.execNode(ctx, h.Manager(), "docker", "image", "inspect",
		"--format", "{{.Id}}", testJobImage)
	if err != nil {
		t.Fatalf("inspect fault-injection image: %v: %s", err, imageID)
	}
	var managerID string
	readyDeadline := time.Now().Add(2 * time.Minute)
	for {
		container, listErr := h.execNode(ctx, h.Manager(), "docker", "ps", "-q",
			"--filter", "label=com.docker.swarm.service.name="+managerService)
		if listErr == nil && len(strings.Fields(string(container))) == 1 {
			id := strings.TrimSpace(string(container))
			actualImage, imageErr := h.execNode(ctx, h.Manager(), "docker", "inspect", "--format", "{{.Image}}", id)
			update, updateErr := h.execNode(ctx, h.Manager(), "docker", "service", "inspect",
				"--format", "{{if .UpdateStatus}}{{.UpdateStatus.State}}{{end}}", managerService)
			if imageErr == nil && updateErr == nil && strings.TrimSpace(string(actualImage)) == strings.TrimSpace(string(imageID)) &&
				strings.TrimSpace(string(update)) == "completed" {
				managerID = id
				break
			}
		}
		if time.Now().After(readyDeadline) {
			t.Fatalf("fault-injection manager did not converge: %v: %s", listErr, container)
		}
		time.Sleep(time.Second)
	}
	serviceID, err := h.execNode(ctx, h.Manager(), "docker", "service", "inspect",
		"--format", "{{.ID}}", workload)
	if err != nil {
		t.Fatalf("inspect quiesce workload: %v: %s", err, serviceID)
	}
	nodeID, err := h.execNode(ctx, h.Manager(), "docker", "info", "--format", "{{.Swarm.NodeID}}")
	if err != nil {
		t.Fatalf("inspect quiesce node: %v: %s", err, nodeID)
	}
	setQuiesceMarker(t, ctx, h, managerID, strings.TrimSpace(string(serviceID)))
	if output, err := h.execNode(ctx, h.Manager(), "docker", "service", "create",
		"--detach=true", "--name", leaseService, "--restart-condition", "none",
		"--constraint", "node.hostname=="+nodeName, "--network", "sb-control",
		"--env", "SB_TEST_MANAGER_TOKEN=integration-token",
		"--env", "SB_TEST_NODE_ID="+strings.TrimSpace(string(nodeID)),
		"--entrypoint", "/usr/local/bin/sb-fixture", testJobImage, "lease", "volume:stack-stop-volume"); err != nil {
		t.Fatalf("start interrupted lease client: %v: %s", err, output)
	}
	deadline := time.Now().Add(60 * time.Second)
	for {
		state, inspectErr := h.execNode(ctx, h.Manager(), "docker", "service", "inspect",
			"--format", "{{.Spec.Mode.Replicated.Replicas}} {{json .Spec.Labels}}", workload)
		if inspectErr == nil && strings.HasPrefix(strings.TrimSpace(string(state)), "1 ") &&
			strings.Contains(string(state), "swarm-backup.quiesce.") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("manager did not persist its pre-scale record: %v: %s", inspectErr, state)
		}
		time.Sleep(time.Second)
	}
	if output, err := h.execNode(ctx, h.Manager(), "docker", "kill", managerID); err != nil {
		t.Fatalf("kill manager between record and scale: %v: %s", err, output)
	}
	if output, err := h.execNode(ctx, h.Manager(), "docker", "service", "rm", leaseService); err != nil {
		t.Fatalf("stop interrupted lease client: %v: %s", err, output)
	}
	deadline = time.Now().Add(2 * time.Minute)
	for {
		state, inspectErr := h.execNode(ctx, h.Manager(), "docker", "service", "inspect",
			"--format", "{{.Spec.Mode.Replicated.Replicas}} {{json .Spec.Labels}}", workload)
		services, serviceErr := h.execNode(ctx, h.Manager(), "docker", "service", "ls", "--format", "{{.Name}} {{.Replicas}}")
		alerts, alertErr := h.execNode(ctx, h.Manager(), "docker", "service", "logs", "--raw", h.runID+"-alerts")
		if inspectErr == nil && serviceErr == nil && alertErr == nil &&
			strings.Contains(string(services), workload+" 1/1") && strings.HasPrefix(strings.TrimSpace(string(state)), "1 ") &&
			!strings.Contains(string(state), "swarm-backup.quiesce.") &&
			strings.Count(string(alerts), `event="recovery_sweep_failed"`) > priorRecoveryAlerts &&
			strings.Contains(string(alerts), "stack-stop-volume") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("restarted manager did not recover and alert: state=%s (%v), alerts=%s (%v)",
				state, inspectErr, alerts, alertErr)
		}
		time.Sleep(time.Second)
	}
	verifyRedeployDuringQuiesce(t, ctx, h, managerService, nodeName)
}

func verifyRedeployDuringQuiesce(
	t *testing.T, ctx context.Context, h *Harness, managerService, nodeName string,
) {
	t.Helper()
	stack := h.runID + "-redeploy"
	service := stack + "_app"
	leaseService := h.runID + "-redeploy-lease"
	healthService := h.runID + "-redeploy-health"
	defer func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_, _ = h.execNode(cleanup, h.Manager(), "docker", "service", "rm", leaseService)
		_, _ = h.execNode(cleanup, h.Manager(), "docker", "service", "rm", healthService)
		_, _ = h.execNode(cleanup, h.Manager(), "docker", "stack", "rm", stack)
	}()
	if output, err := h.execNode(ctx, h.Manager(), "docker", "service", "create",
		"--detach=true", "--name", healthService, "--restart-condition", "on-failure", "--restart-delay", "2s",
		"--constraint", "node.hostname=="+nodeName, "--network", "sb-control",
		"--env", "SB_MANAGER_HEALTH_URL=http://sb-manager:8080/healthz",
		"--entrypoint", "/usr/local/bin/sb-manager", testJobImage, "health"); err != nil {
		t.Fatalf("start manager DNS readiness check: %v: %s", err, output)
	}
	deadline := time.Now().Add(90 * time.Second)
	for {
		status, err := h.execNode(ctx, h.Manager(), "docker", "service", "ps",
			"--format", "{{.CurrentState}}", healthService)
		if err == nil && strings.Contains(string(status), "Complete") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("manager DNS did not become ready: %v: %s", err, status)
		}
		time.Sleep(time.Second)
	}
	if output, err := h.execNode(ctx, h.Manager(), "docker", "volume", "create",
		"--label", "backup.enable=true", "redeploy-volume"); err != nil {
		t.Fatalf("create redeploy volume: %v: %s", err, output)
	}
	compose := filepath.Join(t.TempDir(), "redeploy.yml")
	writeCompose := func(replicas int) {
		t.Helper()
		data := fmt.Sprintf(`version: "3.9"
services:
  app:
    image: %s
    entrypoint: ["/usr/local/bin/sb-fixture"]
    command: ["hold", "/data"]
    volumes: ["data:/data"]
    deploy:
      replicas: %d
      placement:
        constraints: ["node.hostname == %s"]
volumes:
  data:
    external: true
    name: redeploy-volume
`, testJobImage, replicas, nodeName)
		if err := os.WriteFile(compose, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeCompose(1)
	if err := h.DeployStack(ctx, "redeploy", compose, nil); err != nil {
		t.Fatalf("deploy redeploy test workload: %v", err)
	}
	deadline = time.Now().Add(60 * time.Second)
	for {
		output, err := h.execNode(ctx, h.Manager(), "docker", "service", "ls", "--format", "{{.Name}} {{.Replicas}}")
		if err == nil && strings.Contains(string(output), service+" 1/1") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("redeploy test workload did not start: %v: %s", err, output)
		}
		time.Sleep(time.Second)
	}
	manager, err := h.execNode(ctx, h.Manager(), "docker", "ps", "-q",
		"--filter", "label=com.docker.swarm.service.name="+managerService)
	if err != nil || len(strings.Fields(string(manager))) != 1 {
		t.Fatalf("locate manager for redeploy test: %v: %s", err, manager)
	}
	managerID := strings.TrimSpace(string(manager))
	serviceID, err := h.execNode(ctx, h.Manager(), "docker", "service", "inspect", "--format", "{{.ID}}", service)
	if err != nil {
		t.Fatalf("inspect redeploy test service: %v: %s", err, serviceID)
	}
	nodeID, err := h.execNode(ctx, h.Manager(), "docker", "info", "--format", "{{.Swarm.NodeID}}")
	if err != nil {
		t.Fatalf("inspect redeploy node: %v: %s", err, nodeID)
	}
	setQuiesceMarker(t, ctx, h, managerID, strings.TrimSpace(string(serviceID)))
	if output, err := h.execNode(ctx, h.Manager(), "docker", "service", "create",
		"--detach=true", "--name", leaseService, "--restart-condition", "none",
		"--constraint", "node.hostname=="+nodeName, "--network", "sb-control",
		"--env", "SB_TEST_MANAGER_TOKEN=integration-token",
		"--env", "SB_TEST_NODE_ID="+strings.TrimSpace(string(nodeID)),
		"--entrypoint", "/usr/local/bin/sb-fixture", testJobImage, "lease", "volume:redeploy-volume"); err != nil {
		t.Fatalf("start redeploy lease client: %v: %s", err, output)
	}
	deadline = time.Now().Add(45 * time.Second)
	for {
		state, err := h.execNode(ctx, h.Manager(), "docker", "service", "inspect",
			"--format", "{{json .Spec.Labels}}", service)
		if err == nil && strings.Contains(string(state), "swarm-backup.quiesce.") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("quiesce record was not written before redeploy: %v: %s", err, state)
		}
		time.Sleep(time.Second)
	}
	writeCompose(2)
	if err := h.DeployStack(ctx, "redeploy", compose, nil); err != nil {
		t.Fatalf("redeploy during quiesce: %v", err)
	}
	setQuiesceMarker(t, ctx, h, managerID, "released")
	deadline = time.Now().Add(60 * time.Second)
	for {
		state, inspectErr := h.execNode(ctx, h.Manager(), "docker", "service", "inspect",
			"--format", "{{.Spec.Mode.Replicated.Replicas}} {{json .Spec.Labels}}", service)
		services, serviceErr := h.execNode(ctx, h.Manager(), "docker", "service", "ls", "--format", "{{.Name}} {{.Replicas}}")
		alerts, alertErr := h.execNode(ctx, h.Manager(), "docker", "service", "logs", "--raw", h.runID+"-alerts")
		if inspectErr == nil && serviceErr == nil && alertErr == nil &&
			strings.Contains(string(services), service+" 2/2") && strings.HasPrefix(strings.TrimSpace(string(state)), "2 ") &&
			!strings.Contains(string(state), "swarm-backup.quiesce.") &&
			strings.Contains(string(alerts), "quiesce_failed") && strings.Contains(string(alerts), "redeploy-volume") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("redeploy was not preserved and alerted: state=%s (%v), alerts=%s (%v)",
				state, inspectErr, alerts, alertErr)
		}
		time.Sleep(time.Second)
	}
}

func setQuiesceMarker(t *testing.T, ctx context.Context, h *Harness, managerID, value string) {
	t.Helper()
	pid, err := h.execNode(ctx, h.Manager(), "docker", "inspect", "--format", "{{.State.Pid}}", managerID)
	if err != nil {
		t.Fatalf("inspect fault-injection manager PID: %v: %s", err, pid)
	}
	// Docker cp does not write into the running container's tmpfs mount.
	output, err := h.execNode(ctx, h.Manager(), "sh", "-c",
		`printf '%s' "$2" > "/proc/$1/root/tmp/.swarm-backup-test-pause-quiesce"`,
		"sh", strings.TrimSpace(string(pid)), value)
	if err != nil {
		t.Fatalf("set quiesce marker: %v: %s", err, output)
	}
}

func verifyAgentLeaseExpiryAfterSetup(
	t *testing.T, ctx context.Context, h *Harness, agentService, workload, nodeName, marker string,
	runDirect func(...string) string,
) {
	t.Helper()
	agents, err := h.execNode(ctx, h.Manager(), "docker", "ps", "-q",
		"--filter", "label=com.docker.swarm.service.name="+agentService)
	if err != nil || len(strings.Fields(string(agents))) != 1 {
		t.Fatalf("locate fault-injection agent: %v: %s", err, agents)
	}
	agentID := strings.TrimSpace(string(agents))
	before := strings.Split(runDirect("snapshots", "volume:stack-stop-volume"), "\n")
	if output, err := h.execNode(ctx, h.Manager(), "sh", "-c",
		"printf stack-stop-volume > /var/lib/docker/volumes/.swarm-backup-test-pause-backup"); err != nil {
		t.Fatalf("pause agent backup after its snapshot: %v: %s", err, output)
	}
	deadline := time.Now().Add(2 * time.Minute)
	for {
		replicas, inspectErr := h.execNode(ctx, h.Manager(), "docker", "service", "inspect",
			"--format", "{{.Spec.Mode.Replicated.Replicas}}", workload)
		snapshots := strings.Split(runDirect("snapshots", "volume:stack-stop-volume"), "\n")
		if inspectErr == nil && strings.TrimSpace(string(replicas)) == "0" && len(snapshots) > len(before) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("agent did not pause while holding the lease: %v: replicas=%s snapshots=%v", inspectErr, replicas, snapshots)
		}
		time.Sleep(time.Second)
	}
	if output, err := h.execNode(ctx, h.Manager(), "docker", "kill", agentID); err != nil {
		t.Fatalf("kill agent while it holds a lease: %v: %s", err, output)
	}
	if output, err := h.execNode(ctx, h.Manager(), "docker", "service", "update",
		"--detach=true", "--constraint-add", "node.hostname!="+nodeName, agentService); err != nil {
		t.Fatalf("keep replacement agent off the leased node: %v: %s", err, output)
	}
	if output, err := h.execNode(ctx, h.Manager(), "rm", "-f", marker); err != nil {
		t.Fatalf("remove agent pause marker: %v: %s", err, output)
	}
	deadline = time.Now().Add(6 * time.Minute)
	for {
		replicas, inspectErr := h.execNode(ctx, h.Manager(), "docker", "service", "inspect",
			"--format", "{{.Spec.Mode.Replicated.Replicas}}", workload)
		services, serviceErr := h.execNode(ctx, h.Manager(), "docker", "service", "ls", "--format", "{{.Name}} {{.Replicas}}")
		alerts, alertErr := h.execNode(ctx, h.Manager(), "docker", "service", "logs", "--raw", h.runID+"-alerts")
		if inspectErr == nil && serviceErr == nil && alertErr == nil &&
			strings.Contains(string(services), workload+" 1/1") && strings.TrimSpace(string(replicas)) == "1" &&
			strings.Contains(string(alerts), "lease expired") && strings.Contains(string(alerts), "stack-stop-volume") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("expired agent lease did not restore and alert: replicas=%s (%v), alerts=%s (%v)",
				replicas, inspectErr, alerts, alertErr)
		}
		time.Sleep(2 * time.Second)
	}
}
