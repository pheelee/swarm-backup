package command

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/docker/docker/api/types/filters"
	"github.com/docker/docker/api/types/network"
	"github.com/docker/docker/api/types/swarm"
	dockerclient "github.com/docker/docker/client"
	"github.com/pheelee/swarm-backup/internal/config"
	"github.com/pheelee/swarm-backup/internal/dockeroperator"
	"github.com/pheelee/swarm-backup/internal/jobs"
	"github.com/pheelee/swarm-backup/internal/repository"
	"github.com/pheelee/swarm-backup/internal/resilience"
)

const (
	defaultControlNetwork = "sb-control"
	repositoryAPITimeout  = 30 * time.Second
)

func runSwarmRepositoryCommand(ctx context.Context, args []string) int {
	if err := validateRepositoryCommand(args); err != nil {
		if !writeCommandError("sb", err) {
			return 1
		}
		return 2
	}
	runtime, err := newSwarmJobRuntime(ctx)
	if err != nil {
		if !writeCommandError("sb", err) {
			return 1
		}
		return commandExitCode(err)
	}
	var commandErr error
	switch args[0] {
	case "restore":
		options, parseErr := parseRestoreArgs(args)
		if parseErr != nil {
			commandErr = parseErr
		} else {
			commandErr = executeRestoreCommand(ctx, options, runtime, os.Stdout)
		}
	case "relabel":
		options, parseErr := parseRelabelArgs(args)
		if parseErr != nil {
			commandErr = parseErr
		} else {
			commandErr = executeRelabelCommand(ctx, options, runtime, os.Stdout)
		}
	default:
		commandErr = executeRepositoryJob(
			ctx, args, runtime.config, runtime.image, runtime.secrets, runtime.networks, runtime.runner, os.Stdout,
		)
	}
	if commandErr != nil {
		if !writeCommandError("sb", commandErr) {
			return 1
		}
		return commandExitCode(commandErr)
	}
	return 0
}

type swarmJobRuntime struct {
	config   config.Config
	image    string
	docker   dockerclient.APIClient
	secrets  []jobs.Secret
	networks []string
	runner   *jobs.Runner
}

func newSwarmJobRuntime(ctx context.Context) (swarmJobRuntime, error) {
	cfg, err := config.FromEnv()
	if err == nil {
		err = cfg.RequireRepository()
	}
	if err != nil {
		return swarmJobRuntime{}, fmt.Errorf("%w: %w", repository.ErrUsage, err)
	}
	image := strings.TrimSpace(os.Getenv("SB_JOB_IMAGE"))
	if image == "" {
		return swarmJobRuntime{}, fmt.Errorf("%w: SB_JOB_IMAGE is required for Swarm commands", repository.ErrUsage)
	}
	docker, err := dockeroperator.NewClient()
	if err != nil {
		return swarmJobRuntime{}, err
	}
	apiCtx, cancel, err := resilience.WithTimeout(ctx, repositoryAPITimeout)
	if err != nil {
		return swarmJobRuntime{}, err
	}
	info, err := docker.Info(apiCtx)
	cancel()
	if err != nil {
		return swarmJobRuntime{}, fmt.Errorf("read Swarm manager state: %w", err)
	}
	if !info.Swarm.ControlAvailable || info.Swarm.LocalNodeState != swarm.LocalNodeStateActive {
		return swarmJobRuntime{}, errors.New("swarm manager mode is required")
	}
	secretRefs, err := resolveSecrets(ctx, docker)
	if err != nil {
		return swarmJobRuntime{}, err
	}
	networkIDs, err := resolveNetworks(ctx, docker, cfg.S3Network)
	if err != nil {
		return swarmJobRuntime{}, err
	}
	runner, err := jobs.NewRunner(docker)
	if err != nil {
		return swarmJobRuntime{}, err
	}
	runner.LogOutput = os.Stderr
	return swarmJobRuntime{
		config: cfg, image: image, docker: docker,
		secrets: secretRefs, networks: networkIDs, runner: runner,
	}, nil
}

func validateRepositoryCommand(args []string) error {
	if len(args) == 1 && (args[0] == "init" || args[0] == "ls" || args[0] == "status") {
		return nil
	}
	if len(args) == 2 && args[0] == "snapshots" && strings.TrimSpace(args[1]) != "" {
		return nil
	}
	if len(args) == 3 && args[0] == "forget-target" &&
		strings.TrimSpace(args[1]) != "" && args[2] == "--yes" {
		return nil
	}
	if len(args) > 0 && args[0] == "restore" {
		_, err := parseRestoreArgs(args)
		return err
	}
	if len(args) > 0 && args[0] == "relabel" {
		_, err := parseRelabelArgs(args)
		return err
	}
	return fmt.Errorf("%w: expected init, ls, snapshots <target>, status, forget-target <target> --yes, restore, or relabel",
		repository.ErrUsage)
}

func executeRepositoryJob(
	ctx context.Context,
	args []string,
	cfg config.Config,
	image string,
	secrets []jobs.Secret,
	networks []string,
	runner *jobs.Runner,
	output io.Writer,
) error {
	if err := validateRepositoryCommand(args); err != nil {
		return err
	}
	if runner == nil || output == nil {
		return errors.New("repository job runner and output are required")
	}
	name, err := newJobServiceName()
	if err != nil {
		return err
	}
	task := args[0]
	jobArgs := append([]string{"_job"}, args...)
	if task == "forget-target" {
		jobArgs = jobArgs[:len(jobArgs)-1]
	}
	result, runErr := runner.Run(ctx, jobs.ServiceConfig{
		Name:           name,
		Image:          image,
		Args:           jobArgs,
		TaskName:       task,
		Networks:       networks,
		Secrets:        secrets,
		Repository:     cfg.Repository,
		ManagerURL:     cfg.ManagerURL,
		S3Region:       cfg.S3Region,
		S3BucketLookup: cfg.S3BucketLookup,
		LockWait:       cfg.LockWait,
	})
	if len(result.Data) == 0 {
		return errors.Join(runErr, fmt.Errorf("%s job returned no result data", task))
	}
	target := ""
	if task == "snapshots" || task == "forget-target" {
		target = args[1]
	}
	if err := writeRepositoryJobResult(output, task, target, result.Data); err != nil {
		return errors.Join(runErr, err)
	}
	return runErr
}

func writeRepositoryJobResult(output io.Writer, task, target string, data json.RawMessage) error {
	switch task {
	case "init":
		if !jsonObject(data) {
			return errors.New("init job returned invalid JSON data")
		}
		var result struct {
			Created bool `json:"created"`
		}
		if err := json.Unmarshal(data, &result); err != nil {
			return fmt.Errorf("decode init job result: %w", err)
		}
		message := "Repository already initialized."
		if result.Created {
			message = "Repository initialized."
		}
		_, err := fmt.Fprintln(output, message)
		return err
	case "snapshots":
		var snapshots []repository.SnapshotInfo
		if err := json.Unmarshal(data, &snapshots); err != nil || snapshots == nil {
			return errors.New("snapshots job returned invalid JSON data")
		}
		return repository.WriteSnapshots(output, snapshots)
	case "forget-target":
		if !jsonObject(data) {
			return errors.New("forget-target job returned invalid JSON data")
		}
		var result struct {
			Forgotten int `json:"forgotten"`
		}
		if err := json.Unmarshal(data, &result); err != nil {
			return fmt.Errorf("decode forget-target job result: %w", err)
		}
		if result.Forgotten < 0 {
			return errors.New("forget-target job returned a negative snapshot count")
		}
		_, err := fmt.Fprintf(output, "Forgot %d snapshots for %s.\n", result.Forgotten, target)
		return err
	case "ls", "status":
		var targets []repository.TargetInfo
		if err := json.Unmarshal(data, &targets); err != nil || targets == nil {
			return fmt.Errorf("%s job returned invalid JSON data", task)
		}
		return repository.WriteTargets(output, targets)
	default:
		return fmt.Errorf("unsupported repository job result %q", task)
	}
}

func jsonObject(data json.RawMessage) bool {
	data = bytes.TrimSpace(data)
	return len(data) > 0 && data[0] == '{' && json.Valid(data)
}

func writeCommandError(component string, err error) bool {
	_, writeErr := fmt.Fprintf(os.Stderr, "%s: %s\n", component, err)
	return writeErr == nil
}

func resolveSecrets(ctx context.Context, docker interface {
	SecretList(context.Context, swarm.SecretListOptions) ([]swarm.Secret, error)
}) ([]jobs.Secret, error) {
	names := []string{
		"sb_repo_password",
		"sb_s3_access_key",
		"sb_s3_secret_key",
		"sb_shoutrrr_url",
	}
	result := make([]jobs.Secret, 0, len(names))
	for _, name := range names {
		secret, err := resolveSecret(ctx, docker, name)
		if err != nil {
			return nil, err
		}
		result = append(result, secret)
	}
	return result, nil
}

func resolveSecret(ctx context.Context, docker interface {
	SecretList(context.Context, swarm.SecretListOptions) ([]swarm.Secret, error)
}, name string) (jobs.Secret, error) {
	callCtx, cancel, err := resilience.WithTimeout(ctx, repositoryAPITimeout)
	if err != nil {
		return jobs.Secret{}, err
	}
	query := filters.NewArgs()
	query.Add("name", name)
	items, listErr := docker.SecretList(callCtx, swarm.SecretListOptions{Filters: query})
	cancel()
	if listErr != nil {
		return jobs.Secret{}, fmt.Errorf("find Swarm secret %s: %w", name, listErr)
	}
	var found []swarm.Secret
	for _, item := range items {
		if item.Spec.Name == name {
			found = append(found, item)
		}
	}
	if len(found) != 1 || found[0].ID == "" {
		return jobs.Secret{}, fmt.Errorf("expected exactly one Swarm secret named %s", name)
	}
	return jobs.Secret{ID: found[0].ID, Name: name}, nil
}

func resolveNetworks(ctx context.Context, docker interface {
	NetworkList(context.Context, network.ListOptions) ([]network.Summary, error)
}, s3Network string) ([]string, error) {
	names := []string{strings.TrimSpace(valueOr(os.Getenv("SB_CONTROL_NETWORK"), defaultControlNetwork))}
	if s3Network = strings.TrimSpace(s3Network); s3Network != "" && s3Network != names[0] {
		names = append(names, s3Network)
	}
	result := make([]string, 0, len(names))
	for _, name := range names {
		callCtx, cancel, err := resilience.WithTimeout(ctx, repositoryAPITimeout)
		if err != nil {
			return nil, err
		}
		query := filters.NewArgs()
		query.Add("name", name)
		items, listErr := docker.NetworkList(callCtx, network.ListOptions{Filters: query})
		cancel()
		if listErr != nil {
			return nil, fmt.Errorf("find Swarm network %s: %w", name, listErr)
		}
		var found []network.Summary
		for _, item := range items {
			if item.Name == name && item.ID != "" {
				found = append(found, item)
			}
		}
		if len(found) != 1 {
			return nil, fmt.Errorf("expected exactly one Swarm network named %s", name)
		}
		result = append(result, found[0].ID)
	}
	return result, nil
}

func newJobServiceName() (string, error) {
	var value [8]byte
	if _, err := rand.Read(value[:]); err != nil {
		return "", fmt.Errorf("generate job service name: %w", err)
	}
	return "sb-job-" + hex.EncodeToString(value[:]), nil
}

func valueOr(value, fallback string) string {
	if value == "" {
		return fallback
	}
	return value
}
