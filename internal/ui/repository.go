package ui

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/pheelee/swarm-backup/internal/config"
	"github.com/pheelee/swarm-backup/internal/prune"
	"github.com/pheelee/swarm-backup/internal/repository"
	"github.com/pheelee/swarm-backup/internal/restic"
	"github.com/pheelee/swarm-backup/internal/secrets"
)

const (
	uiSecretDir     = "/run/secrets"
	uiResticTimeout = 24 * time.Hour
)

type RepositorySummary struct {
	ID        string `json:"id,omitempty"`
	SizeBytes int64  `json:"size_bytes"`
}

type ReadRepository interface {
	List(context.Context) ([]repository.TargetInfo, error)
	ListMetadata(context.Context) ([]repository.TargetInfo, error)
	Nodes(context.Context) ([]string, error)
	Snapshots(context.Context, string) ([]repository.SnapshotInfo, error)
	SnapshotMetadata(context.Context, string) ([]repository.SnapshotInfo, error)
	Retention(context.Context, string) (map[string][]string, error)
	SnapshotByID(context.Context, string) (repository.SnapshotInfo, error)
	RepositoryID(context.Context) (string, error)
	Summary(context.Context) (RepositorySummary, error)
}

type resticRepository struct {
	client     *restic.Client
	queries    *repository.Queries
	safetyKeep time.Duration
}

// NewReadRepository wraps an existing restic client for Web UI read queries.
func NewReadRepository(client *restic.Client, staleAfter, safetyKeep time.Duration) ReadRepository {
	return &resticRepository{
		client:     client,
		queries:    &repository.Queries{Restic: client, StaleAfter: staleAfter},
		safetyKeep: safetyKeep,
	}
}

func newReadRepository(cfg config.Config) (ReadRepository, error) {
	paths := map[string]string{
		"repository password": uiSecretDir + "/sb_repo_password",
		"S3 access key":       uiSecretDir + "/sb_s3_access_key",
		"S3 secret key":       uiSecretDir + "/sb_s3_secret_key",
	}
	store, err := secrets.Load(paths)
	if err != nil {
		return nil, errors.New("load repository credentials: " + err.Error())
	}
	access, err := store.Get("S3 access key")
	if err != nil {
		return nil, err
	}
	secret, err := store.Get("S3 secret key")
	if err != nil {
		return nil, err
	}
	client, err := restic.New(restic.Config{
		Binary:          envOr("SB_UI_RESTIC_BINARY", "/usr/local/bin/restic"),
		Repository:      cfg.Repository,
		PasswordFile:    uiSecretDir + "/sb_repo_password",
		AccessKeyID:     access,
		SecretAccessKey: secret,
		Region:          cfg.S3Region,
		BucketLookup:    cfg.S3BucketLookup,
		LockWait:        cfg.LockWait,
		Timeout:         uiResticTimeout,
		Redactions:      store.Redactions(),
		BaseEnvironment: resticEnvironment(),
	})
	if err != nil {
		return nil, errors.New("configure read-only repository access: " + store.Redact(err.Error()))
	}
	return &resticRepository{client: client, queries: &repository.Queries{Restic: client, StaleAfter: cfg.StaleAfter}, safetyKeep: cfg.SafetyKeep}, nil
}

func resticEnvironment() []string {
	env := []string{"PATH=/usr/local/bin:/usr/bin:/bin", "HOME=/tmp", "TMPDIR=/tmp"}
	for _, key := range []string{"XDG_CACHE_HOME", "TZ", "SSL_CERT_FILE", "SSL_CERT_DIR"} {
		if value, ok := os.LookupEnv(key); ok && !strings.ContainsAny(value, "\r\n") {
			env = append(env, key+"="+value)
		}
	}
	return env
}

func (r *resticRepository) List(ctx context.Context) ([]repository.TargetInfo, error) {
	return r.queries.List(ctx)
}
func (r *resticRepository) ListMetadata(ctx context.Context) ([]repository.TargetInfo, error) {
	return r.queries.ListMetadata(ctx)
}
func (r *resticRepository) Nodes(ctx context.Context) ([]string, error) {
	messages, err := r.client.RunJSON(ctx, "snapshots", "--tag", "sb", "--json")
	if err != nil {
		return nil, fmt.Errorf("list snapshots for node inventory: %w", err)
	}
	items, err := prune.ParseSnapshots(messages)
	if err != nil {
		return nil, err
	}
	seen := make(map[string]struct{})
	for _, item := range items {
		if item.Metadata.Node != "" {
			seen[item.Metadata.Node] = struct{}{}
		}
	}
	result := make([]string, 0, len(seen))
	for node := range seen {
		result = append(result, node)
	}
	sort.Strings(result)
	return result, nil
}
func (r *resticRepository) Snapshots(ctx context.Context, target string) ([]repository.SnapshotInfo, error) {
	return r.queries.Snapshots(ctx, target)
}
func (r *resticRepository) SnapshotMetadata(ctx context.Context, target string) ([]repository.SnapshotInfo, error) {
	return r.queries.SnapshotMetadata(ctx, target)
}
func (r *resticRepository) Retention(ctx context.Context, target string) (map[string][]string, error) {
	return prune.EvaluateTargetRetention(ctx, r.client, target, r.safetyKeep)
}
func (r *resticRepository) SnapshotByID(ctx context.Context, id string) (repository.SnapshotInfo, error) {
	return r.queries.SnapshotByID(ctx, id)
}
func (r *resticRepository) RepositoryID(ctx context.Context) (string, error) {
	result, err := r.client.Run(ctx, "cat", "config")
	if err != nil {
		return "", fmt.Errorf("read repository config: %w", err)
	}
	var repoConfig struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(result.Stdout, &repoConfig); err != nil {
		return "", errors.New("invalid repository config response")
	}
	return repoConfig.ID, nil
}
func (r *resticRepository) Summary(ctx context.Context) (RepositorySummary, error) {
	repoID, err := r.RepositoryID(ctx)
	if err != nil {
		return RepositorySummary{}, err
	}
	snapshots, err := r.client.RunJSON(ctx, "snapshots", "--tag", "sb", "--json")
	if err != nil {
		return RepositorySummary{}, fmt.Errorf("list repository snapshots: %w", err)
	}
	if len(snapshots) == 0 {
		return RepositorySummary{ID: repoID}, nil
	}
	messages, err := r.client.RunJSON(ctx, "stats", "--tag", "sb", "--mode", "raw-data", "--json")
	if err != nil {
		return RepositorySummary{}, fmt.Errorf("read repository statistics: %w", err)
	}
	if len(messages) != 1 {
		return RepositorySummary{}, fmt.Errorf("restic stats returned %d results", len(messages))
	}
	var stats struct {
		TotalSize json.Number `json:"total_size"`
	}
	decoder := json.NewDecoder(bytes.NewReader(messages[0]))
	decoder.UseNumber()
	if err := decoder.Decode(&stats); err != nil {
		return RepositorySummary{}, errors.New("invalid repository statistics")
	}
	size, err := strconv.ParseInt(string(stats.TotalSize), 10, 64)
	if err != nil || size < 0 {
		return RepositorySummary{}, errors.New("invalid repository size")
	}
	return RepositorySummary{ID: repoID, SizeBytes: size}, nil
}
