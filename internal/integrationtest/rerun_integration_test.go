//go:build integration

package integrationtest

import (
	"context"
	"strings"
	"testing"
	"time"
)

func verifyInterruptedBackupRerun(
	t *testing.T, ctx context.Context, h *Harness, nodeName, repository string,
	env map[string]string, runDirect func(...string) string,
) {
	t.Helper()
	const volume = "rerun-backup"
	const marker = "/var/lib/docker/volumes/.swarm-backup-test-pause-backup"
	if output, err := h.execNode(ctx, h.Manager(), "docker", "volume", "create",
		"--label", "backup.enable=true", volume); err != nil {
		t.Fatalf("create rerun backup volume: %v: %s", err, output)
	}
	if output, err := h.execNode(ctx, h.Manager(), "sh", "-c",
		"printf original > /var/lib/docker/volumes/rerun-backup/_data/data && "+
			"printf rerun-backup > "+marker); err != nil {
		t.Fatalf("prepare interrupted backup: %v: %s", err, output)
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		_, _ = h.execNode(cleanup, h.Manager(), "rm", "-f", marker)
	}()
	jobEnv := make(map[string]string, len(env))
	for key, value := range env {
		jobEnv[key] = value
	}
	jobEnv["SB_JOB_IMAGE"] = testJobImage
	type backupResult struct {
		output []byte
		err    error
	}
	done := make(chan backupResult, 1)
	go func() {
		output, err := h.RunSBWithDockerSocket(ctx, h.Manager(), testRuntimeImage, jobEnv,
			"backup", "now", "--node", nodeName, "--target", "volume:"+volume, "--include-inactive")
		done <- backupResult{output, err}
	}()
	deadline := time.Now().Add(2 * time.Minute)
	for {
		if snapshots := runDirect("snapshots", "volume:"+volume); len(strings.Split(snapshots, "\n")) == 2 {
			break
		}
		select {
		case result := <-done:
			t.Fatalf("backup exited before interruption: %v: %s", result.err, result.output)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("backup did not reach the post-snapshot interruption point")
		}
		time.Sleep(time.Second)
	}
	containers, err := h.execNode(ctx, h.Manager(), "docker", "ps", "-q",
		"--filter", "label=swarm-backup.component=job")
	if err != nil {
		t.Fatalf("find backup job: %v: %s", err, containers)
	}
	var job string
	for _, id := range strings.Fields(string(containers)) {
		args, inspectErr := h.execNode(ctx, h.Manager(), "docker", "inspect", "--format", "{{json .Args}}", id)
		if inspectErr == nil && strings.Contains(string(args), "volume:"+volume) {
			if job != "" {
				t.Fatal("multiple matching backup jobs")
			}
			job = id
		}
	}
	if job == "" {
		t.Fatalf("could not identify paused backup job: %s", containers)
	}
	if output, err := h.execNode(ctx, h.Manager(), "docker", "kill", job); err != nil {
		t.Fatalf("interrupt backup job: %v: %s", err, output)
	}
	if output, err := h.execNode(ctx, h.Manager(), "rm", "-f", marker); err != nil {
		t.Fatalf("release backup marker: %v: %s", err, output)
	}
	select {
	case result := <-done:
		if result.err == nil {
			t.Fatalf("interrupted backup reported success: %s", result.output)
		}
	case <-time.After(60 * time.Second):
		t.Fatal("interrupted backup command did not finish")
	}
	services, err := h.execNode(ctx, h.Manager(), "docker", "service", "ls", "-q",
		"--filter", "label=swarm-backup.component=job")
	if err != nil {
		t.Fatalf("inspect interrupted job cleanup: %v: %s", err, services)
	}
	for _, id := range strings.Fields(string(services)) {
		args, inspectErr := h.execNode(ctx, h.Manager(), "docker", "service", "inspect",
			"--format", "{{json .Spec.TaskTemplate.ContainerSpec.Args}}", id)
		if inspectErr == nil && strings.Contains(string(args), "volume:"+volume) {
			t.Fatalf("interrupted backup left its job service behind: %s", id)
		}
	}
	if output, err := h.RunSBWithDockerSocket(ctx, h.Manager(), testRuntimeImage, env,
		"backup", "now", "--node", nodeName, "--target", "volume:"+volume, "--include-inactive"); err != nil ||
		!strings.Contains(string(output), "succeeded=1") {
		t.Fatalf("rerun backup failed: %v: %s", err, output)
	}
	snapshots := strings.Split(runDirect("snapshots", "volume:"+volume), "\n")
	if len(snapshots) != 3 {
		t.Fatalf("interrupted and retried backups did not retain both snapshots: %v", snapshots)
	}
	id := strings.Fields(snapshots[1])[0]
	resticClient := integrationRestic{h: h, repository: repository}
	result, err := resticClient.Run(ctx, "dump", id, "/source/volumes/"+volume+"/_data/data")
	if err != nil || string(result.Stdout) != "original" {
		t.Fatalf("rerun snapshot is corrupt: %v: %s", err, result.Stdout)
	}
}
