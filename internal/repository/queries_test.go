package repository

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/pheelee/swarm-backup/internal/config"
	"github.com/pheelee/swarm-backup/internal/prune"
	"github.com/pheelee/swarm-backup/internal/restic"
	"github.com/pheelee/swarm-backup/internal/snapshot"
)

func TestSnapshotsListsTargetHistoryNewestFirst(t *testing.T) {
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	backup := repositorySnapshot(t, "backup", "volume:db", "node-a", snapshot.KindBackup, now.Add(-time.Hour), 1)
	safety := repositorySnapshot(t, "safety", "volume:db", "node-a", snapshot.KindSafety, now, 1)
	other := repositorySnapshot(t, "other", "volume:other", "node-b", snapshot.KindBackup, now, 2)
	client := &queryRestic{
		snapshots: []json.RawMessage{queryMessage(t, backup), queryMessage(t, other), queryMessage(t, safety)},
		sizes:     map[string]int64{"backup": 100, "safety": 25, "other": 200},
	}
	queries := &Queries{Restic: client, StaleAfter: 36 * time.Hour}
	result, err := queries.Snapshots(context.Background(), "volume:db")
	if err != nil {
		t.Fatal(err)
	}
	if len(result) != 2 || result[0].ID != "safety" || result[0].Size != 25 ||
		result[0].Kind != snapshot.KindSafety || result[1].ID != "backup" ||
		result[1].Size != 100 || result[1].VolumeCreated != 1 ||
		result[1].Retention != (config.Retention{Daily: 7, Weekly: 4}) ||
		result[1].Labels["backup.enable"] != "true" {
		t.Fatalf("unexpected target snapshots: %+v", result)
	}
	if strings.Join(client.calls, "|") != "snapshots|stats:safety|stats:backup" {
		t.Fatalf("unexpected restic calls: %v", client.calls)
	}
}

func TestListCombinesLatestBackupStaleAndDuplicateStatus(t *testing.T) {
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	dbBackup := repositorySnapshot(t, "db-backup", "volume:db", "node-a", snapshot.KindBackup, now.Add(-time.Hour), 1)
	dbSafety := repositorySnapshot(t, "db-safety", "volume:db", "node-a", snapshot.KindSafety, now, 1)
	stale := repositorySnapshot(t, "stale", "volume:stale", "node-old", snapshot.KindBackup, now.Add(-37*time.Hour), 3)
	duplicate := []prune.Snapshot{
		repositorySnapshot(t, "dup-a1", "volume:dup", "node-a", snapshot.KindBackup, now, 10),
		repositorySnapshot(t, "dup-a2", "volume:dup", "node-a", snapshot.KindBackup, now.Add(-time.Hour), 10),
		repositorySnapshot(t, "dup-b1", "volume:dup", "node-b", snapshot.KindBackup, now, 20),
		repositorySnapshot(t, "dup-b2", "volume:dup", "node-b", snapshot.KindBackup, now.Add(-time.Hour), 20),
	}
	messages := []json.RawMessage{
		queryMessage(t, dbBackup), queryMessage(t, dbSafety), queryMessage(t, stale),
	}
	sizes := map[string]int64{"db-backup": 100, "db-safety": 20, "stale": 5}
	for _, item := range duplicate {
		messages = append(messages, queryMessage(t, item))
		sizes[item.ID] = int64(len(item.ID))
	}
	client := &queryRestic{snapshots: messages, sizes: sizes}
	queries := &Queries{Restic: client, StaleAfter: 36 * time.Hour, Now: func() time.Time { return now }}
	result, err := queries.List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(result) != 3 {
		t.Fatalf("got %d targets, want 3: %+v", len(result), result)
	}
	if result[0].Target != "volume:db" || result[0].SnapshotCount != 2 ||
		result[0].Node != "node-a" || result[0].Size != 100 || result[0].Stale ||
		result[0].Retention != (config.Retention{Daily: 7, Weekly: 4}) {
		t.Fatalf("incorrect db listing: %+v", result[0])
	}
	if result[1].Target != "volume:dup" || !result[1].Duplicate || result[1].Stale {
		t.Fatalf("incorrect duplicate listing: %+v", result[1])
	}
	if result[2].Target != "volume:stale" || !result[2].Stale || result[2].Duplicate {
		t.Fatalf("incorrect stale listing: %+v", result[2])
	}
	if result[0].LastBackup == nil || !result[0].LastBackup.Equal(dbBackup.Time) {
		t.Fatalf("last backup should exclude later safety copy: %+v", result[0])
	}
}

func TestListReadsSizeOnlyForLatestBackup(t *testing.T) {
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	oldest := repositorySnapshot(t, "oldest", "volume:db", "node-a", snapshot.KindBackup, now.Add(-3*time.Hour), 1)
	middle := repositorySnapshot(t, "middle", "volume:db", "node-a", snapshot.KindBackup, now.Add(-2*time.Hour), 1)
	latest := repositorySnapshot(t, "latest", "volume:db", "node-b", snapshot.KindBackup, now.Add(-time.Hour), 2)
	safety := repositorySnapshot(t, "safety", "volume:db", "node-a", snapshot.KindSafety, now, 1)
	client := &queryRestic{
		snapshots: []json.RawMessage{queryMessage(t, oldest), queryMessage(t, middle), queryMessage(t, latest), queryMessage(t, safety)},
		sizes:     map[string]int64{"latest": 123},
	}
	queries := &Queries{Restic: client, StaleAfter: 36 * time.Hour, Now: func() time.Time { return now }}
	result, err := queries.List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(result) != 1 || result[0].Size != 123 || result[0].Node != "node-b" ||
		result[0].LastBackup == nil || !result[0].LastBackup.Equal(latest.Time) {
		t.Fatalf("unexpected target summary: %+v", result)
	}
	if got := strings.Join(client.calls, "|"); got != "snapshots|stats:latest" {
		t.Fatalf("unexpected restic calls: %s", got)
	}
}

func TestMetadataQueriesDoNotCalculateSizes(t *testing.T) {
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	old := repositorySnapshot(t, "old", "volume:db", "node-a", snapshot.KindBackup, now.Add(-time.Hour), 1)
	latest := repositorySnapshot(t, "latest", "volume:db", "node-b", snapshot.KindBackup, now, 2)
	client := &queryRestic{snapshots: []json.RawMessage{queryMessage(t, old), queryMessage(t, latest)}}
	queries := &Queries{Restic: client, StaleAfter: 36 * time.Hour, Now: func() time.Time { return now }}
	targets, err := queries.ListMetadata(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(targets) != 1 || targets[0].Node != "node-b" || targets[0].SnapshotCount != 2 || targets[0].LastBackup == nil || !targets[0].LastBackup.Equal(now) {
		t.Fatalf("unexpected metadata targets: %+v", targets)
	}
	snapshots, err := queries.SnapshotMetadata(context.Background(), "volume:db")
	if err != nil {
		t.Fatal(err)
	}
	if len(snapshots) != 2 || snapshots[0].ID != "latest" || snapshots[1].ID != "old" {
		t.Fatalf("unexpected metadata snapshots: %+v", snapshots)
	}
	if got := strings.Join(client.calls, "|"); got != "snapshots|snapshots" {
		t.Fatalf("metadata unexpectedly calculated sizes: %s", got)
	}
}

func TestListRejectsInvalidStats(t *testing.T) {
	item := repositorySnapshot(t, "snapshot", "volume:db", "node-a", snapshot.KindBackup, time.Now(), 1)
	client := &queryRestic{
		snapshots: []json.RawMessage{queryMessage(t, item)},
		stats:     map[string]json.RawMessage{"snapshot": json.RawMessage(`{"total_size":-1}`)},
	}
	queries := &Queries{Restic: client, StaleAfter: time.Hour}
	if _, err := queries.List(context.Background()); err == nil {
		t.Fatal("List accepted a negative raw data size")
	}
}

func TestInitializeIsIdempotent(t *testing.T) {
	tests := []struct {
		name        string
		responses   []initResponse
		wantCreated bool
		wantErr     bool
	}{
		{
			name: "existing repository",
			responses: []initResponse{
				{command: "cat", args: []string{"config"}, stdout: []byte(`{"id":"repo","version":2}`)},
			},
		},
		{
			name: "new repository",
			responses: []initResponse{
				{command: "cat", args: []string{"config"}, err: fmt.Errorf("repository does not exist")},
				{command: "init"},
			},
			wantCreated: true,
		},
		{
			name: "concurrent initialization",
			responses: []initResponse{
				{command: "cat", args: []string{"config"}, err: fmt.Errorf("repository does not exist")},
				{command: "init", err: fmt.Errorf("repository already initialized")},
				{command: "cat", args: []string{"config"}, stdout: []byte(`{"id":"repo","version":2}`)},
			},
		},
		{
			name: "invalid config is not reinitialized",
			responses: []initResponse{
				{command: "cat", args: []string{"config"}, stdout: []byte(`{}`)},
			},
			wantErr: true,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			client := &initRestic{responses: test.responses}
			created, err := Initialize(context.Background(), client)
			if (err != nil) != test.wantErr {
				t.Fatalf("Initialize error = %v, wantErr %v", err, test.wantErr)
			}
			if created != test.wantCreated {
				t.Fatalf("Initialize created = %t, want %t", created, test.wantCreated)
			}
			if client.next != len(test.responses) {
				t.Fatalf("consumed %d responses, want %d", client.next, len(test.responses))
			}
		})
	}
}

type initResponse struct {
	command string
	args    []string
	stdout  []byte
	err     error
}

type initRestic struct {
	responses []initResponse
	next      int
}

func (r *initRestic) Run(_ context.Context, command string, args ...string) (restic.Result, error) {
	if r.next >= len(r.responses) {
		return restic.Result{}, fmt.Errorf("unexpected restic command %q", command)
	}
	response := r.responses[r.next]
	r.next++
	if command != response.command || strings.Join(args, "|") != strings.Join(response.args, "|") {
		return restic.Result{}, fmt.Errorf("got restic command %q %v, want %q %v",
			command, args, response.command, response.args)
	}
	return restic.Result{Stdout: response.stdout}, response.err
}

func (r *initRestic) RunJSON(context.Context, string, ...string) ([]json.RawMessage, error) {
	return nil, fmt.Errorf("unexpected RunJSON call")
}

type queryRestic struct {
	snapshots []json.RawMessage
	sizes     map[string]int64
	stats     map[string]json.RawMessage
	calls     []string
}

func (r *queryRestic) Run(context.Context, string, ...string) (restic.Result, error) {
	return restic.Result{}, nil
}

func (r *queryRestic) RunJSON(_ context.Context, command string, args ...string) ([]json.RawMessage, error) {
	if command == "snapshots" {
		r.calls = append(r.calls, "snapshots")
		return r.snapshots, nil
	}
	if command == "stats" {
		if len(args) != 4 || args[0] != "--mode" || args[1] != "raw-data" || args[2] != "--json" {
			return nil, fmt.Errorf("unexpected restic stats arguments: %v", args)
		}
		id := args[3]
		r.calls = append(r.calls, "stats:"+id)
		if message, ok := r.stats[id]; ok {
			return []json.RawMessage{message}, nil
		}
		return []json.RawMessage{json.RawMessage(fmt.Sprintf(`{"total_size":%d}`, r.sizes[id]))}, nil
	}
	return nil, fmt.Errorf("unexpected restic command %q", command)
}

func repositorySnapshot(t *testing.T, id, target, node string, kind snapshot.Kind, created time.Time, volumeCreated int64) prune.Snapshot {
	t.Helper()
	return prune.Snapshot{
		ID:   id,
		Time: created,
		Metadata: snapshot.Metadata{
			Target:        target,
			Node:          node,
			Kind:          kind,
			VolumeCreated: volumeCreated,
			Retention:     config.Retention{Daily: 7, Weekly: 4},
			Consistency:   config.ConsistencyCrash,
			Labels: map[string]string{
				"backup.enable":    "true",
				"backup.retention": "7/4",
			},
		},
	}
}

func queryMessage(t *testing.T, item prune.Snapshot) json.RawMessage {
	t.Helper()
	tags, err := snapshot.BuildTags(item.Metadata)
	if err != nil {
		t.Fatal(err)
	}
	message, err := json.Marshal(struct {
		ID   string    `json:"id"`
		Time time.Time `json:"time"`
		Tags []string  `json:"tags"`
	}{ID: item.ID, Time: item.Time, Tags: tags})
	if err != nil {
		t.Fatal(err)
	}
	return message
}
