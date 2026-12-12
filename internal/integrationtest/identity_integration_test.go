//go:build integration

package integrationtest

import (
	"context"
	"strings"
	"testing"
	"time"
)

func verifyPostBackupMismatch(
	t *testing.T, ctx context.Context, h *Harness, nodeName string,
	env map[string]string, runDirect func(...string) string,
) {
	t.Helper()
	const volume = "identity-mismatch"
	if output, err := h.execNode(ctx, h.Manager(), "docker", "volume", "create",
		"--label", "backup.enable=true", volume); err != nil {
		t.Fatalf("create identity test volume: %v: %s", err, output)
	}
	const marker = "/var/lib/docker/volumes/.swarm-backup-test-pause-backup"
	if output, err := h.execNode(ctx, h.Manager(), "sh", "-c",
		"printf original > /var/lib/docker/volumes/identity-mismatch/_data/data && "+
			"printf identity-mismatch > /var/lib/docker/volumes/.swarm-backup-test-pause-backup"); err != nil {
		t.Fatalf("prepare identity mismatch: %v: %s", err, output)
	}
	cleanup := func() {
		t.Helper()
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		if output, err := h.execNode(cleanupCtx, h.Manager(), "sh", "-c",
			"rm -f /var/lib/docker/volumes/.swarm-backup-test-pause-backup; "+
				"if [ -d /var/lib/docker/volumes/identity-mismatch/_data-test-original ]; then "+
				"rmdir /var/lib/docker/volumes/identity-mismatch/_data && "+
				"mv /var/lib/docker/volumes/identity-mismatch/_data-test-original /var/lib/docker/volumes/identity-mismatch/_data; fi"); err != nil {
			t.Errorf("restore identity test source: %v: %s", err, output)
		}
	}
	defer cleanup()
	testEnv := make(map[string]string, len(env))
	for key, value := range env {
		testEnv[key] = value
	}
	testEnv["SB_JOB_IMAGE"] = testJobImage
	type backupResult struct {
		output []byte
		err    error
	}
	done := make(chan backupResult, 1)
	go func() {
		output, err := h.RunSBWithDockerSocket(ctx, h.Manager(), testRuntimeImage, testEnv,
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
			t.Fatalf("backup exited before identity injection: %v: %s", result.err, result.output)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("backup did not create its snapshot before identity injection")
		}
		time.Sleep(time.Second)
	}
	if output, err := h.execNode(ctx, h.Manager(), "sh", "-c",
		"mv /var/lib/docker/volumes/identity-mismatch/_data /var/lib/docker/volumes/identity-mismatch/_data-test-original && "+
			"mkdir /var/lib/docker/volumes/identity-mismatch/_data && rm -f "+marker); err != nil {
		t.Fatalf("replace identity test source: %v: %s", err, output)
	}
	select {
	case result := <-done:
		if result.err == nil || !strings.Contains(string(result.output), "source changed after backup") {
			t.Fatalf("source mismatch was not refused: %v: %s", result.err, result.output)
		}
	case <-time.After(2 * time.Minute):
		t.Fatal("backup did not finish after source replacement")
	}
	if snapshots := runDirect("snapshots", "volume:"+volume); len(strings.Split(snapshots, "\n")) != 1 {
		t.Fatalf("source mismatch left a snapshot: %s", snapshots)
	}
}
