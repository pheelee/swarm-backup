package main

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func TestBackupStackInvariants(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "..", "backup-stack.yml"))
	if err != nil {
		t.Fatal(err)
	}
	stack := string(data)
	managerStart := strings.Index(stack, "  manager:")
	agentStart := strings.Index(stack, "\n  agent:")
	if managerStart < 0 || agentStart < 0 || agentStart <= managerStart {
		t.Fatal("backup-stack.yml is missing manager or agent service")
	}
	if strings.Contains(stack, "\n  ui:") || strings.Contains(stack, "\n  prune:") {
		t.Fatal("backup-stack.yml must define only manager and agent services")
	}
	mgr := stack[managerStart:agentStart]
	for _, required := range []string{
		"${SB_IMAGE:?", `command: ["manager"]`, "65532:", "read_only: true", "- ALL",
		"node.role == manager", "/var/run/docker.sock", "- sb-manager",
		"SB_OIDC_ISSUER", "SB_OIDC_CLIENT_ID", "SB_OIDC_REDIRECT_URL", "sb_oidc_client_secret",
		"SB_CHECK_STATUS_FILE: /var/lib/swarm-backup/data-check.json",
		"sb_repo_password", "sb_s3_access_key", "sb_s3_secret_key", "sb_shoutrrr_url", "sb_manager_token",
	} {
		if !strings.Contains(mgr, required) {
			t.Errorf("manager service is missing %q", required)
		}
	}
	agt := stack[agentStart:]
	for _, required := range []string{
		"${SB_IMAGE:?", `command: ["agent"]`, "mode: global", "read_only: true", "- ALL",
		"target: /source/volumes\n        read_only: true",
		"target: /target/volumes",
		"source: /proc/1/mountinfo",
		"DAC_READ_SEARCH", "SETFCAP",
	} {
		if !strings.Contains(agt, required) {
			t.Errorf("agent service is missing %q", required)
		}
	}

	// Docker CLI's `docker stack` template parser misparses hyphens inside ${VAR:?err}
	// error messages (e.g. "swarm-backup"), causing the expression to evaluate to the
	// trailing text even when VAR is set.
	re := regexp.MustCompile(`\$\{[A-Za-z0-9_]+:\?([^}]+)\}`)
	for _, match := range re.FindAllStringSubmatch(stack, -1) {
		if strings.Contains(match[1], "-") {
			t.Errorf("placeholder %q contains '-' in error message, which breaks docker stack interpolation", match[0])
		}
	}
}
