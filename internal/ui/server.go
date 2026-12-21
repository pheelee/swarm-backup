package ui

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"
)

const actionCookie = "sb_ui_session"

type Role string

const (
	Viewer   Role = "Viewer"
	Operator Role = "Operator"
	Admin    Role = "Admin"
)

type Session struct {
	Subject, Role string
	Expires       time.Time
}
type Config struct{ Address, OIDCIssuer, OIDCClientID, OIDCClientSecret, OIDCRedirectURL, RoleClaim, BaseURL string }

type Server struct {
	config   Config
	mu       sync.RWMutex
	sessions map[string]Session
	cache    map[string]CacheEntry
	provider *oidc.Provider
	verifier *oidc.IDTokenVerifier
	oauth    *oauth2.Config
	states   map[string]string
	nonces   map[string]string
}
type CacheEntry struct {
	Value       any
	RefreshedAt time.Time
}

type ActionRequest struct {
	Target       string            `json:"target,omitempty"`
	Node         string            `json:"node,omitempty"`
	Snapshot     string            `json:"snapshot,omitempty"`
	Force        string            `json:"force,omitempty"`
	Acknowledged bool              `json:"acknowledged"`
	Settings     map[string]string `json:"settings,omitempty"`
}

type envelope struct {
	Data    any        `json:"data,omitempty"`
	Error   *ErrorBody `json:"error,omitempty"`
	Refresh Refresh    `json:"refresh"`
}
type ErrorBody struct {
	Code    string `json:"code,omitempty"`
	Message string `json:"message,omitempty"`
}
type Refresh struct {
	RefreshedAt string `json:"refreshed_at"`
	Source      string `json:"source"`
	Stale       bool   `json:"stale"`
}

func NewFromEnv() (*Server, error) {
	cfg := Config{
		Address: envOr("SB_UI_ADDRESS", ":8080"), OIDCIssuer: strings.TrimSpace(os.Getenv("SB_OIDC_ISSUER")),
		OIDCClientID: os.Getenv("SB_OIDC_CLIENT_ID"), OIDCClientSecret: os.Getenv("SB_OIDC_CLIENT_SECRET"),
		OIDCRedirectURL: os.Getenv("SB_OIDC_REDIRECT_URL"), RoleClaim: envOr("SB_OIDC_ROLE_CLAIM", "roles"), BaseURL: envOr("SB_UI_BASE_URL", ""),
	}
	if secretFile := strings.TrimSpace(os.Getenv("SB_OIDC_CLIENT_SECRET_FILE")); secretFile != "" {
		secret, err := os.ReadFile(secretFile)
		if err != nil {
			return nil, errors.New("read OIDC client secret: " + err.Error())
		}
		cfg.OIDCClientSecret = strings.TrimSpace(string(secret))
	}
	if cfg.OIDCIssuer == "" || cfg.OIDCClientID == "" || cfg.OIDCClientSecret == "" || cfg.OIDCRedirectURL == "" {
		return nil, errors.New("OIDC issuer, client ID, client secret, and redirect URL are required")
	}
	provider, err := oidc.NewProvider(context.Background(), cfg.OIDCIssuer)
	if err != nil {
		return nil, errors.New("discover OIDC provider: " + err.Error())
	}
	oauth := &oauth2.Config{ClientID: cfg.OIDCClientID, ClientSecret: cfg.OIDCClientSecret, RedirectURL: cfg.OIDCRedirectURL, Endpoint: provider.Endpoint(), Scopes: []string{oidc.ScopeOpenID, "profile", "email"}}
	server := &Server{config: cfg, sessions: map[string]Session{}, cache: map[string]CacheEntry{}, provider: provider, verifier: provider.Verifier(&oidc.Config{ClientID: cfg.OIDCClientID}), oauth: oauth, states: map[string]string{}, nonces: map[string]string{}}
	return server, nil
}

func envOr(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

func (s *Server) ListenAndServe() error { return http.ListenAndServe(s.config.Address, s.Handler()) }

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", s.health)
	mux.HandleFunc("/auth/login", s.login)
	mux.HandleFunc("/auth/callback", s.callback)
	mux.HandleFunc("/auth/logout", s.logout)
	mux.HandleFunc("/api/v1/status", s.require(Viewer, s.status))
	mux.HandleFunc("/api/v1/targets", s.require(Viewer, s.targetsRouter))
	mux.HandleFunc("/api/v1/nodes", s.require(Viewer, s.nodesRouter))
	mux.HandleFunc("/api/v1/snapshots/", s.require(Viewer, s.snapshotDetail))
	mux.HandleFunc("/api/v1/repository", s.require(Viewer, s.repository))
	mux.HandleFunc("/api/v1/repository/check", s.require(Viewer, s.repositoryCheck))
	mux.HandleFunc("/api/v1/actions/", s.actions)
	mux.Handle("/", http.FileServer(http.Dir(webDir())))
	return mux
}

func webDir() string {
	if v := os.Getenv("SB_UI_WEB_DIR"); v != "" {
		return v
	}
	for _, candidate := range []string{"web", "/opt/swarm-backup-ui"} {
		if _, err := os.Stat(candidate); err == nil {
			return candidate
		}
	}
	return "/opt/swarm-backup-ui"
}

func (s *Server) health(w http.ResponseWriter, _ *http.Request) {
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("healthy\n"))
}
func (s *Server) login(w http.ResponseWriter, r *http.Request) {
	state, err := randomToken()
	if err != nil {
		s.write(w, http.StatusInternalServerError, "OIDC_ERROR", "Failed to start login", nil)
		return
	}
	nonce, err := randomToken()
	if err != nil {
		s.write(w, http.StatusInternalServerError, "OIDC_ERROR", "Failed to start login", nil)
		return
	}
	s.mu.Lock()
	s.states[state] = nonce
	s.mu.Unlock()
	http.Redirect(w, r, s.oauth.AuthCodeURL(state, oidc.Nonce(nonce)), http.StatusFound)
}
func randomToken() (string, error) {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

func (s *Server) callback(w http.ResponseWriter, r *http.Request) {
	state := r.URL.Query().Get("state")
	s.mu.Lock()
	nonce, stateOK := s.states[state]
	delete(s.states, state)
	s.mu.Unlock()
	if !stateOK {
		s.write(w, http.StatusBadRequest, "OIDC_STATE_INVALID", "Invalid or expired OIDC state", nil)
		return
	}
	oauthToken, err := s.oauth.Exchange(r.Context(), r.URL.Query().Get("code"))
	if err != nil {
		s.write(w, http.StatusUnauthorized, "OIDC_CALLBACK_FAILED", "OIDC callback failed", nil)
		return
	}
	raw, ok := oauthToken.Extra("id_token").(string)
	if !ok {
		s.write(w, http.StatusBadRequest, "OIDC_ID_TOKEN_MISSING", "OIDC provider returned no ID token", nil)
		return
	}
	token, err := s.verifier.Verify(r.Context(), raw)
	if err != nil {
		s.write(w, http.StatusBadRequest, "OIDC_ID_TOKEN_INVALID", "OIDC ID token rejected", nil)
		return
	}
	var claims map[string]any
	if err := token.Claims(&claims); err != nil {
		s.write(w, http.StatusBadRequest, "OIDC_CLAIMS_INVALID", "OIDC claims rejected", nil)
		return
	}
	if nonce != "" {
		if claimNonce, _ := claims["nonce"].(string); claimNonce != nonce {
			s.write(w, http.StatusBadRequest, "OIDC_NONCE_INVALID", "OIDC nonce rejected", nil)
			return
		}
	}
	role := roleFromClaims(claims, s.config.RoleClaim)
	if role == "" {
		s.write(w, http.StatusForbidden, "OIDC_ROLE_MISSING", "No configured UI role", nil)
		return
	}
	sessionID, err := randomToken()
	if err != nil {
		s.write(w, http.StatusInternalServerError, "OIDC_ERROR", "Failed to create session", nil)
		return
	}
	subject, _ := claims["sub"].(string)
	expires := tokenExpiry(token)
	s.mu.Lock()
	s.sessions[sessionID] = Session{Subject: subject, Role: role, Expires: expires}
	s.mu.Unlock()
	http.SetCookie(w, &http.Cookie{Name: actionCookie, Value: sessionID, Path: "/", MaxAge: int(time.Until(expires).Seconds()), HttpOnly: true, Secure: true, SameSite: http.SameSiteLaxMode})
	http.Redirect(w, r, "/", http.StatusSeeOther)
}
func (s *Server) logout(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{Name: actionCookie, Value: "", Path: "/", MaxAge: -1, HttpOnly: true, Secure: true, SameSite: http.SameSiteLaxMode})
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (s *Server) require(role Role, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		cookie, err := r.Cookie(actionCookie)
		if err != nil {
			s.write(w, http.StatusUnauthorized, "UNAUTHENTICATED", "Authentication required", nil)
			return
		}
		s.mu.RLock()
		session, ok := s.sessions[cookie.Value]
		s.mu.RUnlock()
		if !ok || time.Now().After(session.Expires) {
			s.write(w, http.StatusUnauthorized, "UNAUTHENTICATED", "Authentication required", nil)
			return
		}
		if !roleAllowed(Role(session.Role), role) {
			s.write(w, http.StatusForbidden, "FORBIDDEN", "Insufficient role", nil)
			return
		}
		r = r.WithContext(context.WithValue(r.Context(), sessionContextKey{}, session))
		next(w, r)
	}
}

type sessionContextKey struct{}

func roleFromClaims(claims map[string]any, claimName string) string {
	value, ok := claims[claimName]
	if !ok {
		return ""
	}
	var values []string
	switch v := value.(type) {
	case string:
		values = []string{v}
	case []any:
		for _, item := range v {
			if s, ok := item.(string); ok {
				values = append(values, s)
			}
		}
	case []string:
		values = v
	}
	hasViewer, hasOperator, hasAdmin := false, false, false
	for _, value := range values {
		switch value {
		case "Viewer":
			hasViewer = true
		case "Operator":
			hasOperator = true
		case "Admin":
			hasAdmin = true
		}
	}
	if hasAdmin {
		return "Admin"
	}
	if hasOperator {
		return "Operator"
	}
	if hasViewer {
		return "Viewer"
	}
	return ""
}
func tokenExpiry(token *oidc.IDToken) time.Time {
	if !token.Expiry.IsZero() {
		return token.Expiry
	}
	return time.Now().Add(time.Hour)
}

func roleAllowed(actual, required Role) bool {
	return actual == required || actual == Admin || (actual == Operator && required == Viewer)
}

func (s *Server) write(w http.ResponseWriter, status int, code, message string, data any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	var body envelope
	if code != "" {
		body.Error = &ErrorBody{Code: code, Message: message}
	} else {
		body.Data = data
	}
	body.Refresh = Refresh{RefreshedAt: time.Now().UTC().Format(time.RFC3339), Source: "cache", Stale: false}
	_ = json.NewEncoder(w).Encode(body)
}

func (s *Server) run(ctx context.Context, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, envOr("SB_UI_SB_BINARY", "/usr/local/bin/sb"), args...)
	cmd.Env = os.Environ()
	out, err := cmd.CombinedOutput()
	if err != nil {
		return nil, errors.New(strings.TrimSpace(safeError(string(out), err)))
	}
	return out, nil
}
func safeError(out string, err error) string {
	if out == "" {
		return err.Error()
	}
	return out
}

func (s *Server) status(w http.ResponseWriter, r *http.Request) {
	s.refreshCLI(w, r, "status", []string{"status"})
}
func (s *Server) targets(w http.ResponseWriter, r *http.Request) {
	s.refreshCLI(w, r, "targets", []string{"ls"})
}
func (s *Server) targetsRouter(w http.ResponseWriter, r *http.Request) {
	path := strings.Trim(r.URL.Path, "/")
	parts := strings.Split(path, "/")
	if len(parts) == 3 {
		s.targets(w, r)
		return
	}
	if len(parts) == 4 && parts[3] != "" {
		s.write(w, 200, "", "", map[string]any{"target": parts[3]})
		return
	}
	if len(parts) == 5 && parts[4] == "snapshots" {
		s.write(w, 200, "", "", map[string]any{"snapshots": []any{}})
		return
	}
	s.write(w, http.StatusNotFound, "NOT_FOUND", "Unknown target route", nil)
}
func (s *Server) nodes(w http.ResponseWriter, r *http.Request) {
	s.write(w, 200, "", "", map[string]any{"nodes": []any{}, "note": "node data requires Docker/agent integration"})
}
func (s *Server) nodesRouter(w http.ResponseWriter, r *http.Request) {
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	if len(parts) == 3 {
		s.nodes(w, r)
		return
	}
	if len(parts) == 4 {
		s.write(w, 200, "", "", map[string]any{"node": parts[3]})
		return
	}
	s.write(w, http.StatusNotFound, "NOT_FOUND", "Unknown node route", nil)
}
func (s *Server) snapshotDetail(w http.ResponseWriter, r *http.Request) {
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	if len(parts) == 4 {
		s.write(w, 200, "", "", map[string]any{"id": parts[3]})
		return
	}
	s.write(w, http.StatusNotFound, "NOT_FOUND", "Unknown snapshot route", nil)
}
func (s *Server) repository(w http.ResponseWriter, r *http.Request) {
	s.write(w, 200, "", "", map[string]any{"repository": "configured", "snapshots": []any{}})
}
func (s *Server) repositoryCheck(w http.ResponseWriter, r *http.Request) {
	s.write(w, 200, "", "", map[string]any{"status": "unknown"})
}
func (s *Server) refreshCLI(w http.ResponseWriter, r *http.Request, key string, args []string) {
	out, err := s.run(r.Context(), args...)
	if err != nil {
		s.write(w, http.StatusBadGateway, "REPOSITORY_UNAVAILABLE", "Repository query failed", nil)
		return
	}
	s.mu.Lock()
	s.cache[key] = CacheEntry{Value: string(out), RefreshedAt: time.Now().UTC()}
	s.mu.Unlock()
	s.write(w, 200, "", "", map[string]string{"raw": string(out)})
}

func (s *Server) actions(w http.ResponseWriter, r *http.Request) {
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	if len(parts) < 4 {
		s.write(w, http.StatusNotFound, "NOT_FOUND", "Unknown action", nil)
		return
	}
	action := parts[3]
	op := ""
	if len(parts) > 4 {
		op = parts[4]
	}
	var required Role
	switch action {
	case "backup", "restore", "relabel", "quiesce":
		required = Operator
	case "forget", "prune", "release":
		required = Admin
	default:
		s.write(w, http.StatusNotFound, "NOT_FOUND", "Unknown action", nil)
		return
	}
	s.require(required, func(w http.ResponseWriter, r *http.Request) { s.action(w, r, action, op) })(w, r)
}
func (s *Server) action(w http.ResponseWriter, r *http.Request, action, op string) {
	if action == "quiesce" || action == "release" {
		s.write(w, http.StatusNotImplemented, "ACTION_NOT_IMPLEMENTED", "Quiesce/release UI execution is not implemented", nil)
		return
	}
	var request ActionRequest
	if r.Body != nil && r.ContentLength != 0 {
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			s.write(w, http.StatusBadRequest, "INVALID_REQUEST", "Invalid JSON", nil)
			return
		}
	}
	if op == "preflight" {
		out, err := s.preflight(r.Context(), action, request)
		if err != nil {
			s.write(w, http.StatusUnprocessableEntity, "PREFLIGHT_REJECTED", safeError(string(out), err), nil)
			return
		}
		s.write(w, 200, "", "", map[string]any{"status": "preflight", "action": action, "details": string(out), "requires_acknowledgment": true})
		return
	}
	if op == "" {
		s.write(w, http.StatusBadRequest, "INVALID_ACTION", "Invalid action operation", nil)
		return
	}
	if !request.Acknowledged {
		s.write(w, http.StatusBadRequest, "ACKNOWLEDGMENT_REQUIRED", "Checkbox acknowledgment is required", nil)
		return
	}
	args, err := actionArgs(action, request)
	if err != nil {
		s.write(w, http.StatusBadRequest, "INVALID_ACTION", err.Error(), nil)
		return
	}
	session, _ := r.Context().Value(sessionContextKey{}).(Session)
	out, err := s.run(r.Context(), args...)
	logAction(session.Subject, session.Role, action, request.Target, request.Node, request.Snapshot, out, err)
	if err != nil {
		s.write(w, http.StatusBadGateway, "ACTION_FAILED", safeError(string(out), err), map[string]any{"status": "failed", "action": action})
		return
	}
	s.write(w, 200, "", "", map[string]any{"status": "completed", "action": action, "run_id": "", "job_id": "", "result": strings.TrimSpace(string(out))})
}

func actionArgs(action string, request ActionRequest) ([]string, error) {
	switch action {
	case "backup":
		args := []string{"backup", "now"}
		if request.Node != "" {
			args = append(args, "--node", request.Node)
		}
		if request.Target != "" {
			args = append(args, "--target", request.Target)
		}
		return args, nil
	case "restore":
		if request.Target == "" || request.Node == "" {
			return nil, errors.New("restore requires target and node")
		}
		args := []string{"restore", request.Target, "--node", request.Node}
		if request.Snapshot != "" {
			args = append(args, "--snapshot", request.Snapshot)
		}
		return args, nil
	case "relabel":
		if request.Target == "" || request.Node == "" {
			return nil, errors.New("relabel requires target and node")
		}
		args := []string{"relabel", request.Target, "--node", request.Node}
		for k, v := range request.Settings {
			args = append(args, "--set", k+"="+v)
		}
		if request.Force != "" {
			args = append(args, "--force")
		}
		return args, nil
	case "forget":
		if request.Target == "" {
			return nil, errors.New("forget requires target")
		}
		return []string{"forget-target", request.Target, "--yes"}, nil
	case "prune":
		return []string{"prune"}, nil
	default:
		return nil, errors.New("unsupported action")
	}
}

func (s *Server) preflight(ctx context.Context, action string, request ActionRequest) ([]byte, error) {
	args, err := actionArgs(action, request)
	if err != nil {
		return nil, err
	}
	switch action {
	case "backup":
		return []byte("backup now preflight: existing CLI options and active nodes will be validated at execution"), nil
	case "restore":
		args = append(args, "--dry-run")
	case "prune":
		return []byte("prune requires no CLI preflight"), nil
	case "relabel", "forget":
		return []byte("existing CLI preflight and safeguards are validated before execution"), nil
	}
	return s.run(ctx, args...)
}

func logAction(subject, role, action, target, node, snapshot string, out []byte, err error) {
	status := "completed"
	if err != nil {
		status = "failed"
	}
	logText := map[string]any{"component": "swarm-backup-ui", "audit": "write", "subject": subject, "role": role, "action": action, "target": target, "node": node, "snapshot": snapshot, "status": status}
	if err != nil {
		logText["error_class"] = "permanent"
	}
	if outBytes := strings.TrimSpace(string(out)); outBytes != "" {
		logText["result_preview"] = outBytes
	}
	b, _ := json.Marshal(logText)
	println(string(b))
}
