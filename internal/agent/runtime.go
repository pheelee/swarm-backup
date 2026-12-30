package agent

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/pheelee/swarm-backup/internal/alerts"
	"github.com/pheelee/swarm-backup/internal/config"
	"github.com/pheelee/swarm-backup/internal/dockeragent"
	"github.com/pheelee/swarm-backup/internal/logging"
	"github.com/pheelee/swarm-backup/internal/resilience"
	"github.com/pheelee/swarm-backup/internal/restic"
	"github.com/pheelee/swarm-backup/internal/scheduler"
	"github.com/pheelee/swarm-backup/internal/secrets"
)

const (
	defaultSecretDir     = "/run/secrets"
	defaultSourceRoot    = "/source/volumes"
	defaultResticBinary  = "restic"
	resticCommandTimeout = 24 * time.Hour
	dockerCommandTimeout = 30 * time.Second
	alertCommandTimeout  = 10 * time.Second
)

func Run(ctx context.Context) error {
	cfg, err := config.FromEnv()
	if err != nil {
		return err
	}
	if err := cfg.RequireRepository(); err != nil {
		return err
	}
	secretDir := defaultSecretDir
	secretStore, err := secrets.Load(map[string]string{
		"repository password": filepath.Join(secretDir, "sb_repo_password"),
		"S3 access key":       filepath.Join(secretDir, "sb_s3_access_key"),
		"S3 secret key":       filepath.Join(secretDir, "sb_s3_secret_key"),
		"alert delivery URL":  filepath.Join(secretDir, "sb_shoutrrr_url"),
		"manager API token":   filepath.Join(secretDir, "sb_manager_token"),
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
	passwordFile := filepath.Join(defaultSecretDir, "sb_repo_password")
	resticClient, err := restic.New(restic.Config{
		Binary:          defaultResticBinary,
		Repository:      cfg.Repository,
		PasswordFile:    passwordFile,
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
	dockerClient, err := dockeragent.NewLocalAgentClientWithTimeout(dockerCommandTimeout)
	if err != nil {
		return err
	}
	info, err := dockerClient.Info(ctx)
	if err != nil {
		return fmt.Errorf("read Docker node identity: %w", err)
	}
	if info.ID == "" || info.Name == "" {
		return errors.New("docker node ID and name are required")
	}
	managerQuiescer, err := NewManagerQuiescer(cfg.ManagerURL, managerToken)
	if err != nil {
		return err
	}
	selfID, err := ResolveSelfContainerID(ctx, dockerClient)
	if err != nil {
		return err
	}
	discoverer, err := NewDiscoverer(dockerClient, alertClient, cfg.DefaultRetention)
	if err != nil {
		return err
	}
	backupRunner := &BackupRunner{
		Restic:          resticClient,
		Verifier:        &FilesystemVerifier{Docker: dockerClient, VolumeRoot: defaultSourceRoot},
		Docker:          dockerClient,
		Quiescer:        managerQuiescer,
		Alerts:          alertClient,
		TempDir:         os.TempDir(),
		CleanupTimeout:  dockerCommandTimeout,
		SelfContainerID: selfID,
		QuiesceNodeID:   info.SwarmNodeID,
	}
	cronScheduler, err := scheduler.New(cfg.Schedule, info.ID, cfg.Jitter, nil)
	if err != nil {
		return err
	}
	heartbeatPath := os.Getenv("SB_HEARTBEAT_FILE")
	if heartbeatPath == "" {
		heartbeatPath = scheduler.DefaultHeartbeatPath
	}
	heartbeat, err := scheduler.NewHeartbeat(heartbeatPath, scheduler.DefaultHeartbeatInterval, nil)
	if err != nil {
		return err
	}
	if err := logger.Info("agent started",
		logging.F("node", info.Name),
		logging.F("schedule", cfg.Schedule),
		logging.F("jitter", cronScheduler.Jitter()),
	); err != nil {
		return err
	}
	return cronScheduler.Run(ctx, &scheduler.RunGuard{}, heartbeat, func(runCtx context.Context) error {
		return runScheduled(runCtx, info.Name, selfID, discoverer, backupRunner, logger)
	}, func(runErr error) error {
		return logger.Error("scheduled backup run failed",
			logging.F("node", info.Name),
			logging.F("error", secretStore.Redact(runErr.Error())),
		)
	}, func() error {
		return logger.Info("scheduled backup run skipped", logging.F("node", info.Name))
	})
}

func runScheduled(
	ctx context.Context,
	node, selfID string,
	discoverer *Discoverer,
	runner *BackupRunner,
	logger *logging.Logger,
) error {
	runID, err := newRunID()
	if err != nil {
		return err
	}
	if err := logger.Info("backup run started",
		logging.F("node", node), logging.F("run_id", runID)); err != nil {
		return err
	}
	discovery, err := discoverer.Discover(ctx, DiscoveryOptions{SelfContainerID: selfID})
	if err != nil {
		return err
	}
	summary, err := runner.Run(ctx, node, discovery.Targets, discovery.Inactive)
	if err != nil {
		return err
	}
	if err := logger.Info("backup run finished",
		logging.F("node", node),
		logging.F("run_id", runID),
		logging.F("processed", summary.Processed),
		logging.F("succeeded", summary.Succeeded),
		logging.F("failed", summary.Failed),
		logging.F("skipped_stop", summary.SkippedStop),
		logging.F("inactive", summary.Inactive),
	); err != nil {
		return err
	}
	if summary.Failed > 0 {
		return fmt.Errorf("backup run %s had %d failed target(s)", runID, summary.Failed)
	}
	return nil
}

func newRunID() (string, error) {
	var value [16]byte
	if _, err := rand.Read(value[:]); err != nil {
		return "", fmt.Errorf("generate run ID: %w", err)
	}
	return hex.EncodeToString(value[:]), nil
}
