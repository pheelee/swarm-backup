package restic

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/pheelee/swarm-backup/internal/failure"
	"github.com/pheelee/swarm-backup/internal/snapshot"
)

func testConfig(binary string) Config {
	return Config{
		Binary:          binary,
		Repository:      "s3:https://s3.example.test/bucket/repo",
		PasswordFile:    "/run/secrets/repo_password",
		AccessKeyID:     "access-secret",
		SecretAccessKey: "s3-secret-value",
		Region:          "us-east-1",
		BucketLookup:    "path",
		LockWait:        30 * time.Minute,
		Timeout:         time.Second,
		Redactions:      []string{"repo-secret-value"},
	}
}

func writeFakeRestic(t *testing.T, script string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "restic")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+script+"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestArgumentsAndEnvironment(t *testing.T) {
	client, err := New(testConfig("restic"))
	if err != nil {
		t.Fatal(err)
	}
	args, err := client.Arguments("backup", "/source")
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(args, " ")
	for _, expected := range []string{
		"-r s3:https://s3.example.test/bucket/repo",
		"-o s3.region=us-east-1",
		"-o s3.bucket-lookup=path",
		"--retry-lock 30m",
		"backup /source",
	} {
		if !strings.Contains(joined, expected) {
			t.Errorf("arguments %q do not contain %q", joined, expected)
		}
	}
	for _, secret := range []string{"access-secret", "s3-secret-value", "repo-secret-value"} {
		if strings.Contains(joined, secret) {
			t.Errorf("arguments expose a credential: %q", joined)
		}
	}
	env := client.EnvironmentFrom([]string{
		"PATH=/bin",
		"AWS_ACCESS_KEY_ID=old",
		"AWS_SECRET_ACCESS_KEY=old",
		"RESTIC_PASSWORD_FILE=old",
	})
	for _, expected := range []string{
		"PATH=/bin",
		"AWS_ACCESS_KEY_ID=access-secret",
		"AWS_SECRET_ACCESS_KEY=s3-secret-value",
		"RESTIC_PASSWORD_FILE=/run/secrets/repo_password",
	} {
		if !contains(env, expected) {
			t.Errorf("environment %v does not contain %q", env, expected)
		}
	}
	if len(env) != 4 {
		t.Fatalf("environment contains duplicate credential keys: %v", env)
	}
}

func TestArgumentsRejectCredentialsIncludingEncodedSnapshotLabels(t *testing.T) {
	client, err := New(testConfig("restic"))
	if err != nil {
		t.Fatal(err)
	}
	labels, err := snapshot.EncodeLabels(map[string]string{"backup.exclude": "repo-secret-value"})
	if err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"--tag", "target=volume:s3-secret-value"},
		{"--tag", "labels=" + labels},
		{"/source/access-secret"},
	} {
		_, err := client.Arguments("backup", args...)
		if err == nil {
			t.Errorf("Arguments(%q) accepted a credential", args)
		} else if strings.Contains(err.Error(), "secret-value") || strings.Contains(err.Error(), "access-secret") {
			t.Errorf("argument rejection exposed a credential: %v", err)
		}
	}
}

func TestRunAndParseJSONLines(t *testing.T) {
	binary := writeFakeRestic(t, `printf '{"message_type":"status"}\n'
printf '{"message_type":"summary"}\n'`)
	client, err := New(testConfig(binary))
	if err != nil {
		t.Fatal(err)
	}
	messages, err := client.RunJSON(context.Background(), "backup", "/source")
	if err != nil {
		t.Fatal(err)
	}
	if len(messages) != 2 {
		t.Fatalf("RunJSON() returned %d messages", len(messages))
	}
	var first map[string]string
	if err := json.Unmarshal(messages[0], &first); err != nil || first["message_type"] != "status" {
		t.Fatalf("first message = %s, %v", messages[0], err)
	}
}

func TestParseJSONOutputAcceptsSnapshotArrayAndRejectsMalformedData(t *testing.T) {
	messages, err := ParseJSONOutput([]byte(`[{"id":"a"},{"id":"b"}]`))
	if err != nil || len(messages) != 2 {
		t.Fatalf("ParseJSONOutput() = %v, %v", messages, err)
	}
	empty, err := ParseJSONOutput([]byte(`[]`))
	if err != nil || len(empty) != 0 {
		t.Fatalf("ParseJSONOutput([]) = %v, %v; want an empty array", empty, err)
	}
	for _, data := range [][]byte{nil, []byte(""), []byte("{"), []byte(`true`), []byte(`[true]`)} {
		if _, err := ParseJSONOutput(data); err == nil {
			t.Errorf("ParseJSONOutput(%q) returned no error", data)
		}
	}
}

func TestRunMapsExitCodesAndRedactsSecrets(t *testing.T) {
	binary := writeFakeRestic(t, `printf '%s\n' "$FAKE_STDERR" >&2
printf 'secret marker %s\n' "$AWS_SECRET_ACCESS_KEY" >&2
exit "$FAKE_EXIT"`)
	for _, tt := range []struct {
		name   string
		code   int
		stderr string
		want   failure.Class
	}{
		{name: "repository locked", code: 11, want: failure.Transient},
		{name: "wrong password", code: 12, stderr: "wrong password", want: failure.Permanent},
		{name: "S3 unreachable", code: 1, stderr: "lookup s3.example: no such host", want: failure.Transient},
		{name: "permanent error", code: 1, stderr: "invalid repository config", want: failure.Permanent},
	} {
		t.Run(tt.name, func(t *testing.T) {
			client, err := New(testConfig(binary))
			if err != nil {
				t.Fatal(err)
			}
			t.Setenv("FAKE_EXIT", strconv.Itoa(tt.code))
			t.Setenv("FAKE_STDERR", tt.stderr)
			_, err = client.Run(context.Background(), "snapshots")
			if err == nil || failure.Classify(err) != tt.want {
				t.Fatalf("Run() error = %v, class %q; want %q", err, failure.Classify(err), tt.want)
			}
			if strings.Contains(err.Error(), "s3-secret-value") {
				t.Fatalf("Run() exposed the S3 secret: %v", err)
			}
			var commandErr *CommandError
			if !errors.As(err, &commandErr) || commandErr.ExitCode != tt.code {
				t.Fatalf("Run() error = %#v, want exit code %d", err, tt.code)
			}
		})
	}
}

func TestRunRedactsJSONEscapedCredentials(t *testing.T) {
	const secret = "secret\"\nvalue"
	encoded, err := json.Marshal(secret)
	if err != nil {
		t.Fatal(err)
	}
	binary := writeFakeRestic(t, "printf '%s\\n' '{\"detail\":"+string(encoded)+"}' >&2\nexit 1")
	cfg := testConfig(binary)
	cfg.Redactions = []string{secret}
	client, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	result, err := client.Run(context.Background(), "snapshots")
	if err == nil || strings.Contains(err.Error(), string(encoded[1:len(encoded)-1])) ||
		!strings.Contains(string(result.Stderr), "[REDACTED]") {
		t.Fatalf("escaped credential was not redacted: %v: %s", err, result.Stderr)
	}
}

func TestRunHonorsTimeout(t *testing.T) {
	binary := writeFakeRestic(t, `exec sleep 1`)
	cfg := testConfig(binary)
	cfg.Timeout = 10 * time.Millisecond
	client, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	_, err = client.Run(context.Background(), "backup")
	if err == nil || failure.Classify(err) != failure.Transient {
		t.Fatalf("Run() error = %v, want transient timeout", err)
	}
}

func TestNewRejectsIncompleteConfiguration(t *testing.T) {
	cfg := testConfig("restic")
	cfg.AccessKeyID = ""
	if _, err := New(cfg); err == nil {
		t.Fatal("New() accepted missing S3 credentials")
	}
}

func contains(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}
