//go:build integration

package integrationtest

import (
	"context"
	"strings"
	"testing"
	"time"
)

func verifyScheduledSourceIdentity(
	t *testing.T, parent context.Context, h *Harness, repository string, runDirect func(...string) string,
) {
	t.Helper()
	ctx, cancel := context.WithTimeout(parent, 5*time.Minute)
	defer cancel()
	worker := h.Workers()[0]
	name, err := h.execNode(ctx, worker, "docker", "info", "--format", "{{.Name}}")
	if err != nil {
		t.Fatalf("inspect identity test node: %v: %s", err, name)
	}
	if output, err := h.execNode(ctx, worker, "docker", "volume", "create",
		"--label", "backup.enable=true", "scheduled-identity"); err != nil {
		t.Fatalf("create scheduled identity volume: %v: %s", err, output)
	}
	if output, err := h.execNode(ctx, worker, "sh", "-c",
		"printf real > /var/lib/docker/volumes/scheduled-identity/_data/data && "+
			"mkdir -p /tmp/sb-wrong-source/scheduled-identity/_data /tmp/sb-source-alias && "+
			"printf wrong > /tmp/sb-wrong-source/scheduled-identity/_data/data && "+
			"mount --bind /var/lib/docker/volumes /tmp/sb-source-alias"); err != nil {
		t.Fatalf("prepare scheduled source aliases: %v: %s", err, output)
	}
	holder := h.runID + "-identity-workload"
	if output, err := h.execNode(ctx, worker, "docker", "run", "-d", "--pull=never",
		"--name", holder, "--volume", "scheduled-identity:/data",
		"--entrypoint", "/usr/local/bin/sb-fixture", testJobImage, "hold", "/data"); err != nil {
		t.Fatalf("start identity workload: %v: %s", err, output)
	}
	service := h.runID + "-identity-agent"
	defer func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		_, _ = h.execNode(cleanup, h.Manager(), "docker", "service", "rm", service)
		_, _ = h.execNode(cleanup, worker, "docker", "rm", "-f", holder)
	}()
	args := []string{
		"docker", "service", "create", "--name", service, "--replicas", "1",
		"--constraint", "node.hostname==" + strings.TrimSpace(string(name)),
		"--network", "sb-control", "--network", "sb-s3",
		"--label", "swarm-backup.component=agent", "--container-label", "swarm-backup.component=agent",
		"--env", "SB_REPOSITORY=" + repository, "--env", "SB_S3_BUCKET_LOOKUP=path",
		"--env", "SB_SCHEDULE=* * * * *", "--env", "SB_JITTER=0s",
		"--mount", "type=bind,source=/var/run/docker.sock,target=/var/run/docker.sock,readonly",
		"--mount", "type=bind,source=/tmp/sb-wrong-source,target=/source/volumes,readonly",
		"--mount", "type=bind,source=/proc/1/mountinfo,target=/run/swarm-backup-host-mountinfo,readonly",
		"--mount", "type=tmpfs,destination=/tmp",
	}
	for _, secret := range []string{
		"sb_repo_password", "sb_s3_access_key", "sb_s3_secret_key", "sb_shoutrrr_url", "sb_manager_token",
	} {
		args = append(args, "--secret", secret)
	}
	args = append(args, testRuntimeImage, "agent")
	if output, err := h.execNode(ctx, h.Manager(), args...); err != nil {
		t.Fatalf("create wrong-root scheduled agent: %v: %s", err, output)
	}
	deadline := time.Now().Add(2 * time.Minute)
	for {
		logs, err := h.execNode(ctx, h.Manager(), "docker", "service", "logs", "--raw", service)
		alerts, alertErr := h.execNode(ctx, h.Manager(), "docker", "service", "logs", "--raw", h.runID+"-alerts")
		if err == nil && alertErr == nil && strings.Contains(string(logs), `failed="1"`) &&
			strings.Contains(string(alerts), "volume:scheduled-identity") &&
			strings.Contains(string(alerts), "verify volume source before backup") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("wrong-root scheduled agent did not refuse: %v: %s; alerts: %v: %s", err, logs, alertErr, alerts)
		}
		time.Sleep(time.Second)
	}
	if snapshots := runDirect("snapshots", "volume:scheduled-identity"); len(strings.Split(snapshots, "\n")) != 1 {
		t.Fatalf("wrong-root scheduled agent created a snapshot: %s", snapshots)
	}
	if output, err := h.execNode(ctx, h.Manager(), "docker", "service", "update",
		"--mount-rm", "/source/volumes", service); err != nil {
		t.Fatalf("remove wrong source mount: %v: %s", err, output)
	}
	if output, err := h.execNode(ctx, h.Manager(), "docker", "service", "update",
		"--mount-add", "type=bind,source=/tmp/sb-source-alias,target=/source/volumes,readonly", service); err != nil {
		t.Fatalf("add valid source bind alias: %v: %s", err, output)
	}
	deadline = time.Now().Add(2 * time.Minute)
	for {
		if snapshots := runDirect("snapshots", "volume:scheduled-identity"); len(strings.Split(snapshots, "\n")) > 1 {
			break
		}
		if time.Now().After(deadline) {
			logs, _ := h.execNode(ctx, h.Manager(), "docker", "service", "logs", "--raw", service)
			t.Fatalf("scheduled agent did not back up valid bind alias: %s", logs)
		}
		time.Sleep(3 * time.Second)
	}
}
