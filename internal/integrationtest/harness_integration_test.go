//go:build integration

package integrationtest

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"
)

var integrationHarness *Harness

func TestMain(m *testing.M) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Hour)
	harness, err := NewHarness(ctx)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		cancel()
		os.Exit(1)
	}
	integrationHarness = harness
	code := m.Run()
	cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), time.Minute)
	if err := integrationHarness.Close(cleanupCtx); err != nil {
		fmt.Fprintf(os.Stderr, "integration harness cleanup failed: %v\n", err)
		code = 1
	}
	cleanupCancel()
	cancel()
	os.Exit(code)
}

func TestDindSwarmHarnessReady(t *testing.T) {
	if integrationHarness == nil {
		t.Fatal("integration harness was not initialized")
	}
	if integrationHarness.Manager() == "" || len(integrationHarness.Workers()) != 2 {
		t.Fatalf("harness did not create one manager and two workers: manager=%q workers=%v",
			integrationHarness.Manager(), integrationHarness.Workers())
	}
	if integrationHarness.MinIOEndpoint() == "" {
		t.Fatal("harness did not start MinIO")
	}
}

func TestNoopJobRoundTrip(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	secretID, err := integrationHarness.execNode(ctx, integrationHarness.Manager(),
		"sh", "-c", "printf integration-only | docker secret create sb-integration-secret -")
	if err != nil {
		t.Fatalf("create integration secret: %v", err)
	}

	defer func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cleanupCancel()
		if _, err := integrationHarness.execNode(cleanupCtx, integrationHarness.Manager(),
			"docker", "secret", "rm", "sb-integration-secret"); err != nil {
			t.Errorf("remove integration secret: %v", err)
		}
	}()
	node, err := integrationHarness.execNode(ctx, integrationHarness.Workers()[0],
		"docker", "info", "--format", "{{.Name}}")
	if err != nil {
		t.Fatalf("inspect integration worker hostname: %v", err)
	}
	image := os.Getenv("SB_TEST_JOB_IMAGE")
	if image == "" {
		image = testJobImage
	}
	output, err := integrationHarness.RunSBWithDockerSocket(
		ctx, integrationHarness.Manager(), image,
		map[string]string{
			"DOCKER_HOST":       "unix:///var/run/docker.sock",
			"SB_JOB_IMAGE":      image,
			"SB_TEST_SECRET_ID": strings.TrimSpace(string(secretID)),
			"SB_TEST_NODE":      strings.TrimSpace(string(node)),
		},
		"_integration-job-roundtrip",
	)
	if err != nil {
		t.Fatalf("run no-op job round-trip: %v: %s", err, strings.TrimSpace(string(output)))
	}
	if !strings.Contains(string(output), "no-op Swarm job round-trip completed") {
		t.Fatalf("unexpected no-op job output: %s", strings.TrimSpace(string(output)))
	}
	if output, err := integrationHarness.execNode(ctx, integrationHarness.Manager(), "docker", "--config",
		"/tmp/sb-integration-context", "context", "create", "isolated",
		"--docker", "host=unix:///var/run/docker.sock"); err != nil {
		t.Fatalf("create Docker context: %v: %s", err, output)
	}
	output, err = integrationHarness.execNode(ctx, integrationHarness.Manager(), "docker", "run", "--rm", "--pull=never",
		"--label", testLabel+"=true", "--label", runLabel+"="+integrationHarness.runID,
		"--volume", "/var/run/docker.sock:/var/run/docker.sock:ro",
		"--volume", "/tmp/sb-integration-context:/docker-config:ro", "--tmpfs", "/tmp",
		"--env", "DOCKER_CONFIG=/docker-config", "--env", "DOCKER_CONTEXT=isolated",
		"--env", "SB_JOB_IMAGE="+image, "--env", "SB_TEST_SECRET_ID="+strings.TrimSpace(string(secretID)),
		"--env", "SB_TEST_NODE="+strings.TrimSpace(string(node)),
		image, "_integration-job-roundtrip")
	if err != nil || !strings.Contains(string(output), "no-op Swarm job round-trip completed") {
		t.Fatalf("Docker context no-op job round-trip: %v: %s", err, output)
	}
	verifySSHJobRoundTrip(t, ctx, integrationHarness, image,
		strings.TrimSpace(string(secretID)), strings.TrimSpace(string(node)))
}
