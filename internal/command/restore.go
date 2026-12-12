package command

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"time"

	"github.com/docker/docker/api/types/swarm"
	"github.com/pheelee/swarm-backup/internal/jobs"
	"github.com/pheelee/swarm-backup/internal/repository"
	"github.com/pheelee/swarm-backup/internal/resilience"
	"github.com/pheelee/swarm-backup/internal/snapshot"
)

func executeRestoreCommand(
	ctx context.Context,
	options restoreOptions,
	runtime swarmJobRuntime,
	output io.Writer,
) error {
	if runtime.runner == nil || runtime.docker == nil || output == nil {
		return errors.New("restore job runtime and output are required")
	}
	destination, err := restoreDestination(options)
	if err != nil {
		return err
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

	candidates, err := queryRestoreSnapshots(ctx, options, runtime)
	if err != nil {
		return err
	}
	selected, err := repository.SelectRestoreSnapshot(
		candidates, options.SnapshotID, options.FromNode, time.Now(), runtime.config.StaleAfter,
	)
	if err != nil {
		return err
	}
	if selected.Root == nil {
		return errors.New("selected snapshot does not contain volume-root metadata and cannot be restored losslessly")
	}

	services, err := listRestoreServices(ctx, runtime.docker)
	if err != nil {
		return err
	}
	if err := checkRestoreServiceReferences(destination, services, options.Force, options.Quiesce); err != nil {
		return err
	}
	references := restoreServiceReferences(destination, services)
	var managerToken jobs.Secret
	if options.Quiesce {
		managerToken, err = resolveSecret(ctx, runtime.docker, "sb_manager_token")
		if err != nil {
			return err
		}
	}
	if options.DryRun {
		preflight, err := runRestorePreflightJob(ctx, options, destination, runtime)
		if err != nil {
			return err
		}
		preconditionsOK := (len(references) == 0 || options.Force || options.Quiesce) &&
			(len(preflight.LocalConsumers) == 0 || options.Force) &&
			(preflight.DestinationEmpty || options.Overwrite) &&
			(!preflight.VolumeExists || preflight.SourceVerified)
		localConsumers := "none"
		if len(preflight.LocalConsumers) > 0 {
			localConsumers = strings.Join(preflight.LocalConsumers, ",")
		}
		preconditionStatus := "ready"
		if !preconditionsOK {
			preconditionStatus = "would-refuse"
		}
		if _, err := fmt.Fprintf(output,
			"dry-run node=%s target=%s volume=%s snapshot=%s size=%d service_references=%s "+
				"volume_exists=%t volume_empty=%t local_consumers=%s source_verified=%t preconditions=%s\n",
			options.Node, options.Target, destination, selected.ID, selected.Size,
			displayServiceReferences(references), preflight.VolumeExists, preflight.DestinationEmpty,
			localConsumers, preflight.SourceVerified, preconditionStatus,
		); err != nil {
			return err
		}
		return nil
	}
	if options.Quiesce {
		runtime.secrets = append(runtime.secrets, managerToken)
	}

	jobArgs := []string{"_job", "restore", options.Target, selected.ID, destination}
	if options.Overwrite {
		jobArgs = append(jobArgs, "--overwrite")
	}
	if options.SafetyCopy {
		jobArgs = append(jobArgs, "--safety-copy")
	}
	if options.Force {
		jobArgs = append(jobArgs, "--force")
	}
	if options.Quiesce {
		jobArgs = append(jobArgs, "--quiesce")
	}
	name, err := newJobServiceName()
	if err != nil {
		return err
	}
	result, runErr := runtime.runner.Run(ctx, jobs.ServiceConfig{
		Name:            name,
		Image:           runtime.image,
		Args:            jobArgs,
		TaskName:        "restore",
		Node:            options.Node,
		Networks:        runtime.networks,
		Secrets:         runtime.secrets,
		Repository:      runtime.config.Repository,
		ManagerURL:      runtime.config.ManagerURL,
		S3Region:        runtime.config.S3Region,
		S3BucketLookup:  runtime.config.S3BucketLookup,
		LockWait:        runtime.config.LockWait,
		MountDockerSock: true,
		RestoreVolume:   destination,
		RestoreLabels:   selected.Labels,
	})
	if len(result.Data) == 0 {
		return errors.Join(runErr, errors.New("restore job returned no result data"))
	}
	if err := writeRestoreJobResult(output, result.Data, options, destination); err != nil {
		return errors.Join(runErr, err)
	}
	if runErr != nil {
		return runErr
	}
	return writeRestoreMoveReminder(output, candidates, selected, options.Node)
}

func runRestorePreflightJob(
	ctx context.Context,
	options restoreOptions,
	destination string,
	runtime swarmJobRuntime,
) (repositoryRestorePreflight, error) {
	name, err := newJobServiceName()
	if err != nil {
		return repositoryRestorePreflight{}, err
	}
	networks := runtime.networks
	if len(networks) > 1 {
		networks = networks[:1]
	}
	result, runErr := runtime.runner.Run(ctx, jobs.ServiceConfig{
		Name:             name,
		Image:            runtime.image,
		Args:             []string{"_job", "restore-preflight", destination},
		TaskName:         "restore-preflight",
		Node:             options.Node,
		Networks:         networks,
		Repository:       runtime.config.Repository,
		ManagerURL:       runtime.config.ManagerURL,
		S3Region:         runtime.config.S3Region,
		S3BucketLookup:   runtime.config.S3BucketLookup,
		LockWait:         runtime.config.LockWait,
		MountDockerSock:  true,
		SourceVolumeRoot: runtime.config.VolumeRoot,
	})
	if len(result.Data) == 0 {
		return repositoryRestorePreflight{}, errors.Join(runErr, errors.New("restore preflight job returned no result data"))
	}
	var preflight repositoryRestorePreflight
	if !jsonObject(result.Data) || json.Unmarshal(result.Data, &preflight) != nil ||
		preflight.Destination != destination ||
		(preflight.VolumeExists && !preflight.SourceVerified) {
		return repositoryRestorePreflight{}, errors.Join(runErr, errors.New("restore preflight job returned invalid data"))
	}
	if runErr != nil {
		return repositoryRestorePreflight{}, runErr
	}
	return preflight, nil
}

type repositoryRestorePreflight struct {
	Destination      string   `json:"destination"`
	VolumeExists     bool     `json:"volume_exists"`
	DestinationEmpty bool     `json:"destination_empty"`
	SourceVerified   bool     `json:"source_verified"`
	LocalConsumers   []string `json:"local_consumers"`
}

func queryRestoreSnapshots(
	ctx context.Context,
	options restoreOptions,
	runtime swarmJobRuntime,
) ([]repository.SnapshotInfo, error) {
	name, err := newJobServiceName()
	if err != nil {
		return nil, err
	}
	result, runErr := runtime.runner.Run(ctx, jobs.ServiceConfig{
		Name:           name,
		Image:          runtime.image,
		Args:           []string{"_job", "snapshots", options.Target},
		TaskName:       "snapshots",
		Networks:       runtime.networks,
		Secrets:        runtime.secrets,
		Repository:     runtime.config.Repository,
		ManagerURL:     runtime.config.ManagerURL,
		S3Region:       runtime.config.S3Region,
		S3BucketLookup: runtime.config.S3BucketLookup,
		LockWait:       runtime.config.LockWait,
	})
	if len(result.Data) == 0 {
		return nil, errors.Join(runErr, errors.New("snapshot query job returned no data"))
	}
	var snapshots []repository.SnapshotInfo
	if err := json.Unmarshal(result.Data, &snapshots); err != nil || snapshots == nil {
		return nil, errors.Join(runErr, errors.New("snapshot query job returned invalid data"))
	}
	if runErr != nil {
		return nil, runErr
	}
	return snapshots, nil
}

func listRestoreServices(
	ctx context.Context,
	docker interface {
		ServiceList(context.Context, swarm.ServiceListOptions) ([]swarm.Service, error)
	},
) ([]swarm.Service, error) {
	callCtx, cancel, err := repositoryCallContext(ctx)
	if err != nil {
		return nil, err
	}
	services, listErr := docker.ServiceList(callCtx, swarm.ServiceListOptions{})
	cancel()
	if listErr != nil {
		return nil, fmt.Errorf("list Swarm services for restore preflight: %w", listErr)
	}
	return services, nil
}

func displayServiceReferences(references []string) string {
	if len(references) == 0 {
		return "none"
	}
	return strings.Join(references, ",")
}

func writeRestoreJobResult(
	output io.Writer,
	data json.RawMessage,
	options restoreOptions,
	destination string,
) error {
	var result struct {
		Target           string `json:"target"`
		Destination      string `json:"destination"`
		SnapshotID       string `json:"snapshot_id"`
		SafetyCopyID     string `json:"safety_copy_id"`
		ContentVerified  bool   `json:"content_verified"`
		MetadataVerified bool   `json:"metadata_verified"`
	}
	if !jsonObject(data) {
		return errors.New("restore job returned invalid result data")
	}
	if err := json.Unmarshal(data, &result); err != nil {
		return fmt.Errorf("decode restore job result: %w", err)
	}
	if result.Target != options.Target || result.Destination != destination ||
		result.SnapshotID == "" || !result.ContentVerified || !result.MetadataVerified {
		return errors.New("restore job returned an incomplete verification result")
	}
	if _, err := fmt.Fprintf(output,
		"restored target=%s volume=%s snapshot=%s content_verified=true metadata_verified=true",
		result.Target, result.Destination, result.SnapshotID,
	); err != nil {
		return err
	}
	if result.SafetyCopyID != "" {
		if _, err := fmt.Fprintf(output, " safety_copy=%s", result.SafetyCopyID); err != nil {
			return err
		}
	}
	_, err := fmt.Fprintln(output)
	return err
}

func restoreDestination(options restoreOptions) (string, error) {
	if options.NewName != "" {
		return options.NewName, nil
	}
	if _, err := snapshot.PathForTarget(options.Target); err != nil {
		return "", err
	}
	return strings.TrimPrefix(options.Target, "volume:"), nil
}

func writeRestoreMoveReminder(
	output io.Writer,
	candidates []repository.SnapshotInfo,
	selected repository.SnapshotInfo,
	node string,
) error {
	nodes := make(map[string]struct{})
	for _, candidate := range candidates {
		if candidate.Kind == snapshot.KindBackup && candidate.Node != node &&
			!candidate.Time.After(selected.Time) {
			nodes[candidate.Node] = struct{}{}
		}
	}
	if len(nodes) == 0 {
		return nil
	}
	olderNodes := make([]string, 0, len(nodes))
	for olderNode := range nodes {
		olderNodes = append(olderNodes, olderNode)
	}
	sort.Strings(olderNodes)
	_, err := fmt.Fprintf(output,
		"reminder: remove or unlabel the older volume copy on node(s) %s\n",
		strings.Join(olderNodes, ", "),
	)
	return err
}

func repositoryCallContext(ctx context.Context) (context.Context, context.CancelFunc, error) {
	callCtx, cancel, err := resilience.WithTimeout(ctx, repositoryAPITimeout)
	if err != nil {
		return nil, nil, err
	}
	return callCtx, cancel, nil
}
