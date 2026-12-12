package repository

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/pheelee/swarm-backup/internal/snapshot"
)

func TestValidateDirectArgs(t *testing.T) {
	tests := []struct {
		args   []string
		wantOK bool
	}{
		{args: []string{"init"}, wantOK: true},
		{args: []string{"ls"}, wantOK: true},
		{args: []string{"status"}, wantOK: true},
		{args: []string{"snapshots", "volume:db"}, wantOK: true},
		{args: nil},
		{args: []string{"ls", "unexpected"}},
		{args: []string{"snapshots"}},
		{args: []string{"snapshots", " "}},
		{args: []string{"restore"}},
	}
	for _, test := range tests {
		err := validateDirectArgs(test.args)
		if (err == nil) != test.wantOK {
			t.Errorf("validateDirectArgs(%v) error = %v, wantOK %t", test.args, err, test.wantOK)
		}
		if err != nil && !errors.Is(err, ErrUsage) {
			t.Errorf("validateDirectArgs(%v) error = %v, want ErrUsage", test.args, err)
		}
	}
}

func TestDirectStatusReturnsUnhealthyAfterPrintingTargets(t *testing.T) {
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	stale := repositorySnapshot(t, "stale", "volume:db", "node-a", snapshot.KindBackup, now.Add(-37*time.Hour), 1)
	client := &queryRestic{
		snapshots: []json.RawMessage{queryMessage(t, stale)},
		sizes:     map[string]int64{"stale": 100},
	}
	queries := &Queries{
		Restic:     client,
		StaleAfter: 36 * time.Hour,
		Now:        func() time.Time { return now },
	}
	var output bytes.Buffer
	err := runDirectCommand(context.Background(), []string{"status"}, &output, client, queries)
	if !errors.Is(err, ErrUnhealthy) {
		t.Fatalf("status error = %v, want ErrUnhealthy", err)
	}
	if !strings.Contains(output.String(), "volume:db") || !strings.Contains(output.String(), "stale") {
		t.Fatalf("status output omitted stale target: %q", output.String())
	}
}

func TestRunDirectInitUsesRedactedEnvironmentAndRemovesPasswordFile(t *testing.T) {
	dir := t.TempDir()
	binary := filepath.Join(dir, "restic")
	capturedPasswordPath := filepath.Join(dir, "password-path")
	script := "#!/bin/sh\n" +
		"printf '%s\\n' \"$RESTIC_PASSWORD_FILE\" > \"$SB_TEST_PASSWORD_PATH\"\n" +
		"test -f \"$RESTIC_PASSWORD_FILE\" || exit 91\n" +
		"test -z \"$SB_REPO_PASSWORD\" || exit 93\n" +
		"test -z \"$SB_S3_ACCESS_KEY\" || exit 94\n" +
		"test -z \"$SB_S3_SECRET_KEY\" || exit 95\n" +
		"case \"$*\" in *\"cat config\") printf '%s\\n' '{\"id\":\"repo\",\"version\":2}' ;; *) exit 92 ;; esac\n"
	if err := os.WriteFile(binary, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("SB_REPOSITORY", "s3:https://example.invalid/repo")
	t.Setenv("SB_REPO_PASSWORD", "repo-password")
	t.Setenv("SB_S3_ACCESS_KEY", "access-secret")
	t.Setenv("SB_S3_SECRET_KEY", "secret-secret")
	t.Setenv("SB_TEST_PASSWORD_PATH", capturedPasswordPath)

	var output bytes.Buffer
	if err := RunDirect(context.Background(), []string{"init"}, &output); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(output.String(), "already initialized") {
		t.Fatalf("unexpected init output: %q", output.String())
	}
	passwordPath, err := os.ReadFile(capturedPasswordPath)
	if err != nil {
		t.Fatal(err)
	}
	path := strings.TrimSpace(string(passwordPath))
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("temporary password file still exists at %q: %v", path, err)
	}
}

func TestLoadDirectSecretsPrefersFiles(t *testing.T) {
	dir := t.TempDir()
	values := map[string]string{
		"SB_REPO_PASSWORD_FILE": "file-password",
		"SB_S3_ACCESS_KEY_FILE": "file-access",
		"SB_S3_SECRET_KEY_FILE": "file-secret",
	}
	for variable, value := range values {
		path := filepath.Join(dir, variable)
		if err := os.WriteFile(path, []byte(value+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv(variable, path)
	}
	t.Setenv("SB_REPO_PASSWORD", "env-password")
	t.Setenv("SB_S3_ACCESS_KEY", "env-access")
	t.Setenv("SB_S3_SECRET_KEY", "env-secret")
	store, err := loadDirectSecrets()
	if err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{
		"repository password": "file-password",
		"S3 access key":       "file-access",
		"S3 secret key":       "file-secret",
	} {
		got, err := store.Get(name)
		if err != nil || got != want {
			t.Errorf("Get(%q) = %q, %v; want %q", name, got, err, want)
		}
	}
	if got := store.Redact("credential=file-secret"); got != "credential=[REDACTED]" {
		t.Fatalf("secret redaction = %q", got)
	}
}

func TestDirectEnvironmentFiltersSecretValuesAndFilePaths(t *testing.T) {
	input := []string{
		"PATH=/bin",
		"SB_REPO_PASSWORD=password",
		"SB_REPO_PASSWORD_FILE=/secret/password",
		"SB_S3_ACCESS_KEY=access",
		"SB_S3_ACCESS_KEY_FILE=/secret/access",
		"SB_S3_SECRET_KEY=secret",
		"SB_S3_SECRET_KEY_FILE=/secret/key",
	}
	got := strings.Join(directEnvironment(input), "\n")
	if got != "PATH=/bin" {
		t.Fatalf("directEnvironment leaked credentials: %q", got)
	}
}
