package prune

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/pheelee/swarm-backup/internal/snapshot"
)

var (
	ErrRetentionTargetNotFound = errors.New("retention target not found")
	ErrRetentionSnapshotChange = errors.New("snapshots changed during retention evaluation")
)

// EvaluateTargetRetention evaluates the current prune policy without deleting
// snapshots. The dry runs use --no-lock so opening a UI view does not block
// backups; snapshot inventories are checked for changes before and after.
func EvaluateTargetRetention(ctx context.Context, client Restic, target string, safetyKeep time.Duration) (map[string][]string, error) {
	if ctx == nil || client == nil {
		return nil, errors.New("retention evaluation requires a context and restic client")
	}
	if _, err := snapshot.PathForTarget(target); err != nil {
		return nil, err
	}
	before, err := targetSnapshots(ctx, client, target)
	if err != nil {
		return nil, err
	}
	if len(before) == 0 {
		return nil, ErrRetentionTargetNotFound
	}
	expected := make(map[string]snapshot.Kind, len(before))
	reasons := make(map[string][]string, len(before))
	for _, item := range before {
		expected[item.ID] = item.Metadata.Kind
		reasons[item.ID] = []string{}
	}
	plans := RetentionPlans(before)
	if len(plans) > 0 {
		args := append(backupForgetArgs(plans[0]), "--dry-run", "--no-lock", "--json")
		messages, err := client.RunJSON(ctx, "forget", args...)
		if err != nil {
			return nil, fmt.Errorf("evaluate backup retention: %w", err)
		}
		if err := applyRetentionGroups(messages, snapshot.KindBackup, expected, reasons); err != nil {
			return nil, err
		}
	}
	if len(safetyTargets(before)) > 0 {
		if safetyKeep <= 0 {
			return nil, errors.New("safety-copy retention is unavailable")
		}
		args := append(safetyForgetArgs(target, safetyKeep), "--dry-run", "--no-lock", "--json")
		messages, err := client.RunJSON(ctx, "forget", args...)
		if err != nil {
			return nil, fmt.Errorf("evaluate safety-copy retention: %w", err)
		}
		if err := applyRetentionGroups(messages, snapshot.KindSafety, expected, reasons); err != nil {
			return nil, err
		}
	}
	after, err := targetSnapshots(ctx, client, target)
	if err != nil {
		return nil, err
	}
	if len(after) != len(expected) {
		return nil, ErrRetentionSnapshotChange
	}
	for _, item := range after {
		if kind, ok := expected[item.ID]; !ok || kind != item.Metadata.Kind {
			return nil, ErrRetentionSnapshotChange
		}
	}
	return reasons, nil
}

func targetSnapshots(ctx context.Context, client Restic, target string) ([]Snapshot, error) {
	messages, err := client.RunJSON(ctx, "snapshots", "--tag", "sb", "--json")
	if err != nil {
		return nil, fmt.Errorf("list snapshots for retention evaluation: %w", err)
	}
	items, err := ParseSnapshots(messages)
	if err != nil {
		return nil, fmt.Errorf("parse snapshots for retention evaluation: %w", err)
	}
	result := make([]Snapshot, 0)
	for _, item := range items {
		if item.Metadata.Target == target {
			result = append(result, item)
		}
	}
	return result, nil
}

type retentionGroup struct {
	Keep []struct {
		ID string `json:"id"`
	} `json:"keep"`
	Remove []struct {
		ID string `json:"id"`
	} `json:"remove"`
	Reasons []struct {
		Snapshot struct {
			ID string `json:"id"`
		} `json:"snapshot"`
		Matches []string `json:"matches"`
	} `json:"reasons"`
}

func applyRetentionGroups(messages []json.RawMessage, kind snapshot.Kind, expected map[string]snapshot.Kind, reasons map[string][]string) error {
	seen := make(map[string]bool)
	for _, message := range messages {
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(message, &fields); err != nil || fields == nil {
			return errors.New("invalid restic retention evaluation")
		}
		for _, key := range []string{"keep", "remove", "reasons"} {
			if _, ok := fields[key]; !ok {
				return errors.New("incomplete restic retention evaluation")
			}
		}
		var group retentionGroup
		if err := json.Unmarshal(message, &group); err != nil {
			return errors.New("invalid restic retention evaluation")
		}
		kept := make(map[string]bool, len(group.Keep))
		for _, item := range group.Keep {
			if expected[item.ID] != kind || seen[item.ID] {
				return ErrRetentionSnapshotChange
			}
			seen[item.ID], kept[item.ID] = true, true
		}
		for _, item := range group.Remove {
			if expected[item.ID] != kind || seen[item.ID] {
				return ErrRetentionSnapshotChange
			}
			seen[item.ID] = true
		}
		reasoned := make(map[string]bool, len(group.Reasons))
		for _, item := range group.Reasons {
			id := item.Snapshot.ID
			if !kept[id] || reasoned[id] || len(item.Matches) == 0 {
				return errors.New("invalid restic retention reasons")
			}
			reasoned[id] = true
			daily, weekly := false, false
			for _, match := range item.Matches {
				if kind == snapshot.KindSafety {
					if !strings.HasPrefix(match, "within ") {
						return errors.New("unknown safety-copy retention reason")
					}
					continue
				}
				switch match {
				case "daily snapshot", "oldest daily snapshot":
					daily = true
				case "weekly snapshot", "oldest weekly snapshot":
					weekly = true
				case "last snapshot", "oldest last snapshot":
				default:
					return errors.New("unknown backup retention reason")
				}
			}
			if daily {
				reasons[id] = append(reasons[id], "daily")
			}
			if weekly {
				reasons[id] = append(reasons[id], "weekly")
			}
		}
		if len(reasoned) != len(kept) {
			return errors.New("incomplete restic retention reasons")
		}
	}
	for id, expectedKind := range expected {
		if expectedKind == kind && !seen[id] {
			return ErrRetentionSnapshotChange
		}
	}
	return nil
}
