package agentops

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/pheelee/swarm-backup/internal/agent"
	"github.com/pheelee/swarm-backup/internal/alerts"
	"github.com/pheelee/swarm-backup/internal/config"
	"github.com/pheelee/swarm-backup/internal/dockeragent"
	"github.com/pheelee/swarm-backup/internal/failure"
	pb "github.com/pheelee/swarm-backup/internal/gen/swarmbackup/v1"
	"github.com/pheelee/swarm-backup/internal/repository"
	"github.com/pheelee/swarm-backup/internal/snapshot"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	defaultSourceRoot      = "/source/volumes"
	defaultTargetRoot      = "/target/volumes"
	defaultCleanupTimeout  = 30 * time.Second
	defaultConsumerWait    = 30 * time.Second
	swarmServiceIDLabelKey = "com.docker.swarm.service.id"
	swarmTaskIDLabelKey    = "com.docker.swarm.task.id"
)

// LeaseAcquirer is implemented by *agent.GRPCQuiescer.
type LeaseAcquirer interface {
	AcquireForPurpose(ctx context.Context, target, nodeID string, purpose pb.LeasePurpose, consistency string) (agent.Lease, error)
}

type Executor struct {
	Docker           dockeragent.RelabelClient
	Restic           repository.Restic
	Discoverer       *agent.Discoverer
	BackupRunner     *agent.BackupRunner
	Quiescer         LeaseAcquirer
	SourceVerifier   agent.SourceVerifier
	TargetVerifier   agent.SourceVerifier
	DefaultRetention config.Retention
	StaleAfter       time.Duration
	NodeName         string
	SwarmNodeID      string
	SelfContainerID  string
	SourceRoot       string
	TargetRoot       string
	CleanupTimeout   time.Duration
	OnInventoryDirty func()

	mu               sync.Mutex
	volumeLocks      map[string]*sync.Mutex
	lastScheduledRun *pb.ScheduledRunSummary
}

func (e *Executor) SetLastScheduledRun(summary *pb.ScheduledRunSummary) {
	e.mu.Lock()
	e.lastScheduledRun = summary
	e.mu.Unlock()
}

func (e *Executor) CollectHeartbeat(ctx context.Context) (*pb.Heartbeat, error) {
	_, err := e.Docker.Info(ctx)
	e.mu.Lock()
	last := e.lastScheduledRun
	e.mu.Unlock()
	return &pb.Heartbeat{
		SentAt:           timestamppb.Now(),
		DockerHealthy:    err == nil,
		LastScheduledRun: last,
	}, nil
}

func (e *Executor) CollectInventory(ctx context.Context) (*pb.VolumeInventory, error) {
	return e.Discoverer.ListInventory(ctx, e.SelfContainerID)
}

func (e *Executor) ExecuteOperation(
	ctx context.Context,
	op *pb.DispatchOperation,
	reportProgress func(phase, message string),
) *pb.OperationResult {
	if reportProgress == nil {
		reportProgress = func(string, string) {}
	}
	switch spec := op.GetSpec().(type) {
	case *pb.DispatchOperation_BackupNow:
		return e.executeBackupNow(ctx, op.GetOperationId(), spec.BackupNow, reportProgress)
	case *pb.DispatchOperation_RestorePreflight:
		return e.executeRestorePreflight(ctx, op.GetOperationId(), spec.RestorePreflight)
	case *pb.DispatchOperation_Restore:
		return e.executeRestore(ctx, op.GetOperationId(), spec.Restore, reportProgress)
	case *pb.DispatchOperation_RelabelPreflight:
		return e.executeRelabelPreflight(ctx, op.GetOperationId(), spec.RelabelPreflight)
	case *pb.DispatchOperation_Relabel:
		return e.executeRelabel(ctx, op.GetOperationId(), spec.Relabel, reportProgress)
	default:
		return failedResult(op.GetOperationId(), "UNSUPPORTED_OPERATION", pb.ErrorClass_ERROR_CLASS_PERMANENT, "unsupported operation spec")
	}
}

func (e *Executor) lockVolume(name string) func() {
	e.mu.Lock()
	if e.volumeLocks == nil {
		e.volumeLocks = make(map[string]*sync.Mutex)
	}
	m, ok := e.volumeLocks[name]
	if !ok {
		m = &sync.Mutex{}
		e.volumeLocks[name] = m
	}
	e.mu.Unlock()
	m.Lock()
	return m.Unlock
}

func (e *Executor) sourceRoot() string {
	if e.SourceRoot != "" {
		return e.SourceRoot
	}
	return defaultSourceRoot
}

func (e *Executor) targetRoot() string {
	if e.TargetRoot != "" {
		return e.TargetRoot
	}
	return defaultTargetRoot
}

func (e *Executor) cleanupTimeout() time.Duration {
	if e.CleanupTimeout > 0 {
		return e.CleanupTimeout
	}
	return defaultCleanupTimeout
}

func (e *Executor) executeBackupNow(
	ctx context.Context,
	opID string,
	spec *pb.BackupNowSpec,
	reportProgress func(string, string),
) *pb.OperationResult {
	reportProgress("discover", "discovering local targets")
	discovered, err := e.Discoverer.Discover(ctx, agent.DiscoveryOptions{
		IncludeInactive: spec.GetIncludeInactive(),
		SelfContainerID: e.SelfContainerID,
	})
	if err != nil {
		return errorResult(opID, "DISCOVERY_FAILED", err)
	}
	selected := discovered.Targets
	if len(spec.GetTargets()) > 0 {
		wanted := make(map[string]struct{}, len(spec.GetTargets()))
		for _, t := range spec.GetTargets() {
			wanted[t] = struct{}{}
		}
		filtered := make([]agent.Target, 0, len(selected))
		for _, t := range selected {
			if _, ok := wanted[t.Identity]; ok {
				filtered = append(filtered, t)
			}
		}
		selected = filtered
	}

	outcomes := make([]*pb.TargetBackupOutcome, 0, len(selected))
	var succeeded, failed int32
	for _, target := range selected {
		reportProgress("backup", "backing up "+target.Identity)
		unlock := e.lockVolume(target.Name)
		snapID, runErr, skipped := e.BackupRunner.RunTarget(ctx, discovered.Node, target)
		unlock()
		outcome := &pb.TargetBackupOutcome{
			Target:     target.Identity,
			SnapshotId: snapID,
		}
		if runErr != nil {
			failed++
			outcome.Status = "failed"
			outcome.ErrorCode = "BACKUP_FAILED"
			if skipped {
				outcome.ErrorCode = "STOP_TARGET_SKIPPED"
				_ = e.BackupRunner.NotifyAlert(ctx, alerts.Alert{
					Event:      alerts.StopTargetSkipped,
					Target:     target.Identity,
					Node:       discovered.Node,
					ErrorClass: failure.Classify(runErr),
					Message:    runErr.Error(),
				})
			}
			outcome.ErrorClass = classifyProtoError(runErr)
			outcome.Message = runErr.Error()
		} else {
			succeeded++
			outcome.Status = "completed"
		}
		outcomes = append(outcomes, outcome)
	}

	if e.OnInventoryDirty != nil {
		e.OnInventoryDirty()
	}

	status := pb.OperationStatus_OPERATION_STATUS_COMPLETED
	errCode := ""
	msg := fmt.Sprintf("backed up %d target(s)", succeeded)
	if failed > 0 {
		status = pb.OperationStatus_OPERATION_STATUS_FAILED
		errCode = "PARTIAL_OR_FAILED_BACKUP"
		msg = fmt.Sprintf("%d target(s) succeeded, %d failed", succeeded, failed)
	}
	return &pb.OperationResult{
		OperationId: opID,
		Status:      status,
		ErrorCode:   errCode,
		Message:     msg,
		Detail: &pb.OperationResult_Backup{
			Backup: &pb.BackupResult{
				RunId:     opID,
				Succeeded: succeeded,
				Failed:    failed,
				Inactive:  int32(discovered.Inactive),
				Outcomes:  outcomes,
			},
		},
	}
}

func (e *Executor) executeRestorePreflight(
	ctx context.Context,
	opID string,
	spec *pb.RestorePreflightSpec,
) *pb.OperationResult {
	dest := spec.GetDestinationVolume()
	if dest == "" {
		dest = strings.TrimPrefix(spec.GetTarget(), "volume:")
	}
	if _, err := snapshot.PathForTarget("volume:" + dest); err != nil {
		return failedResult(opID, "INVALID_DESTINATION", pb.ErrorClass_ERROR_CLASS_PERMANENT, err.Error())
	}

	result := &pb.RestorePreflightResult{VolumeName: dest}
	vol, err := e.Docker.VolumeInspect(ctx, dest)
	if err == nil {
		result.Exists = true
		result.CurrentLabels = copyMap(vol.Labels)
		dataPath := filepath.Join(e.sourceRoot(), dest, "_data")
		empty, emptyErr := repository.DirectoryEmpty(dataPath)
		if emptyErr != nil {
			return errorResult(opID, "PREFLIGHT_FAILED", fmt.Errorf("check destination emptiness: %w", emptyErr))
		}
		result.Empty = empty
	} else {
		result.Exists = false
		result.Empty = true
	}

	consumers, err := e.listLocalConsumers(ctx, dest)
	if err != nil {
		return errorResult(opID, "PREFLIGHT_FAILED", err)
	}
	result.Consumers = consumers

	return &pb.OperationResult{
		OperationId: opID,
		Status:      pb.OperationStatus_OPERATION_STATUS_COMPLETED,
		Detail: &pb.OperationResult_RestorePreflight{
			RestorePreflight: result,
		},
	}
}

func (e *Executor) executeRestore(
	ctx context.Context,
	opID string,
	spec *pb.RestoreSpec,
	reportProgress func(string, string),
) *pb.OperationResult {
	dest := spec.GetDestinationVolume()
	if dest == "" {
		dest = strings.TrimPrefix(spec.GetTarget(), "volume:")
	}
	if _, err := snapshot.PathForTarget("volume:" + dest); err != nil {
		return failedResult(opID, "INVALID_DESTINATION", pb.ErrorClass_ERROR_CLASS_PERMANENT, err.Error())
	}
	if spec.GetSnapshotId() == "" {
		return failedResult(opID, "MISSING_SNAPSHOT", pb.ErrorClass_ERROR_CLASS_PERMANENT, "snapshot ID is required")
	}

	unlock := e.lockVolume(dest)
	defer unlock()

	workCtx := ctx
	var lease agent.Lease
	var runErr error
	if spec.GetQuiesce() {
		if e.Quiescer == nil {
			return failedResult(opID, "QUIESCE_UNAVAILABLE", pb.ErrorClass_ERROR_CLASS_PERMANENT, "quiescing is unavailable")
		}
		reportProgress("quiesce", "acquiring restore quiesce lease")
		var err error
		lease, err = e.Quiescer.AcquireForPurpose(ctx, "volume:"+dest, e.SwarmNodeID, pb.LeasePurpose_LEASE_PURPOSE_RESTORE, "")
		if err != nil {
			return errorResult(opID, "QUIESCE_FAILED", err)
		}
		defer func() {
			relCtx, cancel := context.WithTimeout(context.Background(), e.cleanupTimeout())
			defer cancel()
			_ = lease.Release(relCtx, runErr)
		}()
		workCtx = lease.Context()
	}

	// Verify local consumers (R8.5): accept verified exited leased task containers when quiesced.
	if !spec.GetForce() {
		reportProgress("check", "verifying local volume consumers")
		if err := e.waitForNoActiveConsumers(workCtx, dest, lease, true); err != nil {
			runErr = err
			return refusedResult(opID, "VOLUME_IN_USE", err.Error())
		}
	}

	// Look up snapshot metadata for root restoration & labels.
	queries := &repository.Queries{Restic: e.Restic, StaleAfter: e.StaleAfter}
	snapInfo, err := queries.SnapshotByID(workCtx, spec.GetSnapshotId())
	if err != nil {
		runErr = err
		return errorResult(opID, "SNAPSHOT_NOT_FOUND", err)
	}
	if snapInfo.Root == nil {
		runErr = errors.New("snapshot lacks required root metadata tags")
		return failedResult(opID, "INCOMPLETE_SNAPSHOT", pb.ErrorClass_ERROR_CLASS_PERMANENT, runErr.Error())
	}

	// Ensure destination volume exists (create with snapshot labels if missing, R8.2).
	createdVolume := false
	if _, err := e.Docker.VolumeInspect(workCtx, dest); err != nil {
		labels := spec.GetSnapshotLabels()
		if len(labels) == 0 {
			labels = snapInfo.Labels
		}
		reportProgress("create-volume", "creating local volume "+dest)
		if err := e.Docker.VolumeCreate(workCtx, dockeragent.VolumeCreateOptions{
			Name:   dest,
			Driver: "local",
			Labels: copyMap(labels),
		}); err != nil {
			runErr = err
			return errorResult(opID, "VOLUME_CREATE_FAILED", err)
		}
		createdVolume = true
	}

	targetPath := filepath.Join(e.targetRoot(), dest, "_data")
	if e.TargetVerifier != nil {
		if _, err := e.TargetVerifier.Verify(workCtx, agent.Target{Name: dest, Identity: "volume:" + dest}); err != nil {
			runErr = err
			return errorResult(opID, "IDENTITY_CHECK_FAILED", err)
		}
	}

	empty, err := repository.DirectoryEmpty(targetPath)
	if err != nil {
		runErr = err
		return errorResult(opID, "CHECK_EMPTY_FAILED", err)
	}
	if !empty && !spec.GetOverwrite() {
		runErr = errors.New("destination volume is not empty and overwrite was not selected")
		return refusedResult(opID, "DESTINATION_NOT_EMPTY", runErr.Error())
	}

	var safetySnapshotID string
	if !empty && spec.GetOverwrite() && spec.GetSafetyCopy() {
		reportProgress("safety-copy", "creating safety-copy snapshot before overwrite")
		safetySnapshotID, err = e.createSafetySnapshot(workCtx, dest, opID)
		if err != nil {
			runErr = err
			return errorResult(opID, "SAFETY_COPY_FAILED", err)
		}
	}

	sourcePath := spec.GetSourcePath()
	if sourcePath == "" && len(snapInfo.Paths) > 0 && snapInfo.Paths[0] != "" {
		sourcePath = snapInfo.Paths[0]
	}
	if sourcePath == "" {
		sourcePath, err = snapshot.PathForTarget(spec.GetTarget())
		if err != nil {
			runErr = err
			return failedResult(opID, "INVALID_TARGET", pb.ErrorClass_ERROR_CLASS_PERMANENT, err.Error())
		}
	}

	reportProgress("restore", "restoring snapshot "+snapInfo.ID)
	restoreArgs := []string{
		snapInfo.ID + ":" + sourcePath,
		"--target", targetPath,
		"--sparse",
		"--verify",
	}
	if spec.GetOverwrite() {
		restoreArgs = append(restoreArgs, "--overwrite", "always", "--delete")
	}
	if _, err := e.Restic.Run(workCtx, "restore", restoreArgs...); err != nil {
		runErr = err
		return errorResult(opID, "RESTORE_FAILED", err)
	}

	reportProgress("verify", "applying root metadata and verifying restored files")
	if err := repository.ApplyRootMetadata(targetPath, snapInfo.Root); err != nil {
		runErr = err
		return errorResult(opID, "VERIFICATION_FAILED", err)
	}
	if err := repository.RestoreSnapshotRootXattrs(workCtx, e.Restic, snapInfo.ID, sourcePath, targetPath); err != nil {
		runErr = err
		return errorResult(opID, "VERIFICATION_FAILED", err)
	}
	filesVerified, err := repository.VerifyRestoredSnapshot(workCtx, e.Restic, snapInfo.ID, sourcePath, targetPath)
	if err != nil {
		runErr = err
		return errorResult(opID, "VERIFICATION_FAILED", err)
	}

	if e.OnInventoryDirty != nil {
		e.OnInventoryDirty()
	}

	return &pb.OperationResult{
		OperationId: opID,
		Status:      pb.OperationStatus_OPERATION_STATUS_COMPLETED,
		Message:     fmt.Sprintf("restored and verified %d entries into %s", filesVerified, dest),
		Detail: &pb.OperationResult_Restore{
			Restore: &pb.RestoreResult{
				DestinationVolume: dest,
				SnapshotId:        snapInfo.ID,
				SafetySnapshotId:  safetySnapshotID,
				CreatedVolume:     createdVolume,
				Verified:          true,
				FilesVerified:     filesVerified,
			},
		},
	}
}

func (e *Executor) executeRelabelPreflight(
	ctx context.Context,
	opID string,
	spec *pb.RelabelPreflightSpec,
) *pb.OperationResult {
	volName := spec.GetVolumeName()
	if _, err := snapshot.PathForTarget("volume:" + volName); err != nil {
		return failedResult(opID, "INVALID_VOLUME", pb.ErrorClass_ERROR_CLASS_PERMANENT, err.Error())
	}

	result := &pb.RelabelPreflightResult{VolumeName: volName}
	vol, err := e.Docker.VolumeInspect(ctx, volName)
	if err != nil {
		result.Exists = false
		result.Eligible = false
		result.IneligibleReason = "volume does not exist on this node"
		return &pb.OperationResult{
			OperationId: opID,
			Status:      pb.OperationStatus_OPERATION_STATUS_COMPLETED,
			Detail:      &pb.OperationResult_RelabelPreflight{RelabelPreflight: result},
		}
	}
	result.Exists = true
	result.CurrentLabels = copyMap(vol.Labels)

	if vol.Driver != "local" || agent.IsRemoteVolumeOptions(vol.Options) || agent.IsAnonymousVolume(vol) {
		result.Eligible = false
		result.IneligibleReason = "only named local non-remote Docker volumes can be relabelled"
		return &pb.OperationResult{
			OperationId: opID,
			Status:      pb.OperationStatus_OPERATION_STATUS_COMPLETED,
			Detail:      &pb.OperationResult_RelabelPreflight{RelabelPreflight: result},
		}
	}

	ownVolume, err := e.isSwarmBackupVolume(ctx, volName)
	if err != nil {
		return errorResult(opID, "PREFLIGHT_FAILED", err)
	}
	if ownVolume {
		result.Eligible = false
		result.IneligibleReason = "refusing to relabel volume mounted by swarm-backup service"
		return &pb.OperationResult{
			OperationId: opID,
			Status:      pb.OperationStatus_OPERATION_STATUS_COMPLETED,
			Detail:      &pb.OperationResult_RelabelPreflight{RelabelPreflight: result},
		}
	}

	merged, _, err := repository.ComputeRelabelLabels(vol.Labels, spec.GetSetLabels(), spec.GetUnsetLabels(), e.DefaultRetention)
	if err != nil {
		result.Eligible = false
		result.IneligibleReason = err.Error()
		return &pb.OperationResult{
			OperationId: opID,
			Status:      pb.OperationStatus_OPERATION_STATUS_COMPLETED,
			Detail:      &pb.OperationResult_RelabelPreflight{RelabelPreflight: result},
		}
	}
	result.Eligible = true
	result.ResultingLabels = merged

	consumers, err := e.listLocalConsumers(ctx, volName)
	if err != nil {
		return errorResult(opID, "PREFLIGHT_FAILED", err)
	}
	result.Consumers = consumers

	return &pb.OperationResult{
		OperationId: opID,
		Status:      pb.OperationStatus_OPERATION_STATUS_COMPLETED,
		Detail:      &pb.OperationResult_RelabelPreflight{RelabelPreflight: result},
	}
}

func (e *Executor) executeRelabel(
	ctx context.Context,
	opID string,
	spec *pb.RelabelSpec,
	reportProgress func(string, string),
) *pb.OperationResult {
	volName := spec.GetVolumeName()
	targetIdentity := "volume:" + volName
	if _, err := snapshot.PathForTarget(targetIdentity); err != nil {
		return failedResult(opID, "INVALID_VOLUME", pb.ErrorClass_ERROR_CLASS_PERMANENT, err.Error())
	}

	unlock := e.lockVolume(volName)
	defer unlock()

	ownVolume, err := e.isSwarmBackupVolume(ctx, volName)
	if err != nil {
		return errorResult(opID, "RELABEL_FAILED", err)
	}
	if ownVolume {
		return failedResult(opID, "RELABEL_REFUSED", pb.ErrorClass_ERROR_CLASS_PERMANENT, "refusing to relabel volume mounted by swarm-backup service")
	}

	workCtx := ctx
	var lease agent.Lease
	var runErr error
	if spec.GetQuiesce() {
		if e.Quiescer == nil {
			return failedResult(opID, "QUIESCE_UNAVAILABLE", pb.ErrorClass_ERROR_CLASS_PERMANENT, "quiescing is unavailable")
		}
		reportProgress("quiesce", "acquiring relabel quiesce lease")
		var err error
		lease, err = e.Quiescer.AcquireForPurpose(ctx, targetIdentity, e.SwarmNodeID, pb.LeasePurpose_LEASE_PURPOSE_RELABEL, "")
		if err != nil {
			return errorResult(opID, "QUIESCE_FAILED", err)
		}
		defer func() {
			relCtx, cancel := context.WithTimeout(context.Background(), e.cleanupTimeout())
			defer cancel()
			_ = lease.Release(relCtx, runErr)
		}()
		workCtx = lease.Context()
	}

	if !spec.GetForce() {
		reportProgress("check", "verifying local volume consumers")
		if err := e.waitForNoActiveConsumers(workCtx, volName, lease, spec.GetQuiesce()); err != nil {
			runErr = err
			return refusedResult(opID, "VOLUME_IN_USE", err.Error())
		}
	}

	vol, err := e.Docker.VolumeInspect(workCtx, volName)
	if err != nil {
		runErr = err
		return errorResult(opID, "VOLUME_NOT_FOUND", err)
	}
	if vol.Driver != "local" || agent.IsRemoteVolumeOptions(vol.Options) || agent.IsAnonymousVolume(vol) {
		runErr = errors.New("only named local non-remote Docker volumes can be relabelled")
		return refusedResult(opID, "VOLUME_INELIGIBLE", runErr.Error())
	}

	mergedLabels, newSettings, err := repository.ComputeRelabelLabels(vol.Labels, spec.GetSetLabels(), spec.GetUnsetLabels(), e.DefaultRetention)
	if err != nil {
		runErr = err
		return failedResult(opID, "INVALID_LABELS", pb.ErrorClass_ERROR_CLASS_PERMANENT, err.Error())
	}

	sourcePath, err := snapshot.PathForTarget(targetIdentity)
	if err != nil {
		runErr = err
		return failedResult(opID, "INVALID_TARGET", pb.ErrorClass_ERROR_CLASS_PERMANENT, err.Error())
	}
	if e.SourceRoot != "" {
		sourcePath = filepath.Join(e.SourceRoot, volName, "_data")
	}
	createdAt, err := time.Parse(time.RFC3339Nano, vol.CreatedAt)
	if err != nil {
		createdAt = time.Now().UTC()
	}
	if e.SourceVerifier != nil {
		if _, err := e.SourceVerifier.Verify(workCtx, agent.Target{
			Name:      volName,
			Identity:  targetIdentity,
			CreatedAt: createdAt,
		}); err != nil {
			runErr = err
			return errorResult(opID, "IDENTITY_CHECK_FAILED", err)
		}
	}

	// Step 1: Back up current content with the NEW labels (R9.2).
	reportProgress("backup", "backing up current volume content with new labels")
	backupTarget := agent.Target{
		Name:      volName,
		Identity:  targetIdentity,
		CreatedAt: createdAt,
		Settings:  newSettings,
		Labels:    snapshot.BackupLabels(mergedLabels),
		Active:    true,
	}
	// Run backup directly via BackupOne (we already hold any relabel lease).
	confirmedID, err := e.BackupRunner.BackupOne(workCtx, backupTarget, e.NodeName)
	if err != nil {
		runErr = err
		return errorResult(opID, "RELABEL_BACKUP_FAILED", runErr)
	}

	// Step 2: Confirm snapshot exists in repository before removing volume (R9.2).
	reportProgress("confirm", "confirming snapshot "+confirmedID+" in repository")
	queries := &repository.Queries{Restic: e.Restic, StaleAfter: e.StaleAfter}
	confirmedSnap, err := queries.SnapshotByID(workCtx, confirmedID)
	if err != nil {
		runErr = fmt.Errorf("confirm relabel snapshot %s: %w", confirmedID, err)
		return errorResult(opID, "SNAPSHOT_CONFIRM_FAILED", runErr)
	}
	if confirmedSnap.Root == nil {
		runErr = errors.New("confirmed relabel snapshot lacks root metadata tags")
		return failedResult(opID, "INCOMPLETE_SNAPSHOT", pb.ErrorClass_ERROR_CLASS_PERMANENT, runErr.Error())
	}

	// Step 3: If quiesced, remove verified exited leased task containers blocking VolumeRemove.
	if spec.GetQuiesce() && lease != nil {
		reportProgress("cleanup-containers", "removing exited leased task containers before volume recreation")
		if err := e.removeExitedLeasedContainers(workCtx, volName, lease); err != nil {
			runErr = err
			return errorResult(opID, "CONTAINER_CLEANUP_FAILED", err)
		}
	}

	// Step 4: Remove and re-create local volume with same driver options and new labels.
	reportProgress("recreate", "removing and re-creating volume with new labels")
	if err := e.Docker.VolumeRemove(workCtx, volName); err != nil {
		runErr = err
		return errorResult(opID, "VOLUME_REMOVE_FAILED", err)
	}
	postRemoveFail := func(code string, err error) *pb.OperationResult {
		runErr = err
		return &pb.OperationResult{
			OperationId: opID,
			Status:      pb.OperationStatus_OPERATION_STATUS_FAILED,
			ErrorCode:   code,
			ErrorClass:  classifyProtoError(err),
			Message:     fmt.Sprintf("%v (volume was removed; restore from confirmed snapshot %s)", err, confirmedID),
			Detail: &pb.OperationResult_Relabel{
				Relabel: &pb.RelabelResult{
					VolumeName:          volName,
					ConfirmedSnapshotId: confirmedID,
					AppliedLabels:       mergedLabels,
					VolumeRemoved:       true,
					Verified:            false,
				},
			},
		}
	}

	if err := repository.RelabelAfterVolumeRemoved(e.targetRoot(), volName); err != nil {
		return postRemoveFail("INJECTED_POST_REMOVE_FAILURE", err)
	}

	if err := e.Docker.VolumeCreate(workCtx, dockeragent.VolumeCreateOptions{
		Name:    volName,
		Driver:  vol.Driver,
		Options: copyMap(vol.Options),
		Labels:  copyMap(mergedLabels),
	}); err != nil {
		return postRemoveFail("VOLUME_CREATE_FAILED", err)
	}

	// Step 5: Restore confirmed snapshot into the newly created volume and verify.
	targetPath := filepath.Join(e.targetRoot(), volName, "_data")
	if e.TargetVerifier != nil {
		if _, err := e.TargetVerifier.Verify(workCtx, agent.Target{Name: volName, Identity: targetIdentity}); err != nil {
			return postRemoveFail("IDENTITY_CHECK_FAILED", err)
		}
	}

	reportProgress("restore", "restoring confirmed snapshot "+confirmedID)
	if _, err := e.Restic.Run(workCtx, "restore",
		confirmedID+":"+sourcePath,
		"--target", targetPath,
		"--sparse",
		"--verify",
	); err != nil {
		return postRemoveFail("RELABEL_RESTORE_FAILED", err)
	}

	reportProgress("verify", "verifying restored content and metadata")
	if err := repository.ApplyRootMetadata(targetPath, confirmedSnap.Root); err != nil {
		return postRemoveFail("VERIFICATION_FAILED", err)
	}
	if err := repository.RestoreSnapshotRootXattrs(workCtx, e.Restic, confirmedID, sourcePath, targetPath); err != nil {
		return postRemoveFail("VERIFICATION_FAILED", err)
	}
	if _, err := repository.VerifyRestoredSnapshot(workCtx, e.Restic, confirmedID, sourcePath, targetPath); err != nil {
		return postRemoveFail("VERIFICATION_FAILED", err)
	}

	if e.OnInventoryDirty != nil {
		e.OnInventoryDirty()
	}

	return &pb.OperationResult{
		OperationId: opID,
		Status:      pb.OperationStatus_OPERATION_STATUS_COMPLETED,
		Message:     fmt.Sprintf("relabelled volume %s and verified snapshot %s", volName, confirmedID),
		Detail: &pb.OperationResult_Relabel{
			Relabel: &pb.RelabelResult{
				VolumeName:          volName,
				ConfirmedSnapshotId: confirmedID,
				AppliedLabels:       mergedLabels,
				VolumeRemoved:       true,
				Verified:            true,
			},
		},
	}
}

func (e *Executor) createSafetySnapshot(ctx context.Context, volName, opID string) (string, error) {
	vol, err := e.Docker.VolumeInspect(ctx, volName)
	if err != nil {
		return "", err
	}
	createdAt, err := time.Parse(time.RFC3339Nano, vol.CreatedAt)
	if err != nil {
		createdAt = time.Now().UTC()
	}
	sourcePath := filepath.Join(e.sourceRoot(), volName, "_data")
	rootMeta, err := agent.ReadSourceRootMetadata(sourcePath)
	if err != nil {
		return "", err
	}
	tags, err := snapshot.BuildTags(snapshot.Metadata{
		Target:        "volume:" + volName,
		Node:          e.NodeName,
		Kind:          snapshot.KindSafety,
		VolumeCreated: createdAt.Unix(),
		Retention:     e.DefaultRetention,
		Consistency:   config.ConsistencyCrash,
		Labels:        snapshot.BackupLabels(vol.Labels),
		Root:          rootMeta,
	})
	if err != nil {
		return "", err
	}
	args := []string{sourcePath, "--host", "swarm", "--one-file-system", "--json"}
	for _, tag := range tags {
		args = append(args, "--tag", tag)
	}
	messages, err := e.Restic.RunJSON(ctx, "backup", args...)
	if err != nil {
		return "", fmt.Errorf("create safety snapshot for %s (op %s): %w", volName, opID, err)
	}
	return agent.BackupSnapshotID(messages)
}

func (e *Executor) isSwarmBackupVolume(ctx context.Context, volName string) (bool, error) {
	containers, err := e.Docker.ContainerList(ctx, map[string][]string{"volume": {volName}})
	if err != nil {
		return false, fmt.Errorf("list containers mounting %q: %w", volName, err)
	}
	for _, c := range containers {
		if !hasVolumeMount(c.Mounts, volName) {
			continue
		}
		if e.SelfContainerID != "" && c.ID == e.SelfContainerID {
			return true, nil
		}
		if _, own := c.Labels["swarm-backup.component"]; own {
			return true, nil
		}
	}
	return false, nil
}

func (e *Executor) listLocalConsumers(ctx context.Context, volName string) ([]*pb.LocalConsumer, error) {
	containers, err := e.Docker.ContainerList(ctx, map[string][]string{"volume": {volName}})
	if err != nil {
		return nil, fmt.Errorf("list containers mounting %q: %w", volName, err)
	}
	out := make([]*pb.LocalConsumer, 0)
	for _, c := range containers {
		if e.SelfContainerID != "" && c.ID == e.SelfContainerID {
			continue
		}
		if _, own := c.Labels["swarm-backup.component"]; own {
			continue
		}
		if !hasVolumeMount(c.Mounts, volName) {
			continue
		}
		out = append(out, &pb.LocalConsumer{
			ContainerId:   c.ID,
			ContainerName: c.Hostname,
			State:         c.State,
			Running:       c.State == "running" || c.Running,
			ServiceId:     c.Labels[swarmServiceIDLabelKey],
			ServiceName:   c.Labels["com.docker.swarm.service.name"],
			TaskId:        c.Labels[swarmTaskIDLabelKey],
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].GetContainerId() < out[j].GetContainerId() })
	return out, nil
}

func (e *Executor) waitForNoActiveConsumers(ctx context.Context, volName string, lease agent.Lease, allowExitedLeased bool) error {
	leased := make(map[string]struct{})
	if lease != nil {
		for _, id := range lease.Services() {
			leased[id] = struct{}{}
		}
	}
	deadline := time.Now().Add(defaultConsumerWait)
	for {
		consumers, err := e.listLocalConsumers(ctx, volName)
		if err != nil {
			return err
		}
		var blocking []string
		var waitingRunningLeased bool
		for _, c := range consumers {
			_, isLeased := leased[c.GetServiceId()]
			if allowExitedLeased && isLeased && c.GetTaskId() != "" {
				if !c.GetRunning() && c.GetState() == "exited" {
					continue
				}
				if c.GetRunning() && time.Now().Before(deadline) {
					waitingRunningLeased = true
					continue
				}
			}
			blocking = append(blocking, fmt.Sprintf("%s(state=%s)", c.GetContainerId(), c.GetState()))
		}
		if len(blocking) > 0 {
			return fmt.Errorf("volume %q is mounted by local container(s): %s", volName, strings.Join(blocking, ", "))
		}
		if !waitingRunningLeased {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
	}
}

func (e *Executor) removeExitedLeasedContainers(ctx context.Context, volName string, lease agent.Lease) error {
	leased := make(map[string]struct{}, len(lease.Services()))
	for _, id := range lease.Services() {
		leased[id] = struct{}{}
	}
	consumers, err := e.listLocalConsumers(ctx, volName)
	if err != nil {
		return err
	}
	for _, c := range consumers {
		if _, ok := leased[c.GetServiceId()]; !ok || c.GetTaskId() == "" {
			return fmt.Errorf("refusing to remove unleased container %s mounting %q", c.GetContainerId(), volName)
		}
		if c.GetRunning() || c.GetState() != "exited" {
			return fmt.Errorf("refusing to remove non-exited container %s (state=%s)", c.GetContainerId(), c.GetState())
		}
		if err := e.Docker.RemoveExitedLeasedContainer(ctx, c.GetContainerId(), c.GetServiceId(), c.GetTaskId()); err != nil {
			return err
		}
	}
	return nil
}

func hasVolumeMount(mounts []dockeragent.Mount, volName string) bool {
	for _, m := range mounts {
		if m.Type == "volume" && m.Name == volName {
			return true
		}
	}
	return false
}

func copyMap(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func classifyProtoError(err error) pb.ErrorClass {
	if failure.Classify(err) == failure.Transient {
		return pb.ErrorClass_ERROR_CLASS_TRANSIENT
	}
	return pb.ErrorClass_ERROR_CLASS_PERMANENT
}

func failedResult(opID, code string, class pb.ErrorClass, message string) *pb.OperationResult {
	return &pb.OperationResult{
		OperationId: opID,
		Status:      pb.OperationStatus_OPERATION_STATUS_FAILED,
		ErrorCode:   code,
		ErrorClass:  class,
		Message:     message,
	}
}

func refusedResult(opID, code, message string) *pb.OperationResult {
	return &pb.OperationResult{
		OperationId: opID,
		Status:      pb.OperationStatus_OPERATION_STATUS_REFUSED,
		ErrorCode:   code,
		ErrorClass:  pb.ErrorClass_ERROR_CLASS_PERMANENT,
		Message:     message,
	}
}

func errorResult(opID, code string, err error) *pb.OperationResult {
	if errors.Is(err, context.Canceled) {
		return &pb.OperationResult{
			OperationId: opID,
			Status:      pb.OperationStatus_OPERATION_STATUS_CANCELLED,
			ErrorCode:   "CANCELLED",
			ErrorClass:  pb.ErrorClass_ERROR_CLASS_TRANSIENT,
			Message:     err.Error(),
		}
	}
	return failedResult(opID, code, classifyProtoError(err), err.Error())
}
