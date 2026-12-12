package command

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/pheelee/swarm-backup/internal/repository"
	"github.com/pheelee/swarm-backup/internal/snapshot"
)

func TestRestoreDestinationUsesSourceOrRequestedName(t *testing.T) {
	tests := []struct {
		name    string
		options restoreOptions
		want    string
	}{
		{name: "source volume", options: restoreOptions{Target: "volume:db"}, want: "db"},
		{name: "new volume", options: restoreOptions{Target: "volume:db", NewName: "db-copy"}, want: "db-copy"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, err := restoreDestination(test.options)
			if err != nil || got != test.want {
				t.Fatalf("restoreDestination() = %q, %v; want %q", got, err, test.want)
			}
		})
	}
}

func TestWriteRestoreJobResultRequiresMatchingVerifiedResult(t *testing.T) {
	options := restoreOptions{Target: "volume:db"}
	var output bytes.Buffer
	if err := writeRestoreJobResult(&output, json.RawMessage(
		`{"target":"volume:db","destination":"db","snapshot_id":"0123456789abcdef","content_verified":true,"metadata_verified":true}`,
	), options, "db"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(output.String(), "content_verified=true metadata_verified=true") {
		t.Fatalf("verification status missing from output: %q", output.String())
	}
	for _, data := range []json.RawMessage{
		json.RawMessage(`{"target":"volume:db","destination":"other","snapshot_id":"0123456789abcdef","content_verified":true,"metadata_verified":true}`),
		json.RawMessage(`{"target":"volume:db","destination":"db","snapshot_id":"0123456789abcdef","content_verified":true,"metadata_verified":false}`),
		json.RawMessage(`null`),
	} {
		if err := writeRestoreJobResult(&output, data, options, "db"); err == nil {
			t.Errorf("accepted incomplete restore result %s", data)
		}
	}
}

func TestWriteRestoreMoveReminderOnlyNamesOlderOtherNodes(t *testing.T) {
	now := time.Now()
	snapshots := []repository.SnapshotInfo{
		{Kind: snapshot.KindBackup, Node: "old-node", Time: now.Add(-time.Hour)},
		{Kind: snapshot.KindBackup, Node: "new-node", Time: now},
		{Kind: snapshot.KindSafety, Node: "safety-node", Time: now.Add(-2 * time.Hour)},
	}
	var output bytes.Buffer
	if err := writeRestoreMoveReminder(&output, snapshots, snapshots[1], "new-node"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(output.String(), "old-node") || strings.Contains(output.String(), "safety-node") {
		t.Fatalf("unexpected move reminder: %q", output.String())
	}
	output.Reset()
	selected := repository.SnapshotInfo{Kind: snapshot.KindBackup, Node: "source-node", Time: now}
	if err := writeRestoreMoveReminder(&output, []repository.SnapshotInfo{selected}, selected, "target-node"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(output.String(), "source-node") {
		t.Fatalf("move reminder omitted the selected snapshot's source node: %q", output.String())
	}
}
