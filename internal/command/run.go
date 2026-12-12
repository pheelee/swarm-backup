package command

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/pheelee/swarm-backup/internal/agent"
	"github.com/pheelee/swarm-backup/internal/config"
	"github.com/pheelee/swarm-backup/internal/prune"
	"github.com/pheelee/swarm-backup/internal/repository"
	"github.com/pheelee/swarm-backup/internal/scheduler"
)

func Run(component string, args []string) int {
	if err := config.LoadEnvironmentFileFromEnv(); err != nil {
		if _, writeErr := fmt.Fprintf(os.Stderr, "%s: configuration: %s\n", component, err); writeErr != nil {
			return 1
		}
		return 1
	}
	if component == "sb-manager" {
		return runManager(args)
	}
	if component == "sb" && len(args) > 0 && args[0] == "--direct" {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		if err := repository.RunDirect(ctx, args[1:], os.Stdout); err != nil {
			if _, writeErr := fmt.Fprintf(os.Stderr, "sb: %s\n", err); writeErr != nil {
				return 1
			}
			if errors.Is(err, repository.ErrUsage) {
				return 2
			}
			return 1
		}
		return 0
	}
	if component == "sb" && len(args) > 0 && args[0] == "jobs" {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		return runJobs(ctx, args[1:])
	}
	if component == "sb" && len(args) > 0 && args[0] == "_job" {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		return repository.RunWorker(ctx, args[1:], os.Stdout)
	}
	if component == "sb" && len(args) == 1 && args[0] == "_integration-job-roundtrip" {
		return runIntegrationJobRoundTrip()
	}
	if component == "sb" && len(args) > 0 &&
		(args[0] == "init" || args[0] == "ls" || args[0] == "snapshots" ||
			args[0] == "status" || args[0] == "forget-target" ||
			args[0] == "restore" || args[0] == "relabel") {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		return runSwarmRepositoryCommand(ctx, args)
	}
	if component == "sb" && len(args) > 0 && args[0] == "backup" {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		return runSwarmBackupNow(ctx, args)
	}
	if component == "sb" && len(args) == 1 && args[0] == "agent" {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		if err := agent.Run(ctx); err != nil {
			if _, writeErr := fmt.Fprintf(os.Stderr, "sb agent: %s\n", err); writeErr != nil {
				return 1
			}
			return 1
		}
		return 0
	}
	if component == "sb" && len(args) == 1 && args[0] == "prune" {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		if err := prune.Run(ctx); err != nil {
			if _, writeErr := fmt.Fprintf(os.Stderr, "sb prune: %s\n", err); writeErr != nil {
				return 1
			}
			return 1
		}
		return 0
	}
	if component == "sb" && len(args) == 1 && args[0] == "health" {
		path := os.Getenv("SB_HEARTBEAT_FILE")
		if path == "" {
			path = scheduler.DefaultHeartbeatPath
		}
		if err := scheduler.CheckHeartbeat(path, scheduler.DefaultHeartbeatInterval); err != nil {
			if _, writeErr := fmt.Fprintf(os.Stderr, "sb health: %s\n", err); writeErr != nil {
				return 1
			}
			return 1
		}
		if _, err := fmt.Fprintln(os.Stdout, "healthy"); err != nil {
			return 1
		}
		return 0
	}
	if len(args) > 0 && (args[0] == "-h" || args[0] == "--help" || args[0] == "help") {
		if _, err := fmt.Fprintf(os.Stdout, "usage: %s [command]\n", component); err != nil {
			return 1
		}
		return 0
	}
	if _, err := fmt.Fprintf(os.Stderr, "%s: command implementation is not available yet\n", component); err != nil {
		return 1
	}
	return 2
}
