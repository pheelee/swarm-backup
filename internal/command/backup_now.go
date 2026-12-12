package command

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"

	"github.com/docker/docker/api/types/swarm"
	"github.com/pheelee/swarm-backup/internal/config"
	"github.com/pheelee/swarm-backup/internal/jobs"
	"github.com/pheelee/swarm-backup/internal/repository"
	"github.com/pheelee/swarm-backup/internal/resilience"
	"github.com/pheelee/swarm-backup/internal/snapshot"
)

type backupNowOptions struct {
	Nodes           []string
	Targets         []string
	IncludeInactive bool
}

func runSwarmBackupNow(ctx context.Context, args []string) int {
	options, err := parseBackupNowArgs(args)
	if err != nil {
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
	managerToken, err := resolveSecret(ctx, runtime.docker, "sb_manager_token")
	if err != nil {
		if !writeCommandError("sb", err) {
			return 1
		}
		return commandExitCode(err)
	}
	runtime.secrets = append(runtime.secrets, managerToken)
	callCtx, cancel, err := resilience.WithTimeout(ctx, repositoryAPITimeout)
	if err != nil {
		if !writeCommandError("sb", err) {
			return 1
		}
		return 1
	}
	nodes, listErr := runtime.docker.NodeList(callCtx, swarm.NodeListOptions{})
	cancel()
	if listErr != nil {
		if !writeCommandError("sb", fmt.Errorf("list Swarm nodes: %w", listErr)) {
			return 1
		}
		return 1
	}
	nodeNames, err := selectActiveNodes(nodes, options.Nodes)
	if err != nil {
		if !writeCommandError("sb", err) {
			return 1
		}
		return 2
	}
	if err := executeBackupJobs(
		ctx, options, nodeNames, runtime.config, runtime.image,
		runtime.secrets, runtime.networks, runtime.runner, os.Stdout,
	); err != nil {
		if !writeCommandError("sb", err) {
			return 1
		}
		return commandExitCode(err)
	}
	return 0
}

func parseBackupNowArgs(args []string) (backupNowOptions, error) {
	if len(args) < 2 || args[0] != "backup" || args[1] != "now" {
		return backupNowOptions{}, fmt.Errorf("%w: expected backup now [options]", repository.ErrUsage)
	}
	options := backupNowOptions{}
	for index := 2; index < len(args); index++ {
		switch args[index] {
		case "--node":
			index++
			if index >= len(args) || strings.TrimSpace(args[index]) == "" ||
				strings.ContainsAny(args[index], "\r\n\t ,=&|()") {
				return backupNowOptions{}, fmt.Errorf("%w: --node requires a valid hostname", repository.ErrUsage)
			}
			if containsString(options.Nodes, args[index]) {
				return backupNowOptions{}, fmt.Errorf("%w: duplicate node %q", repository.ErrUsage, args[index])
			}
			options.Nodes = append(options.Nodes, args[index])
		case "--target":
			index++
			if index >= len(args) {
				return backupNowOptions{}, fmt.Errorf("%w: --target requires a target", repository.ErrUsage)
			}
			if _, err := snapshot.PathForTarget(args[index]); err != nil {
				return backupNowOptions{}, fmt.Errorf("%w: %v", repository.ErrUsage, err)
			}
			if containsString(options.Targets, args[index]) {
				return backupNowOptions{}, fmt.Errorf("%w: duplicate target %q", repository.ErrUsage, args[index])
			}
			options.Targets = append(options.Targets, args[index])
		case "--include-inactive":
			if options.IncludeInactive {
				return backupNowOptions{}, fmt.Errorf("%w: --include-inactive may be specified once", repository.ErrUsage)
			}
			options.IncludeInactive = true
		default:
			return backupNowOptions{}, fmt.Errorf("%w: unknown backup option %q", repository.ErrUsage, args[index])
		}
	}
	if options.IncludeInactive && (len(options.Targets) == 0 || len(options.Nodes) == 0) {
		return backupNowOptions{}, fmt.Errorf(
			"%w: --include-inactive requires --target and --node", repository.ErrUsage,
		)
	}
	return options, nil
}

func selectActiveNodes(nodes []swarm.Node, requested []string) ([]string, error) {
	available := make(map[string]struct{})
	for _, node := range nodes {
		if node.Status.State == swarm.NodeStateReady && node.Description.Hostname != "" {
			if _, duplicate := available[node.Description.Hostname]; duplicate {
				return nil, fmt.Errorf("multiple Swarm nodes have hostname %q", node.Description.Hostname)
			}
			available[node.Description.Hostname] = struct{}{}
		}
	}
	if len(requested) == 0 {
		result := make([]string, 0, len(available))
		for hostname := range available {
			result = append(result, hostname)
		}
		sort.Strings(result)
		if len(result) == 0 {
			return nil, errors.New("swarm has no ready nodes")
		}
		return result, nil
	}
	result := make([]string, 0, len(requested))
	for _, hostname := range requested {
		if _, ok := available[hostname]; !ok {
			return nil, fmt.Errorf("swarm node %q is not ready or does not exist", hostname)
		}
		result = append(result, hostname)
	}
	return result, nil
}

func executeBackupJobs(
	ctx context.Context,
	options backupNowOptions,
	nodes []string,
	cfg config.Config,
	image string,
	secrets []jobs.Secret,
	networks []string,
	runner *jobs.Runner,
	output io.Writer,
) error {
	if runner == nil || output == nil {
		return errors.New("backup job runner and output are required")
	}
	var failures []error
	handledTargets := make(map[string]struct{}, len(options.Targets))
	for _, node := range nodes {
		name, err := newJobServiceName()
		if err != nil {
			failures = append(failures, err)
			continue
		}
		jobArgs := []string{"_job", "backup", "now"}
		if options.IncludeInactive {
			jobArgs = append(jobArgs, "--include-inactive")
		}
		for _, target := range options.Targets {
			jobArgs = append(jobArgs, "--target", target)
		}
		result, runErr := runner.Run(ctx, jobs.ServiceConfig{
			Name:             name,
			Image:            image,
			Args:             jobArgs,
			TaskName:         "backup",
			Node:             node,
			Networks:         networks,
			Secrets:          secrets,
			Repository:       cfg.Repository,
			ManagerURL:       cfg.ManagerURL,
			S3Region:         cfg.S3Region,
			S3BucketLookup:   cfg.S3BucketLookup,
			LockWait:         cfg.LockWait,
			MountDockerSock:  true,
			SourceVolumeRoot: cfg.VolumeRoot,
		})
		if len(result.Data) == 0 {
			failures = append(failures, errors.Join(fmt.Errorf("backup job on %s returned no result data", node), runErr))
			continue
		}
		decoded, decodeErr := decodeBackupJobResult(result.Data)
		if decodeErr != nil {
			failures = append(failures, errors.Join(fmt.Errorf("backup job on %s: %w", node, decodeErr), runErr))
			continue
		}
		for _, target := range decoded.SucceededTargets {
			handledTargets[target] = struct{}{}
		}
		for _, target := range decoded.SkippedTargets {
			handledTargets[target] = struct{}{}
		}
		for _, failure := range decoded.Failures {
			handledTargets[failure.Target] = struct{}{}
		}
		if err := writeBackupJobResult(output, result.Data); err != nil {
			failures = append(failures, errors.Join(fmt.Errorf("backup job on %s: %w", node, err), runErr))
			continue
		}
		if runErr != nil {
			failures = append(failures, fmt.Errorf("backup job on %s: %w", node, runErr))
		}
	}
	for _, target := range options.Targets {
		if _, ok := handledTargets[target]; !ok {
			failures = append(failures, fmt.Errorf(
				"target %q was not found on any selected ready node as an opted-in local volume",
				target,
			))
		}
	}
	return errors.Join(failures...)
}

type backupJobFailure struct {
	Target string `json:"target"`
	Error  string `json:"error"`
}

type backupJobSummary struct {
	Node             string             `json:"node"`
	Processed        int                `json:"processed"`
	Succeeded        int                `json:"succeeded"`
	Failed           int                `json:"failed"`
	SkippedStop      int                `json:"skipped_stop"`
	Inactive         int                `json:"inactive"`
	SucceededTargets []string           `json:"succeeded_targets"`
	SkippedTargets   []string           `json:"skipped_targets"`
	MissingTargets   []string           `json:"missing_targets"`
	Failures         []backupJobFailure `json:"failures"`
}

func decodeBackupJobResult(data json.RawMessage) (backupJobSummary, error) {
	if !jsonObject(data) {
		return backupJobSummary{}, errors.New("backup job returned invalid JSON data")
	}
	var result backupJobSummary
	if err := json.Unmarshal(data, &result); err != nil {
		return backupJobSummary{}, fmt.Errorf("decode backup job result: %w", err)
	}
	if result.Node == "" || result.Processed < 0 || result.Succeeded < 0 ||
		result.Failed < 0 || result.SkippedStop < 0 || result.Inactive < 0 {
		return backupJobSummary{}, errors.New("backup job returned invalid counters")
	}
	return result, nil
}

func writeBackupJobResult(output io.Writer, data json.RawMessage) error {
	result, err := decodeBackupJobResult(data)
	if err != nil {
		return err
	}
	if _, err := fmt.Fprintf(output,
		"node=%s processed=%d succeeded=%d failed=%d skipped_stop=%d inactive=%d\n",
		result.Node, result.Processed, result.Succeeded, result.Failed, result.SkippedStop, result.Inactive,
	); err != nil {
		return err
	}
	for _, target := range result.SkippedTargets {
		if _, err := fmt.Fprintf(output, "skipped target=%s\n", target); err != nil {
			return err
		}
	}
	for _, target := range result.MissingTargets {
		if _, err := fmt.Fprintf(output, "missing target=%s\n", target); err != nil {
			return err
		}
	}
	for _, failure := range result.Failures {
		if _, err := fmt.Fprintf(output, "failed target=%s error=%s\n", failure.Target, failure.Error); err != nil {
			return err
		}
	}
	return nil
}

func containsString(values []string, candidate string) bool {
	for _, value := range values {
		if value == candidate {
			return true
		}
	}
	return false
}
