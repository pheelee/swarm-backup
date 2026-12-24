package command

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestExecuteLeaseCommandsUseAuthenticatedManagerRoutes(t *testing.T) {
	calls := make([]string, 0)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer manager-token" {
			t.Errorf("authorization=%q", r.Header.Get("Authorization"))
		}
		calls = append(calls, r.URL.Path)
		var request map[string]string
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Errorf("decode request: %v", err)
		}
		if r.URL.Path == "/v1/lease" && request["lease"] != "0123456789abcdef0123456789abcdef" {
			t.Errorf("lease inspect request=%v", request)
		}
		switch r.URL.Path {
		case "/v1/lease":
			_, _ = w.Write([]byte(`{"lease":"0123456789abcdef0123456789abcdef","target":"volume:db","purpose":"restore","services":["service-id"]}`))
		case "/v1/renew":
			_, _ = w.Write([]byte(`{"ttl_seconds":90}`))
		case "/v1/release":
			_, _ = w.Write([]byte(`{"status":"released"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	leaseID := "0123456789abcdef0123456789abcdef"
	for _, options := range []releaseLeaseOptions{{Lease: leaseID, DryRun: true}, {Lease: leaseID, Renew: true}, {Lease: leaseID, Result: "ok"}} {
		var output strings.Builder
		if err := executeReleaseLease(context.Background(), server.URL, "manager-token", options, &output); err != nil {
			t.Fatal(err)
		}
		if output.Len() == 0 {
			t.Fatal("lease command produced no result")
		}
	}
	if strings.Join(calls, ",") != "/v1/lease,/v1/renew,/v1/release" {
		t.Fatalf("manager API calls=%v", calls)
	}
}

func TestParseQuiesceCommandArgs(t *testing.T) {
	tests := []struct {
		name    string
		args    []string
		wantErr bool
		wantRun bool
		wantDry bool
	}{
		{name: "preview", args: []string{"quiesce", "volume:db", "--node", "worker-1", "--purpose", "restore", "--dry-run"}, wantDry: true},
		{name: "acquire", args: []string{"quiesce", "volume:db", "--node", "worker-1", "--purpose", "backup"}},
		{name: "renew", args: []string{"quiesce", "renew", "0123456789abcdef0123456789abcdef"}, wantRun: true},
		{name: "release preview", args: []string{"quiesce", "release", "0123456789abcdef0123456789abcdef", "--dry-run"}, wantRun: true, wantDry: true},
		{name: "release result", args: []string{"quiesce", "release", "0123456789abcdef0123456789abcdef", "--result", "failed"}, wantRun: true},
		{name: "missing node", args: []string{"quiesce", "volume:db", "--purpose", "backup"}, wantErr: true},
		{name: "bad purpose", args: []string{"quiesce", "volume:db", "--node", "worker-1", "--purpose", "forget"}, wantErr: true},
		{name: "not a named volume", args: []string{"quiesce", "path:/data", "--node", "worker-1", "--purpose", "backup"}, wantErr: true},
		{name: "invalid lease", args: []string{"quiesce", "release", "not-a-lease"}, wantErr: true},
		{name: "invalid release result", args: []string{"quiesce", "release", "0123456789abcdef0123456789abcdef", "--result", "unknown"}, wantErr: true},
		{name: "duplicate dry run", args: []string{"quiesce", "volume:db", "--node", "worker-1", "--purpose", "backup", "--dry-run", "--dry-run"}, wantErr: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			quiesce, release, isRelease, err := parseQuiesceCommandArgs(test.args)
			if (err != nil) != test.wantErr {
				t.Fatalf("err=%v, wantErr=%t", err, test.wantErr)
			}
			if err != nil {
				return
			}
			if isRelease != test.wantRun {
				t.Fatalf("isRelease=%t, want=%t", isRelease, test.wantRun)
			}
			gotDryRun := quiesce.DryRun
			if isRelease {
				gotDryRun = release.DryRun
			}
			if gotDryRun != test.wantDry {
				t.Fatalf("dryRun=%t, want=%t", gotDryRun, test.wantDry)
			}
		})
	}
}
