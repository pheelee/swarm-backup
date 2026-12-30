package repository

import (
	"context"
	"errors"
	"fmt"
	"sort"

	"github.com/pheelee/swarm-backup/internal/prune"
	"github.com/pheelee/swarm-backup/internal/snapshot"
)

func ForgetTarget(ctx context.Context, client Restic, target string) (int, error) {
	if client == nil {
		return 0, errors.New("repository forget client is required")
	}
	if ctx == nil {
		return 0, errors.New("repository forget context is required")
	}
	if _, err := snapshot.PathForTarget(target); err != nil {
		return 0, err
	}
	messages, err := client.RunJSON(ctx, "snapshots", "--tag", "sb", "--json")
	if err != nil {
		return 0, fmt.Errorf("list snapshots before forgetting target: %w", err)
	}
	snapshots, err := prune.ParseSnapshots(messages)
	if err != nil {
		return 0, err
	}
	ids := make([]string, 0)
	for _, item := range snapshots {
		if item.Metadata.Target == target {
			ids = append(ids, item.ID)
		}
	}
	if len(ids) == 0 {
		return 0, nil
	}
	sort.Strings(ids)
	if _, err := client.Run(ctx, "unlock"); err != nil {
		return 0, fmt.Errorf("unlock repository before forgetting target %s: %w", target, err)
	}
	if _, err := client.Run(ctx, "forget", ids...); err != nil {
		return 0, fmt.Errorf("forget snapshots for target %s: %w", target, err)
	}
	return len(ids), nil
}
