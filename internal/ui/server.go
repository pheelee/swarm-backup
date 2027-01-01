package ui

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/pheelee/swarm-backup/internal/checkstatus"
	"github.com/pheelee/swarm-backup/internal/config"
	"github.com/pheelee/swarm-backup/internal/failure"
	pb "github.com/pheelee/swarm-backup/internal/gen/swarmbackup/v1"
	"github.com/pheelee/swarm-backup/internal/repository"
	"github.com/pheelee/swarm-backup/internal/snapshot"
	"github.com/pheelee/swarm-backup/web"
	"golang.org/x/oauth2"
)

const (
	sessionCookieName = "sb_ui_session"
	stateCookieName   = "sb_ui_oidc_state"
	flowLifetime      = 10 * time.Minute
	maxSessions       = 4096
	maxOIDCFlows      = 1024
	defaultCacheTTL   = 5 * time.Minute
	defaultCacheItems = 64
)

type Role string

const (
	Viewer   Role = "Viewer"
	Operator Role = "Operator"
	Admin    Role = "Admin"
)

type Session struct {
	Subject     string
	DisplayName string
	AvatarURL   string
	Initials    string
	Role        Role
	Expires     time.Time
}

type Config struct {
	Address         string
	OIDCIssuer      string
	OIDCClientID    string
	OIDCRedirectURL string
	RoleClaim       string
	CacheTTL        time.Duration
	MaxCacheEntries int
	CookieSecure    bool
	CheckStatusPath string
}

type Identity struct {
	Subject string
	Claims  map[string]any
	Expires time.Time
}

type OIDCClient interface {
	AuthCodeURL(state, nonce, pkceVerifier string) string
	Exchange(context.Context, string, string, string) (Identity, error)
}

type oidcClient struct {
	provider *oidc.Provider
	oauth    *oauth2.Config
}

func (c *oidcClient) AuthCodeURL(state, nonce, pkceVerifier string) string {
	return c.oauth.AuthCodeURL(state, oidc.Nonce(nonce), oauth2.S256ChallengeOption(pkceVerifier))
}

func (c *oidcClient) Exchange(ctx context.Context, code, nonce, pkceVerifier string) (Identity, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	token, err := c.oauth.Exchange(ctx, code, oauth2.VerifierOption(pkceVerifier))
	if err != nil {
		return Identity{}, err
	}
	raw, ok := token.Extra("id_token").(string)
	if !ok || raw == "" {
		return Identity{}, errors.New("OIDC response is missing an ID token")
	}
	verifier := c.provider.Verifier(&oidc.Config{ClientID: c.oauth.ClientID})
	idToken, err := verifier.Verify(ctx, raw)
	if err != nil {
		return Identity{}, err
	}
	var claims map[string]any
	if err := idToken.Claims(&claims); err != nil {
		return Identity{}, err
	}
	claimNonce, _ := claims["nonce"].(string)
	if nonce == "" || claimNonce == "" || subtle.ConstantTimeCompare([]byte(nonce), []byte(claimNonce)) != 1 {
		return Identity{}, errors.New("OIDC nonce validation failed")
	}
	subject, _ := claims["sub"].(string)
	if subject == "" {
		return Identity{}, errors.New("OIDC ID token has no subject")
	}
	return Identity{Subject: subject, Claims: claims, Expires: idToken.Expiry}, nil
}

type Refresh struct {
	RefreshedAt string `json:"refreshed_at"`
	Source      string `json:"source"`
	Stale       bool   `json:"stale"`
}

type ErrorBody struct {
	Code    string         `json:"code"`
	Message string         `json:"message"`
	Details map[string]any `json:"details"`
}

type envelope struct {
	Data    any        `json:"data"`
	Error   *ErrorBody `json:"error"`
	Refresh Refresh    `json:"refresh"`
}

type CacheEntry struct {
	Value       any
	RefreshedAt time.Time
	LastAccess  time.Time
}

type loginFlow struct {
	nonce   string
	pkce    string
	expires time.Time
}

type sessionContextKey struct{}

type Server struct {
	config          Config
	repo            ReadRepository
	oidc            OIDCClient
	actions         ActionExecutor
	live            LiveControl
	now             func() time.Time
	checkStatusPath string

	sessionMu sync.Mutex
	sessions  map[string]Session
	flows     map[string]loginFlow

	cacheMu sync.Mutex
	cache   map[string]CacheEntry

	actionMu    sync.Mutex
	preflights  map[string]pendingPreflight
	actionSlots chan struct{}
}

func NewFromEnv() (*Server, error) {
	if err := config.LoadEnvironmentFileFromEnv(); err != nil {
		return nil, fmt.Errorf("load UI configuration: %w", err)
	}
	appConfig, err := config.FromEnv()
	if err != nil {
		return nil, fmt.Errorf("parse UI repository configuration: %w", err)
	}
	if err := appConfig.RequireRepository(); err != nil {
		return nil, err
	}

	uiConfig := Config{
		Address:         envOr("SB_UI_ADDRESS", ":8080"),
		OIDCIssuer:      strings.TrimSpace(os.Getenv("SB_OIDC_ISSUER")),
		OIDCClientID:    strings.TrimSpace(os.Getenv("SB_OIDC_CLIENT_ID")),
		OIDCRedirectURL: strings.TrimSpace(os.Getenv("SB_OIDC_REDIRECT_URL")),
		RoleClaim:       envOr("SB_OIDC_ROLE_CLAIM", "roles"),
		CacheTTL:        defaultCacheTTL,
		MaxCacheEntries: defaultCacheItems,
		CookieSecure:    true,
		CheckStatusPath: envOr("SB_CHECK_STATUS_FILE", checkstatus.DefaultPath),
	}
	secretValue, hasSecretValue := os.LookupEnv("SB_OIDC_CLIENT_SECRET")
	clientSecret, err := resolveOIDCClientSecret(secretValue, hasSecretValue, os.Getenv("SB_OIDC_CLIENT_SECRET_FILE"), os.ReadFile)
	if err != nil {
		return nil, err
	}
	if uiConfig.OIDCIssuer == "" || uiConfig.OIDCClientID == "" || uiConfig.OIDCRedirectURL == "" {
		return nil, errors.New("OIDC issuer, client ID, and redirect URL are required")
	}
	if err := validateOIDCURL(uiConfig.OIDCIssuer, false); err != nil {
		return nil, errors.New("OIDC issuer must be an absolute HTTPS URL")
	}
	if err := validateOIDCURL(uiConfig.OIDCRedirectURL, true); err != nil {
		return nil, errors.New("OIDC redirect URL must be an absolute HTTPS URL")
	}

	providerCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	provider, err := oidc.NewProvider(providerCtx, uiConfig.OIDCIssuer)
	if err != nil {
		return nil, errors.New("discover configured OIDC provider")
	}
	oauth := &oauth2.Config{
		ClientID:     uiConfig.OIDCClientID,
		ClientSecret: clientSecret,
		RedirectURL:  uiConfig.OIDCRedirectURL,
		Endpoint:     provider.Endpoint(),
		Scopes:       []string{oidc.ScopeOpenID, "profile", "email"},
	}
	reader, err := newReadRepository(appConfig)
	if err != nil {
		return nil, err
	}
	server, err := newServer(uiConfig, reader, &oidcClient{provider: provider, oauth: oauth}, time.Now)
	if err != nil {
		return nil, err
	}
	server.actions = newCLIActionExecutor(envOr("SB_UI_SB_BINARY", "/usr/local/bin/sb"), reader)
	return server, nil
}

func resolveOIDCClientSecret(value string, hasValue bool, path string, readFile func(string) ([]byte, error)) (string, error) {
	path = strings.TrimSpace(path)
	if hasValue {
		if path != "" {
			return "", errors.New("set only one of SB_OIDC_CLIENT_SECRET and SB_OIDC_CLIENT_SECRET_FILE")
		}
		if value == "" {
			return "", errors.New("OIDC client secret is empty")
		}
		return value, nil
	}
	if path == "" {
		path = "/run/secrets/sb_oidc_client_secret"
	}
	secretBytes, err := readFile(path)
	if err != nil {
		return "", errors.New("read OIDC client secret from configured secret file")
	}
	secret := strings.TrimSuffix(strings.TrimSuffix(string(secretBytes), "\n"), "\r")
	if secret == "" {
		return "", errors.New("OIDC client secret is empty")
	}
	return secret, nil
}

func validateOIDCURL(value string, allowLoopbackHTTP bool) error {
	parsed, err := url.Parse(value)
	if err != nil || !parsed.IsAbs() || parsed.Host == "" || parsed.User != nil || parsed.Fragment != "" || parsed.RawQuery != "" {
		return errors.New("invalid OIDC URL")
	}
	if parsed.Scheme == "https" {
		return nil
	}
	if allowLoopbackHTTP && parsed.Scheme == "http" {
		host := parsed.Hostname()
		if host == "localhost" {
			return nil
		}
		if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
			return nil
		}
	}
	return errors.New("OIDC URL must use HTTPS")
}

// NewServer constructs a Web UI server with explicit dependencies.
func NewServer(cfg Config, reader ReadRepository, oidcFlow OIDCClient, now func() time.Time) (*Server, error) {
	return newServer(cfg, reader, oidcFlow, now)
}

func newServer(cfg Config, reader ReadRepository, oidcFlow OIDCClient, now func() time.Time) (*Server, error) {
	if reader == nil {
		return nil, errors.New("read-only repository is required")
	}
	if oidcFlow == nil {
		return nil, errors.New("OIDC client is required")
	}
	if cfg.Address == "" {
		cfg.Address = ":8080"
	}
	if cfg.RoleClaim == "" {
		cfg.RoleClaim = "roles"
	}
	if cfg.CacheTTL <= 0 {
		cfg.CacheTTL = defaultCacheTTL
	}
	if cfg.MaxCacheEntries <= 0 {
		cfg.MaxCacheEntries = defaultCacheItems
	}
	if cfg.CheckStatusPath == "" {
		cfg.CheckStatusPath = checkstatus.DefaultPath
	}
	if now == nil {
		now = time.Now
	}
	return &Server{config: cfg, repo: reader, oidc: oidcFlow, now: now, checkStatusPath: cfg.CheckStatusPath, sessions: make(map[string]Session), flows: make(map[string]loginFlow), cache: make(map[string]CacheEntry), preflights: make(map[string]pendingPreflight), actionSlots: make(chan struct{}, 2)}, nil
}

func envOr(key, fallback string) string {
	if value := strings.TrimSpace(os.Getenv(key)); value != "" {
		return value
	}
	return fallback
}

func (s *Server) ListenAndServe() error {
	server := &http.Server{Addr: s.config.Address, Handler: s.Handler(), ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 90 * time.Second}
	return server.ListenAndServe()
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", s.health)
	mux.HandleFunc("/auth/login", s.login)
	mux.HandleFunc("/auth/callback", s.callback)
	mux.HandleFunc("/auth/logout", s.logout)
	mux.HandleFunc("/api/v1/session", s.requireViewer(s.sessionInfo))
	mux.HandleFunc("/api/v1/status", s.requireViewer(s.status))
	mux.HandleFunc("/api/v1/targets", s.requireViewer(s.targets))
	mux.HandleFunc("/api/v1/targets/", s.requireViewer(s.targetRoute))
	mux.HandleFunc("/api/v1/snapshots/", s.requireViewer(s.snapshotRoute))
	mux.HandleFunc("/api/v1/nodes", s.requireViewer(s.nodes))
	mux.HandleFunc("/api/v1/swarm/nodes", s.requireViewer(s.swarmNodes))
	mux.HandleFunc("/api/v1/nodes/", s.requireViewer(s.nodeRoute))
	mux.HandleFunc("/api/v1/leases", s.requireViewer(s.leasesRoute))
	mux.HandleFunc("/api/v1/operations/", s.requireViewer(s.operationRoute))
	mux.HandleFunc("/api/v1/repository", s.requireViewer(s.repositorySummary))
	mux.HandleFunc("/api/v1/repository/check", s.requireViewer(s.repositoryCheck))
	mux.HandleFunc("/api/v1/actions/", s.actionRoute)
	mux.HandleFunc("/api/v1/", s.apiNotFound)
	mux.HandleFunc("/", s.frontend)
	return securityHeaders(mux)
}

func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; img-src 'self' https:; base-uri 'self'; frame-ancestors 'none'; form-action 'self'; object-src 'none'")
		next.ServeHTTP(w, r)
	})
}

func (s *Server) health(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("healthy\n"))
}

func (s *Server) login(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		s.writeError(w, http.StatusMethodNotAllowed, "METHOD_NOT_ALLOWED", "Method not allowed", Refresh{})
		return
	}
	state, err := randomToken()
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, "OIDC_ERROR", "Unable to start login", Refresh{})
		return
	}
	nonce, err := randomToken()
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, "OIDC_ERROR", "Unable to start login", Refresh{})
		return
	}
	pkce, err := randomToken()
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, "OIDC_ERROR", "Unable to start login", Refresh{})
		return
	}
	now := s.now()
	s.sessionMu.Lock()
	s.purgeFlowsLocked(now)
	if len(s.flows) >= maxOIDCFlows {
		s.sessionMu.Unlock()
		s.writeError(w, http.StatusServiceUnavailable, "LOGIN_CAPACITY", "Login is temporarily unavailable", Refresh{})
		return
	}
	s.flows[state] = loginFlow{nonce: nonce, pkce: pkce, expires: now.Add(flowLifetime)}
	s.sessionMu.Unlock()
	http.SetCookie(w, &http.Cookie{Name: stateCookieName, Value: state, Path: "/auth/callback", MaxAge: int(flowLifetime.Seconds()), HttpOnly: true, Secure: s.config.CookieSecure, SameSite: http.SameSiteLaxMode})
	http.Redirect(w, r, s.oidc.AuthCodeURL(state, nonce, pkce), http.StatusFound)
}

func (s *Server) callback(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		s.writeError(w, http.StatusMethodNotAllowed, "METHOD_NOT_ALLOWED", "Method not allowed", Refresh{})
		return
	}
	state := r.URL.Query().Get("state")
	stateCookie, cookieErr := r.Cookie(stateCookieName)
	clearCookie(w, stateCookieName, "/auth/callback", s.config.CookieSecure)
	if cookieErr != nil || state == "" || subtle.ConstantTimeCompare([]byte(state), []byte(stateCookie.Value)) != 1 {
		s.writeError(w, http.StatusBadRequest, "OIDC_STATE_INVALID", "Login state is invalid or expired", Refresh{})
		return
	}
	s.sessionMu.Lock()
	flow, found := s.flows[state]
	delete(s.flows, state)
	s.sessionMu.Unlock()
	if !found || !s.now().Before(flow.expires) {
		s.writeError(w, http.StatusBadRequest, "OIDC_STATE_INVALID", "Login state is invalid or expired", Refresh{})
		return
	}
	if providerErr := r.URL.Query().Get("error"); providerErr != "" {
		s.writeError(w, http.StatusUnauthorized, "OIDC_LOGIN_FAILED", "Identity provider rejected login", Refresh{})
		return
	}
	identity, err := s.oidc.Exchange(r.Context(), r.URL.Query().Get("code"), flow.nonce, flow.pkce)
	if err != nil || identity.Subject == "" || !identity.Expires.After(s.now()) {
		s.writeError(w, http.StatusUnauthorized, "OIDC_TOKEN_INVALID", "Identity token was rejected", Refresh{})
		return
	}
	role := roleFromClaims(identity.Claims, s.config.RoleClaim)
	if role == "" {
		s.writeError(w, http.StatusForbidden, "OIDC_ROLE_MISSING", "No configured UI role was present", Refresh{})
		return
	}
	sessionID, err := randomToken()
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, "SESSION_ERROR", "Unable to create a session", Refresh{})
		return
	}
	s.sessionMu.Lock()
	s.purgeSessionsLocked(s.now())
	if len(s.sessions) >= maxSessions {
		s.evictEarliestSessionLocked()
	}
	displayName := identityDisplayName(identity.Claims, identity.Subject)
	s.sessions[sessionID] = Session{Subject: identity.Subject, DisplayName: displayName, AvatarURL: validatedPictureURL(identity.Claims), Initials: initials(displayName), Role: role, Expires: identity.Expires}
	s.sessionMu.Unlock()
	maxAge := int(identity.Expires.Sub(s.now()).Seconds())
	if maxAge < 1 {
		maxAge = 1
	}
	http.SetCookie(w, &http.Cookie{Name: sessionCookieName, Value: sessionID, Path: "/", MaxAge: maxAge, HttpOnly: true, Secure: s.config.CookieSecure, SameSite: http.SameSiteLaxMode})
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (s *Server) logout(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		s.writeError(w, http.StatusMethodNotAllowed, "METHOD_NOT_ALLOWED", "Use POST to log out", Refresh{})
		return
	}
	if cookie, err := r.Cookie(sessionCookieName); err == nil {
		s.sessionMu.Lock()
		delete(s.sessions, cookie.Value)
		s.sessionMu.Unlock()
	}
	clearCookie(w, sessionCookieName, "/", s.config.CookieSecure)
	if strings.Contains(r.Header.Get("Accept"), "application/json") {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	http.Redirect(w, r, "/auth/login", http.StatusSeeOther)
}

func clearCookie(w http.ResponseWriter, name, path string, secure bool) {
	http.SetCookie(w, &http.Cookie{Name: name, Value: "", Path: path, MaxAge: -1, HttpOnly: true, Secure: secure, SameSite: http.SameSiteLaxMode})
}

func (s *Server) purgeFlowsLocked(now time.Time) {
	for state, flow := range s.flows {
		if !now.Before(flow.expires) {
			delete(s.flows, state)
		}
	}
}
func (s *Server) purgeSessionsLocked(now time.Time) {
	for id, session := range s.sessions {
		if !now.Before(session.Expires) {
			delete(s.sessions, id)
		}
	}
}
func (s *Server) evictEarliestSessionLocked() {
	var oldestID string
	var oldest time.Time
	for id, session := range s.sessions {
		if oldestID == "" || session.Expires.Before(oldest) {
			oldestID, oldest = id, session.Expires
		}
	}
	if oldestID != "" {
		delete(s.sessions, oldestID)
	}
}

func (s *Server) requireViewer(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			s.writeError(w, http.StatusMethodNotAllowed, "METHOD_NOT_ALLOWED", "Read-only endpoint", Refresh{})
			return
		}
		session, ok := s.session(r)
		if !ok {
			s.writeError(w, http.StatusUnauthorized, "UNAUTHENTICATED", "Authentication required", Refresh{})
			return
		}
		if !roleAllowed(session.Role, Viewer) {
			s.writeError(w, http.StatusForbidden, "FORBIDDEN", "Insufficient role", Refresh{})
			return
		}
		next(w, r.WithContext(context.WithValue(r.Context(), sessionContextKey{}, session)))
	}
}

func (s *Server) sessionInfo(w http.ResponseWriter, r *http.Request) {
	session, ok := r.Context().Value(sessionContextKey{}).(Session)
	if !ok {
		s.writeError(w, http.StatusUnauthorized, "UNAUTHENTICATED", "Authentication required", Refresh{})
		return
	}
	var picture any
	if session.AvatarURL != "" {
		picture = session.AvatarURL
	}
	data := map[string]any{"display_name": session.DisplayName, "initials": session.Initials, "role": session.Role, "picture_url": picture}
	s.writeJSON(w, http.StatusOK, data, nil, Refresh{RefreshedAt: s.now().UTC().Format(time.RFC3339), Source: "session", Stale: false})
}

func (s *Server) session(r *http.Request) (Session, bool) {
	cookie, err := r.Cookie(sessionCookieName)
	if err != nil {
		return Session{}, false
	}
	now := s.now()
	s.sessionMu.Lock()
	defer s.sessionMu.Unlock()
	session, ok := s.sessions[cookie.Value]
	if !ok {
		return Session{}, false
	}
	if !now.Before(session.Expires) {
		delete(s.sessions, cookie.Value)
		return Session{}, false
	}
	return session, true
}

func roleFromClaims(claims map[string]any, claimName string) Role {
	value, ok := claims[claimName]
	if !ok {
		return ""
	}
	values := make([]string, 0)
	switch v := value.(type) {
	case string:
		values = append(values, v)
	case []any:
		for _, item := range v {
			if role, ok := item.(string); ok {
				values = append(values, role)
			}
		}
	case []string:
		values = append(values, v...)
	}
	for _, candidate := range []Role{Admin, Operator, Viewer} {
		for _, value := range values {
			if value == string(candidate) {
				return candidate
			}
		}
	}
	return ""
}

func identityDisplayName(claims map[string]any, subject string) string {
	for _, key := range []string{"name", "preferred_username", "email"} {
		if value, ok := claims[key].(string); ok {
			if clean := cleanDisplayName(value); clean != "" {
				return clean
			}
		}
	}
	if clean := cleanDisplayName(subject); clean != "" {
		return clean
	}
	return "User"
}

func cleanDisplayName(value string) string {
	clean := strings.Join(strings.Fields(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, value)), " ")
	runes := []rune(clean)
	if len(runes) > 120 {
		clean = string(runes[:120])
	}
	return clean
}

func validatedPictureURL(claims map[string]any) string {
	value, _ := claims["picture"].(string)
	if value == "" || len(value) > 2048 || strings.ContainsAny(value, "\r\n\t ") {
		return ""
	}
	parsed, err := url.Parse(value)
	if err != nil || !parsed.IsAbs() || !strings.EqualFold(parsed.Scheme, "https") || parsed.Host == "" || parsed.User != nil || parsed.Fragment != "" {
		return ""
	}
	return parsed.String()
}

func initials(name string) string {
	parts := strings.Fields(name)
	if len(parts) == 0 {
		return "?"
	}
	first := []rune(parts[0])
	if len(parts) == 1 {
		if len(first) > 1 {
			return strings.ToUpper(string(first[:2]))
		}
		return strings.ToUpper(string(first))
	}
	last := []rune(parts[len(parts)-1])
	return strings.ToUpper(string(first[:1]) + string(last[:1]))
}

func roleAllowed(actual, required Role) bool {
	return actual == required || actual == Admin || (actual == Operator && required == Viewer)
}

func randomToken() (string, error) {
	var value [32]byte
	if _, err := rand.Read(value[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(value[:]), nil
}

func (s *Server) writeJSON(w http.ResponseWriter, status int, data any, errBody *ErrorBody, refresh Refresh) {
	if refresh.RefreshedAt == "" {
		refresh.RefreshedAt = s.now().UTC().Format(time.RFC3339)
	}
	if refresh.Source == "" {
		refresh.Source = "none"
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(envelope{Data: data, Error: errBody, Refresh: refresh})
}
func (s *Server) writeError(w http.ResponseWriter, status int, code, message string, refresh Refresh) {
	s.writeJSON(w, status, nil, &ErrorBody{Code: code, Message: message, Details: map[string]any{}}, refresh)
}
func (s *Server) apiNotFound(w http.ResponseWriter, _ *http.Request) {
	s.writeError(w, http.StatusNotFound, "NOT_FOUND", "API route not found", Refresh{})
}

func (s *Server) frontend(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		s.writeError(w, http.StatusMethodNotAllowed, "METHOD_NOT_ALLOWED", "Method not allowed", Refresh{})
		return
	}
	if _, ok := s.session(r); !ok {
		http.Redirect(w, r, "/auth/login", http.StatusSeeOther)
		return
	}
	name := strings.TrimPrefix(filepath.Clean("/"+r.URL.Path), "/")
	if name == "." || name == "" {
		name = "index.html"
	}
	if strings.Contains(name, "..") {
		http.NotFound(w, r)
		return
	}
	if name != "index.html" && name != "app.js" && name != "app.css" && name != "theme.js" {
		http.NotFound(w, r)
		return
	}
	if name == "index.html" {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
	}
	if customDir := strings.TrimSpace(os.Getenv("SB_UI_WEB_DIR")); customDir != "" {
		http.ServeFile(w, r, filepath.Join(customDir, name))
		return
	}
	data, err := web.Assets.ReadFile(name)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	switch filepath.Ext(name) {
	case ".js":
		w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
	case ".css":
		w.Header().Set("Content-Type", "text/css; charset=utf-8")
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

func (s *Server) cached(ctx context.Context, r *http.Request, key string, loader func(context.Context) (any, error)) (any, Refresh, error) {
	now := s.now()
	force := r.URL.Query().Get("refresh") == "1" || strings.EqualFold(r.URL.Query().Get("refresh"), "true") || strings.Contains(strings.ToLower(r.Header.Get("Cache-Control")), "no-cache")
	s.cacheMu.Lock()
	entry, found := s.cache[key]
	if found && !force {
		entry.LastAccess = now
		s.cache[key] = entry
		s.cacheMu.Unlock()
		return entry.Value, Refresh{RefreshedAt: entry.RefreshedAt.UTC().Format(time.RFC3339), Source: "cache", Stale: now.Sub(entry.RefreshedAt) > s.config.CacheTTL}, nil
	}
	s.cacheMu.Unlock()
	value, err := loader(ctx)
	if err != nil {
		refresh := Refresh{RefreshedAt: now.UTC().Format(time.RFC3339), Source: "repository", Stale: false}
		if found {
			refresh = Refresh{RefreshedAt: entry.RefreshedAt.UTC().Format(time.RFC3339), Source: "cache", Stale: true}
		}
		return nil, refresh, err
	}
	s.cacheMu.Lock()
	s.cache[key] = CacheEntry{Value: value, RefreshedAt: now, LastAccess: now}
	for len(s.cache) > s.config.MaxCacheEntries {
		s.evictOldestCacheLocked()
	}
	s.cacheMu.Unlock()
	return value, Refresh{RefreshedAt: now.UTC().Format(time.RFC3339), Source: "repository", Stale: false}, nil
}
func (s *Server) evictOldestCacheLocked() {
	oldestKey := ""
	var oldest time.Time
	for key, entry := range s.cache {
		if oldestKey == "" || entry.LastAccess.Before(oldest) {
			oldestKey, oldest = key, entry.LastAccess
		}
	}
	if oldestKey != "" {
		delete(s.cache, oldestKey)
	}
}

func (s *Server) status(w http.ResponseWriter, r *http.Request) {
	metadataOnly := r.URL.Query().Get("metadata") == "1"
	cacheKey := "status"
	if metadataOnly {
		cacheKey += ":metadata"
	}
	value, refresh, err := s.cached(r.Context(), r, cacheKey, func(ctx context.Context) (any, error) {
		readCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		var targets []repository.TargetInfo
		var summary RepositorySummary
		var targetErr, summaryErr error
		var reads sync.WaitGroup
		reads.Add(2)
		go func() {
			defer reads.Done()
			if metadataOnly {
				targets, targetErr = s.repo.ListMetadata(readCtx)
			} else {
				targets, targetErr = s.repo.List(readCtx)
			}
			if targetErr != nil {
				cancel()
			}
		}()
		go func() {
			defer reads.Done()
			if metadataOnly {
				summary.ID, summaryErr = s.repo.RepositoryID(readCtx)
			} else {
				summary, summaryErr = s.repo.Summary(readCtx)
			}
			if summaryErr != nil {
				cancel()
			}
		}()
		reads.Wait()
		if targetErr != nil {
			if errors.Is(targetErr, context.Canceled) && summaryErr != nil {
				return nil, summaryErr
			}
			return nil, targetErr
		}
		if summaryErr != nil {
			return nil, summaryErr
		}
		stale, duplicate, snapshots := 0, 0, 0
		targetDetails := make([]map[string]any, 0, len(targets))
		var latest *time.Time
		for _, target := range targets {
			detail := targetResponse(target)
			if metadataOnly {
				detail["size_bytes"] = nil
			}
			targetDetails = append(targetDetails, detail)
			snapshots += target.SnapshotCount
			if target.Stale {
				stale++
			}
			if target.Duplicate {
				duplicate++
			}
			if target.LastBackup != nil && (latest == nil || target.LastBackup.After(*latest)) {
				last := target.LastBackup.UTC()
				latest = &last
			}
		}
		var size any = summary.SizeBytes
		if metadataOnly {
			size = nil
		}
		checkStatus := s.checkStatusData()
		return map[string]any{"repository": "connected", "repository_id": summary.ID, "repository_size_bytes": size, "targets": len(targets), "target_details": targetDetails, "stale": stale, "duplicates": duplicate, "snapshot_count": snapshots, "last_backup": latest, "last_check": checkStatus["last_check"]}, nil
	})
	if err != nil {
		s.repositoryError(w, err, refresh)
		return
	}
	if statusMap, ok := value.(map[string]any); ok {
		value = s.enrichStatusWithLiveCopies(statusMap)
	}
	s.writeJSON(w, http.StatusOK, value, nil, refresh)
}
func (s *Server) targets(w http.ResponseWriter, r *http.Request) {
	metadataOnly := r.URL.Query().Get("metadata") == "1"
	cacheKey := "targets"
	if metadataOnly {
		cacheKey += ":metadata"
	}
	value, refresh, err := s.cached(r.Context(), r, cacheKey, func(ctx context.Context) (any, error) {
		var targets []repository.TargetInfo
		var err error
		if metadataOnly {
			targets, err = s.repo.ListMetadata(ctx)
		} else {
			targets, err = s.repo.List(ctx)
		}
		if err != nil {
			return nil, err
		}
		result := make([]map[string]any, 0, len(targets))
		for _, target := range targets {
			detail := targetResponse(target)
			if metadataOnly {
				detail["size_bytes"] = nil
			}
			result = append(result, detail)
		}
		return result, nil
	})
	if err != nil {
		s.repositoryError(w, err, refresh)
		return
	}
	if targetList, ok := value.([]map[string]any); ok {
		value, _ = s.enrichTargetsWithLiveCopies(targetList)
	}
	s.writeJSON(w, http.StatusOK, value, nil, refresh)
}
func (s *Server) targetRoute(w http.ResponseWriter, r *http.Request) {
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	if len(parts) == 5 && parts[3] != "" && parts[4] == "retention" {
		target, err := url.PathUnescape(parts[3])
		if err != nil {
			s.writeError(w, http.StatusBadRequest, "INVALID_TARGET", "Invalid target", Refresh{})
			return
		}
		value, refresh, err := s.cached(r.Context(), r, "retention:"+target, func(ctx context.Context) (any, error) {
			reasons, err := s.repo.Retention(ctx, target)
			if err != nil {
				return nil, err
			}
			snapshots, err := s.repo.SnapshotMetadata(ctx, target)
			if err != nil {
				return nil, err
			}
			ids := make(map[string]bool, len(snapshots))
			for _, item := range snapshots {
				ids[item.ID] = true
			}
			if len(reasons) != len(ids) {
				return nil, errors.New("retention evaluation does not cover the snapshot inventory")
			}
			for id := range reasons {
				if !ids[id] {
					return nil, errors.New("retention evaluation contains an inconsistent snapshot set")
				}
			}
			evaluatedAt := s.now().UTC()
			return map[string]any{"target": target, "reasons": reasons, "snapshot_ids": ids, "evaluated_at": evaluatedAt}, nil
		})
		if err != nil {
			s.repositoryError(w, err, refresh)
			return
		}
		s.writeJSON(w, http.StatusOK, value, nil, refresh)
		return
	}
	if len(parts) == 4 && parts[3] != "" {
		target, err := url.PathUnescape(parts[3])
		if err != nil {
			s.writeError(w, http.StatusBadRequest, "INVALID_TARGET", "Invalid target", Refresh{})
			return
		}
		value, refresh, err := s.cached(r.Context(), r, "target:"+target, func(ctx context.Context) (any, error) {
			item, err := s.targetByID(ctx, target)
			if err != nil {
				return nil, err
			}
			return targetResponse(item), nil
		})
		if errors.Is(err, errTargetNotFound) {
			s.writeError(w, http.StatusNotFound, "TARGET_NOT_FOUND", "Volume not found", refresh)
			return
		}
		if err != nil {
			s.repositoryError(w, err, refresh)
			return
		}
		s.writeJSON(w, http.StatusOK, value, nil, refresh)
		return
	}
	if len(parts) == 5 && parts[3] != "" && parts[4] == "snapshots" {
		target, err := url.PathUnescape(parts[3])
		if err != nil {
			s.writeError(w, http.StatusBadRequest, "INVALID_TARGET", "Invalid target", Refresh{})
			return
		}
		metadataOnly := r.URL.Query().Get("metadata") == "1"
		cacheKey := "snapshots:" + target
		if metadataOnly {
			cacheKey += ":metadata"
		}
		value, refresh, err := s.cached(r.Context(), r, cacheKey, func(ctx context.Context) (any, error) {
			if metadataOnly {
				return s.snapshotMetadataList(ctx, target)
			}
			return s.snapshotList(ctx, target)
		})
		if errors.Is(err, errTargetNotFound) {
			s.writeError(w, http.StatusNotFound, "TARGET_NOT_FOUND", "Volume not found", refresh)
			return
		}
		if err != nil {
			s.repositoryError(w, err, refresh)
			return
		}
		s.writeJSON(w, http.StatusOK, value, nil, refresh)
		return
	}
	s.writeError(w, http.StatusNotFound, "NOT_FOUND", "API route not found", Refresh{})
}

var errTargetNotFound = errors.New("target not found")

func (s *Server) targetByID(ctx context.Context, id string) (repository.TargetInfo, error) {
	targets, err := s.repo.List(ctx)
	if err != nil {
		return repository.TargetInfo{}, err
	}
	for _, target := range targets {
		if target.Target == id {
			return target, nil
		}
	}
	return repository.TargetInfo{}, errTargetNotFound
}
func targetResponse(target repository.TargetInfo) map[string]any {
	var retention any
	if target.LastBackup != nil {
		retention = target.Retention.String()
	}
	return map[string]any{"target": target.Target, "last_backup": utcPointer(target.LastBackup), "node": target.Node, "size_bytes": target.Size, "snapshot_count": target.SnapshotCount, "consistency": target.Consistency, "retention": retention, "stale": target.Stale, "duplicate": target.Duplicate, "active_copies": nil, "inactive_copies": nil}
}

func (s *Server) liveTargetCopies() (active, inactive map[string][]string) {
	if s.live == nil {
		return nil, nil
	}
	activeSets := make(map[string]map[string]struct{})
	inactiveSets := make(map[string]map[string]struct{})
	for _, agent := range s.live.Agents() {
		if !agent.Online {
			continue
		}
		node := agent.Hostname
		if node == "" {
			node = agent.NodeID
		}
		if node == "" {
			continue
		}
		for _, vol := range agent.Volumes {
			if vol.GetStatus() != pb.VolumeStatus_VOLUME_STATUS_OPTED_IN {
				continue
			}
			target := "volume:" + vol.GetName()
			if vol.GetActive() {
				if activeSets[target] == nil {
					activeSets[target] = make(map[string]struct{})
				}
				activeSets[target][node] = struct{}{}
			} else {
				if inactiveSets[target] == nil {
					inactiveSets[target] = make(map[string]struct{})
				}
				inactiveSets[target][node] = struct{}{}
			}
		}
	}
	active = make(map[string][]string, len(activeSets))
	for target, set := range activeSets {
		nodes := make([]string, 0, len(set))
		for n := range set {
			nodes = append(nodes, n)
		}
		sort.Strings(nodes)
		active[target] = nodes
	}
	inactive = make(map[string][]string, len(inactiveSets))
	for target, set := range inactiveSets {
		nodes := make([]string, 0, len(set))
		for n := range set {
			nodes = append(nodes, n)
		}
		sort.Strings(nodes)
		inactive[target] = nodes
	}
	return active, inactive
}

func (s *Server) enrichTargetsWithLiveCopies(items []map[string]any) ([]map[string]any, int) {
	if s.live == nil {
		dups := 0
		for _, item := range items {
			if dup, _ := item["duplicate"].(bool); dup {
				dups++
			}
		}
		return items, dups
	}
	active, inactive := s.liveTargetCopies()
	out := make([]map[string]any, 0, len(items))
	dups := 0
	for _, item := range items {
		copied := make(map[string]any, len(item))
		for k, v := range item {
			copied[k] = v
		}
		target, _ := copied["target"].(string)
		activeNodes := active[target]
		inactiveNodes := inactive[target]
		if len(activeNodes) > 0 {
			copied["active_copies"] = activeNodes
		}
		if len(inactiveNodes) > 0 {
			copied["inactive_copies"] = inactiveNodes
		}
		dup, _ := copied["duplicate"].(bool)
		if len(activeNodes) > 1 {
			dup = true
			copied["duplicate"] = true
		}
		if dup {
			dups++
		}
		out = append(out, copied)
	}
	return out, dups
}

func (s *Server) enrichStatusWithLiveCopies(status map[string]any) map[string]any {
	if s.live == nil {
		return status
	}
	out := make(map[string]any, len(status))
	for k, v := range status {
		out[k] = v
	}
	if details, ok := status["target_details"].([]map[string]any); ok {
		enriched, dups := s.enrichTargetsWithLiveCopies(details)
		out["target_details"] = enriched
		out["duplicates"] = dups
	}
	return out
}
func utcPointer(value *time.Time) *time.Time {
	if value == nil {
		return nil
	}
	utc := value.UTC()
	return &utc
}
func (s *Server) snapshotList(ctx context.Context, target string) (any, error) {
	targetInfo, err := s.targetByID(ctx, target)
	if err != nil {
		return nil, err
	}
	snapshots, err := s.repo.Snapshots(ctx, target)
	if err != nil {
		return nil, err
	}
	result := make([]map[string]any, 0, len(snapshots))
	for _, item := range snapshots {
		result = append(result, snapshotResponse(item))
	}
	var retention any
	if targetInfo.LastBackup != nil {
		retention = targetInfo.Retention.String()
	}
	return map[string]any{"snapshots": result, "retention": retention}, nil
}
func (s *Server) snapshotMetadataList(ctx context.Context, target string) (any, error) {
	snapshots, err := s.repo.SnapshotMetadata(ctx, target)
	if err != nil {
		return nil, err
	}
	if len(snapshots) == 0 {
		return nil, errTargetNotFound
	}
	result := make([]map[string]any, 0, len(snapshots))
	var latestBackup *repository.SnapshotInfo
	for i := range snapshots {
		item := &snapshots[i]
		response := snapshotResponse(*item)
		response["size_bytes"] = nil
		result = append(result, response)
		if item.Kind == snapshot.KindBackup && (latestBackup == nil || item.Time.After(latestBackup.Time)) {
			latestBackup = item
		}
	}
	var retention any
	if latestBackup != nil {
		retention = latestBackup.Retention.String()
	}
	return map[string]any{"snapshots": result, "retention": retention}, nil
}

func snapshotResponse(item repository.SnapshotInfo) map[string]any {
	var volumeCreated any
	if item.VolumeCreated > 0 {
		volumeCreated = time.Unix(item.VolumeCreated, 0).UTC()
	}
	return map[string]any{"id": item.ID, "time": item.Time.UTC(), "node": item.Node, "kind": item.Kind, "size_bytes": item.Size, "volume_created_at": volumeCreated, "tags": item.Labels, "retained": true, "retention": item.Retention.String(), "retention_reasons": nil, "retention_evaluated_at": nil}
}
func validUISnapshotID(id string) bool {
	if len(id) < 8 || len(id) > 64 {
		return false
	}
	for _, c := range id {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') && (c < 'A' || c > 'F') {
			return false
		}
	}
	return true
}

func (s *Server) snapshotRoute(w http.ResponseWriter, r *http.Request) {
	id, err := url.PathUnescape(strings.TrimPrefix(r.URL.Path, "/api/v1/snapshots/"))
	if err != nil || !validUISnapshotID(id) {
		s.writeError(w, http.StatusBadRequest, "INVALID_SNAPSHOT_ID", "Invalid snapshot ID", Refresh{})
		return
	}
	value, refresh, err := s.cached(r.Context(), r, "snapshot:"+id, func(ctx context.Context) (any, error) {
		item, err := s.repo.SnapshotByID(ctx, id)
		if err != nil {
			return nil, err
		}
		return snapshotResponse(item), nil
	})
	if errors.Is(err, repository.ErrSnapshotNotFound) {
		s.writeError(w, http.StatusNotFound, "SNAPSHOT_NOT_FOUND", "Snapshot not found", refresh)
		return
	}
	if err != nil {
		s.repositoryError(w, err, refresh)
		return
	}
	s.writeJSON(w, http.StatusOK, value, nil, refresh)
}
func (s *Server) nodes(w http.ResponseWriter, r *http.Request) {
	if s.live != nil {
		data, err := s.nodeData(r.Context())
		if err != nil {
			s.repositoryError(w, err, Refresh{})
			return
		}
		s.writeJSON(w, http.StatusOK, data, nil, Refresh{
			RefreshedAt: s.now().UTC().Format(time.RFC3339),
			Source:      "live",
			Stale:       false,
		})
		return
	}
	value, refresh, err := s.cached(r.Context(), r, "nodes", func(ctx context.Context) (any, error) { return s.nodeData(ctx) })
	if err != nil {
		s.repositoryError(w, err, refresh)
		return
	}
	s.writeJSON(w, http.StatusOK, value, nil, refresh)
}

func (s *Server) swarmNodes(w http.ResponseWriter, r *http.Request) {
	provider, ok := s.actions.(swarmNodeProvider)
	if !ok {
		s.repositoryError(w, errors.New("swarm node inventory is unavailable"), Refresh{})
		return
	}
	value, refresh, err := s.cached(r.Context(), r, "swarm:nodes", func(ctx context.Context) (any, error) {
		nodes, err := provider.SwarmNodes(ctx)
		if err != nil {
			return nil, err
		}
		if nodes == nil {
			nodes = []string{}
		}
		return map[string]any{"nodes": nodes}, nil
	})
	if err != nil {
		s.repositoryError(w, err, refresh)
		return
	}
	s.writeJSON(w, http.StatusOK, value, nil, refresh)
}

type nodeResponse struct {
	Node             string     `json:"node"`
	NodeID           string     `json:"node_id,omitempty"`
	Arch             string     `json:"arch,omitempty"`
	Status           string     `json:"status"`
	LastHeartbeat    *time.Time `json:"last_heartbeat"`
	LastAgentRun     *time.Time `json:"last_agent_run"`
	DockerHealth     string     `json:"docker_health"`
	ActiveTargets    []string   `json:"active_targets"`
	InactiveTargets  []string   `json:"inactive_targets"`
	LocalVolumeCount int        `json:"local_volume_count"`
	RecentFailures   []string   `json:"recent_failures"`
}

func (s *Server) nodeRoute(w http.ResponseWriter, r *http.Request) {
	rawPath := strings.TrimPrefix(r.URL.Path, "/api/v1/nodes/")
	if strings.HasSuffix(rawPath, "/volumes") {
		nodeName, err := url.PathUnescape(strings.TrimSuffix(rawPath, "/volumes"))
		if err != nil || nodeName == "" || strings.Contains(nodeName, "/") {
			s.writeError(w, http.StatusBadRequest, "INVALID_NODE", "Invalid node", Refresh{})
			return
		}
		s.nodeVolumes(w, r, nodeName)
		return
	}
	name, err := url.PathUnescape(rawPath)
	if err != nil || name == "" {
		s.writeError(w, http.StatusBadRequest, "INVALID_NODE", "Invalid node", Refresh{})
		return
	}
	value, refresh, err := s.cached(r.Context(), r, "node:"+name, func(ctx context.Context) (any, error) {
		all, err := s.nodeData(ctx)
		if err != nil {
			return nil, err
		}
		for _, node := range all {
			if node.Node == name {
				return node, nil
			}
		}
		return nil, errNodeNotFound
	})
	if errors.Is(err, errNodeNotFound) {
		s.writeError(w, http.StatusNotFound, "NODE_NOT_FOUND", "Node not found in repository history", refresh)
		return
	}
	if err != nil {
		s.repositoryError(w, err, refresh)
		return
	}
	s.writeJSON(w, http.StatusOK, value, nil, refresh)
}

var errNodeNotFound = errors.New("node not found")

func (s *Server) nodeData(ctx context.Context) ([]nodeResponse, error) {
	byName := make(map[string]nodeResponse)
	names, err := s.repo.Nodes(ctx)
	if err != nil && s.live == nil {
		return nil, err
	}
	for _, name := range names {
		byName[name] = nodeResponse{
			Node:         name,
			Status:       "unknown",
			DockerHealth: "unknown",
		}
	}
	if s.live != nil {
		for _, a := range s.live.Agents() {
			name := a.Hostname
			if name == "" {
				name = a.NodeID
			}
			entry := byName[name]
			entry.Node = name
			entry.NodeID = a.NodeID
			entry.Arch = a.Arch
			if a.Online {
				entry.Status = "online"
			} else {
				entry.Status = "offline"
			}
			if !a.LastHeartbeat.IsZero() {
				hb := a.LastHeartbeat.UTC()
				entry.LastHeartbeat = &hb
			}
			if a.DockerHealthy {
				entry.DockerHealth = "healthy"
			} else {
				entry.DockerHealth = "unhealthy"
			}
			if a.LastScheduledRun != nil {
				if a.LastScheduledRun.GetFinishedAt() != nil {
					t := a.LastScheduledRun.GetFinishedAt().AsTime().UTC()
					entry.LastAgentRun = &t
				}
				if msg := a.LastScheduledRun.GetLastError(); msg != "" {
					entry.RecentFailures = []string{msg}
				}
			}
			var active, inactive []string
			for _, vol := range a.Volumes {
				if vol.GetStatus() == 1 { // VOLUME_STATUS_OPTED_IN
					if vol.GetActive() {
						active = append(active, "volume:"+vol.GetName())
					} else {
						inactive = append(inactive, "volume:"+vol.GetName())
					}
				}
			}
			entry.ActiveTargets = active
			entry.InactiveTargets = inactive
			entry.LocalVolumeCount = len(a.Volumes)
			byName[name] = entry
		}
	}
	result := make([]nodeResponse, 0, len(byName))
	for _, entry := range byName {
		result = append(result, entry)
	}
	sort.Slice(result, func(i, j int) bool {
		return result[i].Node < result[j].Node
	})
	return result, nil
}
func (s *Server) repositorySummary(w http.ResponseWriter, r *http.Request) {
	value, refresh, err := s.cached(r.Context(), r, "repository", func(ctx context.Context) (any, error) { return s.repo.Summary(ctx) })
	if err != nil {
		s.repositoryError(w, err, refresh)
		return
	}
	s.writeJSON(w, http.StatusOK, value, nil, refresh)
}
func (s *Server) checkStatusData() map[string]any {
	record, err := checkstatus.Read(s.checkStatusPath)
	if err != nil {
		status := "unknown"
		detail := "No repository data check has been recorded yet."
		if !errors.Is(err, os.ErrNotExist) {
			status = "unavailable"
			detail = "The latest repository data check result is unavailable."
		}
		return map[string]any{"status": status, "last_check": nil, "subset": nil, "total_subsets": nil, "detail": detail}
	}
	return map[string]any{
		"status": record.Status, "last_check": record.CheckedAt.UTC(),
		"subset": record.Subset, "total_subsets": record.TotalSubsets,
		"detail": checkstatus.Detail(record),
	}
}

func (s *Server) repositoryCheck(w http.ResponseWriter, r *http.Request) {
	value := s.checkStatusData()
	source := "repository"
	if value["status"] == "unknown" || value["status"] == "unavailable" {
		source = "unavailable"
	}
	s.writeJSON(w, http.StatusOK, value, nil, Refresh{RefreshedAt: s.now().UTC().Format(time.RFC3339), Source: source, Stale: false})
}
func (s *Server) repositoryError(w http.ResponseWriter, err error, refresh Refresh) {
	if err == nil {
		return
	}
	code := "REPOSITORY_UNAVAILABLE"
	status := http.StatusBadGateway
	if failure.Classify(err) == failure.Transient {
		code = "REPOSITORY_TEMPORARILY_UNAVAILABLE"
		status = http.StatusServiceUnavailable
	}
	log.Printf("event=ui_repository_error code=%q error=%q", code, err.Error())
	refresh.Stale = true
	s.writeError(w, status, code, "Repository query failed; details were withheld", refresh)
}
