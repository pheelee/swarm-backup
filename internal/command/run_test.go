package command

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestUsageHelp(t *testing.T) {
	tests := []struct {
		name string
		args []string
		want []string
	}{
		{name: "no arguments", want: []string{"Usage:", "backup now", "restore", "--direct"}},
		{name: "root help", args: []string{"--help"}, want: []string{"snapshots", "forget-target", "quiesce", "swarm nodes", "jobs gc"}},
		{name: "swarm nodes help", args: []string{"swarm", "nodes", "--help"}, want: []string{"Usage: sb swarm nodes --json", "ready, active"}},
		{name: "prune help", args: []string{"help", "prune"}, want: []string{"Usage: sb prune [now|--dry-run]", "without mutation"}},
		{name: "quiesce help", args: []string{"help", "quiesce"}, want: []string{"quiesce release", "--dry-run", "automatically"}},
		{name: "backup help", args: []string{"backup", "now", "--help"}, want: []string{"--node", "--target", "--include-inactive"}},
		{name: "restore help", args: []string{"help", "restore"}, want: []string{"--snapshot", "--from-node", "--dry-run", "--safety-copy", "--quiesce"}},
		{name: "help after options", args: []string{"restore", "volume:db", "--node", "worker", "--help"}, want: []string{"Usage: sb restore", "--overwrite"}},
		{name: "relabel help", args: []string{"relabel", "--help"}, want: []string{"--set", "--unset", "--force"}},
		{name: "jobs help", args: []string{"help", "jobs", "gc"}, want: []string{"--dry-run", "24 hours"}},
		{name: "direct help", args: []string{"--direct", "snapshots", "--help"}, want: []string{"sb --direct snapshots", "SB_REPO_PASSWORD", "restic"}},
	}
	t.Setenv("SB_CONFIG_FILE", filepath.Join(t.TempDir(), "missing"))
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			code, stdout, stderr := captureRun(t, test.args)
			if code != 0 || stderr != "" {
				t.Fatalf("Run(%v) = %d, stderr %q", test.args, code, stderr)
			}
			for _, text := range test.want {
				if !strings.Contains(stdout, text) {
					t.Errorf("Run(%v) output missing %q:\n%s", test.args, text, stdout)
				}
			}
		})
	}
}

func TestUnknownCommandAndHelpTopic(t *testing.T) {
	t.Setenv("SB_CONFIG_FILE", "")
	for _, args := range [][]string{{"--version"}, {"help", "unknown"}} {
		code, _, stderr := captureRun(t, args)
		if code != 2 || !strings.Contains(stderr, "unknown") ||
			!strings.Contains(stderr, "sb --help") || strings.Contains(stderr, "implementation is not available") {
			t.Errorf("Run(%v) = %d, stderr %q", args, code, stderr)
		}
	}
}

func captureRun(t *testing.T, args []string) (int, string, string) {
	t.Helper()
	stdout, err := os.CreateTemp(t.TempDir(), "stdout")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stdout.Close() }()
	stderr, err := os.CreateTemp(t.TempDir(), "stderr")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stderr.Close() }()
	oldStdout, oldStderr := os.Stdout, os.Stderr
	os.Stdout, os.Stderr = stdout, stderr
	defer func() { os.Stdout, os.Stderr = oldStdout, oldStderr }()
	code := Run("sb", args)
	if _, err := stdout.Seek(0, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	if _, err := stderr.Seek(0, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	out, err := io.ReadAll(stdout)
	if err != nil {
		t.Fatal(err)
	}
	errOut, err := io.ReadAll(stderr)
	if err != nil {
		t.Fatal(err)
	}
	return code, string(out), string(errOut)
}

func TestHealthCommandUsesHeartbeatFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "heartbeat")
	now := time.Now().UTC().UnixNano()
	if err := os.WriteFile(path, []byte(strconv.FormatInt(now, 10)), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SB_HEARTBEAT_FILE", path)
	if code := Run("sb", []string{"health"}); code != 0 {
		t.Fatalf("Run(health) = %d, want 0", code)
	}
	if code := Run("sb-manager", []string{"invalid"}); code != 2 {
		t.Fatalf("manager invalid command = %d, want 2", code)
	}
}

func TestHealthCommandFailsWhenHeartbeatIsStale(t *testing.T) {
	path := filepath.Join(t.TempDir(), "heartbeat")
	stale := time.Now().Add(-time.Minute).UnixNano()
	if err := os.WriteFile(path, []byte(strconv.FormatInt(stale, 10)), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SB_HEARTBEAT_FILE", path)
	if code := Run("sb", []string{"health"}); code != 1 {
		t.Fatalf("Run(health) = %d, want 1", code)
	}
}

func TestManagerHealthCommandUsesConfiguredURL(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	t.Setenv("SB_MANAGER_HEALTH_URL", server.URL)
	if code := Run("sb-manager", []string{"health"}); code != 0 {
		t.Fatalf("Run(sb-manager health) = %d, want 0", code)
	}
}
