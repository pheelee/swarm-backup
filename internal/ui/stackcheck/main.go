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
	managerStart := strings.Index(stack, "  manager:")
	agentStart := strings.Index(stack, "\n  agent:")
	if managerStart < 0 || agentStart < 0 || agentStart <= managerStart {
		fmt.Fprintln(os.Stderr, "stack review failed: manager or agent service missing")
		os.Exit(1)
	}
	mgr := stack[managerStart:agentStart]
	agt := stack[agentStart:]

	checks := map[string]bool{
		"no legacy ui service":    !strings.Contains(stack, "\n  ui:"),
		"no legacy prune service": !strings.Contains(stack, "\n  prune:"),
		"manager pinned image":    strings.Contains(mgr, "${SB_IMAGE:?"),
		"manager command":         strings.Contains(mgr, `command: ["manager"]`),
		"manager read-only root":  strings.Contains(mgr, "read_only: true"),
		"manager cap_drop ALL":    strings.Contains(mgr, "cap_drop:") && strings.Contains(mgr, "- ALL"),
		"manager non-root user":   strings.Contains(mgr, "65532:"),
		"manager placement":       strings.Contains(mgr, "node.role == manager"),
		"manager Docker socket":   strings.Contains(mgr, "/var/run/docker.sock"),
		"manager gRPC alias":      strings.Contains(mgr, "- sb-manager"),
		"manager OIDC issuer":     strings.Contains(mgr, "SB_OIDC_ISSUER"),
		"manager OIDC secret":     strings.Contains(mgr, "sb_oidc_client_secret"),
		"manager check status":    strings.Contains(mgr, "SB_CHECK_STATUS_FILE: /var/lib/swarm-backup/data-check.json"),
		"manager healthcheck":     strings.Contains(mgr, `"health", "manager"`),
		"agent pinned image":      strings.Contains(agt, "${SB_IMAGE:?"),
		"agent command":           strings.Contains(agt, `command: ["agent"]`),
		"agent global mode":       strings.Contains(agt, "mode: global"),
		"agent source mount ro":   strings.Contains(agt, "target: /source/volumes\n        read_only: true"),
		"agent target mount rw":   strings.Contains(agt, "target: /target/volumes"),
		"agent mountinfo ro":      strings.Contains(agt, "source: /proc/1/mountinfo"),
		"agent healthcheck":       strings.Contains(agt, `"health", "agent"`),
		"encrypted sb-control":    strings.Contains(stack, "name: sb-control") && strings.Contains(stack, `encrypted: "true"`),
	}
	var failed []string
	for name, passed := range checks {
		if !passed {
			failed = append(failed, name)
		}
	}
	if len(failed) > 0 {
		fmt.Fprintln(os.Stderr, "stack review failed:", strings.Join(failed, ", "))
		os.Exit(1)
	}
	fmt.Println("stack review passed")
}
