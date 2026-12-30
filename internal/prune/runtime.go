package prune

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/pheelee/swarm-backup/internal/alerts"
	"github.com/pheelee/swarm-backup/internal/checkstatus"
	"github.com/pheelee/swarm-backup/internal/config"
	"github.com/pheelee/swarm-backup/internal/logging"
	"github.com/pheelee/swarm-backup/internal/resilience"
	"github.com/pheelee/swarm-backup/internal/restic"
	"github.com/pheelee/swarm-backup/internal/secrets"
)

const (
	defaultSecretDir    = "/run/secrets"
	defaultResticBinary = "restic"
	resticTimeout       = 24 * time.Hour
	alertTimeout        = 10 * time.Second
)

func PreviewFromEnv(ctx context.Context) (PreviewReport, error) {
	if ctx == nil {
		return PreviewReport{}, errors.New("prune preview context is required")
	}
	cfg, err := config.FromEnv()
	if err != nil {
		return PreviewReport{}, err
	}
	if err := cfg.RequireRepository(); err != nil {
		return PreviewReport{}, err
	}
	secretStore, err := secrets.Load(map[string]string{
		"repository password": filepath.Join(defaultSecretDir, "sb_repo_password"),
		"S3 access key":       filepath.Join(defaultSecretDir, "sb_s3_access_key"),
		"S3 secret key":       filepath.Join(defaultSecretDir, "sb_s3_secret_key"),
	})
	if err != nil {
		return PreviewReport{}, err
	}
	accessKey, err := secretStore.Get("S3 access key")
	if err != nil {
		return PreviewReport{}, err
	}
	secretKey, err := secretStore.Get("S3 secret key")
	if err != nil {
		return PreviewReport{}, err
	}
	client, err := restic.New(restic.Config{
		Binary: defaultResticBinary, Repository: cfg.Repository,
		PasswordFile: filepath.Join(defaultSecretDir, "sb_repo_password"),
		AccessKeyID:  accessKey, SecretAccessKey: secretKey, Region: cfg.S3Region,
		BucketLookup: cfg.S3BucketLookup, LockWait: cfg.LockWait, Timeout: resticTimeout,
		Redactions: secretStore.Redactions(),
	})
	if err != nil {
		return PreviewReport{}, secretStore.RedactError(err)
	}
	report, err := Preview(ctx, cfg, client)
	if err != nil {
		return PreviewReport{}, secretStore.RedactError(err)
	}
	for index := range report.Operations {
		report.Operations[index].Output = secretStore.Redact(report.Operations[index].Output)
	}
	return report, nil
}

func Run(ctx context.Context) error {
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
	})
	if err != nil {
		return err
	}
	err = secretStore.RedactError(runWithConfig(ctx, cfg, secretStore))
	return err
}

func RunNow(ctx context.Context) error {
	if ctx == nil {
		return errors.New("prune context is required")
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
	})
	if err != nil {
		return err
	}
	service, err := newServiceFromConfig(cfg, secretStore)
	if err != nil {
		return secretStore.RedactError(err)
	}
	_, err = service.Run(ctx)
	return secretStore.RedactError(err)
}

func runWithConfig(ctx context.Context, cfg config.Config, secretStore *secrets.Store) error {
	service, err := newServiceFromConfig(cfg, secretStore)
	if err != nil {
		return err
	}
	return service.Serve(ctx)
}

func newServiceFromConfig(cfg config.Config, secretStore *secrets.Store) (*Service, error) {
	if secretStore == nil {
		return nil, errors.New("secret store is required")
	}
	logger := logging.NewRedacting(os.Stdout, secretStore.Redact)
	accessKey, err := secretStore.Get("S3 access key")
	if err != nil {
		return nil, err
	}
	secretKey, err := secretStore.Get("S3 secret key")
	if err != nil {
		return nil, err
	}
	deliveryURL, err := secretStore.Get("alert delivery URL")
	if err != nil {
		return nil, err
	}
	client, err := restic.New(restic.Config{
		Binary:          defaultResticBinary,
		Repository:      cfg.Repository,
		PasswordFile:    filepath.Join(defaultSecretDir, "sb_repo_password"),
		AccessKeyID:     accessKey,
		SecretAccessKey: secretKey,
		Region:          cfg.S3Region,
		BucketLookup:    cfg.S3BucketLookup,
		LockWait:        cfg.LockWait,
		Timeout:         resticTimeout,
		Redactions:      secretStore.Redactions(),
	})
	if err != nil {
		return nil, err
	}
	alertClient, err := alerts.New(alerts.Config{
		DeliveryURL: deliveryURL,
		Timeout:     alertTimeout,
		RetryPolicy: resilience.Policy{
			MaxAttempts:  3,
			InitialDelay: time.Second,
			MaxDelay:     5 * time.Second,
		},
		Logger: logger,
		Redact: secretStore.Redact,
	})
	if err != nil {
		return nil, err
	}
	service, err := New(cfg, client, alertClient, logger)
	if err != nil {
		return nil, err
	}
	service.CheckStatusPath = checkstatus.DefaultPath
	if path := strings.TrimSpace(os.Getenv("SB_CHECK_STATUS_FILE")); path != "" {
		service.CheckStatusPath = path
	}
	return service, nil
}
