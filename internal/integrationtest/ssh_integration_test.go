//go:build integration

package integrationtest

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
)

func verifySSHJobRoundTrip(t *testing.T, ctx context.Context, h *Harness, image, secretID, node string) {
	t.Helper()
	helper := h.runID + "-ssh-packages"
	if output, err := h.outer(ctx, "create", "--name", helper, "--label", testLabel+"=true",
		"--label", runLabel+"="+h.runID, "--entrypoint", "sh", dindImage, "-c",
		"apk update && mkdir /tmp/sb-ssh-apks && apk fetch --recursive --output /tmp/sb-ssh-apks openssh-server openssh-client-default libssl3 openssl && test -f /tmp/sb-ssh-apks/openssh-server-9.9_p2-r1.apk"); err != nil {
		t.Fatalf("create SSH package helper: %v: %s", err, output)
	}
	defer func() {
		_, _ = h.outer(context.Background(), "rm", "-f", helper)
	}()
	if output, err := h.outer(ctx, "start", "-a", helper); err != nil {
		t.Fatalf("fetch pinned SSH packages: %v: %s", err, output)
	}
	dir := t.TempDir()
	if output, err := h.outer(ctx, "cp", helper+":/tmp/sb-ssh-apks", dir); err != nil {
		t.Fatalf("copy SSH packages from helper: %v: %s", err, output)
	}
	if output, err := h.outer(ctx, "cp", filepath.Join(dir, "sb-ssh-apks"), h.Manager()+":/tmp/"); err != nil {
		t.Fatalf("copy SSH packages to isolated manager: %v: %s", err, output)
	}
	setup := `set -eu
apk add --no-network --no-cache /tmp/sb-ssh-apks/*.apk
mkdir -p /run/sshd /tmp/sb-test-ssh /root/.ssh
chmod 700 /root/.ssh
ssh-keygen -q -t ed25519 -N '' -f /tmp/sb-test-ssh/host
ssh-keygen -q -t ed25519 -N '' -f /root/.ssh/sb-integration
cp /root/.ssh/sb-integration.pub /tmp/sb-test-ssh/authorized_keys
printf 'root:disposable-test-only\n' | chpasswd
printf '%s\n' 'Host 127.0.0.1' '  IdentityFile /root/.ssh/sb-integration' '  StrictHostKeyChecking no' '  UserKnownHostsFile /dev/null' '  LogLevel ERROR' > /root/.ssh/config
printf '%s\n' 'Port 3222' 'ListenAddress 127.0.0.1' 'HostKey /tmp/sb-test-ssh/host' 'PidFile /tmp/sb-test-ssh/sshd.pid' 'AuthorizedKeysFile /tmp/sb-test-ssh/authorized_keys' 'PermitRootLogin yes' 'PasswordAuthentication no' 'StrictModes no' 'SetEnv PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin' > /tmp/sb-test-ssh/sshd_config
/usr/sbin/sshd -t -f /tmp/sb-test-ssh/sshd_config
docker create --name sb-test-ssh-image "$1"
docker cp sb-test-ssh-image:/usr/local/bin/sb /tmp/sb-test-ssh/sb
docker rm sb-test-ssh-image`
	if output, err := h.execNode(ctx, h.Manager(), "sh", "-c", setup, "sh", image); err != nil {
		t.Fatalf("prepare isolated SSH manager: %v: %s", err, output)
	}
	if output, err := h.outer(ctx, "exec", "-d", h.Manager(),
		"/usr/sbin/sshd", "-D", "-e", "-f", "/tmp/sb-test-ssh/sshd_config"); err != nil {
		t.Fatalf("start isolated SSH server: %v: %s", err, output)
	}
	if output, err := h.execNode(ctx, h.Manager(), "ssh", "-p", "3222", "root@127.0.0.1",
		"docker", "info", "--format", "{{.Swarm.LocalNodeState}}"); err != nil ||
		strings.TrimSpace(string(output)) != "active" {
		t.Fatalf("isolated SSH server is not ready: %v: %s", err, output)
	}
	output, err := h.execNode(ctx, h.Manager(), "env",
		"DOCKER_HOST=ssh://root@127.0.0.1:3222", "SB_JOB_IMAGE="+image,
		"SB_TEST_SECRET_ID="+secretID, "SB_TEST_NODE="+node,
		"/tmp/sb-test-ssh/sb", "_integration-job-roundtrip")
	if err != nil || !strings.Contains(string(output), "no-op Swarm job round-trip completed") {
		t.Fatalf("SSH no-op job round-trip: %v: %s", err, output)
	}
}
