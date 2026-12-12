package command

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"

	"github.com/docker/docker/api/types/swarm"
	"github.com/pheelee/swarm-backup/internal/jobs"
	"github.com/pheelee/swarm-backup/internal/repository"
	"github.com/pheelee/swarm-backup/internal/snapshot"
)

type relabelOptions struct {
	Volume  string
	Node    string
	Set     map[string]string
	Unset   []string
	Force   bool
	Quiesce bool
}

func parseRelabelArgs(args []string) (relabelOptions, error) {
	usageError := func(message string) (relabelOptions, error) {
		return relabelOptions{}, fmt.Errorf("%w: %s", repository.ErrUsage, message)
	}
	if len(args) < 2 || args[0] != "relabel" {
		return usageError("expected relabel <volume> --node <hostname> (--set K=V | --unset K)...")
	}
	volume := args[1]
	if _, err := snapshot.PathForTarget("volume:" + volume); err != nil {
		return usageError(err.Error())
	}
	options := relabelOptions{Volume: volume, Set: make(map[string]string)}
	seenLabels := make(map[string]bool)
	seenFlags := make(map[string]bool)
	for index := 2; index < len(args); index++ {
		option := args[index]
		switch option {
		case "--node":
			if seenFlags[option] {
				return usageError("--node may be specified only once")
			}
			seenFlags[option] = true
			index++
			if index >= len(args) || strings.TrimSpace(args[index]) == "" ||
				strings.ContainsAny(args[index], "\r\n\t ,=&|()") {
				return usageError("--node requires a valid hostname")
			}
			options.Node = args[index]
		case "--set", "--unset":
			index++
			if index >= len(args) {
				return usageError(option + " requires a label")
			}
			key, value, hasValue := strings.Cut(args[index], "=")
			if option == "--set" && !hasValue || option == "--unset" && hasValue {
				return usageError(option + " has an invalid label argument")
			}
			if !strings.HasPrefix(key, "backup.") {
				return usageError("only backup.* labels may be changed")
			}
			if seenLabels[key] {
				return usageError("label " + key + " may be changed only once")
			}
			seenLabels[key] = true
			if option == "--set" {
				options.Set[key] = value
			} else {
				options.Unset = append(options.Unset, key)
			}
		case "--force", "--quiesce":
			if seenFlags[option] {
				return usageError(option + " may be specified only once")
			}
			seenFlags[option] = true
			if option == "--force" {
				options.Force = true
			} else {
				options.Quiesce = true
			}
		default:
			return usageError("unknown relabel option " + option)
		}
	}
	if options.Node == "" {
		return usageError("relabel requires --node")
	}
	if len(options.Set)+len(options.Unset) == 0 {
		return usageError("relabel requires at least one --set or --unset")
	}
	return options, nil
}

func executeRelabelCommand(
	ctx context.Context,
	options relabelOptions,
	runtime swarmJobRuntime,
	output io.Writer,
) error {
	if runtime.runner == nil || runtime.docker == nil || output == nil {
		return errors.New("relabel job runtime and output are required")
	}
	nodesCtx, cancel, err := repositoryCallContext(ctx)
	if err != nil {
		return err
	}
	nodes, nodeErr := runtime.docker.NodeList(nodesCtx, swarm.NodeListOptions{})
	cancel()
	if nodeErr != nil {
		return fmt.Errorf("list Swarm nodes: %w", nodeErr)
	}
	if _, err := selectActiveNodes(nodes, []string{options.Node}); err != nil {
		return err
	}
	services, err := listRestoreServices(ctx, runtime.docker)
	if err != nil {
		return err
	}
	if err := checkRestoreServiceReferences(options.Volume, services, options.Force, options.Quiesce); err != nil {
		return err
	}
	managerToken, err := resolveSecret(ctx, runtime.docker, "sb_manager_token")
	if err != nil {
		return err
	}
	secrets := append(append([]jobs.Secret(nil), runtime.secrets...), managerToken)
	name, err := newJobServiceName()
	if err != nil {
		return err
	}
	jobArgs := []string{"_job", "relabel", options.Volume}
	setKeys := make([]string, 0, len(options.Set))
	for key := range options.Set {
		setKeys = append(setKeys, key)
	}
	sort.Strings(setKeys)
	for _, key := range setKeys {
		value := options.Set[key]
		jobArgs = append(jobArgs, "--set", key+"="+value)
	}
	for _, key := range options.Unset {
		jobArgs = append(jobArgs, "--unset", key)
	}
	if options.Force {
		jobArgs = append(jobArgs, "--force")
	}
	if options.Quiesce {
		jobArgs = append(jobArgs, "--quiesce")
	}
	result, runErr := runtime.runner.Run(ctx, jobs.ServiceConfig{
		Name:                     name,
		Image:                    runtime.image,
		Args:                     jobArgs,
		TaskName:                 "relabel",
		Node:                     options.Node,
		Networks:                 runtime.networks,
		Secrets:                  secrets,
		Repository:               runtime.config.Repository,
		ManagerURL:               runtime.config.ManagerURL,
		S3Region:                 runtime.config.S3Region,
		S3BucketLookup:           runtime.config.S3BucketLookup,
		LockWait:                 runtime.config.LockWait,
		MountDockerSock:          true,
		SourceVolumeRoot:         runtime.config.VolumeRoot,
		WritableSourceVolumeRoot: true,
	})
	if len(result.Data) == 0 {
		return errors.Join(runErr, errors.New("relabel job returned no result data"))
	}
	var jobResult struct {
		Volume           string `json:"volume"`
		SnapshotID       string `json:"snapshot_id"`
		VolumeRemoved    bool   `json:"volume_removed"`
		ContentVerified  bool   `json:"content_verified"`
		MetadataVerified bool   `json:"metadata_verified"`
	}
	if !jsonObject(result.Data) || json.Unmarshal(result.Data, &jobResult) != nil ||
		jobResult.Volume != options.Volume {
		return errors.Join(runErr, errors.New("relabel job returned invalid result data"))
	}
	if runErr != nil {
		if jobResult.SnapshotID != "" {
			recoveryErr := writeRelabelRecoveryHint(output, options, jobResult.SnapshotID)
			return errors.Join(runErr, recoveryErr)
		}
		return runErr
	}
	if jobResult.SnapshotID == "" || !jobResult.ContentVerified || !jobResult.MetadataVerified {
		return errors.New("relabel job returned an incomplete verification result")
	}
	_, err = fmt.Fprintf(output,
		"relabeled volume=%s node=%s snapshot=%s content_verified=true metadata_verified=true\n",
		jobResult.Volume, options.Node, jobResult.SnapshotID,
	)
	return err
}

func writeRelabelRecoveryHint(output io.Writer, options relabelOptions, snapshotID string) error {
	quiesce := ""
	if options.Quiesce {
		quiesce = " --quiesce"
	}
	if _, err := fmt.Fprintf(output,
		"recovery required: snapshot=%s; restore it with: sb restore volume:%s --node %s --snapshot %s --overwrite --safety-copy%s\n",
		snapshotID, options.Volume, options.Node, snapshotID, quiesce,
	); err != nil {
		return err
	}
	return nil
}
