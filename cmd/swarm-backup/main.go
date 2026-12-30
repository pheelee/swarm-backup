package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"
	_ "time/tzdata"

	"github.com/pheelee/swarm-backup/internal/agentops"
	"github.com/pheelee/swarm-backup/internal/managerops"
	"github.com/pheelee/swarm-backup/internal/scheduler"
)

const (
	defaultManagerHealthAddr = "127.0.0.1:8080"
	managerHealthTimeout     = 5 * time.Second
)

type runner struct {
	runManager       func(context.Context) error
	runAgent         func(context.Context) error
	checkManager     func(context.Context) error
	checkAgent       func() error
	stdout           io.Writer
	stderr           io.Writer
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	r := runner{
		runManager:   runManager,
		runAgent:     agentops.Run,
		checkManager: checkManagerHealth,
		checkAgent: func() error {
			path := strings.TrimSpace(os.Getenv("SB_HEARTBEAT_FILE"))
			if path == "" {
				path = scheduler.DefaultHeartbeatPath
			}
			return scheduler.CheckHeartbeat(path, scheduler.DefaultHeartbeatInterval)
		},
		stdout: os.Stdout,
		stderr: os.Stderr,
	}
	os.Exit(r.run(ctx, os.Args[1:]))
}

func (r runner) run(ctx context.Context, args []string) int {
	if len(args) == 0 {
		printUsage(r.stderr)
		return 2
	}
	switch args[0] {
	case "-h", "--help", "help":
		printUsage(r.stdout)
		return 0
	case "manager":
		if len(args) != 1 {
			_, _ = fmt.Fprintln(r.stderr, "usage: swarm-backup manager")
			return 2
		}
		if err := r.runManager(ctx); err != nil && !errors.Is(err, context.Canceled) {
			_, _ = fmt.Fprintf(r.stderr, "swarm-backup manager: %v\n", err)
			return 1
		}
		return 0
	case "agent":
		if len(args) != 1 {
			_, _ = fmt.Fprintln(r.stderr, "usage: swarm-backup agent")
			return 2
		}
		if err := r.runAgent(ctx); err != nil && !errors.Is(err, context.Canceled) {
			_, _ = fmt.Fprintf(r.stderr, "swarm-backup agent: %v\n", err)
			return 1
		}
		return 0
	case "health":
		if len(args) != 2 {
			_, _ = fmt.Fprintln(r.stderr, "usage: swarm-backup health <manager|agent>")
			return 2
		}
		switch args[1] {
		case "manager":
			if err := r.checkManager(ctx); err != nil {
				_, _ = fmt.Fprintf(r.stderr, "swarm-backup health manager: %v\n", err)
				return 1
			}
			return 0
		case "agent":
			if err := r.checkAgent(); err != nil {
				_, _ = fmt.Fprintf(r.stderr, "swarm-backup health agent: %v\n", err)
				return 1
			}
			return 0
		default:
			_, _ = fmt.Fprintf(r.stderr, "unknown health target %q (want manager or agent)\n", args[1])
			return 2
		}
	default:
		_, _ = fmt.Fprintf(r.stderr, "unknown subcommand %q\n", args[0])
		printUsage(r.stderr)
		return 2
	}
}

func printUsage(w io.Writer) {
	_, _ = fmt.Fprintln(w, "usage: swarm-backup <manager|agent|health <manager|agent>>")
}

func runManager(ctx context.Context) error {
	return managerops.Run(ctx)
}

func checkManagerHealth(ctx context.Context) error {
	addr := managerHealthAddress()
	healthURL := "http://" + addr + "/healthz"
	return probeManagerHealth(ctx, healthURL)
}

func managerHealthAddress() string {
	raw := strings.TrimSpace(os.Getenv("SB_UI_LISTEN_ADDRESS"))
	if raw == "" {
		raw = strings.TrimSpace(os.Getenv("SB_UI_ADDRESS"))
	}
	if raw == "" {
		return defaultManagerHealthAddr
	}
	host, port, err := net.SplitHostPort(raw)
	if err != nil || port == "" {
		return defaultManagerHealthAddr
	}
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "127.0.0.1"
	}
	return net.JoinHostPort(host, port)
}

func probeManagerHealth(ctx context.Context, healthURL string) error {
	reqCtx, cancel := context.WithTimeout(ctx, managerHealthTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, healthURL, nil)
	if err != nil {
		return err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("unexpected status %d", resp.StatusCode)
	}
	return nil
}
