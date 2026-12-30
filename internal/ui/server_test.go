package ui

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/pheelee/swarm-backup/internal/checkstatus"
	"github.com/pheelee/swarm-backup/internal/config"
	"github.com/pheelee/swarm-backup/internal/repository"
	"github.com/pheelee/swarm-backup/internal/snapshot"
	"golang.org/x/oauth2"
)

func testServer(t *testing.T, repo ReadRepository, oidc OIDCClient, now func() time.Time) *Server {
	t.Helper()
	server, err := newServer(Config{Address: ":8080", RoleClaim: "roles", CacheTTL: time.Minute, MaxCacheEntries: 3, CookieSecure: true}, repo, oidc, now)
	if err != nil {
		t.Fatal(err)
	}
	return server
}

func addSession(s *Server, id string, role Role, expires time.Time) {
	s.sessionMu.Lock()
	s.sessions[id] = Session{Subject: "user-123", Role: role, Expires: expires}
	s.sessionMu.Unlock()
}
func withSession(req *http.Request, id string) *http.Request {
	req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: id})
	return req
}
func decodeEnvelope(t *testing.T, response *httptest.ResponseRecorder) envelope {
	t.Helper()
	var body envelope
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode response: %v (%s)", err, response.Body.String())
	}
	return body
}
func serve(s *Server, method, path, session string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, nil)
	if session != "" {
		req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: session})
	}
	response := httptest.NewRecorder()
	s.Handler().ServeHTTP(response, req)
	return response
}

func TestUnauthenticatedAPIIsDeniedAndHasStableEnvelope(t *testing.T) {
	s := testServer(t, &fakeRepository{}, &fakeOIDC{}, time.Now)
	response := serve(s, http.MethodGet, "/api/v1/status", "")
	if response.Code != http.StatusUnauthorized {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	body := decodeEnvelope(t, response)
	if body.Error == nil || body.Error.Code != "UNAUTHENTICATED" || body.Data != nil || body.Refresh.RefreshedAt == "" {
		t.Fatalf("unexpected error envelope: %+v", body)
	}
}

func TestLogoutInvalidatesSessionAndRedirectsToLogin(t *testing.T) {
	s := testServer(t, &fakeRepository{}, &fakeOIDC{}, time.Now)
	addSession(s, "viewer", Viewer, time.Now().Add(time.Hour))
	req := withSession(httptest.NewRequest(http.MethodPost, "/auth/logout", nil), "viewer")
	response := httptest.NewRecorder()
	s.Handler().ServeHTTP(response, req)
	if response.Code != http.StatusSeeOther || response.Header().Get("Location") != "/auth/login" {
		t.Fatalf("logout response=%d %q", response.Code, response.Header().Get("Location"))
	}
	if _, ok := s.sessions["viewer"]; ok {
		t.Fatal("logout retained session")
	}
	cookies := response.Result().Cookies()
	if len(cookies) != 1 || cookies[0].Name != sessionCookieName || cookies[0].MaxAge >= 0 {
		t.Fatalf("logout did not clear session cookie: %#v", cookies)
	}
}

func TestStaticFrontendRequiresLogin(t *testing.T) {
	s := testServer(t, &fakeRepository{}, &fakeOIDC{}, time.Now)
	response := serve(s, http.MethodGet, "/", "")
	if response.Code != http.StatusSeeOther || response.Header().Get("Location") != "/auth/login" {
		t.Fatalf("status=%d location=%q", response.Code, response.Header().Get("Location"))
	}
}

func TestAuthenticatedFrontendServesSelfHostedAssetsOnly(t *testing.T) {
	t.Setenv("SB_UI_WEB_DIR", "../../web")
	s := testServer(t, &fakeRepository{}, &fakeOIDC{}, time.Now)
	addSession(s, "viewer", Viewer, time.Now().Add(time.Hour))
	for _, path := range []string{"/", "/app.js", "/app.css", "/theme.js"} {
		response := serve(s, http.MethodGet, path, "viewer")
		if response.Code != http.StatusOK {
			t.Fatalf("%s status=%d", path, response.Code)
		}
	}
	response := serve(s, http.MethodGet, "/secret.txt", "viewer")
	if response.Code != http.StatusNotFound {
		t.Fatalf("unlisted asset status=%d", response.Code)
	}
}

func TestReadAPIsFormatRepositoryData(t *testing.T) {
	now := time.Date(2026, 12, 21, 5, 0, 0, 0, time.UTC)
	target := repository.TargetInfo{Target: "volume:db", LastBackup: timePtr(now.Add(-time.Hour)), Node: "worker-1", Size: 1234, SnapshotCount: 2, Consistency: config.ConsistencyCrash, Retention: config.Retention{Daily: 7, Weekly: 4}, Stale: false}
	backup := repository.SnapshotInfo{ID: "a1b2c3d4", Time: now.Add(-time.Hour), Node: "worker-1", Kind: snapshot.KindBackup, Size: 1234, VolumeCreated: now.Add(-24 * time.Hour).Unix(), Retention: config.Retention{Daily: 7, Weekly: 4}, Labels: map[string]string{"backup.enable": "true"}}
	safety := repository.SnapshotInfo{ID: "e5f6a7b8", Time: now, Node: "worker-1", Kind: snapshot.KindSafety, Size: 50, VolumeCreated: backup.VolumeCreated, Retention: backup.Retention}
	repo := &fakeRepository{targets: []repository.TargetInfo{target}, snapshots: map[string][]repository.SnapshotInfo{"volume:db": {safety, backup}}, summary: RepositorySummary{ID: "repo-id", SizeBytes: 1500}}
	s := testServer(t, repo, &fakeOIDC{}, func() time.Time { return now })
	addSession(s, "viewer", Viewer, now.Add(time.Hour))
	tests := []struct {
		path  string
		check func(*testing.T, envelope)
	}{
		{path: "/api/v1/status", check: func(t *testing.T, b envelope) {
			item := b.Data.(map[string]any)
			if item["targets"] != float64(1) || item["snapshot_count"] != float64(2) || item["stale"] != float64(0) || item["repository_size_bytes"] != float64(1500) {
				t.Fatalf("status=%+v", item)
			}
			details, ok := item["target_details"].([]any)
			if !ok || len(details) != 1 || details[0].(map[string]any)["target"] != "volume:db" {
				t.Fatalf("status target details=%#v", item["target_details"])
			}
		}},
		{path: "/api/v1/targets", check: func(t *testing.T, b envelope) {
			items, ok := b.Data.([]any)
			if !ok || len(items) != 1 {
				t.Fatalf("targets=%#v", b.Data)
			}
			item := items[0].(map[string]any)
			if item["retention"] != "7/4" || item["size_bytes"] != float64(1234) {
				t.Fatalf("target=%+v", item)
			}
		}},
		{path: "/api/v1/targets/volume%3Adb", check: func(t *testing.T, b envelope) {
			item := b.Data.(map[string]any)
			if item["target"] != "volume:db" {
				t.Fatalf("target=%+v", item)
			}
		}},
		{path: "/api/v1/targets/volume%3Adb/snapshots", check: func(t *testing.T, b envelope) {
			data := b.Data.(map[string]any)
			items := data["snapshots"].([]any)
			if len(items) != 2 || data["retention"] != "7/4" {
				t.Fatalf("snapshots=%+v", b.Data)
			}
			item := items[0].(map[string]any)
			if item["id"] != "e5f6a7b8" || item["retained"] != true || item["retention_reasons"] != nil {
				t.Fatalf("snapshot=%+v", item)
			}
		}},
		{path: "/api/v1/snapshots/a1b2c3d4", check: func(t *testing.T, b envelope) {
			item := b.Data.(map[string]any)
			if item["id"] != "a1b2c3d4" || item["retention"] != "7/4" {
				t.Fatalf("snapshot=%+v", item)
			}
		}},
		{path: "/api/v1/repository", check: func(t *testing.T, b envelope) {
			item := b.Data.(map[string]any)
			if item["id"] != "repo-id" || item["size_bytes"] != float64(1500) {
				t.Fatalf("summary=%+v", item)
			}
		}},
	}
	for _, test := range tests {
		t.Run(test.path, func(t *testing.T) {
			response := serve(s, http.MethodGet, test.path, "viewer")
			if response.Code != http.StatusOK {
				t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
			}
			body := decodeEnvelope(t, response)
			if body.Error != nil || body.Refresh.RefreshedAt == "" {
				t.Fatalf("envelope=%+v", body)
			}
			test.check(t, body)
		})
	}
}

func TestRetentionRouteReturnsReasonsAndRejectsInconsistentInventories(t *testing.T) {
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	snapshots := []repository.SnapshotInfo{
		{ID: "backup-1", Time: now, Kind: snapshot.KindBackup},
		{ID: "safety-1", Time: now.Add(time.Minute), Kind: snapshot.KindSafety},
	}

	t.Run("returns overlapping retention reasons", func(t *testing.T) {
		repo := &fakeRepository{
			snapshots: map[string][]repository.SnapshotInfo{"volume:db": snapshots},
			retentionReasons: map[string][]string{
				"backup-1": {"daily", "weekly"},
				"safety-1": {},
			},
		}
		s := testServer(t, repo, &fakeOIDC{}, func() time.Time { return now })
		addSession(s, "viewer", Viewer, now.Add(time.Hour))

		response := serve(s, http.MethodGet, "/api/v1/targets/volume%3Adb/retention", "viewer")
		if response.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
		}
		data := decodeEnvelope(t, response).Data.(map[string]any)
		reasons := data["reasons"].(map[string]any)
		backupReasons := reasons["backup-1"].([]any)
		if len(backupReasons) != 2 || backupReasons[0] != "daily" || backupReasons[1] != "weekly" {
			t.Fatalf("backup reasons=%#v", backupReasons)
		}
		ids := data["snapshot_ids"].(map[string]any)
		if len(ids) != 2 || ids["backup-1"] != true || ids["safety-1"] != true {
			t.Fatalf("snapshot ids=%#v", ids)
		}
		if data["evaluated_at"] != now.Format(time.RFC3339) {
			t.Fatalf("evaluated_at=%v", data["evaluated_at"])
		}
	})

	t.Run("rejects incomplete snapshot inventory", func(t *testing.T) {
		repo := &fakeRepository{
			snapshots: map[string][]repository.SnapshotInfo{"volume:db": snapshots},
			retentionReasons: map[string][]string{
				"backup-1": {"daily"},
			},
		}
		s := testServer(t, repo, &fakeOIDC{}, func() time.Time { return now })
		addSession(s, "viewer", Viewer, now.Add(time.Hour))

		response := serve(s, http.MethodGet, "/api/v1/targets/volume%3Adb/retention", "viewer")
		if response.Code != http.StatusBadGateway {
			t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
		}
		body := decodeEnvelope(t, response)
		if body.Error == nil || body.Data != nil {
			t.Fatalf("inconsistent retention response=%+v", body)
		}
	})
}

func TestSwarmNodeChoiceRouteUsesLiveInventory(t *testing.T) {
	s := testServer(t, &fakeRepository{}, &fakeOIDC{}, time.Now)
	s.actions = &fakeActionExecutor{swarmNodes: []string{"manager-1", "worker-1"}}
	addSession(s, "viewer", Viewer, time.Now().Add(time.Hour))

	response := serve(s, http.MethodGet, "/api/v1/swarm/nodes", "viewer")
	if response.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	data := decodeEnvelope(t, response).Data.(map[string]any)
	nodes := data["nodes"].([]any)
	if len(nodes) != 2 || nodes[0] != "manager-1" || nodes[1] != "worker-1" {
		t.Fatalf("Swarm nodes=%#v", nodes)
	}
}

func TestMetadataRoutesSkipSizeQueries(t *testing.T) {
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	target := repository.TargetInfo{Target: "volume:db", LastBackup: &now, Node: "worker-1", Size: 1234, SnapshotCount: 2, Retention: config.Retention{Daily: 7, Weekly: 4}}
	backup := repository.SnapshotInfo{ID: "a1b2c3d4", Time: now, Node: "worker-1", Kind: snapshot.KindBackup, Size: 1234, Retention: target.Retention}
	safety := repository.SnapshotInfo{ID: "e5f6a7b8", Time: now.Add(time.Hour), Node: "worker-1", Kind: snapshot.KindSafety, Size: 50}
	repo := &fakeRepository{targets: []repository.TargetInfo{target}, snapshots: map[string][]repository.SnapshotInfo{"volume:db": {safety, backup}}, summary: RepositorySummary{ID: "full-repository-id", SizeBytes: 1500}}
	s := testServer(t, repo, &fakeOIDC{}, func() time.Time { return now })
	addSession(s, "viewer", Viewer, now.Add(time.Hour))

	status := serve(s, http.MethodGet, "/api/v1/status?metadata=1", "viewer")
	if status.Code != http.StatusOK {
		t.Fatalf("metadata status=%d body=%s", status.Code, status.Body.String())
	}
	data := decodeEnvelope(t, status).Data.(map[string]any)
	details := data["target_details"].([]any)
	if data["repository_id"] != "full-repository-id" || data["repository_size_bytes"] != nil || len(details) != 1 || details[0].(map[string]any)["size_bytes"] != nil {
		t.Fatalf("metadata status=%+v", data)
	}
	if repo.metadataCalls != 1 || repo.idCalls != 1 || repo.summaryCalls != 0 {
		t.Fatalf("status metadata calls=%d id=%d summary=%d", repo.metadataCalls, repo.idCalls, repo.summaryCalls)
	}

	targets := serve(s, http.MethodGet, "/api/v1/targets?metadata=1", "viewer")
	if targets.Code != http.StatusOK || decodeEnvelope(t, targets).Data.([]any)[0].(map[string]any)["size_bytes"] != nil {
		t.Fatalf("metadata targets=%s", targets.Body.String())
	}
	listCalls := repo.listCalls
	timeline := serve(s, http.MethodGet, "/api/v1/targets/volume%3Adb/snapshots?metadata=1", "viewer")
	if timeline.Code != http.StatusOK {
		t.Fatalf("metadata timeline=%s", timeline.Body.String())
	}
	timelineData := decodeEnvelope(t, timeline).Data.(map[string]any)
	items := timelineData["snapshots"].([]any)
	if timelineData["retention"] != "7/4" || len(items) != 2 || items[0].(map[string]any)["size_bytes"] != nil {
		t.Fatalf("metadata timeline=%+v", timelineData)
	}
	if repo.listCalls != listCalls || repo.summaryCalls != 0 {
		t.Fatalf("timeline performed full list or summary: list=%d summary=%d", repo.listCalls, repo.summaryCalls)
	}
}

func TestStatusReadsTargetsAndSummaryConcurrently(t *testing.T) {
	repo := &parallelStatusRepository{
		fakeRepository: &fakeRepository{},
		listStarted:    make(chan struct{}),
		summaryStarted: make(chan struct{}),
	}
	s := testServer(t, repo, &fakeOIDC{}, time.Now)
	addSession(s, "viewer", Viewer, time.Now().Add(time.Hour))
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	req := withSession(httptest.NewRequest(http.MethodGet, "/api/v1/status", nil).WithContext(ctx), "viewer")
	response := httptest.NewRecorder()
	s.Handler().ServeHTTP(response, req)
	if response.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
}

type parallelStatusRepository struct {
	*fakeRepository
	listStarted    chan struct{}
	summaryStarted chan struct{}
}

func (r *parallelStatusRepository) List(ctx context.Context) ([]repository.TargetInfo, error) {
	close(r.listStarted)
	select {
	case <-r.summaryStarted:
		return []repository.TargetInfo{}, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (r *parallelStatusRepository) Summary(ctx context.Context) (RepositorySummary, error) {
	close(r.summaryStarted)
	select {
	case <-r.listStarted:
		return RepositorySummary{}, nil
	case <-ctx.Done():
		return RepositorySummary{}, ctx.Err()
	}
}

func TestRepositoryCheckAndNodesMarkUnobservedDataUnknown(t *testing.T) {
	repo := &fakeRepository{targets: []repository.TargetInfo{{Target: "volume:db", Node: "worker-1", LastBackup: timePtr(time.Now())}}}
	s := testServer(t, repo, &fakeOIDC{}, time.Now)
	addSession(s, "viewer", Viewer, time.Now().Add(time.Hour))
	response := serve(s, http.MethodGet, "/api/v1/repository/check", "viewer")
	body := decodeEnvelope(t, response)
	if response.Code != http.StatusOK || body.Data.(map[string]any)["status"] != "unknown" || body.Refresh.Source != "unavailable" {
		t.Fatalf("check response=%s", response.Body.String())
	}
	response = serve(s, http.MethodGet, "/api/v1/nodes", "viewer")
	body = decodeEnvelope(t, response)
	nodes := body.Data.([]any)
	node := nodes[0].(map[string]any)
	if response.Code != http.StatusOK || node["docker_health"] != "unknown" || node["last_heartbeat"] != nil || node["last_agent_run"] != nil {
		t.Fatalf("node incorrectly inferred health: %+v", node)
	}
	detail := serve(s, http.MethodGet, "/api/v1/nodes/worker-1", "viewer")
	if detail.Code != http.StatusOK || decodeEnvelope(t, detail).Data.(map[string]any)["node"] != "worker-1" {
		t.Fatalf("node detail=%s", detail.Body.String())
	}
}

func TestRepositoryCheckEndpointAndStatusExposePersistedResult(t *testing.T) {
	now := time.Date(2026, 12, 26, 5, 0, 0, 0, time.UTC)
	repo := &fakeRepository{}
	s := testServer(t, repo, &fakeOIDC{}, func() time.Time { return now })
	addSession(s, "viewer", Viewer, now.Add(time.Hour))
	s.checkStatusPath = filepath.Join(t.TempDir(), "data-check.json")
	record := checkstatus.Record{Status: checkstatus.Passed, CheckedAt: now.Add(-time.Hour), Subset: 5, TotalSubsets: 30}
	if err := checkstatus.Write(s.checkStatusPath, record); err != nil {
		t.Fatal(err)
	}

	check := serve(s, http.MethodGet, "/api/v1/repository/check", "viewer")
	checkData := decodeEnvelope(t, check).Data.(map[string]any)
	if check.Code != http.StatusOK || checkData["status"] != checkstatus.Passed || checkData["subset"] != float64(5) || checkData["total_subsets"] != float64(30) || checkData["detail"] != "Restic integrity check passed for data subset 5 of 30." {
		t.Fatalf("check response=%s", check.Body.String())
	}

	status := serve(s, http.MethodGet, "/api/v1/status?metadata=1", "viewer")
	statusData := decodeEnvelope(t, status).Data.(map[string]any)
	if status.Code != http.StatusOK || statusData["last_check"] == nil {
		t.Fatalf("status response=%s", status.Body.String())
	}
}

func TestReadCacheRefreshAndStaleBehavior(t *testing.T) {
	now := time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC)
	repo := &fakeRepository{targets: []repository.TargetInfo{{Target: "volume:db"}}}
	s := testServer(t, repo, &fakeOIDC{}, func() time.Time { return now })
	addSession(s, "viewer", Viewer, now.Add(time.Hour))
	get := func(path string) envelope {
		response := serve(s, http.MethodGet, path, "viewer")
		if response.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
		}
		return decodeEnvelope(t, response)
	}
	first := get("/api/v1/targets")
	if first.Refresh.Source != "repository" || repo.listCalls != 1 {
		t.Fatalf("first=%+v calls=%d", first.Refresh, repo.listCalls)
	}
	second := get("/api/v1/targets")
	if second.Refresh.Source != "cache" || second.Refresh.Stale || repo.listCalls != 1 {
		t.Fatalf("second=%+v calls=%d", second.Refresh, repo.listCalls)
	}
	now = now.Add(2 * time.Minute)
	stale := get("/api/v1/targets")
	if stale.Refresh.Source != "cache" || !stale.Refresh.Stale || repo.listCalls != 1 {
		t.Fatalf("stale=%+v calls=%d", stale.Refresh, repo.listCalls)
	}
	fresh := get("/api/v1/targets?refresh=1")
	if fresh.Refresh.Source != "repository" || fresh.Refresh.Stale || repo.listCalls != 2 {
		t.Fatalf("fresh=%+v calls=%d", fresh.Refresh, repo.listCalls)
	}
}

func TestExplicitRefreshFailureKeepsOldCacheAndMarksItStale(t *testing.T) {
	now := time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC)
	repo := &fakeRepository{targets: []repository.TargetInfo{{Target: "volume:db"}}}
	s := testServer(t, repo, &fakeOIDC{}, func() time.Time { return now })
	addSession(s, "viewer", Viewer, now.Add(time.Hour))
	if response := serve(s, http.MethodGet, "/api/v1/targets", "viewer"); response.Code != http.StatusOK {
		t.Fatalf("initial query status=%d", response.Code)
	}
	refreshedAt := s.cache["targets"].RefreshedAt
	repo.listErr = errors.New("upstream failure includes TOPSECRET")
	now = now.Add(time.Minute)
	response := serve(s, http.MethodGet, "/api/v1/targets?refresh=1", "viewer")
	if response.Code != http.StatusBadGateway {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	body := decodeEnvelope(t, response)
	if !body.Refresh.Stale || body.Refresh.Source != "cache" || body.Refresh.RefreshedAt != refreshedAt.UTC().Format(time.RFC3339) {
		t.Fatalf("stale metadata=%+v", body.Refresh)
	}
	if strings.Contains(response.Body.String(), "TOPSECRET") {
		t.Fatalf("refresh error leaked: %s", response.Body.String())
	}
	if len(s.cache) != 1 {
		t.Fatalf("failed refresh discarded cache: entries=%d", len(s.cache))
	}
}

func TestRepositoryFailureIsRedacted(t *testing.T) {
	repo := &fakeRepository{listErr: errors.New("request failed with access key TOPSECRET")}
	s := testServer(t, repo, &fakeOIDC{}, time.Now)
	addSession(s, "viewer", Viewer, time.Now().Add(time.Hour))
	response := serve(s, http.MethodGet, "/api/v1/targets?refresh=1", "viewer")
	if response.Code != http.StatusBadGateway {
		t.Fatalf("status=%d", response.Code)
	}
	if strings.Contains(response.Body.String(), "TOPSECRET") || strings.Contains(response.Body.String(), "access key") {
		t.Fatalf("repository error leaked: %s", response.Body.String())
	}
	body := decodeEnvelope(t, response)
	if body.Error == nil || body.Error.Code != "REPOSITORY_UNAVAILABLE" {
		t.Fatalf("error=%+v", body.Error)
	}
}

func TestCacheIsBounded(t *testing.T) {
	s := testServer(t, &fakeRepository{}, &fakeOIDC{}, time.Now)
	request := httptest.NewRequest(http.MethodGet, "/", nil)
	for i := 0; i < 5; i++ {
		key := string(rune('a' + i))
		if _, _, err := s.cached(context.Background(), request, key, func(context.Context) (any, error) { return key, nil }); err != nil {
			t.Fatal(err)
		}
	}
	if len(s.cache) > s.config.MaxCacheEntries {
		t.Fatalf("cache size=%d", len(s.cache))
	}
}

func TestResticEnvironmentDoesNotInheritCredentials(t *testing.T) {
	t.Setenv("AWS_ACCESS_KEY_ID", "ambient-access-secret")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "ambient-secret-key")
	t.Setenv("RESTIC_REPOSITORY", "file:///private/repository")
	values := strings.Join(resticEnvironment(), "\n")
	for _, forbidden := range []string{"ambient-access-secret", "ambient-secret-key", "private/repository", "RESTIC_REPOSITORY"} {
		if strings.Contains(values, forbidden) {
			t.Fatalf("restic environment inherited %q: %s", forbidden, values)
		}
	}
}

func TestProfileFallbackAndPictureURLValidation(t *testing.T) {
	if got := identityDisplayName(map[string]any{"preferred_username": "alice@example.test"}, "subject-id"); got != "alice@example.test" {
		t.Fatalf("display name=%q", got)
	}
	if got := initials(identityDisplayName(map[string]any{"name": "Alice Example"}, "subject-id")); got != "AE" {
		t.Fatalf("initials=%q", got)
	}
	if got := initials(identityDisplayName(nil, "subject-id")); got != "SU" {
		t.Fatalf("subject initials=%q", got)
	}
	for _, value := range []string{"http://avatar.example/me.png", "javascript:alert(1)", "https://user:pass@avatar.example/me.png", "https://avatar.example/me.png#fragment", "data:image/svg+xml,bad"} {
		if got := validatedPictureURL(map[string]any{"picture": value}); got != "" {
			t.Errorf("unsafe picture URL accepted: %q", got)
		}
	}
	if got := validatedPictureURL(map[string]any{"picture": "https://avatar.example/me.png?size=64"}); got != "https://avatar.example/me.png?size=64" {
		t.Fatalf("picture URL=%q", got)
	}
}

func TestOIDCURLValidation(t *testing.T) {
	for _, value := range []string{"https://identity.example/issuer", "http://localhost:9000/issuer", "http://127.0.0.1:9000/callback"} {
		if err := validateOIDCURL(value, true); err != nil {
			t.Errorf("validateOIDCURL(%q): %v", value, err)
		}
	}
	for _, value := range []string{"http://identity.example/issuer", "https://user:pass@identity.example/issuer", "//identity.example/issuer", "https://identity.example/callback#fragment"} {
		if err := validateOIDCURL(value, false); err == nil {
			t.Errorf("validateOIDCURL(%q) accepted unsafe URL", value)
		}
	}
}

func TestOIDCAuthCodeUsesNonceAndS256PKCE(t *testing.T) {
	client := &oidcClient{oauth: &oauth2.Config{ClientID: "client-id", RedirectURL: "https://ui.example/auth/callback", Endpoint: oauth2.Endpoint{AuthURL: "https://idp.example/authorize"}}}
	verifier, nonce := "high-entropy-pkce-verifier", "login-nonce"
	authURL, err := url.Parse(client.AuthCodeURL("state-value", nonce, verifier))
	if err != nil {
		t.Fatal(err)
	}
	query := authURL.Query()
	digest := sha256.Sum256([]byte(verifier))
	wantChallenge := base64.RawURLEncoding.EncodeToString(digest[:])
	if query.Get("state") != "state-value" || query.Get("nonce") != nonce || query.Get("code_challenge_method") != "S256" || query.Get("code_challenge") != wantChallenge {
		t.Fatalf("unsafe authorization request: %s", authURL)
	}
}

func TestOIDCClientVerifiesSignatureIssuerAudienceExpiryAndNonce(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	otherKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	issuer := ""
	tokens := map[string]string{}
	var codeVerifier string
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"issuer": issuer, "authorization_endpoint": issuer + "/authorize", "token_endpoint": issuer + "/token", "jwks_uri": issuer + "/keys", "response_types_supported": []string{"code"}, "subject_types_supported": []string{"public"}, "id_token_signing_alg_values_supported": []string{"RS256"}})
	})
	mux.HandleFunc("/keys", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": []any{map[string]any{"kty": "RSA", "kid": "test-key", "use": "sig", "alg": "RS256", "n": base64.RawURLEncoding.EncodeToString(key.N.Bytes()), "e": "AQAB"}}})
	})
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		codeVerifier = r.Form.Get("code_verifier")
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "access", "token_type": "Bearer", "expires_in": 3600, "id_token": tokens[r.Form.Get("code")]})
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	issuer = server.URL
	oidcProvider, err := oidc.NewProvider(context.Background(), issuer)
	if err != nil {
		t.Fatalf("OIDC discovery: %v", err)
	}
	oauth := &oauth2.Config{ClientID: "client-id", ClientSecret: "client-secret", RedirectURL: "http://client.example/callback", Endpoint: oidcProvider.Endpoint(), Scopes: []string{oidc.ScopeOpenID}}
	client := &oidcClient{provider: oidcProvider, oauth: oauth}
	nonce, verifier := "nonce-value", "a-pkce-verifier-value"
	goodClaims := map[string]any{"iss": issuer, "sub": "subject-1", "aud": "client-id", "iat": time.Now().Unix(), "exp": time.Now().Add(time.Hour).Unix(), "nonce": nonce, "roles": []string{"Viewer"}}
	tokens["valid"], err = signIDToken(key, goodClaims)
	if err != nil {
		t.Fatal(err)
	}
	identity, err := client.Exchange(context.Background(), "valid", nonce, verifier)
	if err != nil {
		t.Fatalf("valid token rejected: %v", err)
	}
	if identity.Subject != "subject-1" || roleFromClaims(identity.Claims, "roles") != Viewer || codeVerifier != verifier {
		t.Fatalf("unexpected identity or PKCE exchange: %+v verifier=%q", identity, codeVerifier)
	}

	cases := []struct {
		name   string
		claims map[string]any
		signer *rsa.PrivateKey
	}{
		{name: "wrong issuer", claims: map[string]any{"iss": "https://wrong.example", "sub": "subject-1", "aud": "client-id", "iat": time.Now().Unix(), "exp": time.Now().Add(time.Hour).Unix(), "nonce": nonce}},
		{name: "wrong audience", claims: map[string]any{"iss": issuer, "sub": "subject-1", "aud": "other-client", "iat": time.Now().Unix(), "exp": time.Now().Add(time.Hour).Unix(), "nonce": nonce}},
		{name: "wrong nonce", claims: map[string]any{"iss": issuer, "sub": "subject-1", "aud": "client-id", "iat": time.Now().Unix(), "exp": time.Now().Add(time.Hour).Unix(), "nonce": "wrong"}},
		{name: "expired", claims: map[string]any{"iss": issuer, "sub": "subject-1", "aud": "client-id", "iat": time.Now().Add(-2 * time.Hour).Unix(), "exp": time.Now().Add(-time.Hour).Unix(), "nonce": nonce}},
		{name: "bad signature", claims: map[string]any{"iss": issuer, "sub": "subject-1", "aud": "client-id", "iat": time.Now().Unix(), "exp": time.Now().Add(time.Hour).Unix(), "nonce": nonce}, signer: otherKey},
	}
	for index, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			signer := tc.signer
			if signer == nil {
				signer = key
			}
			code := fmt.Sprintf("case-%d", index)
			tokens[code], err = signIDToken(signer, tc.claims)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := client.Exchange(context.Background(), code, nonce, verifier); err == nil {
				t.Fatal("invalid ID token was accepted")
			}
		})
	}
}

func signIDToken(key *rsa.PrivateKey, claims map[string]any) (string, error) {
	header, err := json.Marshal(map[string]string{"alg": "RS256", "kid": "test-key", "typ": "JWT"})
	if err != nil {
		return "", err
	}
	payload, err := json.Marshal(claims)
	if err != nil {
		return "", err
	}
	unsigned := base64.RawURLEncoding.EncodeToString(header) + "." + base64.RawURLEncoding.EncodeToString(payload)
	digest := sha256.Sum256([]byte(unsigned))
	signature, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, digest[:])
	if err != nil {
		return "", err
	}
	return unsigned + "." + base64.RawURLEncoding.EncodeToString(signature), nil
}

func TestOIDCLoginStateNonceAndRoleFlow(t *testing.T) {
	now := time.Now().UTC()
	idp := &fakeOIDC{identity: Identity{Subject: "sub-1", Claims: map[string]any{"roles": []any{"Viewer"}, "name": "Alice Example", "picture": "https://identity.example/avatar.png"}, Expires: now.Add(time.Hour)}}
	s := testServer(t, &fakeRepository{}, idp, func() time.Time { return now })
	login := httptest.NewRecorder()
	s.Handler().ServeHTTP(login, httptest.NewRequest(http.MethodGet, "/auth/login", nil))
	if login.Code != http.StatusFound {
		t.Fatalf("login status=%d", login.Code)
	}
	authURL, err := url.Parse(login.Header().Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	state, nonce := authURL.Query().Get("state"), authURL.Query().Get("nonce")
	if state == "" || nonce == "" || authURL.Query().Get("code_challenge") == "" {
		t.Fatalf("missing OIDC protections in %s", authURL)
	}
	var stateCookie *http.Cookie
	for _, cookie := range login.Result().Cookies() {
		if cookie.Name == stateCookieName {
			stateCookie = cookie
		}
	}
	if stateCookie == nil || !stateCookie.HttpOnly || !stateCookie.Secure || stateCookie.SameSite != http.SameSiteLaxMode {
		t.Fatalf("unsafe state cookie: %+v", stateCookie)
	}
	request := httptest.NewRequest(http.MethodGet, "/auth/callback?state="+url.QueryEscape(state)+"&code=valid-code", nil)
	request.AddCookie(stateCookie)
	callback := httptest.NewRecorder()
	s.Handler().ServeHTTP(callback, request)
	if callback.Code != http.StatusSeeOther {
		t.Fatalf("callback status=%d body=%s", callback.Code, callback.Body.String())
	}
	if idp.lastNonce != nonce || idp.lastVerifier == "" {
		t.Fatal("nonce or PKCE verifier was not checked/passed")
	}
	var sessionCookie *http.Cookie
	for _, cookie := range callback.Result().Cookies() {
		if cookie.Name == sessionCookieName {
			sessionCookie = cookie
		}
	}
	if sessionCookie == nil || !sessionCookie.HttpOnly || !sessionCookie.Secure {
		t.Fatalf("unsafe session cookie: %+v", sessionCookie)
	}
	read := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/targets", nil)
	req.AddCookie(sessionCookie)
	s.Handler().ServeHTTP(read, req)
	if read.Code != http.StatusOK {
		t.Fatalf("authenticated GET status=%d body=%s", read.Code, read.Body.String())
	}
	profile := httptest.NewRecorder()
	profileReq := httptest.NewRequest(http.MethodGet, "/api/v1/session", nil)
	profileReq.AddCookie(sessionCookie)
	s.Handler().ServeHTTP(profile, profileReq)
	profileBody := decodeEnvelope(t, profile)
	if profile.Code != http.StatusOK {
		t.Fatalf("session profile status=%d", profile.Code)
	}
	profileData := profileBody.Data.(map[string]any)
	if profileData["display_name"] != "Alice Example" || profileData["initials"] != "AE" || profileData["picture_url"] != "https://identity.example/avatar.png" || profileData["role"] != "Viewer" {
		t.Fatalf("profile=%+v", profileData)
	}
	if _, ok := profileData["sub"]; ok {
		t.Fatalf("profile exposes OIDC subject: %+v", profileData)
	}
}

func TestOIDCStateMismatchCannotCreateSession(t *testing.T) {
	idp := &fakeOIDC{identity: Identity{Subject: "sub-1", Claims: map[string]any{"roles": "Admin"}, Expires: time.Now().Add(time.Hour)}}
	s := testServer(t, &fakeRepository{}, idp, time.Now)
	login := httptest.NewRecorder()
	s.Handler().ServeHTTP(login, httptest.NewRequest(http.MethodGet, "/auth/login", nil))
	var stateCookie *http.Cookie
	for _, cookie := range login.Result().Cookies() {
		if cookie.Name == stateCookieName {
			stateCookie = cookie
		}
	}
	req := httptest.NewRequest(http.MethodGet, "/auth/callback?state=attacker&code=valid", nil)
	req.AddCookie(stateCookie)
	response := httptest.NewRecorder()
	s.Handler().ServeHTTP(response, req)
	if response.Code != http.StatusBadRequest || idp.exchangeCalls != 0 || len(s.sessions) != 0 {
		t.Fatalf("state mismatch accepted: status=%d exchanges=%d", response.Code, idp.exchangeCalls)
	}
}

func TestMissingRoleAndExpiredSessionAreDenied(t *testing.T) {
	idp := &fakeOIDC{identity: Identity{Subject: "no-role", Claims: map[string]any{"roles": "Member"}, Expires: time.Now().Add(time.Hour)}}
	s := testServer(t, &fakeRepository{}, idp, time.Now)
	login := httptest.NewRecorder()
	s.Handler().ServeHTTP(login, httptest.NewRequest(http.MethodGet, "/auth/login", nil))
	auth, _ := url.Parse(login.Header().Get("Location"))
	stateCookie := login.Result().Cookies()[0]
	req := httptest.NewRequest(http.MethodGet, "/auth/callback?state="+url.QueryEscape(auth.Query().Get("state"))+"&code=valid", nil)
	req.AddCookie(stateCookie)
	response := httptest.NewRecorder()
	s.Handler().ServeHTTP(response, req)
	if response.Code != http.StatusForbidden || len(s.sessions) != 0 {
		t.Fatalf("missing role accepted: status=%d", response.Code)
	}
	addSession(s, "expired", Viewer, time.Now().Add(-time.Second))
	response = httptest.NewRecorder()
	s.Handler().ServeHTTP(response, withSession(httptest.NewRequest(http.MethodGet, "/api/v1/targets", nil), "expired"))
	if response.Code != http.StatusUnauthorized {
		t.Fatalf("expired session status=%d", response.Code)
	}
}

func TestInvalidSnapshotIDIsRejectedBeforeRepositoryQuery(t *testing.T) {
	repo := &fakeRepository{}
	s := testServer(t, repo, &fakeOIDC{}, time.Now)
	addSession(s, "viewer", Viewer, time.Now().Add(time.Hour))
	response := serve(s, http.MethodGet, "/api/v1/snapshots/not-an-id", "viewer")
	if response.Code != http.StatusBadRequest || repo.snapshotCalls != 0 {
		t.Fatalf("status=%d queries=%d", response.Code, repo.snapshotCalls)
	}
}

func TestActionRoutesRequirePostAndConfiguredBackend(t *testing.T) {
	s := testServer(t, &fakeRepository{}, &fakeOIDC{}, time.Now)
	addSession(s, "admin", Admin, time.Now().Add(time.Hour))
	get := serve(s, http.MethodGet, "/api/v1/actions/backup", "admin")
	if get.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET action route status=%d", get.Code)
	}
	request := httptest.NewRequest(http.MethodPost, "/api/v1/actions/backup", strings.NewReader(`{"target":"volume:db","node":"node-1"}`))
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	s.Handler().ServeHTTP(response, withSession(request, "admin"))
	if response.Code != http.StatusServiceUnavailable || !strings.Contains(response.Body.String(), "ACTION_BACKEND_UNAVAILABLE") {
		t.Fatalf("POST action route status=%d body=%s", response.Code, response.Body.String())
	}
}

func TestActionPreflightAuthorizationAndAcknowledgment(t *testing.T) {
	s := testServer(t, &fakeRepository{}, &fakeOIDC{}, time.Now)
	executor := &fakeActionExecutor{}
	s.actions = executor
	addSession(s, "viewer", Viewer, time.Now().Add(time.Hour))
	addSession(s, "operator", Operator, time.Now().Add(time.Hour))
	requestBody := `{"target":"volume:db","node":"node-1"}`
	post := func(path, session, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		s.Handler().ServeHTTP(response, withSession(req, session))
		return response
	}
	if response := post("/api/v1/actions/backup/preflight", "viewer", requestBody); response.Code != http.StatusForbidden {
		t.Fatalf("Viewer preflight status=%d body=%s", response.Code, response.Body.String())
	}
	preflight := post("/api/v1/actions/backup/preflight", "operator", requestBody)
	if preflight.Code != http.StatusOK {
		t.Fatalf("preflight status=%d body=%s", preflight.Code, preflight.Body.String())
	}
	data := decodeEnvelope(t, preflight).Data.(map[string]any)
	id, _ := data["preflight_id"].(string)
	if id == "" {
		t.Fatalf("missing preflight id: %+v", data)
	}
	unconfirmed := post("/api/v1/actions/backup", "operator", `{"target":"volume:db","node":"node-1","preflight_id":"`+id+`"}`)
	if unconfirmed.Code != http.StatusBadRequest {
		t.Fatalf("unconfirmed action status=%d body=%s", unconfirmed.Code, unconfirmed.Body.String())
	}
	stale := post("/api/v1/actions/backup", "operator", `{"target":"volume:other","node":"node-1","preflight_id":"`+id+`","acknowledged":true}`)
	if stale.Code != http.StatusConflict {
		t.Fatalf("stale action status=%d body=%s", stale.Code, stale.Body.String())
	}
	preflight = post("/api/v1/actions/backup/preflight", "operator", requestBody)
	data = decodeEnvelope(t, preflight).Data.(map[string]any)
	id, _ = data["preflight_id"].(string)
	executor.revision++
	changedImpact := post("/api/v1/actions/backup", "operator", `{"target":"volume:db","node":"node-1","preflight_id":"`+id+`","acknowledged":true}`)
	if changedImpact.Code != http.StatusConflict || !strings.Contains(changedImpact.Body.String(), "PREFLIGHT_STALE") {
		t.Fatalf("changed preflight status=%d body=%s", changedImpact.Code, changedImpact.Body.String())
	}
	preflight = post("/api/v1/actions/backup/preflight", "operator", requestBody)
	data = decodeEnvelope(t, preflight).Data.(map[string]any)
	id, _ = data["preflight_id"].(string)
	completed := post("/api/v1/actions/backup", "operator", `{"target":"volume:db","node":"node-1","preflight_id":"`+id+`","acknowledged":true}`)
	if completed.Code != http.StatusOK || executor.executeCalls != 1 {
		t.Fatalf("execution status=%d calls=%d body=%s", completed.Code, executor.executeCalls, completed.Body.String())
	}
	result := decodeEnvelope(t, completed).Data.(map[string]any)
	if result["status"] != "completed" || result["run_id"] == "" {
		t.Fatalf("unexpected result: %+v", result)
	}
}

func timePtr(value time.Time) *time.Time { return &value }

type fakeActionExecutor struct {
	executeCalls int
	revision     int
	swarmNodes   []string
	swarmErr     error
}

func (f *fakeActionExecutor) Preflight(_ context.Context, _ string, request ActionRequest) (map[string]any, error) {
	return map[string]any{"target": request.Target, "node": request.Node, "revision": f.revision}, nil
}
func (f *fakeActionExecutor) Execute(_ context.Context, _ string, _ ActionRequest) (string, any, error) {
	f.executeCalls++
	return "done", nil, nil
}
func (f *fakeActionExecutor) SwarmNodes(context.Context) ([]string, error) {
	return f.swarmNodes, f.swarmErr
}

type fakeOIDC struct {
	identity                Identity
	exchangeCalls           int
	lastNonce, lastVerifier string
	err                     error
}

func (f *fakeOIDC) AuthCodeURL(state, nonce, verifier string) string {
	values := url.Values{"state": {state}, "nonce": {nonce}, "code_challenge": {verifier}, "code_challenge_method": {"S256"}}
	return "https://idp.example/authorize?" + values.Encode()
}
func (f *fakeOIDC) Exchange(_ context.Context, code, nonce, verifier string) (Identity, error) {
	f.exchangeCalls++
	f.lastNonce = nonce
	f.lastVerifier = verifier
	if code == "" || nonce == "" || verifier == "" {
		return Identity{}, errors.New("missing proof")
	}
	return f.identity, f.err
}

type fakeRepository struct {
	mu                                                             sync.Mutex
	targets                                                        []repository.TargetInfo
	snapshots                                                      map[string][]repository.SnapshotInfo
	summary                                                        RepositorySummary
	listErr, snapshotErr, summaryErr, retentionErr                 error
	retentionReasons                                               map[string][]string
	listCalls, metadataCalls, snapshotCalls, summaryCalls, idCalls int
}

func (f *fakeRepository) List(context.Context) ([]repository.TargetInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.listCalls++
	if f.listErr != nil {
		return nil, f.listErr
	}
	return append([]repository.TargetInfo(nil), f.targets...), nil
}
func (f *fakeRepository) ListMetadata(ctx context.Context) ([]repository.TargetInfo, error) {
	f.mu.Lock()
	f.metadataCalls++
	f.mu.Unlock()
	return f.List(ctx)
}
func (f *fakeRepository) Nodes(context.Context) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	seen := map[string]struct{}{}
	for _, target := range f.targets {
		if target.Node != "" {
			seen[target.Node] = struct{}{}
		}
	}
	for _, items := range f.snapshots {
		for _, item := range items {
			if item.Node != "" {
				seen[item.Node] = struct{}{}
			}
		}
	}
	result := make([]string, 0, len(seen))
	for node := range seen {
		result = append(result, node)
	}
	sort.Strings(result)
	return result, nil
}

func (f *fakeRepository) Snapshots(_ context.Context, target string) ([]repository.SnapshotInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.snapshotCalls++
	if f.snapshotErr != nil {
		return nil, f.snapshotErr
	}
	return append([]repository.SnapshotInfo(nil), f.snapshots[target]...), nil
}
func (f *fakeRepository) SnapshotMetadata(ctx context.Context, target string) ([]repository.SnapshotInfo, error) {
	return f.Snapshots(ctx, target)
}
func (f *fakeRepository) Retention(_ context.Context, target string) (map[string][]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.retentionErr != nil {
		return nil, f.retentionErr
	}
	if f.retentionReasons != nil {
		result := make(map[string][]string, len(f.retentionReasons))
		for id, reasons := range f.retentionReasons {
			result[id] = append([]string(nil), reasons...)
		}
		return result, nil
	}
	result := make(map[string][]string)
	for _, item := range f.snapshots[target] {
		result[item.ID] = nil
	}
	return result, nil
}
func (f *fakeRepository) SnapshotByID(_ context.Context, id string) (repository.SnapshotInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, items := range f.snapshots {
		for _, item := range items {
			if item.ID == id {
				return item, nil
			}
		}
	}
	return repository.SnapshotInfo{}, repository.ErrSnapshotNotFound
}
func (f *fakeRepository) RepositoryID(context.Context) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.idCalls++
	if f.summaryErr != nil {
		return "", f.summaryErr
	}
	return f.summary.ID, nil
}
func (f *fakeRepository) Summary(context.Context) (RepositorySummary, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.summaryCalls++
	if f.summaryErr != nil {
		return RepositorySummary{}, f.summaryErr
	}
	return f.summary, nil
}
