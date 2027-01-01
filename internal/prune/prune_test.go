package prune

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/pheelee/swarm-backup/internal/alerts"
	"github.com/pheelee/swarm-backup/internal/checkstatus"
	"github.com/pheelee/swarm-backup/internal/config"
	"github.com/pheelee/swarm-backup/internal/failure"
	"github.com/pheelee/swarm-backup/internal/logging"
	"github.com/pheelee/swarm-backup/internal/restic"
	"github.com/pheelee/swarm-backup/internal/snapshot"
)

func TestRetentionPlansUseNewestBackupAndIsolateTargets(t *testing.T) {
	snapshots := []Snapshot{
		testSnapshot(t, "a-old", "volume:a", "node-1", snapshot.KindBackup, time.Unix(1, 0), 1, config.Retention{Daily: 2, Weekly: 1}),
		testSnapshot(t, "a-new", "volume:a", "node-2", snapshot.KindBackup, time.Unix(2, 0), 1, config.Retention{Daily: 9, Weekly: 5}),
		testSnapshot(t, "a-safety", "volume:a", "node-2", snapshot.KindSafety, time.Unix(3, 0), 1, config.Retention{Daily: 99, Weekly: 99}),
		testSnapshot(t, "b-new", "volume:b", "node-1", snapshot.KindBackup, time.Unix(4, 0), 1, config.Retention{Daily: 4, Weekly: 2}),
	}
	plans := RetentionPlans(snapshots)
	if len(plans) != 2 {
		t.Fatalf("got %d retention plans, want 2: %+v", len(plans), plans)
	}
	if plans[0] != (RetentionPlan{Target: "volume:a", Retention: config.Retention{Daily: 9, Weekly: 5}}) ||
		plans[1] != (RetentionPlan{Target: "volume:b", Retention: config.Retention{Daily: 4, Weekly: 2}}) {
		t.Fatalf("unexpected retention plans: %+v", plans)
	}
}

func TestAnalyzeSnapshotsStaleBoundaries(t *testing.T) {
	now := time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC)
	window := 36 * time.Hour
	snapshots := []Snapshot{
		testSnapshot(t, "fresh", "volume:fresh", "node-a", snapshot.KindBackup, now.Add(-window), 1, config.Retention{Daily: 7, Weekly: 4}),
		testSnapshot(t, "stale", "volume:stale", "node-a", snapshot.KindBackup, now.Add(-window-time.Nanosecond), 1, config.Retention{Daily: 7, Weekly: 4}),
		testSnapshot(t, "safety-only", "volume:safety", "node-a", snapshot.KindSafety, now, 1, config.Retention{Daily: 7, Weekly: 4}),
	}
	analysis, err := AnalyzeSnapshots(snapshots, now, window)
	if err != nil {
		t.Fatal(err)
	}
	if len(analysis.Stale) != 2 || analysis.Stale[0].Target != "volume:safety" ||
		analysis.Stale[1].Target != "volume:stale" {
		t.Fatalf("unexpected stale statuses: %+v", analysis.Stale)
	}
	if analysis.Stale[1].LastBackup != now.Add(-window-time.Nanosecond) {
		t.Fatalf("stale time = %v", analysis.Stale[1].LastBackup)
	}
}

func TestAnalyzeSnapshotsDuplicateThresholds(t *testing.T) {
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	window := 36 * time.Hour
	tests := []struct {
		name      string
		snapshots []Snapshot
		want      bool
	}{
		{
			name: "one run per node is a planned move overlap",
			snapshots: []Snapshot{
				testSnapshot(t, "a1", "volume:move", "node-a", snapshot.KindBackup, now, 1, config.Retention{Daily: 7, Weekly: 4}),
				testSnapshot(t, "b1", "volume:move", "node-b", snapshot.KindBackup, now, 2, config.Retention{Daily: 7, Weekly: 4}),
			},
		},
		{
			name: "second node below threshold",
			snapshots: []Snapshot{
				testSnapshot(t, "a1", "volume:move", "node-a", snapshot.KindBackup, now, 1, config.Retention{Daily: 7, Weekly: 4}),
				testSnapshot(t, "a2", "volume:move", "node-a", snapshot.KindBackup, now.Add(-time.Hour), 1, config.Retention{Daily: 7, Weekly: 4}),
				testSnapshot(t, "b1", "volume:move", "node-b", snapshot.KindBackup, now, 2, config.Retention{Daily: 7, Weekly: 4}),
			},
		},
		{
			name: "same volume creation time",
			snapshots: []Snapshot{
				testSnapshot(t, "a1", "volume:move", "node-a", snapshot.KindBackup, now, 1, config.Retention{Daily: 7, Weekly: 4}),
				testSnapshot(t, "a2", "volume:move", "node-a", snapshot.KindBackup, now.Add(-time.Hour), 1, config.Retention{Daily: 7, Weekly: 4}),
				testSnapshot(t, "b1", "volume:move", "node-b", snapshot.KindBackup, now, 1, config.Retention{Daily: 7, Weekly: 4}),
				testSnapshot(t, "b2", "volume:move", "node-b", snapshot.KindBackup, now.Add(-time.Hour), 1, config.Retention{Daily: 7, Weekly: 4}),
			},
		},
		{
			name: "two snapshots per node and distinct creation times",
			snapshots: []Snapshot{
				testSnapshot(t, "a1", "volume:move", "node-a", snapshot.KindBackup, now, 1, config.Retention{Daily: 7, Weekly: 4}),
				testSnapshot(t, "a2", "volume:move", "node-a", snapshot.KindBackup, now.Add(-time.Hour), 1, config.Retention{Daily: 7, Weekly: 4}),
				testSnapshot(t, "b1", "volume:move", "node-b", snapshot.KindBackup, now, 2, config.Retention{Daily: 7, Weekly: 4}),
				testSnapshot(t, "b2", "volume:move", "node-b", snapshot.KindBackup, now.Add(-time.Hour), 2, config.Retention{Daily: 7, Weekly: 4}),
			},
			want: true,
		},
		{
			name: "outside staleness window",
			snapshots: []Snapshot{
				testSnapshot(t, "a1", "volume:move", "node-a", snapshot.KindBackup, now.Add(-window-time.Second), 1, config.Retention{Daily: 7, Weekly: 4}),
				testSnapshot(t, "a2", "volume:move", "node-a", snapshot.KindBackup, now.Add(-window-time.Minute), 1, config.Retention{Daily: 7, Weekly: 4}),
				testSnapshot(t, "b1", "volume:move", "node-b", snapshot.KindBackup, now.Add(-window-time.Second), 2, config.Retention{Daily: 7, Weekly: 4}),
				testSnapshot(t, "b2", "volume:move", "node-b", snapshot.KindBackup, now.Add(-window-time.Minute), 2, config.Retention{Daily: 7, Weekly: 4}),
			},
		},
		{
			name: "staleness window boundary is inclusive",
			snapshots: []Snapshot{
				testSnapshot(t, "a1", "volume:move", "node-a", snapshot.KindBackup, now.Add(-window), 1, config.Retention{Daily: 7, Weekly: 4}),
				testSnapshot(t, "a2", "volume:move", "node-a", snapshot.KindBackup, now.Add(-window), 1, config.Retention{Daily: 7, Weekly: 4}),
				testSnapshot(t, "b1", "volume:move", "node-b", snapshot.KindBackup, now.Add(-window), 2, config.Retention{Daily: 7, Weekly: 4}),
				testSnapshot(t, "b2", "volume:move", "node-b", snapshot.KindBackup, now.Add(-window), 2, config.Retention{Daily: 7, Weekly: 4}),
			},
			want: true,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			analysis, err := AnalyzeSnapshots(test.snapshots, now, window)
			if err != nil {
				t.Fatal(err)
			}
			if got := len(analysis.Duplicates) > 0; got != test.want {
				t.Fatalf("duplicate = %t, want %t; analysis=%+v", got, test.want, analysis)
			}
		})
	}
}

func TestCheckDataSubsetRotatesAndValidates(t *testing.T) {
	tests := []struct {
		date  time.Time
		total int
		want  int
	}{
		{date: time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC), total: 30, want: 14},
		{date: time.Date(2024, 12, 30, 0, 0, 0, 0, time.UTC), total: 30, want: 18},
		{date: time.Date(2024, 12, 31, 0, 0, 0, 0, time.UTC), total: 30, want: 19},
		{date: time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC), total: 30, want: 20},
	}
	for _, test := range tests {
		got, err := CheckDataSubset(test.date, test.total)
		if err != nil || got != test.want {
			t.Errorf("CheckDataSubset(%s, %d) = %d, %v; want %d", test.date, test.total, got, err, test.want)
		}
	}
	if _, err := CheckDataSubset(time.Now(), 0); err == nil {
		t.Fatal("CheckDataSubset accepted zero cycle")
	}
}

func TestRunUsesPerTargetRetentionSafetyRetentionAndRotatingCheck(t *testing.T) {
	now := time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC)
	target := testSnapshot(t, "backup", "volume:db", "node-a", snapshot.KindBackup, now, 1, config.Retention{Daily: 9, Weekly: 5})
	safety := testSnapshot(t, "safety", "volume:db", "node-a", snapshot.KindSafety, now, 1, config.Retention{Daily: 7, Weekly: 4})
	backupMessage := snapshotMessage(t, target)
	safetyMessage := snapshotMessage(t, safety)
	client := &fakeRestic{messages: []json.RawMessage{backupMessage, safetyMessage}, errors: make(map[string]error)}
	alertSink := &fakeAlerts{}
	var logs bytes.Buffer
	cfg := config.Config{
		PruneSchedule:    "0 5 * * *",
		SafetyKeep:       30 * 24 * time.Hour,
		CheckDataSubsets: 30,
		StaleAfter:       36 * time.Hour,
	}
	service, err := New(cfg, client, alertSink, logging.New(&logs))
	if err != nil {
		t.Fatal(err)
	}
	service.Now = func() time.Time { return now }
	service.CheckStatusPath = filepath.Join(t.TempDir(), "data-check.json")
	analysis, err := service.Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(analysis.Stale) != 0 || len(analysis.Duplicates) != 0 {
		t.Fatalf("unexpected snapshot analysis: %+v", analysis)
	}
	got := strings.Join(client.commands, "\n")
	for _, expected := range []string{
		"unlock",
		"snapshots --tag sb --json",
		"forget --tag sb,target=volume:db,kind=backup --group-by paths --keep-daily 9 --keep-weekly 5 --keep-last 1",
		"forget --tag sb,target=volume:db,kind=safety --keep-within 30d",
		"prune",
		"check --read-data-subset=5/30",
	} {
		if !strings.Contains(got, expected) {
			t.Errorf("restic commands %q missing %q", got, expected)
		}
	}
	if !strings.HasPrefix(got, "unlock\nsnapshots") || !strings.HasSuffix(got, "prune\ncheck --read-data-subset=5/30") {
		t.Fatalf("unexpected command ordering: %q", got)
	}
	checkRecord, err := checkstatus.Read(service.CheckStatusPath)
	if err != nil {
		t.Fatal(err)
	}
	if checkRecord.Status != checkstatus.Passed || checkRecord.Subset != 5 || checkRecord.TotalSubsets != 30 || !checkRecord.CheckedAt.Equal(now) {
		t.Fatalf("check status=%+v", checkRecord)
	}
	if len(alertSink.alerts) != 0 {
		t.Fatalf("successful prune sent alerts: %+v", alertSink.alerts)
	}
	if !strings.Contains(logs.String(), "prune run finished") {
		t.Fatalf("prune completion was not logged: %s", logs.String())
	}
}

func TestRunPersistsFailedDataCheck(t *testing.T) {
	now := time.Date(2026, 12, 7, 5, 0, 0, 0, time.UTC)
	checkErr := errors.New("repository data verification failed")
	client := &fakeRestic{messages: []json.RawMessage{}, errors: map[string]error{"check": checkErr}}
	alertSink := &fakeAlerts{}
	service, err := New(config.Config{
		PruneSchedule: "0 5 * * *", SafetyKeep: 30 * 24 * time.Hour,
		CheckDataSubsets: 30, StaleAfter: 36 * time.Hour,
	}, client, alertSink, logging.New(&bytes.Buffer{}))
	if err != nil {
		t.Fatal(err)
	}
	service.Now = func() time.Time { return now }
	service.CheckStatusPath = filepath.Join(t.TempDir(), "data-check.json")
	if _, err := service.Run(context.Background()); err == nil {
		t.Fatal("Run succeeded despite failed data check")
	}
	record, err := checkstatus.Read(service.CheckStatusPath)
	if err != nil {
		t.Fatal(err)
	}
	if record.Status != checkstatus.Failed || record.Subset != 5 || record.TotalSubsets != 30 || !record.CheckedAt.Equal(now) {
		t.Fatalf("failed check status=%+v", record)
	}
	if len(alertSink.alerts) != 1 || alertSink.alerts[0].Event != alerts.CheckFailed {
		t.Fatalf("failed check alerts=%+v", alertSink.alerts)
	}
}

func TestRunAlertsAndContinuesAfterForgetFailure(t *testing.T) {
	now := time.Now().UTC()
	snapshotA := testSnapshot(t, "a", "volume:a", "node-a", snapshot.KindBackup, now, 1, config.Retention{Daily: 2, Weekly: 1})
	snapshotB := testSnapshot(t, "b", "volume:b", "node-b", snapshot.KindBackup, now, 2, config.Retention{Daily: 3, Weekly: 1})
	client := &fakeRestic{
		messages: []json.RawMessage{snapshotMessage(t, snapshotA), snapshotMessage(t, snapshotB)},
		errors:   map[string]error{"forget:volume:a": errors.New("S3 timeout")},
	}
	alertSink := &fakeAlerts{}
	service, err := New(config.Config{
		PruneSchedule: "0 5 * * *", SafetyKeep: 30 * 24 * time.Hour,
		CheckDataSubsets: 30, StaleAfter: 36 * time.Hour,
	}, client, alertSink, logging.New(&bytes.Buffer{}))
	if err != nil {
		t.Fatal(err)
	}
	_, err = service.Run(context.Background())
	if err == nil {
		t.Fatal("Run succeeded despite forget failure")
	}
	if !strings.Contains(strings.Join(client.commands, "\n"), "prune\ncheck") {
		t.Fatalf("run did not continue with prune/check after target failure: %v", client.commands)
	}
	if len(alertSink.alerts) != 1 || alertSink.alerts[0].Event != alerts.PruneFailed ||
		alertSink.alerts[0].Target != "volume:a" || alertSink.alerts[0].ErrorClass != failure.Permanent {
		t.Fatalf("unexpected failure alerts: %+v", alertSink.alerts)
	}
}

func TestRunAlertsStaleAndDuplicateTargetsWithoutFailingForAlertDelivery(t *testing.T) {
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	stale := testSnapshot(t, "stale", "volume:stale", "node-a", snapshot.KindBackup,
		now.Add(-37*time.Hour), 1, config.Retention{Daily: 7, Weekly: 4})
	duplicate := []Snapshot{
		testSnapshot(t, "a1", "volume:duplicate", "node-a", snapshot.KindBackup, now, 1, config.Retention{Daily: 7, Weekly: 4}),
		testSnapshot(t, "a2", "volume:duplicate", "node-a", snapshot.KindBackup, now.Add(-time.Hour), 1, config.Retention{Daily: 7, Weekly: 4}),
		testSnapshot(t, "b1", "volume:duplicate", "node-b", snapshot.KindBackup, now, 2, config.Retention{Daily: 7, Weekly: 4}),
		testSnapshot(t, "b2", "volume:duplicate", "node-b", snapshot.KindBackup, now.Add(-time.Hour), 2, config.Retention{Daily: 7, Weekly: 4}),
	}
	messages := []json.RawMessage{snapshotMessage(t, stale)}
	for _, item := range duplicate {
		messages = append(messages, snapshotMessage(t, item))
	}
	client := &fakeRestic{messages: messages, errors: make(map[string]error)}
	alertSink := &fakeAlerts{err: errors.New("delivery unavailable")}
	var logs bytes.Buffer
	service, err := New(config.Config{
		PruneSchedule: "0 5 * * *", SafetyKeep: 30 * 24 * time.Hour,
		CheckDataSubsets: 30, StaleAfter: 36 * time.Hour,
	}, client, alertSink, logging.New(&logs))
	if err != nil {
		t.Fatal(err)
	}
	service.Now = func() time.Time { return now }
	analysis, err := service.Run(context.Background())
	if err != nil {
		t.Fatalf("alert delivery failure failed prune run: %v", err)
	}
	if len(analysis.Stale) != 1 || len(analysis.Duplicates) != 1 {
		t.Fatalf("unexpected analysis: %+v", analysis)
	}
	if len(alertSink.alerts) != 2 ||
		alertSink.alerts[0].Event != alerts.TargetStale ||
		alertSink.alerts[1].Event != alerts.TargetDuplicate {
		t.Fatalf("stale/duplicate alerts missing: %+v", alertSink.alerts)
	}
	if !strings.Contains(logs.String(), "prune alert failed") {
		t.Fatalf("failed alert delivery was not logged: %s", logs.String())
	}
}

func TestPreviewUsesNonMutatingRetentionCommands(t *testing.T) {
	now := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	backup := testSnapshot(t, "backup-id", "volume:db", "node-a", snapshot.KindBackup, now, 1, config.Retention{Daily: 3, Weekly: 2})
	safety := testSnapshot(t, "safety-id", "volume:db", "node-a", snapshot.KindSafety, now, 1, config.Retention{Daily: 3, Weekly: 2})
	client := &fakeRestic{messages: []json.RawMessage{snapshotMessage(t, backup), snapshotMessage(t, safety)}}
	report, err := Preview(context.Background(), config.Config{SafetyKeep: 30 * 24 * time.Hour}, client)
	if err != nil {
		t.Fatal(err)
	}
	if report.SnapshotCount != 2 || len(report.Operations) != 2 {
		t.Fatalf("preview report=%+v", report)
	}
	if len(client.commands) != 3 || !strings.HasPrefix(client.commands[0], "snapshots ") ||
		!strings.Contains(client.commands[1], "forget --tag sb,target=volume:db,kind=backup") ||
		!strings.Contains(client.commands[1], "--keep-daily 3 --keep-weekly 2 --keep-last 1 --dry-run") ||
		!strings.Contains(client.commands[2], "--keep-within 30d --dry-run") {
		t.Fatalf("preview commands=%q", client.commands)
	}
	for _, command := range client.commands {
		if strings.HasPrefix(command, "unlock") || strings.HasPrefix(command, "prune") || strings.Contains(command, "--prune") {
			t.Fatalf("preview invoked a mutating restic operation: %q", command)
		}
	}
}

func TestResticDurationFormatsResticCompatibleUnits(t *testing.T) {
	tests := []struct {
		in   time.Duration
		want string
	}{
		{in: 30 * 24 * time.Hour, want: "30d"},
		{in: 24 * time.Hour, want: "1d"},
		{in: 12 * time.Hour, want: "12h"},
		{in: 36 * time.Hour, want: "36h"},
		{in: time.Hour, want: "1h"},
		{in: 30 * time.Minute, want: "1h"},
		{in: time.Second, want: "1h"},
	}
	for _, tt := range tests {
		if got := resticDuration(tt.in); got != tt.want {
			t.Errorf("resticDuration(%v) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

func TestParseSnapshotsRejectsMalformedTagsAndDuplicateIDs(t *testing.T) {
	bad := json.RawMessage(`{"id":"one","time":"2026-12-11T00:00:00Z","tags":["sb"]}`)
	if _, err := ParseSnapshots([]json.RawMessage{bad}); err == nil {
		t.Fatal("ParseSnapshots accepted missing metadata tags")
	}
	validSnapshot := testSnapshot(t, "one", "volume:db", "node-a", snapshot.KindBackup, time.Now(), 1, config.Retention{Daily: 7, Weekly: 4})
	valid := snapshotMessage(t, validSnapshot)
	if _, err := ParseSnapshots([]json.RawMessage{valid, valid}); err == nil {
		t.Fatal("ParseSnapshots accepted duplicate IDs")
	}
}

func TestOnlyPrunePackageInvokesPruneCommands(t *testing.T) {
	_, currentFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed")
	}
	root := filepath.Clean(filepath.Join(filepath.Dir(currentFile), "..", ".."))
	pruneDir := filepath.Join(root, "internal", "prune")
	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() {
			if path != root && (filepath.Base(path) == ".git" || filepath.Base(path) == "build" || filepath.Base(path) == "vendor") {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") ||
			filepath.Dir(path) == pruneDir {
			return nil
		}
		file, err := parser.ParseFile(token.NewFileSet(), path, nil, 0)
		if err != nil {
			return err
		}
		ast.Inspect(file, func(node ast.Node) bool {
			call, ok := node.(*ast.CallExpr)
			if !ok {
				return true
			}
			selector, ok := call.Fun.(*ast.SelectorExpr)
			if !ok || (selector.Sel.Name != "Run" && selector.Sel.Name != "RunJSON") || len(call.Args) < 2 {
				return true
			}
			command, ok := call.Args[1].(*ast.BasicLit)
			if !ok || command.Kind != token.STRING {
				return true
			}
			value, err := strconv.Unquote(command.Value)
			if err != nil {
				return true
			}
			if value == "prune" {
				t.Errorf("%s directly invokes restic prune outside internal/prune", path)
			}
			if value == "forget" {
				for _, argument := range call.Args[2:] {
					literal, ok := argument.(*ast.BasicLit)
					if !ok || literal.Kind != token.STRING {
						continue
					}
					flag, err := strconv.Unquote(literal.Value)
					if err == nil && (flag == "--prune" || strings.HasPrefix(flag, "--prune=")) {
						t.Errorf("%s invokes restic forget --prune outside internal/prune", path)
					}
				}
			}
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

type fakeRestic struct {
	commands []string
	messages []json.RawMessage
	errors   map[string]error
}

func (f *fakeRestic) Run(_ context.Context, command string, args ...string) (restic.Result, error) {
	f.commands = append(f.commands, strings.Join(append([]string{command}, args...), " "))
	target := targetFromArgs(args)
	if err := f.errors[command+":"+target]; err != nil {
		return restic.Result{}, err
	}
	return restic.Result{}, f.errors[command]
}

func (f *fakeRestic) RunJSON(_ context.Context, command string, args ...string) ([]json.RawMessage, error) {
	f.commands = append(f.commands, strings.Join(append([]string{command}, args...), " "))
	if err := f.errors[command]; err != nil {
		return nil, err
	}
	return f.messages, nil
}

type fakeAlerts struct {
	alerts []alerts.Alert
	err    error
}

func (f *fakeAlerts) Notify(_ context.Context, alert alerts.Alert) error {
	f.alerts = append(f.alerts, alert)
	return f.err
}

func testSnapshot(t *testing.T, id, target, node string, kind snapshot.Kind, created time.Time, volumeCreated int64, retention config.Retention) Snapshot {
	t.Helper()
	consistency := config.ConsistencyCrash
	metadata := snapshot.Metadata{
		Target:        target,
		Node:          node,
		Kind:          kind,
		VolumeCreated: volumeCreated,
		Retention:     retention,
		Consistency:   consistency,
		Labels: map[string]string{
			"backup.enable":    "true",
			"backup.retention": retention.String(),
		},
	}
	return Snapshot{ID: id, Time: created, Metadata: metadata}
}

func snapshotMessage(t *testing.T, item Snapshot) json.RawMessage {
	t.Helper()
	tags, err := snapshot.BuildTags(item.Metadata)
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(struct {
		ID   string    `json:"id"`
		Time time.Time `json:"time"`
		Tags []string  `json:"tags"`
	}{ID: item.ID, Time: item.Time, Tags: tags})
	if err != nil {
		t.Fatal(err)
	}
	return encoded
}

func targetFromArgs(args []string) string {
	for i := 0; i+1 < len(args); i++ {
		if args[i] == "--tag" {
			for _, tag := range strings.Split(args[i+1], ",") {
				if target, ok := strings.CutPrefix(tag, "target="); ok {
					return target
				}
			}
		}
	}
	return ""
}
