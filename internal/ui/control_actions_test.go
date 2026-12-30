package ui

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	pb "github.com/pheelee/swarm-backup/internal/gen/swarmbackup/v1"
	"github.com/pheelee/swarm-backup/internal/grpcserver"
	"github.com/pheelee/swarm-backup/internal/manager"
	"google.golang.org/protobuf/types/known/timestamppb"
)

type stubLiveControl struct {
	agents  []grpcserver.AgentSnapshot
	volumes map[string][]*pb.LocalVolume
	leases  []manager.Lease
	ops     map[string]grpcserver.OperationRecord
}

func (c *stubLiveControl) Agents() []grpcserver.AgentSnapshot { return c.agents }
func (c *stubLiveControl) AgentByNode(node string) (grpcserver.AgentSnapshot, bool) {
	for _, a := range c.agents {
		if a.NodeID == node || a.Hostname == node {
			return a, true
		}
	}
	return grpcserver.AgentSnapshot{}, false
}
func (c *stubLiveControl) VolumesForNode(node string) ([]*pb.LocalVolume, time.Time, bool) {
	vols, ok := c.volumes[node]
	return vols, time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC), ok
}
func (c *stubLiveControl) GetOperation(id string) (grpcserver.OperationRecord, bool) {
	op, ok := c.ops[id]
	return op, ok
}
func (c *stubLiveControl) ActiveLeases() []manager.Lease { return c.leases }

func TestLiveRoutesNodeVolumesLeasesAndOperations(t *testing.T) {
	srv, cookie := newAuthenticatedTestServer(t, Viewer)
	now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	srv.SetLiveControl(&stubLiveControl{
		agents: []grpcserver.AgentSnapshot{
			{
				NodeID:        "node-1",
				Hostname:      "worker-1",
				Arch:          "arm64",
				Online:        true,
				LastHeartbeat: now,
				DockerHealthy: true,
				Volumes: []*pb.LocalVolume{
					{
						Name:              "legacy_db",
						CreatedAt:         timestamppb.New(now),
						Status:            pb.VolumeStatus_VOLUME_STATUS_UNLABELED,
						Active:            true,
						RunningContainers: 1,
					},
					{
						Name:              "opted_db",
						CreatedAt:         timestamppb.New(now),
						Status:            pb.VolumeStatus_VOLUME_STATUS_OPTED_IN,
						Active:            true,
						RunningContainers: 1,
					},
				},
			},
		},
		volumes: map[string][]*pb.LocalVolume{
			"worker-1": {
				{
					Name:              "legacy_db",
					CreatedAt:         timestamppb.New(now),
					Status:            pb.VolumeStatus_VOLUME_STATUS_UNLABELED,
					Active:            true,
					RunningContainers: 1,
				},
			},
		},
		leases: []manager.Lease{
			{
				ID:        "lease-1",
				Target:    "volume:db",
				NodeID:    "node-1",
				Purpose:   "relabel",
				ExpiresAt: now.Add(time.Minute),
				MaxUntil:  now.Add(time.Hour),
				Services:  []string{"svc-1"},
			},
		},
		ops: map[string]grpcserver.OperationRecord{
			"op-123": {
				ID:        "op-123",
				RequestID: "req-1",
				NodeID:    "node-1",
				Hostname:  "worker-1",
				Status:    "completed",
				StartedAt: now,
			},
		},
	})

	// 1. GET /api/v1/nodes/worker-1/volumes
	req := httptest.NewRequest(http.MethodGet, "/api/v1/nodes/worker-1/volumes", nil)
	req.AddCookie(cookie)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET node volumes status = %d body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"legacy_db"`) || !strings.Contains(rec.Body.String(), `"unlabeled"`) {
		t.Fatalf("unexpected node volumes payload: %s", rec.Body.String())
	}

	// 2. GET /api/v1/leases
	req = httptest.NewRequest(http.MethodGet, "/api/v1/leases", nil)
	req.AddCookie(cookie)
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"lease-1"`) {
		t.Fatalf("GET leases status=%d body=%s", rec.Code, rec.Body.String())
	}

	// 3. GET /api/v1/operations/op-123
	req = httptest.NewRequest(http.MethodGet, "/api/v1/operations/op-123", nil)
	req.AddCookie(cookie)
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"op-123"`) {
		t.Fatalf("GET operation status=%d body=%s", rec.Code, rec.Body.String())
	}

	// 4. GET /api/v1/nodes merges live connected agent + heartbeat + volume counts.
	req = httptest.NewRequest(http.MethodGet, "/api/v1/nodes", nil)
	req.AddCookie(cookie)
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK ||
		!strings.Contains(rec.Body.String(), `"worker-1"`) ||
		!strings.Contains(rec.Body.String(), `"status":"online"`) ||
		!strings.Contains(rec.Body.String(), `"2026-12-26T12:00:00Z"`) ||
		!strings.Contains(rec.Body.String(), `"local_volume_count":2`) {
		t.Fatalf("GET nodes status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestStandaloneQuiesceActionRemovedAndInitRequiresAdmin(t *testing.T) {
	opSrv, opCookie := newAuthenticatedTestServer(t, Operator)
	// Standalone quiesce route is not supported.
	req := httptest.NewRequest(http.MethodPost, "/api/v1/actions/quiesce/preflight", strings.NewReader(`{}`))
	req.AddCookie(opCookie)
	rec := httptest.NewRecorder()
	opSrv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("standalone quiesce preflight status = %d, want 404", rec.Code)
	}

	// Init action requires Admin (Operator gets 403).
	req = httptest.NewRequest(http.MethodPost, "/api/v1/actions/init/preflight", strings.NewReader(`{}`))
	req.AddCookie(opCookie)
	rec = httptest.NewRecorder()
	opSrv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("Operator init preflight status = %d, want 403", rec.Code)
	}
}

func TestEmbeddedFrontendAssetsServeWithoutDiskDir(t *testing.T) {
	t.Setenv("SB_UI_WEB_DIR", "")
	srv, cookie := newAuthenticatedTestServer(t, Viewer)
	for _, path := range []string{"/", "/app.js", "/app.css", "/theme.js"} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.AddCookie(cookie)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || rec.Body.Len() == 0 {
			t.Fatalf("GET %s = %d len=%d, want 200 non-empty", path, rec.Code, rec.Body.Len())
		}
	}
}

func TestLogoutFetchReturnsNoContent(t *testing.T) {
	srv, cookie := newAuthenticatedTestServer(t, Viewer)
	req := httptest.NewRequest(http.MethodPost, "/auth/logout", nil)
	req.Header.Set("Accept", "application/json")
	req.AddCookie(cookie)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("POST /auth/logout (Accept: application/json) = %d, want 204", rec.Code)
	}
	if _, ok := srv.session(req); ok {
		t.Fatal("expected session to be deleted after logout")
	}
}

func newAuthenticatedTestServer(t *testing.T, role Role) (*Server, *http.Cookie) {
	t.Helper()
	now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	srv := testServer(t, &fakeRepository{}, &fakeOIDC{}, func() time.Time { return now })
	addSession(srv, "sess-test", role, now.Add(time.Hour))
	return srv, &http.Cookie{Name: sessionCookieName, Value: "sess-test"}
}
