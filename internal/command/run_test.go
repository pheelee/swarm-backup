package command

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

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
