package repository

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"time"

	"github.com/pheelee/swarm-backup/internal/agent"
	"github.com/pheelee/swarm-backup/internal/alerts"
	"github.com/pheelee/swarm-backup/internal/config"
	"github.com/pheelee/swarm-backup/internal/dockeragent"
	"github.com/pheelee/swarm-backup/internal/failure"
	"github.com/pheelee/swarm-backup/internal/logging"
	"github.com/pheelee/swarm-backup/internal/resilience"
	"github.com/pheelee/swarm-backup/internal/secrets"
	"github.com/pheelee/swarm-backup/internal/snapshot"
)

const restoreTargetPath = "/restore"

var restoreWorkerSnapshotID = regexp.MustCompile(`^[a-f0-9]{8,64}$`)

type restoreWorkerOptions struct {
	Target      string
	SnapshotID  string
	Destination string
	Overwrite   bool
	SafetyCopy  bool
	Force       bool
	Quiesce     bool
}

type restoreWorkerResult struct {
	Target           string `json:"target"`
	Destination      string `json:"destination"`
	SnapshotID       string `json:"snapshot_id"`
	SafetyCopyID     string `json:"safety_copy_id,omitempty"`
	ContentVerified  bool   `json:"content_verified"`
	MetadataVerified bool   `json:"metadata_verified"`
}

func parseRestoreWorkerArgs(args []string) (restoreWorkerOptions, error) {
	if len(args) < 3 {
		return restoreWorkerOptions{}, errors.New("restore task requires target, snapshot ID, and destination")
	}
	if _, err := snapshot.PathForTarget(args[0]); err != nil {
		return restoreWorkerOptions{}, err
	}
	if !restoreWorkerSnapshotID.MatchString(args[1]) {
		return restoreWorkerOptions{}, errors.New("restore task requires a hexadecimal snapshot ID prefix")
	}
	if _, err := snapshot.PathForTarget("volume:" + args[2]); err != nil {
		return restoreWorkerOptions{}, fmt.Errorf("invalid restore destination: %w", err)
	}
	options := restoreWorkerOptions{
		Target: args[0], SnapshotID: args[1], Destination: args[2],
	}
	seen := make(map[string]bool)
	for _, option := range args[3:] {
		if seen[option] {
			return restoreWorkerOptions{}, fmt.Errorf("%s may be specified only once", option)
		}
		seen[option] = true
		switch option {
		case "--overwrite":
			options.Overwrite = true
		case "--safety-copy":
			options.SafetyCopy = true
		case "--force":
			options.Force = true
		case "--quiesce":
			options.Quiesce = true
		default:
			return restoreWorkerOptions{}, fmt.Errorf("unknown restore worker option %q", option)
		}
	}
	if options.SafetyCopy && !options.Overwrite {
		return restoreWorkerOptions{}, errors.New("--safety-copy requires --overwrite")
	}
	return options, nil
}

func runRestoreWorker(
	ctx context.Context,
	cfg config.Config,
	resticClient Restic,
	store *secrets.Store,
	args []string,
) (code int, result restoreWorkerResult, runErr error) {
	options, err := parseRestoreWorkerArgs(args)
	if err != nil {
		return 2, restoreWorkerResult{}, err
	}
	if store == nil {
		return 1, restoreWorkerResult{}, errors.New("restore secret store is required")
	}
	if resticClient == nil {
		return 1, restoreWorkerResult{}, errors.New("restore repository client is required")
	}
	docker, err := dockeragent.NewLocalAgentClientWithTimeout(workerDockerTO)
	if err != nil {
		return 1, restoreWorkerResult{}, err
	}
	info, err := docker.Info(ctx)
	if err != nil {
		return 1, restoreWorkerResult{}, fmt.Errorf("read restore job node identity: %w", err)
	}
	if info.Name == "" {
		return 1, restoreWorkerResult{}, errors.New("restore job Docker node name is required")
	}
	selfID, err := agent.ResolveJobContainerID(ctx, docker)
	if err != nil {
		return 1, restoreWorkerResult{}, err
	}
	alertClient, err := newWorkerAlertClient(store)
	if err != nil {
		return 1, restoreWorkerResult{}, err
	}
	defer func() {
		if runErr == nil {
			return
		}
		alertCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), workerAlertTO)
		alertErr := alertRestore(alertCtx, alertClient, options.Target, info.Name, runErr)
		cancel()
		runErr = errors.Join(store.RedactError(runErr), alertErr)
		code = workerExitCode(code, runErr)
	}()

	queries := &Queries{Restic: resticClient, StaleAfter: cfg.StaleAfter}
	candidates, err := queries.Snapshots(ctx, options.Target)
	if err != nil {
		return 1, restoreWorkerResult{}, store.RedactError(err)
	}
	selected, err := SelectRestoreSnapshot(candidates, options.SnapshotID, "", time.Now(), cfg.StaleAfter)
	if err != nil {
		return 3, restoreWorkerResult{}, err
	}
	if selected.Root == nil {
		return 3, restoreWorkerResult{}, errors.New("selected snapshot does not contain volume-root metadata")
	}

	var lease agent.Lease
	restoreCtx := ctx
	if options.Quiesce {
		token, err := store.Get("manager API token")
		if err != nil {
			return 1, restoreWorkerResult{}, err
		}
		quiescer, err := agent.NewManagerQuiescer(cfg.ManagerURL, token)
		if err != nil {
			return 1, restoreWorkerResult{}, err
		}
		if info.SwarmNodeID == "" {
			return 1, restoreWorkerResult{}, errors.New("restore job Swarm node ID is required for quiescing")
		}
		lease, err = quiescer.AcquireForPurpose(ctx, "volume:"+options.Destination, info.SwarmNodeID, "restore")
		if err != nil {
			return 3, restoreWorkerResult{}, fmt.Errorf("obtain restore quiesce lease: %w", err)
		}
		restoreCtx = lease.Context()
	}

	result = restoreWorkerResult{Target: options.Target, Destination: options.Destination, SnapshotID: selected.ID}
	var resultErr error
	if lease != nil && !options.Force {
		if err := agent.WaitForNoLocalVolumeConsumer(
			restoreCtx, docker, options.Destination, selfID, lease.Services(),
		); err != nil {
			resultErr = fmt.Errorf("%w: restore destination is in use: %w", ErrRestorePrecondition, err)
		}
	}
	if resultErr == nil {
		result, resultErr = executeRestoreWorker(
			restoreCtx, cfg, resticClient, docker, selfID, info.Name,
			options, selected, restoreTargetPath,
		)
	}
	if lease != nil {
		releaseCtx, cancel, timeoutErr := resilience.WithTimeout(
			context.WithoutCancel(ctx), workerDockerTO,
		)
		if timeoutErr != nil {
			resultErr = errors.Join(resultErr, timeoutErr)
		} else {
			releaseErr := lease.Release(releaseCtx, resultErr)
			cancel()
			if releaseErr != nil {
				resultErr = errors.Join(resultErr,
					fmt.Errorf("release restore quiesce lease: %w", releaseErr))
			}
		}
	}
	if resultErr != nil {
		return restoreWorkerExitCode(resultErr), result, store.RedactError(resultErr)
	}
	return 0, result, nil
}

func restoreWorkerExitCode(err error) int {
	code := 1
	switch {
	case errors.Is(err, ErrRestoreVerification):
		code = 5
	case errors.Is(err, ErrRestorePrecondition):
		code = 3
	}
	return workerExitCode(code, err)
}

func executeRestoreWorker(
	ctx context.Context,
	cfg config.Config,
	resticClient Restic,
	docker dockeragent.AgentClient,
	selfID, nodeName string,
	options restoreWorkerOptions,
	selected SnapshotInfo,
	targetPath string,
) (restoreWorkerResult, error) {
	result := restoreWorkerResult{
		Target: options.Target, Destination: options.Destination, SnapshotID: selected.ID,
	}
	if !options.Force {
		if err := agent.CheckNoLocalVolumeConsumer(ctx, docker, options.Destination, selfID); err != nil {
			return result, fmt.Errorf("%w: restore destination is in use: %w",
				ErrRestorePrecondition, err)
		}
	}
	volume, err := docker.VolumeInspect(ctx, options.Destination)
	if err != nil {
		return result, fmt.Errorf("inspect restore destination volume: %w", err)
	}
	if volume.Name != options.Destination {
		return result, fmt.Errorf("%w: restore destination volume identity does not match the requested name",
			ErrRestorePrecondition)
	}
	if volume.Driver != "local" {
		return result, fmt.Errorf("%w: restore destination volume driver %q is not local",
			ErrRestorePrecondition, volume.Driver)
	}
	rootInfo, err := os.Lstat(targetPath)
	if err != nil {
		return result, fmt.Errorf("%w: inspect restore target: %w", ErrRestorePrecondition, err)
	}
	if rootInfo.Mode()&os.ModeSymlink != 0 || !rootInfo.IsDir() {
		return result, fmt.Errorf("%w: restore target is not a real directory", ErrRestorePrecondition)
	}
	entries, err := os.ReadDir(targetPath)
	if err != nil {
		return result, fmt.Errorf("%w: read restore target: %w", ErrRestorePrecondition, err)
	}
	if len(entries) > 0 && !options.Overwrite {
		return result, fmt.Errorf("%w: restore destination is not empty; use --overwrite",
			ErrRestorePrecondition)
	}
	if options.SafetyCopy {
		safetyID, err := safetyCopyBeforeRestore(ctx, cfg, resticClient, volume, nodeName,
			options, selected, targetPath)
		if err != nil {
			return result, fmt.Errorf("create safety copy before restore: %w", err)
		}
		result.SafetyCopyID = safetyID
	}
	sourcePath, err := snapshot.PathForTarget(options.Target)
	if err != nil {
		return result, err
	}
	if selected.Kind == snapshot.KindSafety {
		sourcePath = "/restore"
	}
	restoreArgs := []string{
		selected.ID + ":" + sourcePath, "--target", targetPath, "--sparse", "--verify",
	}
	if options.Overwrite {
		restoreArgs = append(restoreArgs, "--overwrite", "always", "--delete")
	}
	if _, err := resticClient.Run(ctx, "restore", restoreArgs...); err != nil {
		if failure.Classify(err) != failure.Transient {
			return result, fmt.Errorf("%w: restic restore failed: %w", ErrRestoreVerification, err)
		}
		return result, fmt.Errorf("restic restore failed: %w", err)
	}
	if err := ApplyRootMetadata(targetPath, selected.Root); err != nil {
		return result, fmt.Errorf("%w: restore volume-root metadata: %w", ErrRestoreVerification, err)
	}
	if err := restoreSnapshotRootXattrs(ctx, resticClient, selected.ID, sourcePath, targetPath); err != nil {
		if failure.Classify(err) == failure.Transient {
			return result, fmt.Errorf("restore root extended attributes: %w", err)
		}
		return result, fmt.Errorf("%w: restore root extended attributes: %w", ErrRestoreVerification, err)
	}
	if err := verifyRootMetadata(targetPath, selected.Root); err != nil {
		return result, fmt.Errorf("%w: verify volume-root metadata: %w", ErrRestoreVerification, err)
	}
	if err := verifyRestoredSnapshot(ctx, resticClient, selected.ID+":"+sourcePath, targetPath); err != nil {
		if failure.Classify(err) == failure.Transient {
			return result, fmt.Errorf("verify restored snapshot metadata: %w", err)
		}
		return result, fmt.Errorf("%w: verify restored snapshot metadata: %w", ErrRestoreVerification, err)
	}
	result.ContentVerified = true
	result.MetadataVerified = true
	return result, nil
}

func safetyCopyBeforeRestore(
	ctx context.Context,
	cfg config.Config,
	resticClient Restic,
	volume dockeragent.Volume,
	nodeName string,
	options restoreWorkerOptions,
	selected SnapshotInfo,
	targetPath string,
) (string, error) {
	createdAt, err := time.Parse(time.RFC3339Nano, volume.CreatedAt)
	if err != nil {
		return "", fmt.Errorf("parse destination volume creation time: %w", err)
	}
	labels := volume.Labels
	if _, enabled := labels["backup.enable"]; !enabled {
		labels = selected.Labels
	}
	settings, err := config.ParseVolumeLabels(labels, cfg.DefaultRetention)
	if err != nil {
		return "", fmt.Errorf("read destination backup labels: %w", err)
	}
	root, err := readRestoredRootMetadata(targetPath)
	if err != nil {
		return "", err
	}
	target := "volume:" + options.Destination
	tags, err := snapshot.BuildTags(snapshot.Metadata{
		Target: target, Node: nodeName, Kind: snapshot.KindSafety,
		VolumeCreated: createdAt.Unix(), Retention: settings.Retention,
		Consistency: settings.Consistency, Labels: snapshot.BackupLabels(labels), Root: root,
	})
	if err != nil {
		return "", err
	}
	args := []string{targetPath, "--host", "swarm", "--one-file-system", "--json"}
	for _, tag := range tags {
		args = append(args, "--tag", tag)
	}
	messages, err := resticClient.RunJSON(ctx, "backup", args...)
	if err != nil {
		return "", err
	}
	for _, message := range messages {
		var summary struct {
			MessageType string `json:"message_type"`
			SnapshotID  string `json:"snapshot_id"`
		}
		if err := json.Unmarshal(message, &summary); err != nil {
			return "", fmt.Errorf("decode safety backup result: %w", err)
		}
		if summary.MessageType == "summary" && summary.SnapshotID != "" {
			return summary.SnapshotID, nil
		}
	}
	return "", errors.New("safety backup response has no snapshot ID")
}

func newWorkerAlertClient(store *secrets.Store) (*alerts.Client, error) {
	deliveryURL, err := store.Get("alert delivery URL")
	if err != nil {
		return nil, err
	}
	return alerts.New(alerts.Config{
		DeliveryURL: deliveryURL,
		Timeout:     workerAlertTO,
		RetryPolicy: resilience.Policy{
			MaxAttempts: 3, InitialDelay: time.Second, MaxDelay: 5 * time.Second,
		},
		Logger: logging.New(os.Stderr),
		Redact: store.Redact,
	})
}

func alertRestore(ctx context.Context, sink interface {
	Notify(context.Context, alerts.Alert) error
}, target, node string, err error) error {
	if err == nil {
		return nil
	}
	return sink.Notify(ctx, alerts.Alert{
		Event: alerts.RestoreFailed, Target: target, Node: node,
		ErrorClass: failure.Classify(err), Message: err.Error(),
	})
}
