package repository

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pheelee/swarm-backup/internal/agent"
	"github.com/pheelee/swarm-backup/internal/config"
	"github.com/pheelee/swarm-backup/internal/failure"
	"github.com/pheelee/swarm-backup/internal/secrets"
)

type testWorkerResult struct {
	Type string          `json:"type"`
	Task string          `json:"task"`
	Data json.RawMessage `json:"data"`
}

func parseTestWorkerResult(r io.Reader, wantTask string) (testWorkerResult, error) {
	scanner := bufio.NewScanner(r)
	var found *testWorkerResult
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var event testWorkerResult
		if err := json.Unmarshal([]byte(line), &event); err != nil {
			return testWorkerResult{}, err
		}
		if event.Type == "result" {
			if found != nil {
				return testWorkerResult{}, errors.New("multiple result events")
			}
			copyEvent := event
			found = &copyEvent
		}
	}
	if err := scanner.Err(); err != nil {
		return testWorkerResult{}, err
	}
	if found == nil {
		return testWorkerResult{}, errors.New("missing result event")
	}
	if found.Task != wantTask {
		return testWorkerResult{}, errors.New("unexpected task: " + found.Task)
	}
	return *found, nil
}

func TestWorkerExitCodeMapsTransientFailures(t *testing.T) {
	tests := []struct {
		name string
		code int
		err  error
		want int
	}{
		{name: "success", code: 0, want: 0},
		{name: "unexpected error", code: 0, err: errors.New("failed"), want: 1},
		{name: "transient restic error", code: 1, err: failure.MarkTransient(errors.New("temporarily unavailable")), want: 4},
		{name: "preserve usage code", code: 2, err: failure.MarkTransient(errors.New("temporary")), want: 2},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := workerExitCode(test.code, test.err); got != test.want {
				t.Fatalf("workerExitCode(%d, %v) = %d, want %d", test.code, test.err, got, test.want)
			}
		})
	}
}

func TestRunWorkerEmitsSnapshotsArrayProtocol(t *testing.T) {
	dir := t.TempDir()
	secretDir := filepath.Join(dir, "secrets")
	if err := os.Mkdir(secretDir, 0o700); err != nil {
		t.Fatal(err)
	}
	for name, value := range map[string]string{
		"sb_repo_password": "repo-password",
		"sb_s3_access_key": "access-key",
		"sb_s3_secret_key": "secret-key",
		"sb_shoutrrr_url":  "generic://alerts:token@alerts.example",
	} {
		if err := os.WriteFile(filepath.Join(secretDir, name), []byte(value), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	binary := filepath.Join(dir, "restic")
	script := "#!/bin/sh\n" +
		"test -f \"$RESTIC_PASSWORD_FILE\" || exit 91\n" +
		"test -z \"$SB_REPO_PASSWORD\" || exit 92\n" +
		"case \" $* \" in *\" snapshots \"*) printf '%s\\n' '[]' ;; *) exit 93 ;; esac\n"
	if err := os.WriteFile(binary, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("SB_REPOSITORY", "s3:https://example.invalid/repo")
	t.Setenv("SB_REPO_PASSWORD", "must-not-reach-child")

	var output bytes.Buffer
	if code := runWorker(context.Background(), []string{"snapshots", "volume:db"}, &output, secretDir); code != 0 {
		t.Fatalf("runWorker exit code = %d, output=%q", code, output.String())
	}
	result, err := parseTestWorkerResult(strings.NewReader(output.String()), "snapshots")
	if err != nil {
		t.Fatal(err)
	}
	var snapshots []SnapshotInfo
	if err := json.Unmarshal(result.Data, &snapshots); err != nil || snapshots == nil || len(snapshots) != 0 {
		t.Fatalf("worker snapshots result = %#v, %v", snapshots, err)
	}
	if !strings.Contains(output.String(), `"type":"progress"`) {
		t.Fatalf("worker omitted initial progress event: %q", output.String())
	}
}

func TestBackupJobLoadsAllRequiredSecretFiles(t *testing.T) {
	files := map[string]string{
		"sb_repo_password": "repository-value",
		"sb_s3_access_key": "access-value",
		"sb_s3_secret_key": "secret-value",
		"sb_shoutrrr_url":  "generic://alerts.example",
		"sb_manager_token": "manager-value",
	}
	dir := t.TempDir()
	for name, value := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(value+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	store, err := loadBackupJobSecretsAt(dir)
	if err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{
		"repository password": "repository-value",
		"S3 access key":       "access-value",
		"S3 secret key":       "secret-value",
		"alert delivery URL":  "generic://alerts.example",
		"manager API token":   "manager-value",
	} {
		if got, err := store.Get(name); err != nil || got != want {
			t.Fatalf("secret %q = %q, %v", name, got, err)
		}
	}
	for name, value := range files {
		path := filepath.Join(dir, name)
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		if _, err := loadBackupJobSecretsAt(dir); err == nil {
			t.Errorf("missing %s was accepted", name)
		}
		if err := os.WriteFile(path, []byte(value), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func TestWorkerRedactsProtocolFieldsBeforeJSONEncoding(t *testing.T) {
	const secret = "secret\"\nvalue"
	store, err := secrets.New(map[string]string{"credential": secret})
	if err != nil {
		t.Fatal(err)
	}
	data, err := redactWorkerData([]byte(`{"target":"secret\"\nvalue","nested":["secret\"\nvalue"],"counter":9007199254740993}`), store)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "secret") || !strings.Contains(string(data), "[REDACTED]") ||
		!strings.Contains(string(data), "9007199254740993") {
		t.Fatalf("unsafe or changed result data: %s", data)
	}
}

func TestRunWorkerNoopDoesNotRequireSecrets(t *testing.T) {
	var output bytes.Buffer
	if code := runWorker(context.Background(), []string{"noop"}, &output, filepath.Join(t.TempDir(), "missing")); code != 0 {
		t.Fatalf("runWorker exit code = %d, output=%q", code, output.String())
	}
	result, err := parseTestWorkerResult(strings.NewReader(output.String()), "noop")
	if err != nil {
		t.Fatal(err)
	}
	if string(result.Data) != `{"ok":true}` {
		t.Fatalf("noop result data = %s, want {\"ok\":true}", result.Data)
	}
}

func TestParseBackupWorkerOptionsValidatesIncludeInactiveAndTargets(t *testing.T) {
	tests := []struct {
		name    string
		args    []string
		wantErr bool
	}{
		{name: "active by default", args: []string{"now"}},
		{name: "multiple selected", args: []string{"now", "--target", "volume:db", "--target", "volume:cache"}},
		{name: "include inactive selected", args: []string{"now", "--include-inactive", "--target", "volume:db"}},
		{name: "include inactive without target", args: []string{"now", "--include-inactive"}, wantErr: true},
		{name: "duplicate target", args: []string{"now", "--target", "volume:db", "--target", "volume:db"}, wantErr: true},
		{name: "unknown option", args: []string{"now", "--force"}, wantErr: true},
		{name: "missing target value", args: []string{"now", "--target"}, wantErr: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, err := parseBackupWorkerOptions(test.args)
			if (err != nil) != test.wantErr {
				t.Fatalf("parseBackupWorkerOptions(%v) error = %v, wantErr %t", test.args, err, test.wantErr)
			}
		})
	}
}

func TestSelectBackupTargetsReportsInactiveWithoutBackingItUp(t *testing.T) {
	active := agent.Target{Name: "db", Identity: "volume:db", Active: true}
	discovery := agent.DiscoveryResult{
		Targets:         []agent.Target{active},
		Inactive:        1,
		InactiveTargets: []string{"volume:cache"},
	}
	selected, inactive, skipped, missing, err := selectBackupTargets(discovery, backupWorkerOptions{
		Targets: []string{"volume:db", "volume:cache"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(selected) != 1 || selected[0].Identity != "volume:db" ||
		inactive != 1 || len(skipped) != 1 || skipped[0] != "volume:cache" || len(missing) != 0 {
		t.Fatalf("unexpected selected targets: targets=%+v inactive=%d skipped=%v missing=%v", selected, inactive, skipped, missing)
	}
	_, _, _, missing, err = selectBackupTargets(discovery, backupWorkerOptions{Targets: []string{"volume:missing"}})
	if err != nil || len(missing) != 1 || missing[0] != "volume:missing" {
		t.Fatalf("missing target was not reported: missing=%v err=%v", missing, err)
	}
}

func TestSelectBackupTargetsRefusesMissingTargetWhenIncludeInactive(t *testing.T) {
	_, _, _, _, err := selectBackupTargets(agent.DiscoveryResult{}, backupWorkerOptions{
		IncludeInactive: true,
		Targets:         []string{"volume:missing"},
	})
	if err == nil {
		t.Fatal("include-inactive accepted a target not present locally")
	}
}

func TestParseRelabelWorkerArgsAndApplyLabels(t *testing.T) {
	options, err := parseRelabelWorkerArgs([]string{
		"db", "--set", "backup.enable=true", "--set", "backup.retention=7/4",
		"--unset", "backup.exclude", "--quiesce",
	})
	if err != nil {
		t.Fatal(err)
	}
	labels, settings, err := relabelLabels(
		map[string]string{"app.owner": "database", "backup.exclude": "*.tmp"},
		options, config.Retention{Daily: 14, Weekly: 8},
	)
	if err != nil {
		t.Fatal(err)
	}
	if labels["app.owner"] != "database" || labels["backup.enable"] != "true" ||
		labels["backup.retention"] != "7/4" {
		t.Fatalf("relabel did not preserve/apply labels: %v", labels)
	}
	if _, found := labels["backup.exclude"]; found || settings.Retention != (config.Retention{Daily: 7, Weekly: 4}) ||
		!settings.Enabled {
		t.Fatalf("relabel produced unexpected settings: labels=%v settings=%+v", labels, settings)
	}
	tests := [][]string{
		{"db", "--set", "app.owner=x"},
		{"db", "--set", "backup.enable=true", "--unset", "backup.enable"},
		{"db", "--unset", "backup.enable=true"},
		{"db", "--force"},
	}
	for _, args := range tests {
		if _, err := parseRelabelWorkerArgs(args); err == nil {
			t.Errorf("parseRelabelWorkerArgs(%v) accepted invalid operations", args)
		}
	}
}
