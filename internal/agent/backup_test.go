package agent

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/pheelee/swarm-backup/internal/alerts"
	"github.com/pheelee/swarm-backup/internal/config"
	"github.com/pheelee/swarm-backup/internal/dockeragent"
	"github.com/pheelee/swarm-backup/internal/failure"
	"github.com/pheelee/swarm-backup/internal/restic"
	"github.com/pheelee/swarm-backup/internal/snapshot"
)

type fakeRestic struct {
	calls     []fakeResticCall
	response  []json.RawMessage
	backupErr error
	forgetErr error
	onBackup  func([]string) error
}

type fakeResticCall struct {
	command string
	args    []string
}

func (f *fakeRestic) Run(_ context.Context, command string, args ...string) (restic.Result, error) {
	f.calls = append(f.calls, fakeResticCall{command: command, args: append([]string(nil), args...)})
	if command == "forget" {
		return restic.Result{}, f.forgetErr
	}
	return restic.Result{}, nil
}

func (f *fakeRestic) RunJSON(_ context.Context, command string, args ...string) ([]json.RawMessage, error) {
	f.calls = append(f.calls, fakeResticCall{command: command, args: append([]string(nil), args...)})
	if f.onBackup != nil {
		if err := f.onBackup(args); err != nil {
			return nil, err
		}
	}
	if f.backupErr != nil {
		return nil, f.backupErr
	}
	if f.response == nil {
		return []json.RawMessage{json.RawMessage(`{"message_type":"summary","snapshot_id":"snapshot-123"}`)}, nil
	}
	return f.response, nil
}

type fakeSourceVerifier struct {
	verifyCalls int
	afterErr    error
	verifyErr   error
	root        *snapshot.RootMetadata
}

func (f *fakeSourceVerifier) Verify(context.Context, Target) (SourceIdentity, error) {
	f.verifyCalls++
	if f.verifyErr != nil {
		return SourceIdentity{}, f.verifyErr
	}
	return SourceIdentity{
		CreatedAt: time.Unix(1, 0), Mountpoint: "/docker/volumes/db/_data", Root: f.root,
	}, nil
}

func (f *fakeSourceVerifier) VerifyUnchanged(context.Context, Target, SourceIdentity) error {
	f.verifyCalls++
	return f.afterErr
}

type fakeQuiescer struct {
	lease *fakeLease
	err   error
}

func (f fakeQuiescer) Acquire(context.Context, string, string) (Lease, error) {
	return f.lease, f.err
}

type fakeLease struct {
	released bool
	result   error
	err      error
	leaseCtx context.Context
	leaseErr error
	services []string
}

func (l *fakeLease) Context() context.Context {
	if l.leaseCtx != nil {
		return l.leaseCtx
	}
	return context.Background()
}

func (l *fakeLease) Services() []string {
	return l.services
}

func (l *fakeLease) Err() error {
	return l.leaseErr
}

func (l *fakeLease) Release(_ context.Context, result error) error {
	l.released = true
	l.result = result
	return l.err
}

func testTarget(name string, consistency config.Consistency, excludes []string) Target {
	return Target{
		Name:      name,
		Identity:  "volume:" + name,
		CreatedAt: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
		Settings: config.VolumeSettings{
			Enabled:     true,
			Retention:   config.Retention{Daily: 7, Weekly: 4},
			Consistency: consistency,
			Excludes:    excludes,
		},
		Labels: map[string]string{
			"backup.enable":      "true",
			"backup.consistency": string(consistency),
			"backup.retention":   "7/4",
		},
	}
}

func newTestRunner(resticClient *fakeRestic, verifier *fakeSourceVerifier, sink *fakeAlertSink) *BackupRunner {
	return &BackupRunner{
		Restic:        resticClient,
		Verifier:      verifier,
		Alerts:        sink,
		QuiesceNodeID: "node-id",
	}
}

func TestBackupUsesFixedPathTagsOneFilesystemAndScopedExcludes(t *testing.T) {
	resticClient := &fakeRestic{}
	verifier := &fakeSourceVerifier{}
	alertSink := &fakeAlertSink{}
	tempDir := t.TempDir()
	resticClient.onBackup = func(args []string) error {
		if args[0] != "/source/volumes/db/_data" {
			t.Errorf("backup path = %q", args[0])
		}
		joined := strings.Join(args, " ")
		for _, required := range []string{
			"--host swarm", "--one-file-system", "--json",
			"--tag sb", "--tag target=volume:db", "--tag node=worker-a",
			"--tag kind=backup", "--tag retention=7/4", "--tag consistency=crash",
		} {
			if !strings.Contains(joined, required) {
				t.Errorf("backup args %q missing %q", joined, required)
			}
		}
		if strings.Contains(joined, "exclude-caches") {
			t.Error("backup unexpectedly excluded CACHEDIR.TAG directories")
		}
		excludeIndex := indexOf(args, "--exclude-file")
		if excludeIndex < 0 || excludeIndex+1 >= len(args) {
			t.Fatalf("exclude file missing from backup args: %v", args)
		}
		data, err := os.ReadFile(args[excludeIndex+1])
		if err != nil {
			return err
		}
		got := string(data)
		for _, expected := range []string{
			"/source/volumes/db/_data/cache\n",
			"/source/volumes/db/_data/**/logs/*.tmp\n",
		} {
			if !strings.Contains(got, expected) {
				t.Errorf("exclude file %q missing %q", got, expected)
			}
		}
		return nil
	}
	runner := newTestRunner(resticClient, verifier, alertSink)
	runner.TempDir = tempDir
	summary, err := runner.Run(context.Background(), "worker-a", []Target{
		testTarget("db", config.ConsistencyCrash, []string{"/cache", "logs/*.tmp"}),
	}, 2)
	if err != nil {
		t.Fatal(err)
	}
	if summary.Processed != 1 || summary.Succeeded != 1 || summary.Failed != 0 ||
		summary.Inactive != 2 || len(summary.SucceededTargets) != 1 ||
		summary.SucceededTargets[0] != "volume:db" {
		t.Fatalf("unexpected run summary: %+v", summary)
	}
	if verifier.verifyCalls != 2 {
		t.Fatalf("source verifier called %d times, want pre/post checks", verifier.verifyCalls)
	}
	entries, err := os.ReadDir(tempDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("exclude file was not removed: %v", entries)
	}
}

func TestBackupContinuesAfterTargetFailure(t *testing.T) {
	resticClient := &fakeRestic{backupErr: failure.MarkTransient(errors.New("S3 unavailable"))}
	verifier := &fakeSourceVerifier{}
	alertSink := &fakeAlertSink{}
	var sources []string
	resticClient.onBackup = func(args []string) error {
		sources = append(sources, args[0])
		return nil
	}
	runner := newTestRunner(resticClient, verifier, alertSink)
	summary, err := runner.Run(context.Background(), "worker-a", []Target{
		testTarget("db-a", config.ConsistencyCrash, nil),
		testTarget("db-b", config.ConsistencyCrash, nil),
	}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if summary.Processed != 2 || summary.Failed != 2 || summary.Succeeded != 0 {
		t.Fatalf("unexpected run summary: %+v", summary)
	}
	if len(resticClient.calls) != 2 {
		t.Fatalf("restic called %d times, want one call per target", len(resticClient.calls))
	}
	if len(sources) != 2 || sources[0] != "/source/volumes/db-a/_data" ||
		sources[1] != "/source/volumes/db-b/_data" {
		t.Fatalf("targets were not processed sequentially: %v", sources)
	}
	if len(alertSink.alerts) != 1 || alertSink.alerts[0].Event != alerts.BackupFailed {
		t.Fatalf("unexpected aggregated backup alert: %+v", alertSink.alerts)
	}
	alert := alertSink.alerts[0]
	if alert.Target != "multiple" || alert.Node != "worker-a" || alert.ErrorClass != failure.Transient ||
		alert.Message != "volume:db-a — restic backup failed: S3 unavailable\nvolume:db-b — restic backup failed: S3 unavailable" {
		t.Fatalf("unexpected aggregated backup alert details: %+v", alert)
	}
}

func TestBackupRefusesUnverifiedSourceBeforeRestic(t *testing.T) {
	resticClient := &fakeRestic{}
	verifier := &fakeSourceVerifier{verifyErr: errors.New("source path does not match Docker mountpoint")}
	alertSink := &fakeAlertSink{}
	runner := newTestRunner(resticClient, verifier, alertSink)

	summary, err := runner.Run(context.Background(), "worker-a", []Target{
		testTarget("db", config.ConsistencyCrash, nil),
	}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if summary.Failed != 1 || summary.Succeeded != 0 || verifier.verifyCalls != 1 {
		t.Fatalf("unexpected result for unverified source: summary=%+v verifier calls=%d",
			summary, verifier.verifyCalls)
	}
	if len(resticClient.calls) != 0 {
		t.Fatalf("restic ran for an unverified source: %+v", resticClient.calls)
	}
}

func TestBackupStoresSourceRootMetadataInSnapshotTags(t *testing.T) {
	rootTime := time.Date(2026, 12, 11, 12, 30, 0, 0, time.UTC)
	resticClient := &fakeRestic{}
	verifier := &fakeSourceVerifier{root: &snapshot.RootMetadata{
		UID: 123, GID: 456, Mode: uint32(0o40750), ModTime: rootTime,
	}}
	resticClient.onBackup = func(args []string) error {
		for _, required := range []string{
			"--tag rootuid=123", "--tag rootgid=456", "--tag rootmode=16872",
			"--tag rootmtime=2026-12-11T12:30:00Z",
		} {
			if !strings.Contains(strings.Join(args, " "), required) {
				t.Errorf("backup args %q missing root metadata tag %q", args, required)
			}
		}
		return nil
	}
	runner := newTestRunner(resticClient, verifier, &fakeAlertSink{})
	if _, err := runner.Run(context.Background(), "worker-a", []Target{
		testTarget("db", config.ConsistencyCrash, nil),
	}, 0); err != nil {
		t.Fatal(err)
	}
}

func TestPostBackupIdentityMismatchForgetsSnapshotWithoutPrune(t *testing.T) {
	resticClient := &fakeRestic{}
	verifier := &fakeSourceVerifier{afterErr: errors.New("source identity changed")}
	runner := newTestRunner(resticClient, verifier, &fakeAlertSink{})
	summary, err := runner.Run(context.Background(), "worker-a", []Target{
		testTarget("db", config.ConsistencyCrash, nil),
	}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if summary.Failed != 1 || len(resticClient.calls) != 2 {
		t.Fatalf("summary = %+v, calls = %+v", summary, resticClient.calls)
	}
	forget := resticClient.calls[1]
	if forget.command != "forget" || len(forget.args) != 1 || forget.args[0] != "snapshot-123" {
		t.Fatalf("invalid cleanup command: %+v", forget)
	}
	for _, arg := range forget.args {
		if arg == "--prune" || arg == "prune" {
			t.Fatalf("agent attempted prune during cleanup: %+v", forget)
		}
	}
}

func TestStopModeFailsClosedWhenQuiescingUnavailable(t *testing.T) {
	alertSink := &fakeAlertSink{}
	runner := newTestRunner(&fakeRestic{}, &fakeSourceVerifier{}, alertSink)
	summary, err := runner.Run(context.Background(), "worker-a", []Target{
		testTarget("db", config.ConsistencyStop, nil),
	}, 0)
	if err != nil {
		t.Fatal(err)
	}

	if summary.SkippedStop != 1 || summary.Succeeded != 0 || len(runner.Restic.(*fakeRestic).calls) != 0 {
		t.Fatalf("stop target was not skipped safely: %+v", summary)
	}
	if len(alertSink.alerts) != 1 || alertSink.alerts[0].Event != alerts.StopTargetSkipped {
		t.Fatalf("stop skip was not alerted: %+v", alertSink.alerts)
	}
}

func TestStopModeAlwaysReleasesLeaseAndChecksLocalConsumers(t *testing.T) {
	resticClient := &fakeRestic{backupErr: errors.New("backup failed")}
	lease := &fakeLease{}
	alertSink := &fakeAlertSink{}
	docker := &fakeAgentDocker{containers: []dockeragent.Container{{
		ID:     "agent-container",
		Labels: map[string]string{"swarm-backup.component": "agent"},
		Mounts: []dockeragent.Mount{{Type: "volume", Name: "db"}},
	}}}
	runner := newTestRunner(resticClient, &fakeSourceVerifier{}, alertSink)
	runner.Quiescer = fakeQuiescer{lease: lease}
	runner.Docker = docker
	runner.SelfContainerID = "agent-container"
	summary, err := runner.Run(context.Background(), "worker-a", []Target{
		testTarget("db", config.ConsistencyStop, nil),
	}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if summary.Failed != 1 || !lease.released || lease.result == nil {
		t.Fatalf("lease was not released with failed result: summary=%+v lease=%+v", summary, lease)
	}
	if len(resticClient.calls) != 1 || docker.listQuery["volume"][0] != "db" {
		t.Fatalf("unexpected stop-mode calls: restic=%+v query=%+v", resticClient.calls, docker.listQuery)
	}
}

func TestStopModeWaitsForStoppedContainersBeforeBackingUp(t *testing.T) {
	stopped := leasedVolumeConsumer("exited")
	docker := &removingConsumerDocker{
		selfContainerDocker: selfContainerDocker{
			candidates: []dockeragent.Container{leasedVolumeConsumer("running")},
			inspected:  map[string]dockeragent.Container{stopped.ID: stopped},
		},
		afterList: []dockeragent.Container{stopped},
	}
	lease := &fakeLease{services: []string{"service-id"}}
	resticClient := &fakeRestic{onBackup: func([]string) error {
		if docker.lists < 2 {
			t.Fatal("backup started before the quiesced container stopped")
		}
		return nil
	}}
	runner := newTestRunner(resticClient, &fakeSourceVerifier{}, &fakeAlertSink{})
	runner.Docker = docker
	runner.Quiescer = fakeQuiescer{lease: lease}
	summary, err := runner.Run(context.Background(), "worker-a", []Target{testTarget("db", config.ConsistencyStop, nil)}, 0)
	if err != nil || summary.Succeeded != 1 || summary.SkippedStop != 0 || !lease.released {
		t.Fatalf("backup after container stopped failed: summary=%+v err=%v released=%t", summary, err, lease.released)
	}
}

func TestStopModeBacksUpWithRetainedStoppedTaskContainers(t *testing.T) {
	stopped := leasedVolumeConsumer("exited")
	docker := selfContainerDocker{
		candidates: []dockeragent.Container{stopped},
		inspected:  map[string]dockeragent.Container{stopped.ID: stopped},
	}
	lease := &fakeLease{services: []string{"service-id"}}
	resticClient := &fakeRestic{}
	runner := newTestRunner(resticClient, &fakeSourceVerifier{}, &fakeAlertSink{})
	runner.Docker = docker
	runner.Quiescer = fakeQuiescer{lease: lease}
	summary, err := runner.Run(context.Background(), "worker-a", []Target{testTarget("db", config.ConsistencyStop, nil)}, 0)
	if err != nil || summary.Succeeded != 1 || summary.SkippedStop != 0 ||
		!lease.released || lease.result != nil || len(resticClient.calls) != 1 {
		t.Fatalf("backup with retained stopped task failed: summary=%+v err=%v lease=%+v calls=%v",
			summary, err, lease, resticClient.calls)
	}
}

func TestStopModeAbortsAndReleasesWhenLeaseFailsDuringContainerWait(t *testing.T) {
	leaseCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	lease := &fakeLease{leaseCtx: leaseCtx, services: []string{"service-id"}}
	stopped := leasedVolumeConsumer("exited")
	docker := &removingConsumerDocker{
		selfContainerDocker: selfContainerDocker{
			candidates: []dockeragent.Container{stopped},
			inspected:  map[string]dockeragent.Container{stopped.ID: stopped},
		},
		onInspect: func() {
			lease.leaseErr = errors.New("renew rejected")
			cancel()
		},
	}
	resticClient := &fakeRestic{}
	runner := newTestRunner(resticClient, &fakeSourceVerifier{}, &fakeAlertSink{})
	runner.Docker = docker
	runner.Quiescer = fakeQuiescer{lease: lease}
	summary, err := runner.Run(context.Background(), "worker-a", []Target{testTarget("db", config.ConsistencyStop, nil)}, 0)
	if err != nil || summary.Failed != 1 || summary.SkippedStop != 0 ||
		!lease.released || !errors.Is(lease.result, context.Canceled) || len(resticClient.calls) != 0 {
		t.Fatalf("backup did not abort and release its failed lease: summary=%+v err=%v lease=%+v calls=%v",
			summary, err, lease, resticClient.calls)
	}
}

func TestStopModeAbortsAndReleasesWhenApplicationStillMountsVolume(t *testing.T) {
	lease := &fakeLease{}
	docker := &fakeAgentDocker{containers: []dockeragent.Container{{
		ID:     "app-container",
		Mounts: []dockeragent.Mount{{Type: "volume", Name: "db"}},
	}}}
	runner := newTestRunner(&fakeRestic{}, &fakeSourceVerifier{}, &fakeAlertSink{})
	runner.Quiescer = fakeQuiescer{lease: lease}
	runner.Docker = docker
	summary, err := runner.Run(context.Background(), "worker-a", []Target{
		testTarget("db", config.ConsistencyStop, nil),
	}, 0)
	if err != nil {
		t.Fatal(err)
	}

	if summary.SkippedStop != 1 || !lease.released || len(runner.Restic.(*fakeRestic).calls) != 0 {
		t.Fatalf("stop backup did not fail closed: summary=%+v lease=%+v", summary, lease)
	}
}

func TestStopModeAbortsBackupWhenLeaseRenewalFails(t *testing.T) {
	resticClient := &fakeRestic{}
	verifier := &fakeSourceVerifier{}
	sink := &fakeAlertSink{}
	runner := newTestRunner(resticClient, verifier, sink)
	runner.Docker = &fakeAgentDocker{}
	leaseCtx, cancel := context.WithCancel(context.Background())
	cancel()
	lease := &fakeLease{leaseCtx: leaseCtx, leaseErr: errors.New("renew rejected")}
	runner.Quiescer = fakeQuiescer{lease: lease}
	_, err, skipped := runner.RunTarget(context.Background(), "node", testTarget("db", config.ConsistencyStop, nil))
	if err == nil || skipped {
		t.Fatalf("runTarget() = (%v, %v), want an aborted backup failure", err, skipped)
	}
	if lease.result == nil || !lease.released {
		t.Fatalf("lease release = %+v, want failed result and release", lease)
	}
	if len(resticClient.calls) != 0 {
		t.Fatalf("restic ran after lease renewal failed: %v", resticClient.calls)
	}
}

func indexOf(values []string, value string) int {
	for i, candidate := range values {
		if candidate == value {
			return i
		}
	}
	return -1
}
