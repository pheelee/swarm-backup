package managerops

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/pheelee/swarm-backup/internal/alerts"
	"github.com/pheelee/swarm-backup/internal/checkstatus"
	"github.com/pheelee/swarm-backup/internal/config"
	"github.com/pheelee/swarm-backup/internal/dockermanager"
	"github.com/pheelee/swarm-backup/internal/failure"
	"github.com/pheelee/swarm-backup/internal/grpcserver"
	"github.com/pheelee/swarm-backup/internal/logging"
	"github.com/pheelee/swarm-backup/internal/manager"
	"github.com/pheelee/swarm-backup/internal/prune"
	"github.com/pheelee/swarm-backup/internal/repository"
	"github.com/pheelee/swarm-backup/internal/resilience"
	"github.com/pheelee/swarm-backup/internal/restic"
	"github.com/pheelee/swarm-backup/internal/scheduler"
	"github.com/pheelee/swarm-backup/internal/secrets"
	"github.com/pheelee/swarm-backup/internal/ui"
)

const (
	defaultSecretDir     = "/run/secrets"
	defaultResticBinary  = "restic"
	resticCommandTimeout = 24 * time.Hour
	dockerCommandTimeout = 30 * time.Second
	alertCommandTimeout  = 10 * time.Second
	sweepInterval        = 60 * time.Second
	shutdownTimeout      = 15 * time.Second
)

// Run starts the unified manager service: gRPC control server, quiesce/lease
// coordinator + recovery sweep, prune/check scheduler, optional auto-init, and
// the embedded Web UI & HTTP API server.
func Run(ctx context.Context) error {
	if err := config.LoadEnvironmentFileFromEnv(); err != nil {
		return err
	}
	cfg, err := config.FromEnv()
	if err != nil {
		return err
	}
	if err := cfg.RequireRepository(); err != nil {
		return err
	}
	secretStore, err := secrets.Load(map[string]string{
		"repository password": filepath.Join(defaultSecretDir, "sb_repo_password"),
		"S3 access key":       filepath.Join(defaultSecretDir, "sb_s3_access_key"),
		"S3 secret key":       filepath.Join(defaultSecretDir, "sb_s3_secret_key"),
		"alert delivery URL":  filepath.Join(defaultSecretDir, "sb_shoutrrr_url"),
		"manager API token":   filepath.Join(defaultSecretDir, "sb_manager_token"),
	})
	if err != nil {
		return err
	}
	return secretStore.RedactError(runWithConfig(ctx, cfg, secretStore))
}

func runWithConfig(ctx context.Context, cfg config.Config, secretStore *secrets.Store) error {
	logger := logging.NewRedacting(os.Stdout, secretStore.Redact)
	accessKey, err := secretStore.Get("S3 access key")
	if err != nil {
		return err
	}
	secretKey, err := secretStore.Get("S3 secret key")
	if err != nil {
		return err
	}
	deliveryURL, err := secretStore.Get("alert delivery URL")
	if err != nil {
		return err
	}
	managerToken, err := secretStore.Get("manager API token")
	if err != nil {
		return err
	}

	resticClient, err := restic.New(restic.Config{
		Binary:          defaultResticBinary,
		Repository:      cfg.Repository,
		PasswordFile:    filepath.Join(defaultSecretDir, "sb_repo_password"),
		AccessKeyID:     accessKey,
		SecretAccessKey: secretKey,
		Region:          cfg.S3Region,
		BucketLookup:    cfg.S3BucketLookup,
		LockWait:        cfg.LockWait,
		Timeout:         resticCommandTimeout,
		Redactions:      secretStore.Redactions(),
	})
	if err != nil {
		return err
	}
	alertClient, err := alerts.New(alerts.Config{
		DeliveryURL: deliveryURL,
		Timeout:     alertCommandTimeout,
		RetryPolicy: resilience.Policy{
			MaxAttempts:  3,
			InitialDelay: time.Second,
			MaxDelay:     5 * time.Second,
		},
		Logger: logger,
		Redact: secretStore.Redact,
	})
	if err != nil {
		return err
	}

	if cfg.AutoInit {
		created, initErr := repository.Initialize(ctx, resticClient)
		if initErr != nil {
			_ = logger.Error("auto-init repository failed", logging.F("error", secretStore.Redact(initErr.Error())))
		} else if created {
			_ = logger.Info("repository initialized automatically")
		}
	}

	dockerClient, err := dockermanager.NewLocalManagerClientWithTimeout(dockerCommandTimeout)
	if err != nil {
		return err
	}
	leaseMgr, err := manager.NewLeaseManager(manager.DefaultLeaseConfig())
	if err != nil {
		return err
	}
	quiescer, err := manager.NewQuiescer(manager.QuiescerConfig{
		Client:           dockerClient,
		Leases:           leaseMgr,
		RecoveryInterval: sweepInterval,
		Alert: func(alertCtx context.Context, action, target, nodeID string, alertErr error) {
			_ = alertClient.Notify(alertCtx, alerts.Alert{
				Event:      mapQuiesceAlertEvent(action),
				Target:     target,
				Node:       nodeID,
				ErrorClass: failure.Classify(alertErr),
				Message:    secretStore.Redact(alertErr.Error()),
			})
		},
	})
	if err != nil {
		return err
	}
	if err := quiescer.Recover(ctx); err != nil {
		_ = logger.Error("startup quiesce recovery sweep failed", logging.F("error", secretStore.Redact(err.Error())))
	}
	go func() {
		_ = quiescer.RunRecovery(ctx)
	}()

	pruneSvc, err := prune.New(cfg, resticClient, alertClient, logger)
	if err != nil {
		return err
	}
	pruneSvc.CheckStatusPath = cfg.CheckStatusFile
	if pruneSvc.CheckStatusPath == "" {
		pruneSvc.CheckStatusPath = checkstatus.DefaultPath
	}

	pruneScheduler, err := scheduler.New(cfg.PruneSchedule, "manager", 0, nil)
	if err != nil {
		return err
	}
	go func() {
		if err := pruneScheduler.Run(ctx, &scheduler.RunGuard{}, nil, func(runCtx context.Context) error {
			analysis, runErr := pruneSvc.Run(runCtx)
			if runErr != nil {
				return runErr
			}
			return logger.Info("scheduled prune completed",
				logging.F("stale", len(analysis.Stale)),
				logging.F("duplicates", len(analysis.Duplicates)),
			)
		}, func(runErr error) error {
			return logger.Error("scheduled prune failed", logging.F("error", secretStore.Redact(runErr.Error())))
		}, func() error {
			return logger.Info("scheduled prune skipped because previous run is active")
		}); err != nil {
			_ = logger.Error("prune scheduler exited", logging.F("error", secretStore.Redact(err.Error())))
		}
	}()

	controlSrv := grpcserver.NewServer(quiesceGRPCAdapter{quiescer: quiescer}, grpcserver.Options{})
	grpcSrv, err := grpcserver.NewGRPCServer(managerToken, controlSrv)
	if err != nil {
		return err
	}
	grpcLis, err := net.Listen("tcp", cfg.GRPCListenAddress)
	if err != nil {
		return fmt.Errorf("listen gRPC on %s: %w", cfg.GRPCListenAddress, err)
	}

	uiServer, err := ui.NewFromEnv()
	if err != nil {
		_ = grpcLis.Close()
		return err
	}
	controlExecutor := &ui.ControlActionExecutor{
		GRPC:             controlSrv,
		Quiescer:         quiescer,
		Restic:           resticClient,
		PruneService:     pruneSvc,
		StaleAfter:       cfg.StaleAfter,
		DefaultRetention: cfg.DefaultRetention,
	}
	uiServer.SetActionExecutor(controlExecutor)
	uiServer.SetLiveControl(controlExecutor)

	httpSrv := &http.Server{
		Addr:              cfg.UIListenAddress,
		Handler:           uiServer.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       90 * time.Second,
	}

	_ = logger.Info("manager started",
		logging.F("grpc_addr", cfg.GRPCListenAddress),
		logging.F("ui_addr", cfg.UIListenAddress),
		logging.F("prune_schedule", cfg.PruneSchedule),
	)

	errCh := make(chan error, 2)
	go func() {
		if err := grpcSrv.Serve(grpcLis); err != nil {
			errCh <- fmt.Errorf("gRPC server: %w", err)
		}
	}()
	go func() {
		if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- fmt.Errorf("UI HTTP server: %w", err)
		}
	}()

	select {
	case <-ctx.Done():
		shutCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
		defer cancel()
		_ = httpSrv.Shutdown(shutCtx)
		grpcSrv.GracefulStop()
		return nil
	case serveErr := <-errCh:
		shutCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
		defer cancel()
		_ = httpSrv.Shutdown(shutCtx)
		grpcSrv.Stop()
		return serveErr
	}
}

func mapQuiesceAlertEvent(action string) alerts.Event {
	switch action {
	case "quiesce undo", "quiesce rollback":
		return alerts.QuiesceUndoFailed
	case "recovery sweep", "lease expiry":
		return alerts.RecoverySweepFailed
	case "restore":
		return alerts.RestoreFailed
	case "backup":
		return alerts.BackupFailed
	default:
		return alerts.QuiesceFailed
	}
}

type quiesceGRPCAdapter struct {
	quiescer *manager.Quiescer
}

func (a quiesceGRPCAdapter) Acquire(ctx context.Context, req manager.QuiesceRequest) (manager.Lease, error) {
	return a.quiescer.Quiesce(ctx, req)
}

func (a quiesceGRPCAdapter) Renew(id string) (manager.Lease, error) {
	return a.quiescer.Renew(id)
}

func (a quiesceGRPCAdapter) Release(ctx context.Context, id string, opErr error) error {
	if opErr != nil {
		return a.quiescer.ReleaseWithMessage(ctx, id, "failed", opErr.Error())
	}
	return a.quiescer.Release(ctx, id, "ok")
}
