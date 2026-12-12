package command

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/pheelee/swarm-backup/internal/repository"
	"github.com/pheelee/swarm-backup/internal/snapshot"
)

var restoreSnapshotIDPattern = regexp.MustCompile(`^[a-f0-9]{8,64}$`)

type restoreOptions struct {
	Target     string
	Node       string
	SnapshotID string
	FromNode   string
	NewName    string
	DryRun     bool
	Overwrite  bool
	SafetyCopy bool
	Force      bool
	Quiesce    bool
}

func parseRestoreArgs(args []string) (restoreOptions, error) {
	usageError := func(message string) (restoreOptions, error) {
		return restoreOptions{}, fmt.Errorf("%w: %s", repository.ErrUsage, message)
	}
	if len(args) < 2 || args[0] != "restore" {
		return usageError("expected restore <target> --node <hostname> [options]")
	}
	if _, err := snapshot.PathForTarget(args[1]); err != nil {
		return usageError(err.Error())
	}
	options := restoreOptions{Target: args[1]}
	seen := make(map[string]bool)
	for index := 2; index < len(args); index++ {
		option := args[index]
		if seen[option] {
			return usageError(fmt.Sprintf("%s may be specified only once", option))
		}
		seen[option] = true
		switch option {
		case "--node", "--from-node", "--snapshot", "--as":
			index++
			if index >= len(args) || strings.TrimSpace(args[index]) == "" {
				return usageError(option + " requires a value")
			}
			value := args[index]
			switch option {
			case "--node", "--from-node":
				if strings.ContainsAny(value, "\r\n\t ,=&|()") {
					return usageError(option + " requires a valid hostname")
				}
				if option == "--node" {
					options.Node = value
				} else {
					options.FromNode = value
				}
			case "--snapshot":
				if !restoreSnapshotIDPattern.MatchString(value) {
					return usageError("--snapshot requires a hexadecimal snapshot ID prefix")
				}
				options.SnapshotID = value
			case "--as":
				if _, err := snapshot.PathForTarget("volume:" + value); err != nil {
					return usageError("--as requires a valid volume name")
				}
				options.NewName = value
			}
		case "--dry-run":
			options.DryRun = true
		case "--overwrite":
			options.Overwrite = true
		case "--safety-copy":
			options.SafetyCopy = true
		case "--force":
			options.Force = true
		case "--quiesce":
			options.Quiesce = true
		default:
			return usageError("unknown restore option " + option)
		}
	}
	if options.Node == "" {
		return usageError("restore requires --node")
	}
	if options.NewName == strings.TrimPrefix(options.Target, "volume:") {
		return usageError("--as must name a different destination volume")
	}
	if options.SafetyCopy && !options.Overwrite {
		return usageError("--safety-copy requires --overwrite")
	}
	return options, nil
}
