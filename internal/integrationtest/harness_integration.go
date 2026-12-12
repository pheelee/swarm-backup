//go:build integration

package integrationtest

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

type Harness struct {
	dockerHost     string
	runID          string
	network        string
	manager        string
	workers        []string
	minio          string
	minioEndpoint  string
	createdNetwork bool
	closed         bool
}

func NewHarness(ctx context.Context) (_ *Harness, returnErr error) {
	host := os.Getenv("SB_TEST_DOCKER_HOST")
	daemonID := os.Getenv("SB_TEST_DAEMON_ID")
	if err := validateHarnessSelection(host, daemonID, os.Getenv("SB_TEST_DIND_CONFIRM")); err != nil {
		return nil, err
	}

	runID, err := randomRunID()
	if err != nil {
		return nil, err
	}
	harness := &Harness{
		dockerHost: host,
		runID:      runID,
		network:    runID + "-net",
		manager:    runID + "-manager",
		workers:    []string{runID + "-worker-1", runID + "-worker-2"},
		minio:      runID + "-minio",
	}
	defer func() {
		if returnErr != nil {
			cleanupCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			if cleanupErr := harness.Close(cleanupCtx); cleanupErr != nil {
				returnErr = errors.Join(returnErr, fmt.Errorf("clean up failed harness: %w", cleanupErr))
			}
		}
	}()

	identity, err := harness.outer(ctx, "info", "--format", "{{.ID}}|{{.Swarm.LocalNodeState}}|{{json .SecurityOptions}}")
	if err != nil {
		return nil, fmt.Errorf("inspect selected Docker daemon: %w", err)
	}
	if err := validateDockerDaemonInfo(identity, daemonID); err != nil {
		return nil, err
	}

	harness.createdNetwork = true
	if _, err := harness.outer(ctx,
		"network", "create", "--driver", "bridge", "--internal",
		"--label", testLabel+"=true", "--label", runLabel+"="+runID, harness.network,
	); err != nil {
		return nil, fmt.Errorf("create isolated integration network: %w", err)
	}

	if err := harness.startDind(ctx, harness.manager); err != nil {
		return nil, err
	}
	for _, worker := range harness.workers {
		if err := harness.startDind(ctx, worker); err != nil {
			return nil, err
		}
	}
	managerIP, err := harness.containerIP(ctx, harness.manager)
	if err != nil {
		return nil, err
	}
	if _, err := harness.execNode(ctx, harness.manager,
		"docker", "swarm", "init",
		"--advertise-addr", managerIP,
		"--listen-addr", managerIP+":2377",
		"--default-addr-pool", "10.221.0.0/16",
		"--default-addr-pool-mask-length", "24",
	); err != nil {
		return nil, fmt.Errorf("initialize test Swarm: %w", err)
	}
	tokenOutput, err := harness.execNode(ctx, harness.manager, "docker", "swarm", "join-token", "-q", "worker")
	if err != nil {
		return nil, fmt.Errorf("get test worker token: %w", err)
	}
	token := strings.TrimSpace(string(tokenOutput))
	for _, worker := range harness.workers {
		if _, err := harness.execNode(ctx, worker,
			"docker", "swarm", "join", "--token", token, managerIP+":2377",
		); err != nil {
			return nil, fmt.Errorf("join test worker %s to Swarm: %w", worker, err)
		}
	}
	if err := harness.waitForSwarm(ctx); err != nil {
		return nil, err
	}
	if err := harness.startMinIO(ctx); err != nil {
		return nil, err
	}
	if images := splitImages(os.Getenv("SB_TEST_IMAGES")); len(images) > 0 {
		if err := harness.LoadImages(ctx, images...); err != nil {
			return nil, err
		}
	}
	return harness, nil
}

func (h *Harness) LoadImages(ctx context.Context, images ...string) error {
	if len(images) == 0 {
		return errors.New("at least one image is required")
	}
	if _, err := h.outer(ctx, append([]string{"image", "inspect"}, images...)...); err != nil {
		return fmt.Errorf("inspect local test images: %w", err)
	}
	for _, node := range append([]string{h.manager}, h.workers...) {
		if err := h.loadImagesOnNode(ctx, node, images); err != nil {
			return fmt.Errorf("load test images on %s: %w", node, err)
		}
		if _, err := h.execNode(ctx, node, append([]string{"docker", "image", "inspect"}, images...)...); err != nil {
			return fmt.Errorf("verify test images on %s: %w", node, err)
		}
	}
	return nil
}

func (h *Harness) DeployStack(ctx context.Context, stack, composeFile string, env map[string]string) error {
	if !validStackName(stack) {
		return fmt.Errorf("invalid stack name %q", stack)
	}
	stack = h.runID + "-" + stack
	source, err := filepath.Abs(composeFile)
	if err != nil {
		return fmt.Errorf("resolve stack file: %w", err)
	}
	if info, err := os.Stat(source); err != nil || !info.Mode().IsRegular() {
		if err != nil {
			return fmt.Errorf("inspect stack file: %w", err)
		}
		return errors.New("stack file must be a regular file")
	}
	destination := "/tmp/" + h.runID + "-stack.yml"
	if _, err := h.outer(ctx, "cp", source, h.manager+":"+destination); err != nil {
		return fmt.Errorf("copy stack file into test manager: %w", err)
	}
	args := []string{"env"}
	keys := make([]string, 0, len(env))
	for key := range env {
		if !validEnvName(key) {
			return fmt.Errorf("invalid stack environment variable name %q", key)
		}
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		args = append(args, key+"="+env[key])
	}
	args = append(args, "docker", "stack", "deploy", "--compose-file", destination, stack)
	if _, err := h.execNode(ctx, h.manager, args...); err != nil {
		return fmt.Errorf("deploy test stack %q: %w", stack, err)
	}
	return nil
}

func (h *Harness) RemoveStack(ctx context.Context, stack string) error {
	if !validStackName(stack) {
		return fmt.Errorf("invalid stack name %q", stack)
	}
	stack = h.runID + "-" + stack
	if _, err := h.execNode(ctx, h.manager, "docker", "stack", "rm", stack); err != nil {
		return fmt.Errorf("remove test stack %q: %w", stack, err)
	}
	return nil
}

func (h *Harness) RunSB(ctx context.Context, node, network, image string, env map[string]string, args ...string) ([]byte, error) {
	return h.runSB(ctx, node, network, image, env, false, args...)
}

func (h *Harness) RunSBWithDockerSocket(
	ctx context.Context,
	node, image string,
	env map[string]string,
	args ...string,
) ([]byte, error) {
	return h.runSB(ctx, node, "", image, env, true, args...)
}

func (h *Harness) runSB(
	ctx context.Context,
	node, network, image string,
	env map[string]string,
	mountDockerSocket bool,
	args ...string,
) ([]byte, error) {
	if !h.ownsNode(node) {
		return nil, fmt.Errorf("node %q does not belong to this test harness", node)
	}
	if image == "" {
		return nil, errors.New("test image is required")
	}
	runArgs := []string{
		"docker", "run", "--rm", "--pull=never",
		"--label", testLabel + "=true",
		"--label", runLabel + "=" + h.runID,
		"--tmpfs", "/tmp",
	}
	if network != "" {
		runArgs = append(runArgs, "--network", network)
	}
	if mountDockerSocket {
		runArgs = append(runArgs, "--volume", "/var/run/docker.sock:/var/run/docker.sock:ro")
	}
	envKeys := make([]string, 0, len(env))
	for key := range env {
		if !validEnvName(key) {
			return nil, fmt.Errorf("invalid environment variable name %q", key)
		}
		envKeys = append(envKeys, key)
	}
	sort.Strings(envKeys)
	for _, key := range envKeys {
		runArgs = append(runArgs, "--env", key+"="+env[key])
	}
	runArgs = append(runArgs, image)
	runArgs = append(runArgs, args...)
	return h.execNode(ctx, node, runArgs...)
}

func (h *Harness) Manager() string {
	return h.manager
}

func (h *Harness) Workers() []string {
	return append([]string(nil), h.workers...)
}

func (h *Harness) MinIOEndpoint() string {
	return h.minioEndpoint
}

func (h *Harness) MinIOCredentials() (string, string) {
	return "sb-integration-access-id", "sbtest-password-for-disposable-tests"
}

func (h *Harness) Close(ctx context.Context) error {
	if h.closed {
		return nil
	}
	if !h.createdNetwork {
		h.closed = true
		return nil
	}
	var cleanupErrors []error
	containerOutput, err := h.outer(ctx, "ps", "--all", "--quiet",
		"--filter", "label="+testLabel+"=true",
		"--filter", "label="+runLabel+"="+h.runID,
	)
	if err != nil {
		cleanupErrors = append(cleanupErrors, fmt.Errorf("list test containers for cleanup: %w", err))
	} else {
		for _, container := range strings.Fields(string(containerOutput)) {
			label, err := h.outer(ctx, "inspect", "--format", "{{index .Config.Labels \""+testLabel+"\"}}|{{index .Config.Labels \""+runLabel+"\"}}", container)
			if err != nil {
				if !isMissingResource(err) {
					cleanupErrors = append(cleanupErrors, err)
				}
				continue
			}
			if strings.TrimSpace(string(label)) != "true|"+h.runID {
				cleanupErrors = append(cleanupErrors, fmt.Errorf("refusing to remove container %q with unexpected ownership labels", container))
				continue
			}
			if _, err := h.outer(ctx, "rm", "--force", "--volumes", container); err != nil {
				cleanupErrors = append(cleanupErrors, fmt.Errorf("remove test container %q: %w", container, err))
			}
		}
	}
	if h.createdNetwork {
		label, err := h.outer(ctx, "network", "inspect", "--format", "{{index .Labels \""+testLabel+"\"}}|{{index .Labels \""+runLabel+"\"}}", h.network)
		if err != nil {
			if !isMissingResource(err) {
				cleanupErrors = append(cleanupErrors, err)
			}
		} else if strings.TrimSpace(string(label)) != "true|"+h.runID {
			cleanupErrors = append(cleanupErrors, fmt.Errorf("refusing to remove network %q with unexpected ownership labels", h.network))
		} else if _, err := h.outer(ctx, "network", "rm", h.network); err != nil {
			cleanupErrors = append(cleanupErrors, fmt.Errorf("remove test network %q: %w", h.network, err))
		}
	}
	if err := errors.Join(cleanupErrors...); err != nil {
		return err
	}
	h.closed = true
	return nil
}

func (h *Harness) startDind(ctx context.Context, name string) error {
	_, err := h.outer(ctx, dindRunArgs(name, h.network, h.runID)...)
	if err != nil {
		return fmt.Errorf("start privileged DinD node %q: %w", name, err)
	}
	deadline := time.Now().Add(90 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := h.execNode(ctx, name, "docker", "info"); err == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
	logs, _ := h.outer(ctx, "logs", "--tail", "40", name)
	return fmt.Errorf("DinD node %q did not become ready: %s", name, strings.TrimSpace(string(logs)))
}

func (h *Harness) startMinIO(ctx context.Context) error {
	if _, err := h.outer(ctx,
		"run", "--detach",
		"--name", h.minio,
		"--label", testLabel+"=true",
		"--label", runLabel+"="+h.runID,
		"--network", h.network,
		"--network-alias", "minio",
		"--env", "MINIO_ROOT_USER=sb-integration-access-id",
		"--env", "MINIO_ROOT_PASSWORD=sbtest-password-for-disposable-tests",
		minioImage, "server", "/data", "--console-address", ":9001",
	); err != nil {
		return fmt.Errorf("start MinIO: %w", err)
	}
	_, err := h.outer(ctx,
		"run", "--rm",
		"--label", testLabel+"=true",
		"--label", runLabel+"="+h.runID,
		"--network", h.network, curlImage,
		"--fail", "--silent", "--show-error",
		"--retry", "60", "--retry-connrefused", "--retry-delay", "1",
		"http://minio:9000/minio/health/ready",
	)
	if err != nil {
		logs, _ := h.outer(ctx, "logs", "--tail", "40", h.minio)
		return fmt.Errorf("MinIO did not become ready: %w: %s", err, strings.TrimSpace(string(logs)))
	}
	ip, err := h.containerIP(ctx, h.minio)
	if err != nil {
		return err
	}
	h.minioEndpoint = "http://" + ip + ":9000"
	return nil
}

func (h *Harness) waitForSwarm(ctx context.Context) error {
	deadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		output, err := h.execNode(ctx, h.manager, "docker", "node", "ls", "--format", "{{.Status}}|{{.ManagerStatus}}")
		if err == nil {
			ready := strings.Count(string(output), "Ready|") == 3
			leader := strings.Contains(string(output), "Ready|Leader")
			if ready && leader {
				return nil
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
	nodes, _ := h.execNode(ctx, h.manager, "docker", "node", "ls", "--format", "{{.ID}} {{.Hostname}} {{.Status}} {{.ManagerStatus}}")
	return fmt.Errorf("test Swarm did not reach three Ready nodes: %s", strings.TrimSpace(string(nodes)))
}

func (h *Harness) containerIP(ctx context.Context, name string) (string, error) {
	output, err := h.outer(ctx, "inspect", "--format", "{{with index .NetworkSettings.Networks \""+h.network+"\"}}{{.IPAddress}}{{end}}", name)
	if err != nil {
		return "", fmt.Errorf("inspect container IP for %q: %w", name, err)
	}
	ip := strings.TrimSpace(string(output))
	if ip == "" {
		return "", fmt.Errorf("container %q has no address on integration network", name)
	}
	return ip, nil
}

func (h *Harness) loadImagesOnNode(ctx context.Context, node string, images []string) (returnErr error) {
	archive, err := os.CreateTemp("", "swarm-backup-integration-images-*.tar")
	if err != nil {
		return fmt.Errorf("create temporary image archive: %w", err)
	}
	defer func() {
		if err := archive.Close(); err != nil {
			returnErr = errors.Join(returnErr, fmt.Errorf("close temporary image archive: %w", err))
		}
		if err := os.Remove(archive.Name()); err != nil {
			returnErr = errors.Join(returnErr, fmt.Errorf("remove temporary image archive: %w", err))
		}
	}()
	saveArgs := append([]string{"--host", h.dockerHost, "save"}, images...)
	save := exec.CommandContext(ctx, "docker", saveArgs...)
	save.Stdout = archive
	save.Env = cleanDockerEnv()
	var saveError bytes.Buffer
	save.Stderr = &saveError
	if err := save.Run(); err != nil {
		return fmt.Errorf("save images: %w: %s", err, strings.TrimSpace(saveError.String()))
	}
	if _, err := archive.Seek(0, 0); err != nil {
		return fmt.Errorf("rewind temporary image archive: %w", err)
	}
	command := exec.CommandContext(ctx, "docker", "--host", h.dockerHost, "exec", "-i", node, "docker", "load")
	command.Stdin = archive
	command.Env = cleanDockerEnv()
	result, err := command.CombinedOutput()
	if err != nil {
		return fmt.Errorf("load images: %w: %s", err, strings.TrimSpace(string(result)))
	}
	return nil
}

func (h *Harness) ownsNode(node string) bool {
	if node == h.manager {
		return true
	}
	for _, worker := range h.workers {
		if node == worker {
			return true
		}
	}
	return false
}

func (h *Harness) outer(ctx context.Context, args ...string) ([]byte, error) {
	commandArgs := append([]string{"--host", h.dockerHost}, args...)
	command := exec.CommandContext(ctx, "docker", commandArgs...)
	command.Env = cleanDockerEnv()
	output, err := command.CombinedOutput()
	if err != nil {
		return output, fmt.Errorf("docker %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(string(output)))
	}
	return output, nil
}

func (h *Harness) execNode(ctx context.Context, node string, args ...string) ([]byte, error) {
	return h.outer(ctx, append([]string{"exec", node}, args...)...)
}

func cleanDockerEnv() []string {
	var env []string
	for _, item := range os.Environ() {
		if !strings.HasPrefix(item, "DOCKER_HOST=") &&
			!strings.HasPrefix(item, "DOCKER_CONTEXT=") &&
			!strings.HasPrefix(item, "DOCKER_TLS_VERIFY=") &&
			!strings.HasPrefix(item, "DOCKER_CERT_PATH=") {
			env = append(env, item)
		}
	}
	return env
}

func splitImages(value string) []string {
	var images []string
	for _, image := range strings.Split(value, ",") {
		if image = strings.TrimSpace(image); image != "" {
			images = append(images, image)
		}
	}
	return images
}

func validStackName(name string) bool {
	if name == "" || name[0] < 'a' || name[0] > 'z' {
		return false
	}
	for _, character := range name {
		if (character < 'a' || character > 'z') &&
			(character < '0' || character > '9') &&
			character != '_' && character != '-' {
			return false
		}
	}
	return true
}

func validEnvName(name string) bool {
	if name == "" {
		return false
	}
	for i, character := range name {
		if (character < 'a' || character > 'z') &&
			(character < 'A' || character > 'Z') &&
			character != '_' &&
			(i == 0 || character < '0' || character > '9') {
			return false
		}
	}
	return true
}

func isMissingResource(err error) bool {
	return err != nil && (strings.Contains(err.Error(), "No such container") ||
		strings.Contains(err.Error(), "No such network"))
}

func randomRunID() (string, error) {
	var random [8]byte
	if _, err := rand.Read(random[:]); err != nil {
		return "", fmt.Errorf("generate unique harness ID: %w", err)
	}
	return fmt.Sprintf("sb-it-%d-%s", os.Getpid(), hex.EncodeToString(random[:])), nil
}
