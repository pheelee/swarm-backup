package repository

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/pheelee/swarm-backup/internal/agent"
	"github.com/pheelee/swarm-backup/internal/alerts"
	"github.com/pheelee/swarm-backup/internal/config"
	"github.com/pheelee/swarm-backup/internal/dockeragent"
	"github.com/pheelee/swarm-backup/internal/failure"
	"github.com/pheelee/swarm-backup/internal/logging"
	"github.com/pheelee/swarm-backup/internal/resilience"
	"github.com/pheelee/swarm-backup/internal/restic"
	"github.com/pheelee/swarm-backup/internal/secrets"
	"github.com/pheelee/swarm-backup/internal/snapshot"
)

const (
	jobSecretDir     = "/run/secrets"
	workerResticTO   = 24 * time.Hour
	workerDockerTO   = 30 * time.Second
	workerAlertTO    = 10 * time.Second
	workerSourceRoot = "/source/volumes"
)

var ErrUnhealthy = errors.New("repository contains stale or duplicate targets")

func directEnvironment(environment []string) []string {
	secretNames := map[string]struct{}{
		"SB_REPO_PASSWORD":      {},
		"SB_REPO_PASSWORD_FILE": {},
		"SB_S3_ACCESS_KEY":      {},
		"SB_S3_ACCESS_KEY_FILE": {},
		"SB_S3_SECRET_KEY":      {},
		"SB_S3_SECRET_KEY_FILE": {},
	}
	filtered := make([]string, 0, len(environment))
	for _, entry := range environment {
		name, _, ok := strings.Cut(entry, "=")
		if !ok {
			filtered = append(filtered, entry)
			continue
		}
		if _, secret := secretNames[name]; !secret {
			filtered = append(filtered, entry)
		}
	}
	return filtered
}

func RunWorker(ctx context.Context, args []string, output io.Writer) int {
	return runWorker(ctx, args, output, jobSecretDir)
}

func containsWorkerArg(args []string, value string) bool {
	for _, arg := range args {
		if arg == value {
			return true
		}
	}
	return false
}

func runWorker(ctx context.Context, args []string, output io.Writer, secretDir string) int {
	task := ""
	if len(args) > 0 {
		task = args[0]
	}
	var store *secrets.Store
	var loadErr error
	if task != "noop" && task != "restore-preflight" {
		if task == "backup" || task == "relabel" ||
			task == "restore" && containsWorkerArg(args, "--quiesce") {
			store, loadErr = loadBackupJobSecretsAt(secretDir)
		} else {
			store, loadErr = loadJobSecretsAt(secretDir)
		}
	}
	var data any
	code, err := 1, loadErr
	if err == nil {
		if output != nil && task != "" {
			message := "starting " + task
			if store != nil {
				message = store.Redact(message)
			}
			err = json.NewEncoder(output).Encode(protocolResult{Type: "progress", Message: message})
		}
		if err == nil {
			code, data, err = executeWorkerTask(ctx, args, store, secretDir)
		}
	}
	code = workerExitCode(code, err)
	if err != nil && store != nil {
		err = store.RedactError(err)
	}
	if store != nil {
		task = store.Redact(task)
	}
	event := protocolResult{Type: "result", Task: task, ExitCode: &code}
	if data != nil {
		encoded, encodeErr := json.Marshal(data)
		if encodeErr != nil {
			err = errors.Join(err, fmt.Errorf("encode job result data: %w", encodeErr))
			code = 1
		} else if store != nil {
			encoded, encodeErr = redactWorkerData(encoded, store)
			if encodeErr != nil {
				err = errors.Join(err, fmt.Errorf("redact job result data: %w", encodeErr))
				code = 1
			} else {
				event.Data = encoded
			}
		} else {
			event.Data = encoded
		}
	}
	if err != nil {
		event.Error = err.Error()
	}
	if output == nil {
		return 1
	}
	if err := json.NewEncoder(output).Encode(event); err != nil {
		return 1
	}
	return code
}

func redactWorkerData(data []byte, store *secrets.Store) ([]byte, error) {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return nil, err
	}
	var redact func(any) (any, error)
	redact = func(value any) (any, error) {
		switch v := value.(type) {
		case string:
			return store.Redact(v), nil
		case []any:
			for i := range v {
				item, err := redact(v[i])
				if err != nil {
					return nil, err
				}
				v[i] = item
			}
		case map[string]any:
			clean := make(map[string]any, len(v))
			for key, item := range v {
				key = store.Redact(key)
				if _, exists := clean[key]; exists {
					return nil, errors.New("redacted result contains duplicate keys")
				}
				redacted, err := redact(item)
				if err != nil {
					return nil, err
				}
				clean[key] = redacted
			}
			return clean, nil
		}
		return value, nil
	}
	redacted, err := redact(value)
	if err != nil {
		return nil, err
	}
	return json.Marshal(redacted)
}

func workerExitCode(code int, err error) int {
	if err == nil {
		return code
	}
	if code == 0 {
		code = 1
	}
	if code == 1 && failure.Classify(err) == failure.Transient {
		return 4
	}
	return code
}

type protocolResult struct {
	Type     string          `json:"type"`
	Task     string          `json:"task,omitempty"`
	Message  string          `json:"message,omitempty"`
	ExitCode *int            `json:"exit_code,omitempty"`
	Data     json.RawMessage `json:"data,omitempty"`
	Error    string          `json:"error,omitempty"`
}

func executeWorkerTask(ctx context.Context, args []string, store *secrets.Store, secretDir string) (int, any, error) {
	if ctx == nil {
		return 1, nil, errors.New("job context is required")
	}
	if len(args) == 0 {
		return 2, nil, errors.New("job task is required")
	}
	task := args[0]
	if (task == "snapshots" || task == "forget-target") &&
		(len(args) != 2 || strings.TrimSpace(args[1]) == "") {
		return 2, nil, fmt.Errorf("%s task requires a target", task)
	}
	if task == "noop" {
		if len(args) != 1 {
			return 2, nil, errors.New("noop task takes no arguments")
		}
		return 0, struct {
			OK bool `json:"ok"`
		}{OK: true}, nil
	}
	if task == "restore-preflight" {
		if len(args) != 2 {
			return 2, nil, errors.New("restore-preflight task requires a destination volume")
		}
		result, err := runRestorePreflightWorker(ctx, args[1])
		if err != nil {
			return 1, nil, err
		}
		return 0, result, nil
	}
	if task != "init" && task != "ls" && task != "snapshots" &&
		task != "status" && task != "forget-target" && task != "backup" &&
		task != "restore" && task != "restore-preflight" && task != "relabel" {
		return 2, nil, fmt.Errorf("unknown repository job task %q", task)
	}
	if task == "backup" && (len(args) < 2 || args[1] != "now") {
		return 2, nil, errors.New("backup task requires now")
	}
	if task == "restore" && len(args) < 4 {
		return 2, nil, errors.New("restore task requires a target, snapshot ID, and destination")
	}
	if task == "relabel" && len(args) < 2 {
		return 2, nil, errors.New("relabel task requires a volume and label operation")
	}
	if task != "snapshots" && task != "forget-target" && task != "backup" &&
		task != "restore" && task != "relabel" && len(args) != 1 {
		return 2, nil, fmt.Errorf("%s task takes no arguments", task)
	}
	cfg, err := config.FromEnv()
	if err != nil {
		return 1, nil, err
	}
	if err := cfg.RequireRepository(); err != nil {
		return 1, nil, err
	}
	client, err := newResticClient(
		cfg, store, filepath.Join(secretDir, "sb_repo_password"),
		directEnvironment(os.Environ()),
	)
	if err != nil {
		return 1, nil, store.RedactError(err)
	}
	queries := &Queries{Restic: client, StaleAfter: cfg.StaleAfter}
	switch task {
	case "init":
		created, err := Initialize(ctx, client)
		if err != nil {
			return 1, nil, store.RedactError(err)
		}
		return 0, struct {
			Created bool `json:"created"`
		}{Created: created}, nil
	case "snapshots":
		result, err := queries.Snapshots(ctx, args[1])
		if err != nil {
			return 1, nil, store.RedactError(err)
		}
		return 0, result, nil
	case "forget-target":
		count, err := ForgetTarget(ctx, client, args[1])
		if err != nil {
			return 1, nil, store.RedactError(err)
		}
		return 0, struct {
			Forgotten int `json:"forgotten"`
		}{Forgotten: count}, nil
	case "backup":
		code, result, err := runBackupWorker(ctx, cfg, client, store, args[1:])
		return code, result, err
	case "restore":
		code, result, err := runRestoreWorker(ctx, cfg, client, store, args[1:])
		return code, result, err
	case "relabel":
		code, result, err := runRelabelWorker(ctx, cfg, client, store, args[1:])
		return code, result, err
	case "ls", "status":
		result, err := queries.List(ctx)
		if err != nil {
			return 1, nil, store.RedactError(err)
		}
		if task == "status" {
			var unhealthy []string
			for _, target := range result {
				if target.Stale || target.Duplicate {
					unhealthy = append(unhealthy, target.Target)
				}
			}
			if len(unhealthy) > 0 {
				return 1, result, fmt.Errorf("%w: %s", ErrUnhealthy, strings.Join(unhealthy, ", "))
			}
		}
		return 0, result, nil
	default:
		return 2, nil, fmt.Errorf("unknown repository job task %q", task)
	}
}

type backupWorkerOptions struct {
	IncludeInactive bool
	Targets         []string
}

type backupWorkerFailure struct {
	Target string `json:"target,omitempty"`
	Error  string `json:"error"`
}

type backupWorkerResult struct {
	Node             string                `json:"node"`
	Processed        int                   `json:"processed"`
	Succeeded        int                   `json:"succeeded"`
	Failed           int                   `json:"failed"`
	SkippedStop      int                   `json:"skipped_stop"`
	Inactive         int                   `json:"inactive"`
	SucceededTargets []string              `json:"succeeded_targets,omitempty"`
	SkippedTargets   []string              `json:"skipped_targets,omitempty"`
	MissingTargets   []string              `json:"missing_targets,omitempty"`
	Failures         []backupWorkerFailure `json:"failures,omitempty"`
}

func parseBackupWorkerOptions(args []string) (backupWorkerOptions, error) {
	options := backupWorkerOptions{}
	for index := 1; index < len(args); index++ {
		switch args[index] {
		case "--include-inactive":
			if options.IncludeInactive {
				return backupWorkerOptions{}, errors.New("--include-inactive may be specified only once")
			}
			options.IncludeInactive = true
		case "--target":
			index++
			if index >= len(args) {
				return backupWorkerOptions{}, errors.New("--target requires a target")
			}
			target := args[index]
			if _, err := snapshot.PathForTarget(target); err != nil {
				return backupWorkerOptions{}, err
			}
			for _, existing := range options.Targets {
				if existing == target {
					return backupWorkerOptions{}, fmt.Errorf("duplicate backup target %q", target)
				}
			}
			options.Targets = append(options.Targets, target)
		default:
			return backupWorkerOptions{}, fmt.Errorf("unknown backup option %q", args[index])
		}
	}
	if options.IncludeInactive && len(options.Targets) == 0 {
		return backupWorkerOptions{}, errors.New("--include-inactive requires at least one --target")
	}
	return options, nil
}

func runBackupWorker(
	ctx context.Context,
	cfg config.Config,
	resticClient *restic.Client,
	store *secrets.Store,
	args []string,
) (int, backupWorkerResult, error) {
	options, err := parseBackupWorkerOptions(args)
	if err != nil {
		return 2, backupWorkerResult{}, err
	}
	docker, err := dockeragent.NewLocalAgentClientWithTimeout(workerDockerTO)
	if err != nil {
		return 1, backupWorkerResult{}, err
	}
	info, err := docker.Info(ctx)
	if err != nil {
		return 1, backupWorkerResult{}, fmt.Errorf("read backup job node identity: %w", err)
	}
	if info.ID == "" {
		return 1, backupWorkerResult{}, errors.New("backup job Docker engine ID is required")
	}
	selfID, err := agent.ResolveJobContainerID(ctx, docker)
	if err != nil {
		return 1, backupWorkerResult{}, err
	}
	deliveryURL, err := store.Get("alert delivery URL")
	if err != nil {
		return 1, backupWorkerResult{}, err
	}
	managerToken, err := store.Get("manager API token")
	if err != nil {
		return 1, backupWorkerResult{}, err
	}
	alertClient, err := alerts.New(alerts.Config{
		DeliveryURL: deliveryURL,
		Timeout:     workerAlertTO,
		RetryPolicy: resilience.Policy{
			MaxAttempts:  3,
			InitialDelay: time.Second,
			MaxDelay:     5 * time.Second,
		},
		Logger: logging.New(io.Discard),
		Redact: store.Redact,
	})
	if err != nil {
		return 1, backupWorkerResult{}, err
	}
	discoverer, err := agent.NewDiscoverer(docker, alertClient, cfg.DefaultRetention)
	if err != nil {
		return 1, backupWorkerResult{}, err
	}
	managerQuiescer, err := agent.NewManagerQuiescer(cfg.ManagerURL, managerToken)
	if err != nil {
		return 1, backupWorkerResult{}, err
	}
	discovery, err := discoverer.Discover(ctx, agent.DiscoveryOptions{
		IncludeInactive: options.IncludeInactive,
		SelfContainerID: selfID,
	})
	if err != nil {
		return 1, backupWorkerResult{}, err
	}
	targets, inactive, skipped, missing, err := selectBackupTargets(discovery, options)
	if err != nil {
		return 1, backupWorkerResult{}, err
	}
	runner := &agent.BackupRunner{
		Restic:          resticClient,
		Verifier:        &agent.FilesystemVerifier{Docker: docker, VolumeRoot: workerSourceRoot},
		Docker:          docker,
		Quiescer:        managerQuiescer,
		Alerts:          alertClient,
		TempDir:         os.TempDir(),
		CleanupTimeout:  workerDockerTO,
		SelfContainerID: selfID,
		QuiesceNodeID:   info.SwarmNodeID,
	}
	summary, err := runner.Run(ctx, discovery.Node, targets, inactive)
	result := backupWorkerResult{
		Node:             summary.Node,
		Processed:        summary.Processed,
		Succeeded:        summary.Succeeded,
		Failed:           summary.Failed,
		SkippedStop:      summary.SkippedStop,
		Inactive:         summary.Inactive,
		SucceededTargets: summary.SucceededTargets,
		SkippedTargets:   skipped,
		MissingTargets:   missing,
	}
	for _, item := range summary.Failures {
		if item.Err != nil {
			result.Failures = append(result.Failures, backupWorkerFailure{
				Target: item.Target,
				Error:  store.Redact(item.Err.Error()),
			})
		}
	}
	if err != nil {
		return 1, result, store.RedactError(err)
	}
	if summary.Failed > 0 || summary.SkippedStop > 0 {
		return 1, result, fmt.Errorf("backup run on %s completed with failures", summary.Node)
	}
	return 0, result, nil
}

func selectBackupTargets(
	discovery agent.DiscoveryResult,
	options backupWorkerOptions,
) ([]agent.Target, int, []string, []string, error) {
	if len(options.Targets) == 0 {
		return discovery.Targets, discovery.Inactive, nil, nil, nil
	}
	available := make(map[string]agent.Target, len(discovery.Targets))
	for _, target := range discovery.Targets {
		available[target.Identity] = target
	}
	inactiveSet := make(map[string]struct{}, len(discovery.InactiveTargets))
	for _, target := range discovery.InactiveTargets {
		inactiveSet[target] = struct{}{}
	}
	targets := make([]agent.Target, 0, len(options.Targets))
	skipped := make([]string, 0)
	missing := make([]string, 0)
	inactive := 0
	for _, identity := range options.Targets {
		if target, ok := available[identity]; ok {
			targets = append(targets, target)
			continue
		}
		if _, ok := inactiveSet[identity]; ok {
			inactive++
			skipped = append(skipped, identity)
			continue
		}
		if options.IncludeInactive {
			return nil, 0, nil, nil, fmt.Errorf("requested target %q is not an eligible local volume", identity)
		}
		missing = append(missing, identity)
	}
	return targets, inactive, skipped, missing, nil
}

func loadJobSecretsAt(secretDir string) (*secrets.Store, error) {
	return secrets.Load(map[string]string{
		"repository password": filepath.Join(secretDir, "sb_repo_password"),
		"S3 access key":       filepath.Join(secretDir, "sb_s3_access_key"),
		"S3 secret key":       filepath.Join(secretDir, "sb_s3_secret_key"),
		"alert delivery URL":  filepath.Join(secretDir, "sb_shoutrrr_url"),
	})
}

func loadBackupJobSecretsAt(secretDir string) (*secrets.Store, error) {
	return secrets.Load(map[string]string{
		"repository password": filepath.Join(secretDir, "sb_repo_password"),
		"S3 access key":       filepath.Join(secretDir, "sb_s3_access_key"),
		"S3 secret key":       filepath.Join(secretDir, "sb_s3_secret_key"),
		"alert delivery URL":  filepath.Join(secretDir, "sb_shoutrrr_url"),
		"manager API token":   filepath.Join(secretDir, "sb_manager_token"),
	})
}

func newResticClient(
	cfg config.Config,
	store *secrets.Store,
	passwordFile string,
	baseEnvironment []string,
) (*restic.Client, error) {
	if store == nil {
		return nil, errors.New("repository secret store is required")
	}
	accessKey, err := store.Get("S3 access key")
	if err != nil {
		return nil, err
	}
	secretKey, err := store.Get("S3 secret key")
	if err != nil {
		return nil, err
	}
	return restic.New(restic.Config{
		Repository:      cfg.Repository,
		PasswordFile:    passwordFile,
		AccessKeyID:     accessKey,
		SecretAccessKey: secretKey,
		Region:          cfg.S3Region,
		BucketLookup:    cfg.S3BucketLookup,
		LockWait:        cfg.LockWait,
		Timeout:         workerResticTO,
		Redactions:      store.Redactions(),
		BaseEnvironment: baseEnvironment,
	})
}
