package main

import (
	"strings"
	"testing"
)

func TestUIStackInvariantList(t *testing.T) {
	text := `  ui:
    image: ${SB_UI_IMAGE:?set SB_UI_IMAGE to a pinned UI image}
    environment:
      SB_OIDC_ISSUER: ${SB_OIDC_ISSUER:?set SB_OIDC_ISSUER}
      SB_OIDC_CLIENT_ID: ${SB_OIDC_CLIENT_ID:?set SB_OIDC_CLIENT_ID}
      SB_OIDC_REDIRECT_URL: ${SB_OIDC_REDIRECT_URL:?set SB_OIDC_REDIRECT_URL}
      SB_OIDC_ROLE_CLAIM: roles
      SB_JOB_IMAGE: ${SB_IMAGE:?set SB_IMAGE}
    secrets:
      - sb_repo_password
      - sb_s3_access_key
      - sb_s3_secret_key
      - sb_shoutrrr_url
      - sb_manager_token
      - sb_oidc_client_secret
    volumes:
      - type: bind
        source: /var/run/docker.sock
    networks:
      - control
      - s3
    read_only: true
    cap_drop:
      - ALL
    user: "65532:123"
    deploy:
      placement:
        constraints:
          - node.role == manager
  manager:`
	uiStart := strings.Index(text, "  ui:")
	managerStart := strings.Index(text[uiStart:], "\n  manager:")
	if uiStart < 0 || managerStart < 0 {
		t.Fatal("test fixture is missing UI or manager boundary")
	}
	ui := text[uiStart : uiStart+managerStart]
	for _, required := range []string{
		"SB_UI_IMAGE", "SB_OIDC_ISSUER", "SB_OIDC_CLIENT_ID", "SB_OIDC_REDIRECT_URL",
		"SB_JOB_IMAGE", "sb_repo_password", "sb_s3_access_key", "sb_s3_secret_key",
		"sb_shoutrrr_url", "sb_manager_token", "sb_oidc_client_secret",
		"/var/run/docker.sock", "- control", "- s3", "read_only: true", "- ALL", "65532:", "node.role == manager",
	} {
		if !strings.Contains(ui, required) {
			t.Errorf("UI fixture is missing %q", required)
		}
	}
}
