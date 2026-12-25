package command

import (
	"fmt"
	"io"
	"os"
	"strings"
)

const rootHelp = `Back up and restore Docker Swarm volumes.

Usage:
  sb <command> [options]
  sb --direct <command>
  sb help [command]

Commands:
  init           Initialize the repository
  ls             List backed-up targets
  snapshots      List snapshots for a target
  status         List targets and check for stale or duplicate backups
  backup now     Back up selected volumes immediately
  restore        Restore a whole volume to a node
  relabel        Change backup labels on an existing volume
  forget-target  Forget all snapshots for a retired target
  quiesce        Preview or manage a temporary service quiesce lease
  swarm nodes    List ready, active Swarm nodes as JSON
  jobs gc        Remove eligible finished backup jobs
  agent          Run the scheduled backup agent
  prune          Run or preview scheduled retention
  health         Check the agent heartbeat

Options:
  --direct       Run init, ls, snapshots, or status locally with restic
  -h, --help     Show help

Run 'sb help <command>' or 'sb <command> --help' for command details.
Repository, backup, restore, relabel, and prune-now commands require access to a
Swarm manager, SB_JOB_IMAGE, repository configuration, and deployed secrets and
networks. Quiesce commands require the manager API token and access to a Swarm
manager's Docker API. SB_CONFIG_FILE may point to a file of non-secret settings.
Targets use the form volume:<name>.
`

var commandHelp = map[string]string{
	"init": `Usage: sb init

Initialize the configured repository if it does not already exist.
`,
	"ls": `Usage: sb ls

List backed-up targets and their latest backup, node, size, snapshot count,
consistency, and status.
`,
	"snapshots": `Usage: sb snapshots <target>

List snapshots for a target, for example volume:database.
`,
	"status": `Usage: sb status

List repository targets. Exit nonzero if any target is stale or duplicated.
`,
	"backup": `Usage: sb backup now [--node <hostname>]... [--target <target>]... [--include-inactive]

Run an immediate backup using the scheduled backup rules.

  --node <hostname>   Restrict to a node; may be repeated
  --target <target>   Restrict to a volume:<name> target; may be repeated
  --include-inactive  Back up inactive targets; requires --node and --target
`,
	"restore": `Usage: sb restore <target> --node <hostname> [options]

Restore a whole volume, for example volume:database.

  --node <hostname>       Destination node (required)
  --snapshot <id>         Restore a specific snapshot ID or prefix
  --from-node <hostname>  Select the latest backup from this source node
  --as <name>             Restore to a different volume name
  --dry-run               Show the plan and preconditions without restoring
  --overwrite             Replace existing content, deleting extra files
  --safety-copy           Back up existing content first; requires --overwrite
  --force                 Override service and local-container use checks
  --quiesce               Quiesce referencing Swarm services during restore

Without --snapshot or --from-node, the newest backup is selected unless
recent snapshots from multiple nodes make the source ambiguous.
`,
	"relabel": `Usage: sb relabel <volume> --node <hostname> (--set <key=value> | --unset <key>)... [options]

Back up the volume, recreate it with new labels, and restore its contents.

  --node <hostname>  Node containing the volume (required)
  --set <key=value>  Set a backup.* label; may be repeated
  --unset <key>      Remove a backup.* label; may be repeated
  --force            Override service and local-container use checks
  --quiesce          Quiesce referencing Swarm services during relabeling
`,
	"forget-target": `Usage: sb forget-target <target> --yes

Forget all snapshots for a retired target. The next prune reclaims space.
  --yes  Confirm removal (required)
`,
	"jobs": `Usage: sb jobs gc [--dry-run]

Remove recognized finished job services whose task has been terminal for at
least 24 hours.
  --dry-run  List eligible services without removing them
`,
	"agent": `Usage: sb agent

Run the scheduled backup agent. This is normally started by the Swarm stack.
`,
	"prune": `Usage: sb prune [now|--dry-run]

Run the scheduled retention, prune, and repository-check service.

  now        Run pruning and repository checks immediately
  --dry-run  Preview snapshots retention would forget without mutation
`,
	"swarm": `Usage: sb swarm nodes --json

List ready, active Swarm nodes with unique hostnames. Requires access to a Swarm
manager Docker API.
`,
	"quiesce": `Usage:
  sb quiesce <target> --node <hostname> --purpose backup|restore [--dry-run]
  sb quiesce renew <lease>
  sb quiesce release <lease> [--result ok|failed] [--dry-run]

Create or release a temporary manager-controlled service quiesce lease.
A new lease expires automatically unless it is renewed by its holder.

  --dry-run  Preview affected services or inspect a lease without changing it
  --result   Report whether the leased operation succeeded when releasing
`,
	"health": `Usage: sb health

Check the agent heartbeat. SB_HEARTBEAT_FILE overrides its default location.
`,
	"--direct": `Usage:
  sb --direct init
  sb --direct ls
  sb --direct snapshots <target>
  sb --direct status

Run repository commands locally instead of launching a Swarm job. Requires
restic on PATH, SB_REPOSITORY, and repository and S3 credentials in
SB_REPO_PASSWORD, SB_S3_ACCESS_KEY, and SB_S3_SECRET_KEY, or their respective
_FILE variables. SB_CONFIG_FILE may contain non-secret repository settings.
Direct mode does not support backup, restore, or other Swarm commands.
`,
}

func helpTopic(args []string) (string, bool) {
	if len(args) == 0 {
		return "", true
	}
	if args[0] == "help" {
		return strings.Join(args[1:], " "), true
	}
	if len(args) >= 2 && args[0] == "--direct" && args[1] == "help" {
		return strings.Join(append([]string{"--direct"}, args[2:]...), " "), true
	}
	if len(args) == 1 && (args[0] == "-h" || args[0] == "--help") {
		return "", true
	}
	if len(args) >= 2 && (args[len(args)-1] == "-h" || args[len(args)-1] == "--help") &&
		!strings.HasPrefix(args[0], "_") {
		if args[0] == "--direct" {
			return "--direct", true
		}
		return args[0], true
	}
	return "", false
}

func writeHelp(output io.Writer, topic string) (bool, error) {
	switch topic {
	case "":
		_, err := io.WriteString(output, rootHelp)
		return true, err
	case "backup now":
		topic = "backup"
	case "jobs gc":
		topic = "jobs"
	case "--direct init", "--direct ls", "--direct snapshots", "--direct status":
		topic = "--direct"
	}
	text, ok := commandHelp[topic]
	if !ok {
		return false, nil
	}
	_, err := io.WriteString(output, text)
	return true, err
}

func runHelp(args []string) (int, bool) {
	topic, requested := helpTopic(args)
	if !requested {
		return 0, false
	}
	ok, err := writeHelp(os.Stdout, topic)
	if err != nil {
		return 1, true
	}
	if !ok {
		if _, err := fmt.Fprintf(os.Stderr, "sb: unknown help topic %q\nRun 'sb --help' for usage.\n", topic); err != nil {
			return 1, true
		}
		return 2, true
	}
	return 0, true
}
