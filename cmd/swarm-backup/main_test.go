package main

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/pheelee/swarm-backup/internal/scheduler"
)

func TestRunnerUsageAndSubcommands(t *testing.T) {
	tests := []struct {
		name     string
		args     []string
		wantCode int
		wantOut  string
		wantErr  string
	}{
		{name: "no args", args: nil, wantCode: 2, wantErr: "usage: swarm-backup"},
		{name: "help", args: []string{"help"}, wantCode: 0, wantOut: "usage: swarm-backup"},
		{name: "unknown subcommand", args: []string{"cli"}, wantCode: 2, wantErr: "unknown subcommand"},
		{name: "manager extra args", args: []string{"manager", "extra"}, wantCode: 2, wantErr: "usage: swarm-backup manager"},
		{name: "agent extra args", args: []string{"agent", "extra"}, wantCode: 2, wantErr: "usage: swarm-backup agent"},
		{name: "health missing target", args: []string{"health"}, wantCode: 2, wantErr: "usage: swarm-backup health"},
		{name: "health invalid target", args: []string{"health", "prune"}, wantCode: 2, wantErr: "unknown health target"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var out, errBuf bytes.Buffer
			r := runner{
				runManager:   func(context.Context) error { return nil },
				runAgent:     func(context.Context) error { return nil },
				checkManager: func(context.Context) error { return nil },
				checkAgent:   func() error { return nil },
				stdout:       &out,
				stderr:       &errBuf,
			}
			if got := r.run(context.Background(), tc.args); got != tc.wantCode {
				t.Fatalf("run(%v) = %d, want %d (stderr=%q)", tc.args, got, tc.wantCode, errBuf.String())
			}
			if tc.wantOut != "" && !strings.Contains(out.String(), tc.wantOut) {
				t.Fatalf("stdout = %q, want substring %q", out.String(), tc.wantOut)
			}
			if tc.wantErr != "" && !strings.Contains(errBuf.String(), tc.wantErr) {
				t.Fatalf("stderr = %q, want substring %q", errBuf.String(), tc.wantErr)
			}
		})
	}
}

func TestRunnerDispatchesManagerAndAgent(t *testing.T) {
	var managerCalled, agentCalled bool
	var out, errBuf bytes.Buffer
	r := runner{
		runManager:   func(context.Context) error { managerCalled = true; return nil },
		runAgent:     func(context.Context) error { agentCalled = true; return nil },
		checkManager: func(context.Context) error { return nil },
		checkAgent:   func() error { return nil },
		stdout:       &out,
		stderr:       &errBuf,
	}

	if code := r.run(context.Background(), []string{"manager"}); code != 0 || !managerCalled {
		t.Fatalf("manager dispatch: code=%d called=%t", code, managerCalled)
	}
	if code := r.run(context.Background(), []string{"agent"}); code != 0 || !agentCalled {
		t.Fatalf("agent dispatch: code=%d called=%t", code, agentCalled)
	}

	r.runAgent = func(context.Context) error { return errors.New("boom") }
	if code := r.run(context.Background(), []string{"agent"}); code != 1 {
		t.Fatalf("agent error code = %d, want 1", code)
	}
}

func TestHealthAgentChecksHeartbeat(t *testing.T) {
	path := filepath.Join(t.TempDir(), "heartbeat")
	if err := scheduler.CheckHeartbeat(path, time.Minute); err == nil {
		t.Fatal("expected error for missing heartbeat file")
	}

	hb, err := scheduler.NewHeartbeat(path, time.Minute, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := hb.Touch(); err != nil {
		t.Fatal(err)
	}

	var out, errBuf bytes.Buffer
	r := runner{
		checkAgent: func() error { return scheduler.CheckHeartbeat(path, time.Minute) },
		stdout:     &out,
		stderr:     &errBuf,
	}
	if code := r.run(context.Background(), []string{"health", "agent"}); code != 0 {
		t.Fatalf("health agent code = %d, want 0 (stderr=%q)", code, errBuf.String())
	}
}

func TestProbeManagerHealth(t *testing.T) {
	healthy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer healthy.Close()

	if err := probeManagerHealth(context.Background(), healthy.URL); err != nil {
		t.Fatalf("probeManagerHealth(healthy) = %v, want nil", err)
	}

	unhealthy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer unhealthy.Close()

	if err := probeManagerHealth(context.Background(), unhealthy.URL); err == nil {
		t.Fatal("probeManagerHealth(unhealthy) = nil, want error")
	}
}

func TestManagerHealthAddressNormalization(t *testing.T) {
	t.Setenv("SB_UI_LISTEN_ADDRESS", "")
	t.Setenv("SB_UI_ADDRESS", "")
	if got := managerHealthAddress(); got != defaultManagerHealthAddr {
		t.Fatalf("default addr = %q, want %q", got, defaultManagerHealthAddr)
	}

	t.Setenv("SB_UI_LISTEN_ADDRESS", "0.0.0.0:9091")
	if got := managerHealthAddress(); got != "127.0.0.1:9091" {
		t.Fatalf("normalized wildcard addr = %q, want 127.0.0.1:9091", got)
	}

	t.Setenv("SB_UI_LISTEN_ADDRESS", ":8085")
	if got := managerHealthAddress(); got != "127.0.0.1:8085" {
		t.Fatalf("normalized empty-host addr = %q, want 127.0.0.1:8085", got)
	}
}
