package command

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/pheelee/swarm-backup/internal/alerts"
	"github.com/pheelee/swarm-backup/internal/dockermanager"
	"github.com/pheelee/swarm-backup/internal/failure"
	"github.com/pheelee/swarm-backup/internal/logging"
	managerapi "github.com/pheelee/swarm-backup/internal/manager"
	"github.com/pheelee/swarm-backup/internal/resilience"
	"github.com/pheelee/swarm-backup/internal/secrets"
)

const (
	defaultManagerListenAddress = ":8080"
	defaultManagerTokenFile     = "/run/secrets/sb_manager_token"
	defaultManagerHealthURL     = "http://127.0.0.1:8080/healthz"
)

func runManager(args []string) int {
	if len(args) == 1 && (args[0] == "-h" || args[0] == "--help" || args[0] == "help") {
		_, _ = fmt.Fprintln(os.Stdout, "usage: sb-manager serve|health")
		return 0
	}
	if len(args) != 1 || (args[0] != "serve" && args[0] != "health") {
		_, _ = fmt.Fprintln(os.Stderr, "usage: sb-manager serve|health")
		return 2
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	switch args[0] {
	case "health":
		address := strings.TrimSpace(os.Getenv("SB_MANAGER_HEALTH_URL"))
		if address == "" {
			address = defaultManagerHealthURL
		}
		healthCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
		defer cancel()
		if err := managerapi.Health(healthCtx, address); err != nil {
			return managerCommandError(err)
		}
		return 0
	case "serve":
		tokenPath := strings.TrimSpace(os.Getenv("SB_MANAGER_TOKEN_FILE"))
		if tokenPath == "" {
			tokenPath = defaultManagerTokenFile
		}
		store, err := secrets.Load(map[string]string{
			"manager API token":  tokenPath,
			"alert delivery URL": filepath.Join(filepath.Dir(defaultManagerTokenFile), "sb_shoutrrr_url"),
		})
		if err != nil {
			return managerCommandError(err)
		}
		token, err := store.Get("manager API token")
		if err != nil {
			return managerCommandError(err)
		}
		deliveryURL, err := store.Get("alert delivery URL")
		if err != nil {
			return managerCommandError(store.RedactError(err))
		}
		address := strings.TrimSpace(os.Getenv("SB_MANAGER_LISTEN_ADDRESS"))
		if address == "" {
			address = defaultManagerListenAddress
		}
		dockerClient, err := dockermanager.NewLocalManagerClient()
		if err != nil {
			return managerCommandError(store.RedactError(err))
		}
		leases, err := managerapi.NewLeaseManager(managerapi.DefaultLeaseConfig())
		if err != nil {
			return managerCommandError(err)
		}
		logger := logging.NewRedacting(os.Stdout, store.Redact)
		alertClient, err := alerts.New(alerts.Config{
			DeliveryURL: deliveryURL,
			Timeout:     10 * time.Second,
			RetryPolicy: resilience.Policy{
				MaxAttempts: 3, InitialDelay: time.Second, MaxDelay: 5 * time.Second,
			},
			Logger: logger,
			Redact: store.Redact,
		})
		if err != nil {
			return managerCommandError(store.RedactError(err))
		}
		quiescer, err := managerapi.NewQuiescer(managerapi.QuiescerConfig{
			Client: dockerClient,
			Leases: leases,
			Alert: func(_ context.Context, action, target, nodeID string, cause error) {
				fields := []logging.Field{
					logging.F("action", action),
					logging.F("target", store.Redact(target)),
					logging.F("node", store.Redact(nodeID)),
					logging.F("error_class", failure.Classify(cause)),
					logging.F("error", store.Redact(cause.Error())),
				}
				if logErr := logger.Error("manager recovery action failed", fields...); logErr != nil {
					_, _ = fmt.Fprintf(os.Stderr, "sb-manager: action=%q target=%q node=%q error=%q\n",
						store.Redact(action), store.Redact(target), store.Redact(nodeID), store.Redact(cause.Error()))
				}
				event := alerts.RecoverySweepFailed
				switch action {
				case "quiesce":
					event = alerts.QuiesceFailed
				case "quiesce undo", "quiesce rollback":
					event = alerts.QuiesceUndoFailed
				case "backup failed":
					event = alerts.BackupFailed
				case "restore failed":
					event = alerts.RestoreFailed
				}
				_ = alertClient.Notify(ctx, alerts.Alert{
					Event: event, Target: store.Redact(target), Node: store.Redact(nodeID),
					ErrorClass: failure.Classify(cause),
					Message:    store.Redact(cause.Error()),
				})
			},
		})
		if err != nil {
			return managerCommandError(err)
		}
		go func() {
			if err := quiescer.RunRecovery(ctx); err != nil {
				_ = logger.Error("manager recovery stopped", logging.F("error", err))
			}
		}()
		if err := managerapi.ServeWithQuiescer(ctx, address, token, quiescer); err != nil {
			return managerCommandError(store.RedactError(err))
		}
		return 0
	default:
		return 2
	}
}

func managerCommandError(err error) int {
	if err == nil {
		return 0
	}
	if _, writeErr := fmt.Fprintf(os.Stderr, "sb-manager: %s\n", err); writeErr != nil {
		return 1
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return 4
	}
	return 1
}
