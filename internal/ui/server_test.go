package ui

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func testServer() *Server {
	return &Server{sessions: map[string]Session{}, cache: map[string]CacheEntry{}}
}

func TestRequiresAuthentication(t *testing.T) {
	s := testServer()
	r := httptest.NewRequest(http.MethodGet, "/api/v1/status", nil)
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, r)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d", w.Code)
	}
}

func TestRoleMatrix(t *testing.T) {
	if !roleAllowed(Operator, Viewer) || !roleAllowed(Admin, Viewer) || roleAllowed(Viewer, Operator) {
		t.Fatal("unexpected role matrix")
	}
	if roleAllowed(Operator, Admin) {
		t.Fatal("Operator allowed Admin")
	}
}

func TestAuthenticatedViewerCanRead(t *testing.T) {
	s := testServer()
	s.sessions["test"] = Session{Subject: "u1", Role: string(Viewer), Expires: time.Now().Add(time.Hour)}
	r := httptest.NewRequest(http.MethodGet, "/api/v1/nodes", nil)
	r.AddCookie(&http.Cookie{Name: actionCookie, Value: "test"})
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", w.Code, w.Body.String())
	}
}

func TestRoleFromClaims(t *testing.T) {
	claims := map[string]any{"roles": []any{"Viewer", "Operator"}}
	if got := roleFromClaims(claims, "roles"); got != "Operator" {
		t.Fatalf("role = %q", got)
	}
	claims["roles"] = []string{"Admin"}
	if got := roleFromClaims(claims, "roles"); got != "Admin" {
		t.Fatalf("role = %q", got)
	}
}

func TestViewerCannotWrite(t *testing.T) {
	s := testServer()
	s.sessions["test"] = Session{Subject: "u1", Role: string(Viewer), Expires: time.Now().Add(time.Hour)}
	r := httptest.NewRequest(http.MethodPost, "/api/v1/actions/backup", nil)
	r.AddCookie(&http.Cookie{Name: actionCookie, Value: "test"})
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, r)
	if w.Code != http.StatusForbidden {
		t.Fatalf("status = %d", w.Code)
	}
}
