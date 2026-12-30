package prune

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/pheelee/swarm-backup/internal/config"
	"github.com/pheelee/swarm-backup/internal/restic"
	"github.com/pheelee/swarm-backup/internal/snapshot"
)

type retentionRestic struct {
	inventories [][]json.RawMessage
	backup      []json.RawMessage
	safety      []json.RawMessage
	calls       []string
	next        int
}

func (r *retentionRestic) Run(context.Context, string, ...string) (restic.Result, error) {
	return restic.Result{}, errors.New("unexpected mutating command")
}
func (r *retentionRestic) RunJSON(_ context.Context, command string, args ...string) ([]json.RawMessage, error) {
	r.calls = append(r.calls, strings.Join(append([]string{command}, args...), " "))
	switch command {
	case "snapshots":
		if r.next >= len(r.inventories) {
			return nil, errors.New("unexpected inventory read")
		}
		items := r.inventories[r.next]
		r.next++
		return items, nil
	case "forget":
		joined := strings.Join(args, " ")
		if !strings.Contains(joined, "--dry-run") || !strings.Contains(joined, "--no-lock") || !strings.Contains(joined, "--json") || strings.Contains(joined, "--prune") {
			return nil, errors.New("forget was not a safe JSON dry run")
		}
		if strings.Contains(joined, "kind=backup") {
			return r.backup, nil
		}
		if strings.Contains(joined, "kind=safety") {
			return r.safety, nil
		}
	}
	return nil, fmt.Errorf("unexpected command %s", command)
}

func TestEvaluateTargetRetentionUsesPruneRulesAndReadOnlyDryRuns(t *testing.T) {
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	policy := config.Retention{Daily: 2, Weekly: 1}
	items := []Snapshot{
		testSnapshot(t, "backup-new", "volume:db", "node-a", snapshot.KindBackup, now, 1, policy),
		testSnapshot(t, "backup-old", "volume:db", "node-a", snapshot.KindBackup, now.Add(-24*time.Hour), 1, policy),
		testSnapshot(t, "backup-remove", "volume:db", "node-a", snapshot.KindBackup, now.Add(-48*time.Hour), 1, policy),
		testSnapshot(t, "safety", "volume:db", "node-a", snapshot.KindSafety, now, 1, policy),
		testSnapshot(t, "other", "volume:other", "node-a", snapshot.KindBackup, now, 1, policy),
	}
	inventory := make([]json.RawMessage, 0, len(items))
	for _, item := range items {
		inventory = append(inventory, snapshotMessage(t, item))
	}
	client := &retentionRestic{
		inventories: [][]json.RawMessage{inventory, inventory},
		backup:      []json.RawMessage{json.RawMessage(`{"keep":[{"id":"backup-new"},{"id":"backup-old"}],"remove":[{"id":"backup-remove"}],"reasons":[{"snapshot":{"id":"backup-new"},"matches":["last snapshot","daily snapshot","weekly snapshot"]},{"snapshot":{"id":"backup-old"},"matches":["oldest daily snapshot"]}]}`)},
		safety:      []json.RawMessage{json.RawMessage(`{"keep":[{"id":"safety"}],"remove":null,"reasons":[{"snapshot":{"id":"safety"},"matches":["within 30d"]}]}`)},
	}
	got, err := EvaluateTargetRetention(context.Background(), client, "volume:db", 30*24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string][]string{"backup-new": {"daily", "weekly"}, "backup-old": {"daily"}, "backup-remove": {}, "safety": {}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("reasons=%v want=%v", got, want)
	}
	if len(client.calls) != 4 || !strings.Contains(client.calls[1], "--group-by paths --keep-daily 2 --keep-weekly 1 --keep-last 1") || !strings.Contains(client.calls[2], "--keep-within 30d") {
		t.Fatalf("unexpected calls: %v", client.calls)
	}
}

func TestEvaluateTargetRetentionRejectsChangedSnapshotInventory(t *testing.T) {
	now := time.Now()
	item := testSnapshot(t, "snapshot", "volume:db", "node-a", snapshot.KindBackup, now, 1, config.Retention{Daily: 1, Weekly: 1})
	client := &retentionRestic{
		inventories: [][]json.RawMessage{{snapshotMessage(t, item)}, {}},
		backup:      []json.RawMessage{json.RawMessage(`{"keep":[{"id":"snapshot"}],"remove":null,"reasons":[{"snapshot":{"id":"snapshot"},"matches":["daily snapshot"]}]}`)},
	}
	_, err := EvaluateTargetRetention(context.Background(), client, "volume:db", 30*24*time.Hour)
	if !errors.Is(err, ErrRetentionSnapshotChange) {
		t.Fatalf("error=%v, want snapshot change", err)
	}
}

func TestRetentionGroupsRejectIncompleteOrUnknownData(t *testing.T) {
	tests := []string{
		`{"keep":[{"id":"one"}],"remove":null}`,
		`{"keep":[{"id":"other"}],"remove":null,"reasons":null}`,
		`{"keep":[{"id":"one"}],"remove":null,"reasons":null}`,
		`{"keep":[{"id":"one"}],"remove":null,"reasons":[{"snapshot":{"id":"one"},"matches":["unknown reason"]}]}`,
		`{"keep":[{"id":"one"}],"remove":[{"id":"one"}],"reasons":[{"snapshot":{"id":"one"},"matches":["daily snapshot"]}]}`,
	}
	for _, message := range tests {
		expected := map[string]snapshot.Kind{"one": snapshot.KindBackup}
		reasons := map[string][]string{"one": {}}
		if err := applyRetentionGroups([]json.RawMessage{json.RawMessage(message)}, snapshot.KindBackup, expected, reasons); err == nil {
			t.Fatalf("accepted invalid retention output: %s", message)
		}
	}
}
