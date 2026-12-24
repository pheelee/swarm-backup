package main

import (
	"fmt"
	"os"
	"strings"
)

func main() {
	text, err := os.ReadFile("backup-stack.yml")
	if err != nil {
		fmt.Fprintf(os.Stderr, "read backup-stack.yml: %v\n", err)
		os.Exit(1)
	}
	stack := string(text)
	uiStart := strings.Index(stack, "  ui:")
	managerStart := strings.Index(stack[uiStart:], "\n  manager:")
	if uiStart < 0 || managerStart < 0 {
		fmt.Fprintln(os.Stderr, "UI stack review failed: ui or manager service missing")
		os.Exit(1)
	}
	ui := stack[uiStart : uiStart+managerStart]
	checks := map[string]bool{
		"pinned image": strings.Contains(ui, "${SB_UI_IMAGE:?set SB_UI_IMAGE to a pinned UI image}"),
		"read-only root": strings.Contains(ui, "read_only: true"),
		"dropped capabilities": strings.Contains(ui, "cap_drop:") && strings.Contains(ui, "- ALL"),
		"non-root user": strings.Contains(ui, "65532:"),
		"manager placement": strings.Contains(ui, "node.role == manager"),
		"Docker socket": strings.Contains(ui, "/var/run/docker.sock"),
		"control network": strings.Contains(ui, "- control"),
		"S3 network": strings.Contains(ui, "- s3"),
		"OIDC issuer": strings.Contains(ui, "SB_OIDC_ISSUER"),
		"OIDC client": strings.Contains(ui, "SB_OIDC_CLIENT_ID"),
		"OIDC redirect": strings.Contains(ui, "SB_OIDC_REDIRECT_URL"),
		"OIDC role claim": strings.Contains(ui, "SB_OIDC_ROLE_CLAIM"),
		"OIDC secret": strings.Contains(ui, "sb_oidc_client_secret"),
		"job image": strings.Contains(ui, "SB_JOB_IMAGE"),
		"repository password": strings.Contains(ui, "- sb_repo_password"),
		"S3 access": strings.Contains(ui, "- sb_s3_access_key"),
		"S3 secret": strings.Contains(ui, "- sb_s3_secret_key"),
		"alert URL": strings.Contains(ui, "- sb_shoutrrr_url"),
		"manager token": strings.Contains(ui, "- sb_manager_token"),
	}
	failed := make([]string, 0)
	for name, passed := range checks {
		if !passed {
			failed = append(failed, name)
		}
	}
	if len(failed) > 0 {
		fmt.Fprintln(os.Stderr, "UI stack review failed:", strings.Join(failed, ", "))
		os.Exit(1)
	}
	fmt.Println("UI stack review passed")
}
