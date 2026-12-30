package repository

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/pheelee/swarm-backup/internal/prune"
	"github.com/pheelee/swarm-backup/internal/restic"
	"github.com/pheelee/swarm-backup/internal/snapshot"
)

func TestForgetTargetRemovesOnlyExactTargetSnapshotsWithoutPrune(t *testing.T) {
	now := time.Now().UTC()
	items := []prune.Snapshot{
		repositorySnapshot(t, "safety-db", "volume:db", "node-a", snapshot.KindSafety, now, 1),
		repositorySnapshot(t, "backup-db", "volume:db", "node-a", snapshot.KindBackup, now.Add(-time.Hour), 1),
		repositorySnapshot(t, "backup-db2", "volume:db2", "node-b", snapshot.KindBackup, now, 2),
	}
	messages := make([]json.RawMessage, 0, len(items))
	for _, item := range items {
		messages = append(messages, queryMessage(t, item))
	}
	client := &forgetRestic{snapshots: messages}
	count, err := ForgetTarget(context.Background(), client, "volume:db")
	if err != nil {
		t.Fatal(err)
	}
	if count != 2 {
		t.Fatalf("ForgetTarget count = %d, want 2", count)
	}
	want := [][]string{
		{"snapshots", "--tag", "sb", "--json"},
		{"unlock"},
		{"forget", "backup-db", "safety-db"},
	}
	if !reflect.DeepEqual(client.calls, want) {
		t.Fatalf("restic calls = %#v, want %#v", client.calls, want)
	}
}

func TestForgetTargetIsIdempotentAndValidatesTarget(t *testing.T) {
	client := &forgetRestic{}
	count, err := ForgetTarget(context.Background(), client, "volume:db")
	if err != nil || count != 0 || len(client.calls) != 1 {
		t.Fatalf("empty target forget = %d, %v, calls=%v", count, err, client.calls)
	}
	if _, err := ForgetTarget(context.Background(), client, ""); err == nil {
		t.Fatal("ForgetTarget accepted an empty target")
	}
}

func TestForgetTargetSurfacesRepositoryFailures(t *testing.T) {
	client := &forgetRestic{listErr: errors.New("list failed")}
	if _, err := ForgetTarget(context.Background(), client, "volume:db"); err == nil {
		t.Fatal("ForgetTarget hid a snapshot-list failure")
	}
	client = &forgetRestic{
		snapshots: []json.RawMessage{queryMessage(t, repositorySnapshot(
			t, "backup", "volume:db", "node-a", snapshot.KindBackup, time.Now(), 1,
		))},
		forgetErr: errors.New("forget failed"),
	}
	if _, err := ForgetTarget(context.Background(), client, "volume:db"); err == nil {
		t.Fatal("ForgetTarget hid a forget failure")
	}
}

type forgetRestic struct {
	snapshots []json.RawMessage
	calls     [][]string
	listErr   error
	unlockErr error
	forgetErr error
}

func (r *forgetRestic) Run(_ context.Context, command string, args ...string) (restic.Result, error) {
	call := append([]string{command}, args...)
	r.calls = append(r.calls, call)
	switch command {
	case "unlock":
		return restic.Result{}, r.unlockErr
	case "forget":
		return restic.Result{}, r.forgetErr
	default:
		return restic.Result{}, errors.New("unexpected command")
	}
}

func (r *forgetRestic) RunJSON(_ context.Context, command string, args ...string) ([]json.RawMessage, error) {
	r.calls = append(r.calls, append([]string{command}, args...))
	if command != "snapshots" {
		return nil, errors.New("unexpected JSON command")
	}
	return r.snapshots, r.listErr
}
