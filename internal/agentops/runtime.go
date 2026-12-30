package agentops

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"time"

	"github.com/pheelee/swarm-backup/internal/agent"
	"github.com/pheelee/swarm-backup/internal/alerts"
	"github.com/pheelee/swarm-backup/internal/config"
	"github.com/pheelee/swarm-backup/internal/dockeragent"
	pb "github.com/pheelee/swarm-backup/internal/gen/swarmbackup/v1"
	"github.com/pheelee/swarm-backup/internal/grpcclient"
	"github.com/pheelee/swarm-backup/internal/logging"
	"github.com/pheelee/swarm-backup/internal/resilience"
	"github.com/pheelee/swarm-backup/internal/restic"
	"github.com/pheelee/swarm-backup/internal/scheduler"
	"github.com/pheelee/swarm-backup/internal/secrets"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	defaultSecretDir     = "/run/secrets"
	defaultResticBinary  = "restic"
	resticCommandTimeout = 24 * time.Hour
	dockerCommandTimeout = 30 * time.Second
	alertCommandTimeout  = 10 * time.Second
)

// Version is the build version reported by agents during gRPC registration.
var Version = "0.1.0"

// Run starts the agent runtime: outbound gRPC control stream + integrated
// operation executor + scheduled backup loop.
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
	dockerClient, err := dockeragent.NewLocalRelabelClientWithTimeout(dockerCommandTimeout)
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
	selfID, err := agent.ResolveSelfContainerID(ctx, dockerClient)
	if err != nil {
		_ = logger.Info("running without matching agent container label", logging.F("detail", err.Error()))
		selfID = ""
	}
	discoverer, err := agent.NewDiscoverer(dockerClient, alertClient, cfg.DefaultRetention)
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

	executor := &Executor{
		Docker:           dockerClient,
		Restic:           resticClient,
		Discoverer:       discoverer,
		SourceVerifier:   &agent.FilesystemVerifier{Docker: dockerClient, VolumeRoot: defaultSourceRoot},
		TargetVerifier:   &agent.FilesystemVerifier{Docker: dockerClient, VolumeRoot: defaultTargetRoot},
		DefaultRetention: cfg.DefaultRetention,
		StaleAfter:       cfg.StaleAfter,
		NodeName:         info.Name,
		SwarmNodeID:      info.SwarmNodeID,
		SelfContainerID:  selfID,
		SourceRoot:       defaultSourceRoot,
		TargetRoot:       defaultTargetRoot,
		CleanupTimeout:   dockerCommandTimeout,
	}

	nodeID := info.SwarmNodeID
	if nodeID == "" {
		nodeID = info.ID
	}
	grpcClient, err := grpcclient.Dial(grpcclient.Config{
		Address:      cfg.ManagerGRPCAddr,
		Token:        managerToken,
		NodeID:       nodeID,
		Hostname:     info.Name,
		Arch:         runtime.GOARCH,
		AgentVersion: Version,
		OnHeartbeat: func() {
			_ = heartbeat.Touch()
		},
		OnDisconnect: func(discErr error) {
			_ = logger.Error("manager gRPC stream disconnected",
				logging.F("node", info.Name),
				logging.F("error", secretStore.Redact(discErr.Error())),
			)
		},
	}, executor)
	if err != nil {
		return err
	}
	defer func() { _ = grpcClient.Close() }()

	quiescer, err := agent.NewGRPCQuiescer(grpcClient)
	if err != nil {
		return err
	}
	backupRunner := &agent.BackupRunner{
		Restic:          resticClient,
		Verifier:        executor.SourceVerifier,
		Docker:          dockerClient,
		Quiescer:        quiescer,
		Alerts:          alertClient,
		TempDir:         os.TempDir(),
		CleanupTimeout:  dockerCommandTimeout,
		SelfContainerID: selfID,
		QuiesceNodeID:   info.SwarmNodeID,
	}
	executor.BackupRunner = backupRunner
	executor.Quiescer = quiescer
	executor.OnInventoryDirty = grpcClient.TriggerInventoryPush

	cronScheduler, err := scheduler.New(cfg.Schedule, info.ID, cfg.Jitter, nil)
	if err != nil {
		return err
	}
	if err := logger.Info("agent started",
		logging.F("node", info.Name),
		logging.F("manager_grpc", cfg.ManagerGRPCAddr),
		logging.F("schedule", cfg.Schedule),
		logging.F("jitter", cronScheduler.Jitter()),
	); err != nil {
		return err
	}

	go func() {
		_ = grpcClient.Run(ctx)
	}()

	return cronScheduler.Run(ctx, &scheduler.RunGuard{}, heartbeat, func(runCtx context.Context) error {
		return runScheduled(runCtx, info.Name, selfID, discoverer, backupRunner, executor, logger)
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
	discoverer *agent.Discoverer,
	runner *agent.BackupRunner,
	executor *Executor,
	logger *logging.Logger,
) error {
	runID := newAgentRunID()
	started := time.Now().UTC()
	_ = logger.Info("backup run started", logging.F("node", node), logging.F("run_id", runID))

	discovered, err := discoverer.Discover(ctx, agent.DiscoveryOptions{SelfContainerID: selfID})
	if err != nil {
		executor.SetLastScheduledRun(&pb.ScheduledRunSummary{
			RunId:      runID,
			StartedAt:  timestamppb.New(started),
			FinishedAt: timestamppb.Now(),
			Status:     "failed",
			LastError:  err.Error(),
		})
		return err
	}
	summary, runErr := runner.Run(ctx, discovered.Node, discovered.Targets, discovered.Inactive)
	status := "completed"
	lastErr := ""
	if runErr != nil {
		status = "failed"
		lastErr = runErr.Error()
	} else if summary.Failed > 0 || summary.SkippedStop > 0 {
		status = "failed"
		if len(summary.Failures) > 0 && summary.Failures[0].Err != nil {
			lastErr = summary.Failures[0].Err.Error()
		}
	}
	executor.SetLastScheduledRun(&pb.ScheduledRunSummary{
		RunId:           runID,
		StartedAt:       timestamppb.New(started),
		FinishedAt:      timestamppb.Now(),
		Status:          status,
		ActiveTargets:   int32(len(discovered.Targets)),
		InactiveTargets: int32(discovered.Inactive),
		FailedTargets:   int32(summary.Failed + summary.SkippedStop),
		LastError:       lastErr,
	})
	if executor.OnInventoryDirty != nil {
		executor.OnInventoryDirty()
	}
	if err := logger.Info("backup run finished",
		logging.F("node", discovered.Node),
		logging.F("run_id", runID),
		logging.F("succeeded", summary.Succeeded),
		logging.F("failed", summary.Failed),
		logging.F("inactive", discovered.Inactive),
	); err != nil {
		return err
	}
	return runErr
}

func newAgentRunID() string {
	var raw [12]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return fmt.Sprintf("run-%d", time.Now().UnixNano())
	}
	return "run-" + hex.EncodeToString(raw[:])
}
