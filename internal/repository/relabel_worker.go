package repository

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/pheelee/swarm-backup/internal/agent"
	"github.com/pheelee/swarm-backup/internal/alerts"
	"github.com/pheelee/swarm-backup/internal/config"
	"github.com/pheelee/swarm-backup/internal/dockeragent"
	"github.com/pheelee/swarm-backup/internal/failure"
	"github.com/pheelee/swarm-backup/internal/resilience"
	"github.com/pheelee/swarm-backup/internal/secrets"
	"github.com/pheelee/swarm-backup/internal/snapshot"
)

type relabelWorkerOptions struct {
	Volume  string
	Set     map[string]string
	Unset   []string
	Force   bool
	Quiesce bool
}

type relabelWorkerResult struct {
	Volume           string `json:"volume"`
	SnapshotID       string `json:"snapshot_id"`
	VolumeRemoved    bool   `json:"volume_removed"`
	ContentVerified  bool   `json:"content_verified"`
	MetadataVerified bool   `json:"metadata_verified"`
}

func parseRelabelWorkerArgs(args []string) (relabelWorkerOptions, error) {
	if len(args) < 2 {
		return relabelWorkerOptions{}, errors.New("relabel task requires a volume and label operation")
	}
	if _, err := snapshot.PathForTarget("volume:" + args[0]); err != nil {
		return relabelWorkerOptions{}, fmt.Errorf("invalid relabel volume: %w", err)
	}
	options := relabelWorkerOptions{Volume: args[0], Set: make(map[string]string)}
	seen := make(map[string]bool)
	for index := 1; index < len(args); index++ {
		option := args[index]
		if option == "--set" || option == "--unset" {
			index++
			if index >= len(args) {
				return relabelWorkerOptions{}, fmt.Errorf("%s requires a label", option)
			}
			key, value, hasValue := strings.Cut(args[index], "=")
			if option == "--set" && !hasValue || option == "--unset" && hasValue {
				return relabelWorkerOptions{}, fmt.Errorf("%s has an invalid label argument", option)
			}
			if !strings.HasPrefix(key, "backup.") {
				return relabelWorkerOptions{}, fmt.Errorf("relabel may only change backup.* labels, got %q", key)
			}
			if seen[key] {
				return relabelWorkerOptions{}, fmt.Errorf("label %q may be changed only once", key)
			}
			seen[key] = true
			if option == "--set" {
				options.Set[key] = value
			} else {
				options.Unset = append(options.Unset, key)
			}
			continue
		}
		switch option {
		case "--force":
			if options.Force {
				return relabelWorkerOptions{}, errors.New("--force may be specified only once")
			}
			options.Force = true
		case "--quiesce":
			if options.Quiesce {
				return relabelWorkerOptions{}, errors.New("--quiesce may be specified only once")
			}
			options.Quiesce = true
		default:
			return relabelWorkerOptions{}, fmt.Errorf("unknown relabel option %q", option)
		}
	}
	if len(options.Set)+len(options.Unset) == 0 {
		return relabelWorkerOptions{}, errors.New("relabel requires at least one --set or --unset")
	}
	return options, nil
}

func runRelabelWorker(
	ctx context.Context,
	cfg config.Config,
	resticClient Restic,
	store *secrets.Store,
	args []string,
) (int, relabelWorkerResult, error) {
	options, err := parseRelabelWorkerArgs(args)
	if err != nil {
		return 2, relabelWorkerResult{}, err
	}
	if ctx == nil || store == nil || resticClient == nil {
		return 1, relabelWorkerResult{}, errors.New("relabel worker requires context, secrets and repository client")
	}
	docker, err := dockeragent.NewLocalRelabelClientWithTimeout(workerDockerTO)
	if err != nil {
		return 1, relabelWorkerResult{}, err
	}
	info, err := docker.Info(ctx)
	if err != nil {
		return 1, relabelWorkerResult{}, fmt.Errorf("read relabel job node identity: %w", err)
	}
	if info.Name == "" {
		return 1, relabelWorkerResult{}, errors.New("relabel job Docker node name is required")
	}
	if info.SwarmNodeID == "" {
		return 1, relabelWorkerResult{}, errors.New("relabel job Swarm node ID is required")
	}
	selfID, err := agent.ResolveJobContainerID(ctx, docker)
	if err != nil {
		return 1, relabelWorkerResult{}, err
	}
	volume, err := docker.VolumeInspect(ctx, options.Volume)
	if err != nil {
		return 1, relabelWorkerResult{}, fmt.Errorf("inspect relabel volume: %w", err)
	}
	labels, settings, err := relabelLabels(volume.Labels, options, cfg.DefaultRetention)
	if err != nil {
		return 2, relabelWorkerResult{}, err
	}
	var quiescer *agent.ManagerQuiescer
	if options.Quiesce || settings.Consistency == config.ConsistencyStop {
		managerToken, err := store.Get("manager API token")
		if err != nil {
			return 1, relabelWorkerResult{}, err
		}
		quiescer, err = agent.NewManagerQuiescer(cfg.ManagerURL, managerToken)
		if err != nil {
			return 1, relabelWorkerResult{}, err
		}
	}
	var lease agent.Lease
	workCtx := ctx
	if options.Quiesce || settings.Consistency == config.ConsistencyStop {
		lease, err = quiescer.AcquireForPurpose(
			ctx, "volume:"+options.Volume, info.SwarmNodeID, "restore",
		)
		if err != nil {
			return 3, relabelWorkerResult{}, fmt.Errorf("obtain relabel quiesce lease: %w", err)
		}
		workCtx = lease.Context()
	}

	result := relabelWorkerResult{Volume: options.Volume}
	var runErr error
	if lease != nil {
		if err := agent.WaitForNoLocalVolumeConsumer(
			workCtx, docker, options.Volume, selfID, lease.Services(),
		); err != nil {
			runErr = fmt.Errorf("%w: relabel volume is in use: %w", ErrRestorePrecondition, err)
		}
	}
	if runErr == nil {
		result, runErr = executeRelabelWorker(
			workCtx, cfg, resticClient, docker, selfID, info.Name, workerSourceRoot, nil, nil,
			options, volume, labels, settings,
		)
	}
	if lease != nil {
		if lease.Err() != nil {
			runErr = errors.Join(runErr, fmt.Errorf("relabel quiesce lease failed: %w", lease.Err()))
		}
		releaseCtx, cancel, timeoutErr := resilience.WithTimeout(
			context.WithoutCancel(ctx), workerDockerTO,
		)
		if timeoutErr != nil {
			runErr = errors.Join(runErr, timeoutErr)
		} else {
			releaseErr := lease.Release(releaseCtx, runErr)
			cancel()
			if releaseErr != nil {
				runErr = errors.Join(runErr, fmt.Errorf("release relabel quiesce lease: %w", releaseErr))
				if alertClient, alertErr := newWorkerAlertClient(store); alertErr == nil {
					alertCtx, alertCancel := context.WithTimeout(context.WithoutCancel(ctx), workerAlertTO)
					alertErr = alertClient.Notify(alertCtx, alerts.Alert{
						Event:      alerts.QuiesceUndoFailed,
						Target:     "volume:" + options.Volume,
						Node:       info.Name,
						ErrorClass: failure.Classify(releaseErr),
						Message:    releaseErr.Error(),
					})
					alertCancel()
					runErr = errors.Join(runErr, alertErr)
				} else {
					runErr = errors.Join(runErr, alertErr)
				}
			}
		}
	}
	if runErr != nil {
		return relabelWorkerExitCode(runErr), result, store.RedactError(runErr)
	}
	return 0, result, nil
}

func executeRelabelWorker(
	ctx context.Context,
	cfg config.Config,
	resticClient Restic,
	docker dockeragent.RelabelClient,
	selfID, nodeName string,
	volumeRoot string,
	readMountInfo func() ([]byte, error),
	readHostMountInfo func() ([]byte, error),
	options relabelWorkerOptions,
	volume dockeragent.Volume,
	labels map[string]string,
	settings config.VolumeSettings,
) (relabelWorkerResult, error) {
	result := relabelWorkerResult{Volume: options.Volume}
	if volume.Name != options.Volume || volume.Driver != "local" {
		return result, fmt.Errorf("%w: relabel requires the requested local volume", ErrRestorePrecondition)
	}
	if agent.IsRemoteVolumeOptions(volume.Options) {
		return result, fmt.Errorf("%w: relabel refuses a local volume with remote driver options",
			ErrRestorePrecondition)
	}
	if err := agent.CheckNoLocalVolumeConsumer(ctx, docker, options.Volume, selfID); err != nil {
		if options.Force {
			return result, fmt.Errorf("%w: --force cannot safely remove an in-use volume: %w",
				ErrRestorePrecondition, err)
		}
		return result, fmt.Errorf("%w: relabel volume is in use: %w", ErrRestorePrecondition, err)
	}
	createdAt, err := time.Parse(time.RFC3339Nano, volume.CreatedAt)
	if err != nil {
		return result, fmt.Errorf("parse relabel volume creation time: %w", err)
	}
	oldTarget := agent.Target{
		Name: options.Volume, Identity: "volume:" + options.Volume, CreatedAt: createdAt,
		Settings: settings, Labels: snapshot.BackupLabels(labels),
	}
	sourceVerifier := &agent.FilesystemVerifier{
		Docker: docker, VolumeRoot: volumeRoot, ReadMountInfo: readMountInfo, ReadHostMountInfo: readHostMountInfo,
	}
	backup := &agent.BackupRunner{Restic: resticClient, Verifier: sourceVerifier, TempDir: os.TempDir()}
	snapshotID, err := backup.BackupOne(ctx, oldTarget, nodeName)
	if err != nil {
		return result, fmt.Errorf("back up relabeled volume: %w", err)
	}
	queries := &Queries{Restic: resticClient, StaleAfter: cfg.StaleAfter}
	snapshots, err := queries.Snapshots(ctx, oldTarget.Identity)
	if err != nil {
		return result, fmt.Errorf("confirm relabel snapshot: %w", err)
	}
	var selected *SnapshotInfo
	for index := range snapshots {
		candidate := &snapshots[index]
		if candidate.ID == snapshotID {
			selected = candidate
			break
		}
	}
	if selected == nil || selected.Kind != snapshot.KindBackup || selected.Root == nil ||
		selected.Node != nodeName || selected.VolumeCreated != createdAt.Unix() ||
		selected.Consistency != settings.Consistency ||
		!equalLabelMaps(selected.Labels, snapshot.BackupLabels(labels)) {
		return result, errors.New("new relabel snapshot could not be confirmed with the requested labels and metadata")
	}
	result.SnapshotID = snapshotID
	if err := docker.VolumeRemove(ctx, options.Volume); err != nil {
		return result, fmt.Errorf("remove old relabel volume: %w", err)
	}
	result.VolumeRemoved = true
	if err := relabelAfterVolumeRemoved(volumeRoot, options.Volume); err != nil {
		return result, err
	}
	if err := docker.VolumeCreate(ctx, dockeragent.VolumeCreateOptions{
		Name: options.Volume, Driver: volume.Driver,
		Options: volume.Options, Labels: labels,
	}); err != nil {
		return result, fmt.Errorf("re-create relabel volume: %w", err)
	}
	newVolume, err := docker.VolumeInspect(ctx, options.Volume)
	if err != nil {
		return result, fmt.Errorf("inspect re-created relabel volume: %w", err)
	}
	if newVolume.Name != options.Volume || newVolume.Driver != volume.Driver ||
		!equalLabelMaps(newVolume.Labels, labels) ||
		!equalLabelMaps(newVolume.Options, volume.Options) {
		return result, fmt.Errorf("%w: re-created volume configuration does not match the requested labels and driver options",
			ErrRestorePrecondition)
	}
	newCreatedAt, err := time.Parse(time.RFC3339Nano, newVolume.CreatedAt)
	if err != nil {
		return result, fmt.Errorf("parse re-created volume creation time: %w", err)
	}
	newTarget := agent.Target{
		Name: options.Volume, Identity: oldTarget.Identity, CreatedAt: newCreatedAt,
		Settings: settings, Labels: snapshot.BackupLabels(labels),
	}
	newRootPath := filepath.Join(volumeRoot, options.Volume, "_data")
	beforeRestore, err := sourceVerifier.Verify(ctx, newTarget)
	if err != nil {
		return result, fmt.Errorf("%w: verify re-created volume path: %w", ErrRestorePrecondition, err)
	}
	entries, err := os.ReadDir(newRootPath)
	if err != nil {
		return result, fmt.Errorf("inspect re-created volume contents: %w", err)
	}
	if len(entries) != 0 {
		return result, fmt.Errorf("%w: re-created volume is not empty", ErrRestorePrecondition)
	}
	if err := agent.CheckNoLocalVolumeConsumer(ctx, docker, options.Volume, selfID); err != nil {
		return result, fmt.Errorf("%w: re-created volume is now in use: %w", ErrRestorePrecondition, err)
	}
	sourcePath, err := snapshot.PathForTarget(oldTarget.Identity)
	if err != nil {
		return result, err
	}
	restoreArgs := []string{
		snapshotID + ":" + sourcePath,
		"--target", newRootPath, "--sparse", "--verify",
	}
	if _, err := resticClient.Run(ctx, "restore", restoreArgs...); err != nil {
		if failure.Classify(err) != failure.Transient {
			return result, fmt.Errorf("%w: restore relabeled volume: %w", ErrRestoreVerification, err)
		}
		return result, fmt.Errorf("restore relabeled volume: %w", err)
	}
	if err := ApplyRootMetadata(newRootPath, selected.Root); err != nil {
		return result, fmt.Errorf("%w: apply relabeled volume root metadata: %w", ErrRestoreVerification, err)
	}
	if err := restoreSnapshotRootXattrs(ctx, resticClient, snapshotID, sourcePath, newRootPath); err != nil {
		if failure.Classify(err) == failure.Transient {
			return result, fmt.Errorf("restore relabeled volume root extended attributes: %w", err)
		}
		return result, fmt.Errorf("%w: restore relabeled volume root extended attributes: %w", ErrRestoreVerification, err)
	}
	if err := verifyRootMetadata(newRootPath, selected.Root); err != nil {
		return result, fmt.Errorf("%w: verify relabeled volume root metadata: %w", ErrRestoreVerification, err)
	}
	if err := verifyRestoredSnapshot(ctx, resticClient, snapshotID+":"+sourcePath, newRootPath); err != nil {
		return result, fmt.Errorf("%w: verify relabeled volume: %w", ErrRestoreVerification, err)
	}
	if err := sourceVerifier.VerifyUnchanged(ctx, newTarget, beforeRestore); err != nil {
		return result, fmt.Errorf("%w: relabeled volume identity changed during restore: %w",
			ErrRestoreVerification, err)
	}
	result.ContentVerified = true
	result.MetadataVerified = true
	return result, nil
}

func relabelLabels(current map[string]string, options relabelWorkerOptions, fallback config.Retention) (
	map[string]string, config.VolumeSettings, error,
) {
	labels := cloneRelabelLabels(current)
	for _, key := range options.Unset {
		delete(labels, key)
	}
	for key, value := range options.Set {
		labels[key] = value
	}
	settings, err := config.ParseVolumeLabels(labels, fallback)
	if err != nil {
		return nil, config.VolumeSettings{}, fmt.Errorf("validate new volume labels: %w", err)
	}
	return labels, settings, nil
}

func cloneRelabelLabels(values map[string]string) map[string]string {
	result := make(map[string]string, len(values))
	for key, value := range values {
		result[key] = value
	}
	return result
}

func equalLabelMaps(left, right map[string]string) bool {
	if len(left) != len(right) {
		return false
	}
	for key, value := range left {
		if right[key] != value {
			return false
		}
	}
	return true
}

func relabelWorkerExitCode(err error) int {
	switch {
	case errors.Is(err, ErrRestorePrecondition):
		return 3
	case errors.Is(err, ErrRestoreVerification):
		return 5
	default:
		return workerExitCode(1, err)
	}
}
