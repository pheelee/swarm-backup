package repository

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"time"

	"github.com/pheelee/swarm-backup/internal/config"
	"github.com/pheelee/swarm-backup/internal/prune"
	"github.com/pheelee/swarm-backup/internal/restic"
	"github.com/pheelee/swarm-backup/internal/snapshot"
)

type Restic interface {
	Run(context.Context, string, ...string) (restic.Result, error)
	RunJSON(context.Context, string, ...string) ([]json.RawMessage, error)
}

type SnapshotInfo struct {
	ID            string                 `json:"id"`
	Time          time.Time              `json:"time"`
	Node          string                 `json:"node"`
	Kind          snapshot.Kind          `json:"kind"`
	Size          int64                  `json:"size"`
	Consistency   config.Consistency     `json:"consistency"`
	Retention     config.Retention       `json:"retention"`
	VolumeCreated int64                  `json:"volume_created"`
	Labels        map[string]string      `json:"labels,omitempty"`
	Root          *snapshot.RootMetadata `json:"root,omitempty"`
	Paths         []string               `json:"paths,omitempty"`
}

type TargetInfo struct {
	Target        string             `json:"target"`
	LastBackup    *time.Time         `json:"last_backup,omitempty"`
	Node          string             `json:"node,omitempty"`
	Size          int64              `json:"size"`
	SnapshotCount int                `json:"snapshot_count"`
	Consistency   config.Consistency `json:"consistency,omitempty"`
	Retention     config.Retention   `json:"retention"`
	Stale         bool               `json:"stale"`
	Duplicate     bool               `json:"duplicate"`
}

type Queries struct {
	Restic     Restic
	StaleAfter time.Duration
	Now        func() time.Time
}

var errInvalidRepositoryConfig = errors.New("invalid repository config")

func Initialize(ctx context.Context, client Restic) (bool, error) {
	if client == nil {
		return false, errors.New("repository initialization client is required")
	}
	exists, checkErr := repositoryConfig(ctx, client)
	if checkErr == nil && exists {
		return false, nil
	}
	if errors.Is(checkErr, errInvalidRepositoryConfig) {
		return false, checkErr
	}
	if _, err := client.Run(ctx, "init"); err != nil {
		exists, verifyErr := repositoryConfig(ctx, client)
		if verifyErr == nil && exists {
			return false, nil
		}
		if verifyErr != nil {
			return false, errors.Join(fmt.Errorf("initialize repository: %w", err),
				fmt.Errorf("verify repository after initialization failure: %w", verifyErr))
		}
		return false, fmt.Errorf("initialize repository: %w", err)
	}
	return true, nil
}

func (q *Queries) Snapshots(ctx context.Context, target string) ([]SnapshotInfo, error) {
	return q.snapshots(ctx, target, true)
}

// SnapshotMetadata lists snapshots without calculating their raw-data sizes.
func (q *Queries) SnapshotMetadata(ctx context.Context, target string) ([]SnapshotInfo, error) {
	return q.snapshots(ctx, target, false)
}

func (q *Queries) snapshots(ctx context.Context, target string, includeSize bool) ([]SnapshotInfo, error) {
	if q == nil || q.Restic == nil {
		return nil, errors.New("repository query client is required")
	}
	if _, err := snapshot.PathForTarget(target); err != nil {
		return nil, err
	}
	items, err := q.loadSnapshots(ctx)
	if err != nil {
		return nil, err
	}
	matching := make([]prune.Snapshot, 0)
	for _, item := range items {
		if item.Metadata.Target == target {
			matching = append(matching, item)
		}
	}
	sort.Slice(matching, func(i, j int) bool {
		if matching[i].Time.Equal(matching[j].Time) {
			return matching[i].ID > matching[j].ID
		}
		return matching[i].Time.After(matching[j].Time)
	})
	result := make([]SnapshotInfo, 0, len(matching))
	for _, item := range matching {
		info := snapshotMetadata(item)
		if includeSize {
			info, err = q.snapshotInfo(ctx, item)
			if err != nil {
				return nil, err
			}
		}
		result = append(result, info)
	}
	return result, nil
}

func (q *Queries) SnapshotByID(ctx context.Context, id string) (SnapshotInfo, error) {
	if q == nil || q.Restic == nil {
		return SnapshotInfo{}, errors.New("repository query client is required")
	}
	if !validSnapshotID(id) {
		return SnapshotInfo{}, errors.New("invalid snapshot ID")
	}
	items, err := q.loadSnapshots(ctx)
	if err != nil {
		return SnapshotInfo{}, err
	}
	for _, item := range items {
		if item.ID == id {
			return q.snapshotInfo(ctx, item)
		}
	}
	return SnapshotInfo{}, ErrSnapshotNotFound
}

var ErrSnapshotNotFound = errors.New("snapshot not found")

func validSnapshotID(id string) bool {
	if len(id) < 8 || len(id) > 64 {
		return false
	}
	for _, char := range id {
		if (char < '0' || char > '9') && (char < 'a' || char > 'f') && (char < 'A' || char > 'F') {
			return false
		}
	}
	return true
}

func snapshotMetadata(item prune.Snapshot) SnapshotInfo {
	return SnapshotInfo{
		ID: item.ID, Time: item.Time, Node: item.Metadata.Node, Kind: item.Metadata.Kind,
		Consistency: item.Metadata.Consistency, Retention: item.Metadata.Retention,
		VolumeCreated: item.Metadata.VolumeCreated, Labels: cloneSnapshotLabels(item.Metadata.Labels),
		Root: cloneRootMetadata(item.Metadata.Root), Paths: append([]string(nil), item.Paths...),
	}
}

func (q *Queries) snapshotInfo(ctx context.Context, item prune.Snapshot) (SnapshotInfo, error) {
	size, err := q.snapshotSize(ctx, item.ID)
	if err != nil {
		return SnapshotInfo{}, fmt.Errorf("read size for snapshot %s: %w", item.ID, err)
	}
	info := snapshotMetadata(item)
	info.Size = size
	return info, nil
}

func (q *Queries) List(ctx context.Context) ([]TargetInfo, error) {
	return q.list(ctx, true)
}

// ListMetadata lists target summaries without calculating raw-data sizes.
func (q *Queries) ListMetadata(ctx context.Context) ([]TargetInfo, error) {
	return q.list(ctx, false)
}

func (q *Queries) list(ctx context.Context, includeSize bool) ([]TargetInfo, error) {
	if q == nil || q.Restic == nil {
		return nil, errors.New("repository query client is required")
	}
	if q.StaleAfter <= 0 {
		return nil, errors.New("stale threshold must be positive")
	}
	items, err := q.loadSnapshots(ctx)
	if err != nil {
		return nil, err
	}
	now := time.Now
	if q.Now != nil {
		now = q.Now
	}
	analysis, err := prune.AnalyzeSnapshots(items, now(), q.StaleAfter)
	if err != nil {
		return nil, err
	}
	stale := make(map[string]bool, len(analysis.Stale))
	for _, target := range analysis.Stale {
		stale[target.Target] = true
	}
	duplicate := make(map[string]bool, len(analysis.Duplicates))
	for _, target := range analysis.Duplicates {
		duplicate[target.Target] = true
	}
	byTarget := make(map[string][]prune.Snapshot)
	for _, item := range items {
		byTarget[item.Metadata.Target] = append(byTarget[item.Metadata.Target], item)
	}
	targets := make([]string, 0, len(byTarget))
	for target := range byTarget {
		targets = append(targets, target)
	}
	sort.Strings(targets)
	result := make([]TargetInfo, 0, len(targets))
	for _, target := range targets {
		snapshots := byTarget[target]
		info := TargetInfo{
			Target:        target,
			SnapshotCount: len(snapshots),
			Stale:         stale[target],
			Duplicate:     duplicate[target],
		}
		var latest *prune.Snapshot
		var latestBackup *prune.Snapshot
		for i := range snapshots {
			item := &snapshots[i]
			if latest == nil || item.Time.After(latest.Time) {
				latest = item
			}
			if item.Metadata.Kind == snapshot.KindBackup &&
				(latestBackup == nil || item.Time.After(latestBackup.Time)) {
				latestBackup = item
			}
		}
		if latestBackup != nil {
			backupTime := latestBackup.Time
			info.LastBackup = &backupTime
			info.Node = latestBackup.Metadata.Node
			info.Consistency = latestBackup.Metadata.Consistency
			info.Retention = latestBackup.Metadata.Retention
			if includeSize {
				info.Size, err = q.snapshotSize(ctx, latestBackup.ID)
				if err != nil {
					return nil, fmt.Errorf("read size for snapshot %s: %w", latestBackup.ID, err)
				}
			}
		}
		if info.LastBackup == nil && latest != nil {
			info.Consistency = latest.Metadata.Consistency
		}
		result = append(result, info)
	}
	return result, nil
}

func cloneRootMetadata(root *snapshot.RootMetadata) *snapshot.RootMetadata {
	if root == nil {
		return nil
	}
	copy := *root
	return &copy
}

func cloneSnapshotLabels(labels map[string]string) map[string]string {
	if labels == nil {
		return nil
	}
	copy := make(map[string]string, len(labels))
	for key, value := range labels {
		copy[key] = value
	}
	return copy
}

func repositoryConfig(ctx context.Context, client Restic) (bool, error) {
	result, err := client.Run(ctx, "cat", "config")
	if err != nil {
		return false, err
	}
	var value struct {
		ID      string `json:"id"`
		Version int    `json:"version"`
	}
	if err := json.Unmarshal(result.Stdout, &value); err != nil {
		return false, fmt.Errorf("%w: %w", errInvalidRepositoryConfig, err)
	}
	if value.ID == "" || value.Version <= 0 {
		return false, fmt.Errorf("%w: missing ID or version", errInvalidRepositoryConfig)
	}
	return true, nil
}

func (q *Queries) loadSnapshots(ctx context.Context) ([]prune.Snapshot, error) {
	messages, err := q.Restic.RunJSON(ctx, "snapshots", "--tag", "sb", "--json")
	if err != nil {
		return nil, fmt.Errorf("list snapshots: %w", err)
	}
	items, err := prune.ParseSnapshots(messages)
	if err != nil {
		return nil, err
	}
	return items, nil
}

func (q *Queries) snapshotSize(ctx context.Context, id string) (int64, error) {
	messages, err := q.Restic.RunJSON(ctx, "stats", "--mode", "raw-data", "--json", id)
	if err != nil {
		return 0, err
	}
	if len(messages) != 1 {
		return 0, fmt.Errorf("restic stats returned %d results for snapshot %s", len(messages), id)
	}
	var stats struct {
		TotalSize json.Number `json:"total_size"`
	}
	decoder := json.NewDecoder(bytes.NewReader(messages[0]))
	decoder.UseNumber()
	if err := decoder.Decode(&stats); err != nil {
		return 0, fmt.Errorf("parse restic stats for snapshot %s: %w", id, err)
	}
	size, err := strconv.ParseInt(string(stats.TotalSize), 10, 64)
	if err != nil || size < 0 {
		return 0, fmt.Errorf("restic stats for snapshot %s has invalid total_size %q", id, stats.TotalSize)
	}
	return size, nil
}
