//go:build integration

package integrationtest

import (
	"context"
	"strings"
	"testing"
	"time"
)

func TestManagerQuiesceFailures(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Minute)
	defer cancel()
	h, err := NewHarness(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		cleanup, stop := context.WithTimeout(context.Background(), time.Minute)
		defer stop()
		if err := h.Close(cleanup); err != nil {
			t.Errorf("clean up standalone manager fixture: %v", err)
		}
	}()
	manager := h.Manager()
	run := func(args ...string) string {
		t.Helper()
		output, err := h.execNode(ctx, manager, args...)
		if err != nil {
			t.Fatalf("%v: %v: %s", args, err, output)
		}
		return strings.TrimSpace(string(output))
	}
	node := run("docker", "info", "--format", "{{.Name}}")
	run("sh", "-c", "printf integration-token | docker secret create sb_manager_token -")
	run("sh", "-c", "printf generic+http://"+h.runID+"-alerts:8081/alerts | docker secret create sb_shoutrrr_url -")
	run("docker", "network", "create", "--driver", "overlay", "sb-control")
	run("docker", "service", "create", "--name", h.runID+"-alerts", "--network", "sb-control",
		"--entrypoint", "/usr/local/bin/sb-fixture", testJobImage, "alerts", "/unused")
	stack := h.runID + "-fault"
	run("docker", "service", "create", "--name", stack+"_manager",
		"--constraint", "node.hostname=="+node,
		"--network", "name=sb-control,alias=sb-manager",
		"--mount", "type=bind,source=/var/run/docker.sock,target=/var/run/docker.sock,readonly",
		"--mount", "type=tmpfs,destination=/tmp",
		"--secret", "sb_manager_token", "--secret", "sb_shoutrrr_url",
		testManagerImage, "serve")
	workload := h.runID + "-fault-workload"
	run("docker", "volume", "create", "--label", "backup.enable=true", "stack-stop-volume")
	run("docker", "service", "create", "--name", workload, "--constraint", "node.hostname=="+node,
		"--mount", "type=volume,source=stack-stop-volume,target=/data",
		"--entrypoint", "/usr/local/bin/sb-fixture", testJobImage, "hold", "/data")
	deadline := time.Now().Add(2 * time.Minute)
	for {
		services := run("docker", "service", "ls", "--format", "{{.Name}} {{.Replicas}}")
		if strings.Contains(services, stack+"_manager 1/1") &&
			strings.Contains(services, h.runID+"-alerts 1/1") &&
			strings.Contains(services, workload+" 1/1") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("standalone failure fixtures did not start: %s", services)
		}
		time.Sleep(time.Second)
	}
	verifyManagerRestartDuringQuiesce(t, ctx, h, stack, workload, node)
}
