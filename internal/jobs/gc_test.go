package jobs

import (
	"context"
	"testing"
	"time"

	"github.com/docker/docker/api/types/swarm"
)

func TestGarbageCollectOnlyRemovesOldFinishedRecognizedJobs(t *testing.T) {
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	task := completedTask("task-1", "container-1", 0)
	task.Status.Timestamp = now.Add(-25 * time.Hour)
	api := newRecognizedFakeSwarm(t)
	api.tasks = [][]swarm.Task{{task}}
	runner := testRunner(api)

	entries, err := runner.GarbageCollect(context.Background(), now, 24*time.Hour, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name != "sb-job-123" || entries[0].Removed {
		t.Fatalf("unexpected dry-run entries: %+v", entries)
	}
	if api.removed {
		t.Fatal("dry-run removed a service")
	}

	entries, err = runner.GarbageCollect(context.Background(), now, 24*time.Hour, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || !entries[0].Removed || !api.removed {
		t.Fatalf("old finished job was not removed: entries=%+v fake=%+v", entries, api)
	}
}

func TestGarbageCollectSkipsRecentOrMultipleTasks(t *testing.T) {
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	recent := completedTask("task-1", "container-1", 0)
	recent.Status.Timestamp = now.Add(-23 * time.Hour)
	api := newFakeSwarm()
	api.tasks = [][]swarm.Task{{recent}}
	runner := testRunner(api)
	entries, err := runner.GarbageCollect(context.Background(), now, 24*time.Hour, false)
	if err != nil || len(entries) != 0 || api.removed {
		t.Fatalf("recent job should be skipped: entries=%+v removed=%t err=%v", entries, api.removed, err)
	}

	old := recent
	old.Status.Timestamp = now.Add(-25 * time.Hour)
	api = newRecognizedFakeSwarm(t)
	api.tasks = [][]swarm.Task{{old, old}}
	runner = testRunner(api)
	entries, err = runner.GarbageCollect(context.Background(), now, 24*time.Hour, false)
	if err != nil || len(entries) != 0 || api.removed {
		t.Fatalf("multi-task service should be skipped: entries=%+v removed=%t err=%v", entries, api.removed, err)
	}
}

func TestGarbageCollectRechecksTaskIdentityAndServiceVersion(t *testing.T) {
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	first := completedTask("task-1", "container-1", 0)
	first.Status.Timestamp = now.Add(-25 * time.Hour)
	second := completedTask("task-2", "container-2", 0)
	second.Status.Timestamp = first.Status.Timestamp

	api := newRecognizedFakeSwarm(t)
	api.tasks = [][]swarm.Task{{first}, {second}}
	runner := testRunner(api)
	entries, err := runner.GarbageCollect(context.Background(), now, 24*time.Hour, false)
	if err != nil || len(entries) != 0 || api.removed {
		t.Fatalf("changed task identity should not be removed: entries=%+v removed=%t err=%v", entries, api.removed, err)
	}

	api = newRecognizedFakeSwarm(t)
	api.tasks = [][]swarm.Task{{first}}
	api.changeVersionAtInspect = 1
	runner = testRunner(api)
	entries, err = runner.GarbageCollect(context.Background(), now, 24*time.Hour, false)
	if err != nil || len(entries) != 0 || api.removed {
		t.Fatalf("changed service version should not be removed: entries=%+v removed=%t err=%v", entries, api.removed, err)
	}
}

func newRecognizedFakeSwarm(t *testing.T) *fakeSwarm {
	t.Helper()
	api := newFakeSwarm()
	spec, err := BuildServiceSpec(validServiceConfig())
	if err != nil {
		t.Fatal(err)
	}
	api.service = swarm.Service{
		ID:   "service-1",
		Meta: swarm.Meta{Version: swarm.Version{Index: 7}},
		Spec: spec,
	}
	return api
}
