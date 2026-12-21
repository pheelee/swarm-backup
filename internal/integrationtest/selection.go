package integrationtest

import (
	"errors"
	"net/url"
	"path/filepath"
	"strings"
)

const (
	dindImage        = "docker:29.10.2-dind"
	rustfsImage      = "rustfs/rustfs:1.0.7@sha256:69bd3c4d8d79b74723bfd68c9fbd9085155d4d4b44a5a136d87502f3075cc68c"
	curlImage        = "curlimages/curl:8.24.0"
	testJobImage     = "swarm-backup:integration"
	testRuntimeImage = "swarm-backup:integration-runtime"
	testManagerImage = "swarm-backup:integration-manager"
	dindConfirmation = "I_CONFIRM_THIS_IS_AN_ISOLATED_TEST_DAEMON"
	testLabel        = "com.pheelee.swarm-backup.integration"
	runLabel         = "com.pheelee.swarm-backup.integration-run"
)

func validateHarnessSelection(host, daemonID, confirmation string) error {
	if !strings.HasPrefix(host, "unix:///") || strings.ContainsAny(host, "\r\n") {
		return errors.New("set SB_TEST_DOCKER_HOST to an isolated Unix Docker socket")
	}
	parsed, err := url.Parse(host)
	if err != nil || parsed.Scheme != "unix" || parsed.Host != "" ||
		!filepath.IsAbs(parsed.Path) || parsed.RawQuery != "" ||
		parsed.Fragment != "" || parsed.User != nil {
		return errors.New("SB_TEST_DOCKER_HOST must be an absolute Unix socket URL")
	}
	if strings.TrimSpace(daemonID) == "" || strings.ContainsAny(daemonID, "|\r\n") {
		return errors.New("set SB_TEST_DAEMON_ID to the selected daemon's exact ID")
	}
	if confirmation != dindConfirmation {
		return errors.New("confirm the selected daemon is disposable and isolated before starting privileged DinD")
	}
	return nil
}

func validateDockerDaemonInfo(output []byte, expectedID string) error {
	fields := strings.SplitN(strings.TrimSpace(string(output)), "|", 3)
	if len(fields) != 3 || fields[0] == "" {
		return errors.New("selected Docker daemon returned incomplete identity information")
	}
	if fields[0] != expectedID {
		return errors.New("selected Docker daemon ID does not match SB_TEST_DAEMON_ID")
	}
	if fields[1] != "inactive" {
		return errors.New("refusing a Docker daemon that participates in a Swarm")
	}
	if strings.Contains(strings.ToLower(fields[2]), "rootless") {
		return errors.New("selected Docker daemon is rootless; privileged DinD requires an isolated rootful test daemon")
	}
	return nil
}

func dindRunArgs(name, network, runID string) []string {
	return []string{
		"run", "--detach",
		"--name", name,
		"--label", testLabel + "=true",
		"--label", runLabel + "=" + runID,
		"--network", network,
		"--network-alias", name,
		"--privileged",
		"--tmpfs", "/run",
		"--entrypoint", "dockerd",
		dindImage,
		"--host=unix:///var/run/docker.sock",
		"--storage-driver=vfs",
	}
}
