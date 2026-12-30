package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"strings"
	"time"

	"github.com/pheelee/swarm-backup/internal/alerts"
	"github.com/pheelee/swarm-backup/internal/config"
	"github.com/pheelee/swarm-backup/internal/dockeragent"
	"github.com/pheelee/swarm-backup/internal/failure"
	"github.com/pheelee/swarm-backup/internal/resilience"
	"github.com/pheelee/swarm-backup/internal/restic"
	"github.com/pheelee/swarm-backup/internal/snapshot"
)

type Restic interface {
	Run(context.Context, string, ...string) (restic.Result, error)
	RunJSON(context.Context, string, ...string) ([]json.RawMessage, error)
}

type Lease interface {
	Context() context.Context
	Services() []string
	Err() error
	Release(context.Context, error) error
}

type Quiescer interface {
	Acquire(context.Context, string, string) (Lease, error)
}

type TargetFailure struct {
	Target string
	Err    error
}

type RunSummary struct {
	Node             string
	Processed        int
	Succeeded        int
	Failed           int
	SkippedStop      int
	Inactive         int
	SucceededTargets []string
	Failures         []TargetFailure
}

type BackupRunner struct {
	Restic          Restic
	Verifier        SourceVerifier
	Docker          dockeragent.JobClient
	Quiescer        Quiescer
	Alerts          AlertSink
	TempDir         string
	CleanupTimeout  time.Duration
	SelfContainerID string
	QuiesceNodeID   string
	SourceRoot      string
}

func (r *BackupRunner) Run(ctx context.Context, node string, targets []Target, inactive int) (RunSummary, error) {
	if ctx == nil {
		return RunSummary{}, errors.New("backup context is required")
	}
	if r == nil || r.Restic == nil || r.Verifier == nil || r.Alerts == nil {
		return RunSummary{}, errors.New("backup runner requires restic, source verifier, and alert client")
	}
	if node == "" {
		return RunSummary{}, errors.New("backup node name is required")
	}
	summary := RunSummary{Node: node, Inactive: inactive}
	var backupFailures []TargetFailure
	for _, target := range targets {
		if ctx.Err() != nil {
			break
		}
		summary.Processed++
		_, err, skipped := r.RunTarget(ctx, node, target)
		if skipped {
			summary.SkippedStop++
			summary.Failures = append(summary.Failures, TargetFailure{Target: target.Identity, Err: err})
			if alertErr := r.notify(ctx, alerts.Alert{
				Event:      alerts.StopTargetSkipped,
				Target:     target.Identity,
				Node:       node,
				ErrorClass: failure.Classify(err),
				Message:    err.Error(),
			}); alertErr != nil {
				summary.Failures = append(summary.Failures, TargetFailure{Target: target.Identity, Err: alertErr})
			}
			continue
		}
		if err != nil {
			summary.Failed++
			failure := TargetFailure{Target: target.Identity, Err: err}
			summary.Failures = append(summary.Failures, failure)
			backupFailures = append(backupFailures, failure)
			continue
		}
		summary.Succeeded++
		summary.SucceededTargets = append(summary.SucceededTargets, target.Identity)
	}
	if summary.Failed > 0 {
		if err := r.notifyFailures(ctx, backupFailures, node); err != nil {
			summary.Failures = append(summary.Failures, TargetFailure{Err: err})
		}
	}
	return summary, ctx.Err()
}

// RunTarget backs up a single target, acquiring and releasing a quiesce lease
// when the target uses stop consistency. When a stop-consistency target cannot
// be quiesced, skipped is true and the caller fails closed and alerts.
func (r *BackupRunner) RunTarget(ctx context.Context, node string, target Target) (string, error, bool) {
	var lease Lease
	if target.Settings.Consistency == config.ConsistencyStop {
		if r.Quiescer == nil {
			return "", errors.New("service-level quiescing is unavailable"), true
		}
		if r.QuiesceNodeID == "" {
			return "", errors.New("swarm node ID is unavailable for service-level quiescing"), true
		}
		var err error
		lease, err = r.Quiescer.Acquire(ctx, target.Identity, r.QuiesceNodeID)
		if err != nil {
			return "", fmt.Errorf("obtain quiesce lease: %w", err), true
		}
		if err := WaitForNoActiveLocalVolumeConsumer(
			lease.Context(), r.Docker, target.Name, r.SelfContainerID, lease.Services(),
		); err != nil {
			leaseErr := lease.Err()
			if leaseErr != nil {
				err = errors.Join(err, fmt.Errorf("quiesce lease failed: %w", leaseErr))
			}
			releaseErr := r.releaseLease(ctx, lease, target, node, err)
			return "", errors.Join(err, releaseErr), leaseErr == nil
		}
	}
	leaseCtx := ctx
	if lease != nil {
		leaseCtx = lease.Context()
	}
	snapID, err := r.BackupOne(leaseCtx, target, node)
	if lease != nil && lease.Err() != nil {
		err = errors.Join(err, fmt.Errorf("quiesce lease failed: %w", lease.Err()))
	}
	if lease != nil {
		err = errors.Join(err, r.releaseLease(ctx, lease, target, node, err))
	}
	return snapID, err, false
}

// NotifyAlert forwards an alert through the runner's configured alert client.
func (r *BackupRunner) NotifyAlert(ctx context.Context, alert alerts.Alert) error {
	return r.notify(ctx, alert)
}

func (r *BackupRunner) BackupOne(ctx context.Context, target Target, node string) (string, error) {
	if ctx == nil || r == nil || r.Restic == nil || r.Verifier == nil || node == "" {
		return "", errors.New("single-target backup requires context, restic, verifier and node")
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	before, err := r.Verifier.Verify(ctx, target)
	if err != nil {
		return "", fmt.Errorf("verify volume source before backup: %w", err)
	}
	sourcePath, err := snapshot.PathForTarget(target.Identity)
	if err != nil {
		return "", err
	}
	if r.SourceRoot != "" {
		sourcePath = path.Join(r.SourceRoot, target.Name, "_data")
	}
	tags, err := snapshot.BuildTags(snapshot.Metadata{
		Target:        target.Identity,
		Node:          node,
		Kind:          snapshot.KindBackup,
		VolumeCreated: target.CreatedAt.Unix(),
		Retention:     target.Settings.Retention,
		Consistency:   target.Settings.Consistency,
		Labels:        target.Labels,
		Root:          before.Root,
	})
	if err != nil {
		return "", fmt.Errorf("build snapshot tags: %w", err)
	}
	args, cleanup, err := r.backupArguments(sourcePath, tags, target.Settings.Excludes)
	if err != nil {
		return "", err
	}
	defer cleanup()

	messages, err := r.Restic.RunJSON(ctx, "backup", args...)
	if err != nil {
		return "", fmt.Errorf("restic backup failed: %w", err)
	}
	snapshotID, err := backupSnapshotID(messages)
	if err != nil {
		return "", err
	}
	if err := backupAfterSnapshot(ctx, target.Name); err != nil {
		return "", err
	}
	if err := r.Verifier.VerifyUnchanged(ctx, target, before); err != nil {
		forgetErr := r.forgetAfterMismatch(ctx, snapshotID)
		return "", errors.Join(fmt.Errorf("source changed after backup: %w", err), forgetErr)
	}
	return snapshotID, nil
}

func (r *BackupRunner) backupArguments(sourcePath string, tags, excludes []string) ([]string, func(), error) {
	args := []string{sourcePath, "--host", "swarm", "--one-file-system", "--json"}
	for _, tag := range tags {
		args = append(args, "--tag", tag)
	}
	if len(excludes) == 0 {
		return args, func() {}, nil
	}
	file, err := os.CreateTemp(r.TempDir, "swarm-backup-excludes-*")
	if err != nil {
		return nil, func() {}, fmt.Errorf("create exclude file: %w", err)
	}
	pathName := file.Name()
	patterns := make([]string, 0, len(excludes))
	for _, exclude := range excludes {
		if strings.HasPrefix(exclude, "/") {
			patterns = append(patterns, path.Join(sourcePath, strings.TrimPrefix(exclude, "/")))
		} else {
			patterns = append(patterns, path.Join(sourcePath, "**", exclude))
		}
	}
	if _, err := file.WriteString(strings.Join(patterns, "\n") + "\n"); err != nil {
		_ = file.Close()
		_ = os.Remove(pathName)
		return nil, func() {}, fmt.Errorf("write exclude file: %w", err)
	}
	if err := file.Close(); err != nil {
		_ = os.Remove(pathName)
		return nil, func() {}, fmt.Errorf("close exclude file: %w", err)
	}
	args = append(args, "--exclude-file", pathName)
	return args, func() { _ = os.Remove(pathName) }, nil
}

// BackupSnapshotID extracts the committed snapshot ID from restic backup --json output.
func BackupSnapshotID(messages []json.RawMessage) (string, error) {
	return backupSnapshotID(messages)
}

// ReadSourceRootMetadata reads ownership, mode, and mtime for a directory path.
func ReadSourceRootMetadata(pathname string) (*snapshot.RootMetadata, error) {
	info, err := os.Stat(pathname)
	if err != nil {
		return nil, err
	}
	return sourceRootMetadata(info)
}

func backupSnapshotID(messages []json.RawMessage) (string, error) {
	for i := len(messages) - 1; i >= 0; i-- {
		var message struct {
			Type       string `json:"message_type"`
			SnapshotID string `json:"snapshot_id"`
		}
		if err := json.Unmarshal(messages[i], &message); err != nil {
			return "", fmt.Errorf("parse restic backup response: %w", err)
		}
		if message.Type == "summary" {
			if message.SnapshotID == "" {
				return "", errors.New("restic backup summary has no snapshot ID")
			}
			return message.SnapshotID, nil
		}
	}
	return "", errors.New("restic backup response has no summary")
}

func (r *BackupRunner) forgetAfterMismatch(ctx context.Context, snapshotID string) error {
	timeout := r.CleanupTimeout
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	cleanupCtx, cancel, err := resilience.WithTimeout(context.WithoutCancel(ctx), timeout)
	if err != nil {
		return fmt.Errorf("create snapshot cleanup context: %w", err)
	}
	defer cancel()
	if _, err := r.Restic.Run(cleanupCtx, "forget", snapshotID); err != nil {
		return fmt.Errorf("forget invalid snapshot %s: %w", snapshotID, err)
	}
	return nil
}

func (r *BackupRunner) releaseLease(ctx context.Context, lease Lease, target Target, node string, result error) error {
	timeout := r.CleanupTimeout
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	releaseCtx, cancel, err := resilience.WithTimeout(context.WithoutCancel(ctx), timeout)
	if err != nil {
		return fmt.Errorf("create quiesce release context: %w", err)
	}
	defer cancel()
	err = lease.Release(releaseCtx, result)
	if err == nil {
		return nil
	}
	releaseErr := fmt.Errorf("release quiesce lease: %w", err)
	alertErr := r.notify(releaseCtx, alerts.Alert{
		Event:      alerts.QuiesceUndoFailed,
		Target:     target.Identity,
		Node:       node,
		ErrorClass: failure.Classify(err),
		Message:    err.Error(),
	})
	return errors.Join(releaseErr, alertErr)
}

func (r *BackupRunner) notifyFailures(ctx context.Context, failures []TargetFailure, node string) error {
	if len(failures) == 0 {
		return nil
	}
	var messages []string
	errorClass := failure.Permanent
	target := ""
	for _, item := range failures {
		if item.Err == nil {
			continue
		}
		if target == "" {
			target = item.Target
		} else if target != item.Target {
			target = "multiple"
		}
		if failure.Classify(item.Err) == failure.Transient {
			errorClass = failure.Transient
		}
		messages = append(messages, fmt.Sprintf("%s — %v", item.Target, item.Err))
	}
	message := strings.Join(messages, "\n")
	if target != "multiple" && len(messages) == 1 {
		message = strings.TrimPrefix(messages[0], target+" — ")
	}
	return r.notify(ctx, alerts.Alert{
		Event:      alerts.BackupFailed,
		Target:     target,
		Node:       node,
		ErrorClass: errorClass,
		Message:    message,
	})
}

func (r *BackupRunner) notify(ctx context.Context, alert alerts.Alert) error {
	return r.Alerts.Notify(ctx, alert)
}
