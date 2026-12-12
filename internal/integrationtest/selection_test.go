package integrationtest

import (
	"strings"
	"testing"
)

func TestValidateHarnessSelection(t *testing.T) {
	tests := []struct {
		name         string
		host         string
		daemonID     string
		confirmation string
		wantErr      bool
	}{
		{
			name: "explicit isolated Unix daemon",
			host: "unix:///tmp/test-docker.sock", daemonID: "daemon-id",
			confirmation: dindConfirmation,
		},
		{
			name: "remote TCP daemon",
			host: "tcp://localhost:2375", daemonID: "daemon-id",
			confirmation: dindConfirmation, wantErr: true,
		},
		{
			name: "Unix URL without socket path",
			host: "unix://", daemonID: "daemon-id",
			confirmation: dindConfirmation, wantErr: true,
		},
		{
			name: "Unix URL with query",
			host: "unix:///tmp/test-docker.sock?context=production", daemonID: "daemon-id",
			confirmation: dindConfirmation, wantErr: true,
		},
		{
			name:         "missing daemon identity",
			host:         "unix:///tmp/test-docker.sock",
			confirmation: dindConfirmation, wantErr: true,
		},
		{
			name: "missing confirmation",
			host: "unix:///tmp/test-docker.sock", daemonID: "daemon-id",
			wantErr: true,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			err := validateHarnessSelection(test.host, test.daemonID, test.confirmation)
			if (err != nil) != test.wantErr {
				t.Fatalf("validateHarnessSelection() error = %v, wantErr %t", err, test.wantErr)
			}
		})
	}
}

func TestValidateDockerDaemonInfo(t *testing.T) {
	tests := []struct {
		name       string
		output     string
		expectedID string
		wantErr    bool
	}{
		{name: "isolated rootful daemon", output: "daemon-id|inactive|[name=seccomp,profile=builtin]", expectedID: "daemon-id"},
		{name: "daemon ID mismatch", output: "other-id|inactive|[]", expectedID: "daemon-id", wantErr: true},
		{name: "active Swarm", output: "daemon-id|active|[]", expectedID: "daemon-id", wantErr: true},
		{name: "rootless daemon", output: "daemon-id|inactive|[name=rootless]", expectedID: "daemon-id", wantErr: true},
		{name: "incomplete daemon data", output: "daemon-id|inactive", expectedID: "daemon-id", wantErr: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			err := validateDockerDaemonInfo([]byte(test.output), test.expectedID)
			if (err != nil) != test.wantErr {
				t.Fatalf("validateDockerDaemonInfo() error = %v, wantErr %t", err, test.wantErr)
			}
		})
	}
}

func TestDindNodesUseOnlyTheirLocalUnixSockets(t *testing.T) {
	args := dindRunArgs("node", "test-network", "test-run")
	joined := strings.Join(args, " ")
	if !strings.Contains(joined, "--privileged") ||
		!strings.Contains(joined, "--label "+testLabel+"=true") ||
		!strings.Contains(joined, "--label "+runLabel+"=test-run") {
		t.Fatalf("DinD nodes lack required isolation labels or privileges: %v", args)
	}
	if strings.Contains(joined, "tcp://") ||
		!strings.Contains(joined, "--host=unix:///var/run/docker.sock") {
		t.Fatalf("nested Docker daemon is not restricted to its local Unix socket: %v", args)
	}
	for _, arg := range args {
		if arg == "--mount" || arg == "-v" || arg == "--volume" {
			t.Fatalf("DinD node must not mount a host path or socket: %v", args)
		}
	}
}
