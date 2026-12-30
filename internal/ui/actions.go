package ui

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/pheelee/swarm-backup/internal/failure"
	"github.com/pheelee/swarm-backup/internal/repository"
	"github.com/pheelee/swarm-backup/internal/snapshot"
)

const (
	preflightLifetime   = 2 * time.Minute
	maxActionBody       = 1 << 20
	maxActionOutput     = 64 << 10
	maxActionPreflights = 1024
)

var supportedUIActions = map[string]Role{
	"init":    Admin,
	"backup":  Operator,
	"restore": Operator,
	"relabel": Operator,
	"forget":  Admin,
	"prune":   Admin,
	"release": Admin,
}

type ActionSettings struct {
	Set             map[string]string `json:"set,omitempty"`
	Unset           []string          `json:"unset,omitempty"`
	As              string            `json:"as,omitempty"`
	IncludeInactive bool              `json:"include_inactive,omitempty"`
	Overwrite       bool              `json:"overwrite,omitempty"`
	SafetyCopy      bool              `json:"safety_copy,omitempty"`
	Force           bool              `json:"force,omitempty"`
	Quiesce         bool              `json:"quiesce,omitempty"`
	Lease           string            `json:"lease,omitempty"`
	Purpose         string            `json:"purpose,omitempty"`
}

type ActionRequest struct {
	Target       string         `json:"target,omitempty"`
	Node         string         `json:"node,omitempty"`
	Snapshot     string         `json:"snapshot,omitempty"`
	Settings     ActionSettings `json:"settings,omitempty"`
	PreflightID  string         `json:"preflight_id,omitempty"`
	Acknowledged bool           `json:"acknowledged,omitempty"`
}

type ActionExecutor interface {
	Preflight(context.Context, string, ActionRequest) (map[string]any, error)
	Execute(context.Context, string, ActionRequest) (string, any, error)
}

type swarmNodeProvider interface {
	SwarmNodes(context.Context) ([]string, error)
}

type pendingPreflight struct {
	SessionID string
	Action    string
	Request   string
	Impact    string
	Expires   time.Time
}

type actionResponse struct {
	Status string  `json:"status"`
	RunID  string  `json:"run_id"`
	JobID  *string `json:"job_id"`
	Result any     `json:"result"`
	Error  any     `json:"error"`
}

func (s *Server) actionRoute(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		s.writeError(w, http.StatusMethodNotAllowed, "METHOD_NOT_ALLOWED", "Action endpoints require POST", Refresh{})
		return
	}
	session, ok := s.session(r)
	if !ok {
		s.writeError(w, http.StatusUnauthorized, "UNAUTHENTICATED", "Authentication required", Refresh{})
		return
	}
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	if (len(parts) != 4 && len(parts) != 5) || parts[0] != "api" || parts[1] != "v1" || parts[2] != "actions" {
		s.writeError(w, http.StatusNotFound, "NOT_FOUND", "Action route not found", Refresh{})
		return
	}
	action, operation := parts[3], "execute"
	if len(parts) == 5 {
		operation = parts[4]
	}
	required, exists := supportedUIActions[action]
	if !exists || (operation != "preflight" && operation != "execute") {
		s.writeError(w, http.StatusNotFound, "NOT_FOUND", "Action route not found", Refresh{})
		return
	}
	if !roleAllowed(session.Role, required) {
		s.writeError(w, http.StatusForbidden, "FORBIDDEN", "Insufficient role", Refresh{})
		return
	}
	if s.actions == nil {
		s.writeError(w, http.StatusServiceUnavailable, "ACTION_BACKEND_UNAVAILABLE", "Write actions are unavailable", Refresh{})
		return
	}
	var request ActionRequest
	if err := decodeActionRequest(w, r, &request); err != nil {
		s.writeError(w, http.StatusBadRequest, "INVALID_ACTION_REQUEST", "Action request is invalid", Refresh{})
		return
	}
	if err := validateActionRequest(action, request); err != nil {
		s.writeError(w, http.StatusBadRequest, "INVALID_ACTION_REQUEST", err.Error(), Refresh{})
		return
	}
	if operation == "preflight" {
		s.actionPreflight(w, r, session, action, request)
		return
	}
	s.actionExecute(w, r, session, action, request)
}

func decodeActionRequest(w http.ResponseWriter, r *http.Request, destination *ActionRequest) error {
	if !strings.HasPrefix(strings.ToLower(r.Header.Get("Content-Type")), "application/json") {
		return errors.New("application/json is required")
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxActionBody)
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(destination); err != nil {
		return err
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		if err != nil {
			return err
		}
		return errors.New("one JSON value is required")
	}
	return nil
}

func validUILeaseID(value string) bool {
	if len(value) != 32 {
		return false
	}
	for _, character := range value {
		if (character < '0' || character > '9') && (character < 'a' || character > 'f') {
			return false
		}
	}
	return true
}

func hasActionSettings(settings ActionSettings) bool {
	return len(settings.Set) > 0 || len(settings.Unset) > 0 || settings.Overwrite || settings.SafetyCopy || settings.Force || settings.Quiesce || settings.Lease != "" || settings.Purpose != ""
}

func validateActionRequest(action string, request ActionRequest) error {
	if action == "prune" || action == "init" {
		if request.Target != "" || request.Node != "" || request.Snapshot != "" || hasActionSettings(request.Settings) || request.Settings.IncludeInactive || request.Settings.As != "" {
			return fmt.Errorf("%s does not accept a target, node, snapshot, or settings", action)
		}
		return nil
	}
	if action == "release" {
		if !validUILeaseID(request.Settings.Lease) || request.Target != "" || request.Node != "" || request.Snapshot != "" || len(request.Settings.Set) != 0 || len(request.Settings.Unset) != 0 || request.Settings.Overwrite || request.Settings.SafetyCopy || request.Settings.Force || request.Settings.Quiesce || request.Settings.Purpose != "" {
			return errors.New("release requires only a lease ID")
		}
		return nil
	}
	if len(request.Node) > 255 || strings.ContainsAny(request.Node, "\r\n\t ,=&|()") {
		return errors.New("node is invalid")
	}
	if action == "backup" {
		if request.Snapshot != "" || hasActionSettings(request.Settings) || request.Settings.As != "" {
			return errors.New("backup accepts only optional target, optional node, and include_inactive")
		}
		if request.Target != "" {
			if _, err := snapshot.PathForTarget(request.Target); err != nil {
				return errors.New("target is invalid")
			}
		}
		return nil
	}
	if action == "quiesce" {
		if request.Target == "" || request.Node == "" || request.Snapshot != "" || request.Settings.Purpose == "" || (request.Settings.Purpose != "backup" && request.Settings.Purpose != "restore") || len(request.Settings.Set) != 0 || len(request.Settings.Unset) != 0 || request.Settings.Overwrite || request.Settings.SafetyCopy || request.Settings.Force || request.Settings.Quiesce || request.Settings.Lease != "" {
			return errors.New("quiesce requires a target, node, and backup|restore purpose")
		}
		if _, err := snapshot.PathForTarget(request.Target); err != nil {
			return errors.New("target is invalid")
		}
		return nil
	}
	if request.Target == "" {
		return errors.New("target is required")
	}
	if _, err := snapshot.PathForTarget(request.Target); err != nil {
		return errors.New("target is invalid")
	}
	switch action {
	case "backup":
		if request.Node == "" || request.Snapshot != "" || hasActionSettings(request.Settings) {
			return errors.New("backup requires only a target and node")
		}
	case "restore":
		if len(request.Settings.Set) != 0 || len(request.Settings.Unset) != 0 || request.Settings.Lease != "" || request.Settings.Purpose != "" {
			return errors.New("restore settings are invalid")
		}
		if request.Node == "" || request.Snapshot == "" {
			return errors.New("node and snapshot are required")
		}
		if request.Settings.SafetyCopy && !request.Settings.Overwrite {
			return errors.New("safety_copy requires overwrite")
		}
	case "relabel":
		if !strings.HasPrefix(request.Target, "volume:") || request.Node == "" || len(request.Settings.Set)+len(request.Settings.Unset) == 0 || len(request.Settings.Set)+len(request.Settings.Unset) > 32 || request.Snapshot != "" || request.Settings.Overwrite || request.Settings.SafetyCopy || request.Settings.Lease != "" || request.Settings.Purpose != "" {
			return errors.New("relabel requires a volume, node, and between 1 and 32 label changes")
		}
		for key, value := range request.Settings.Set {
			if len(key) > 255 || len(value) > 1024 || !strings.HasPrefix(key, "backup.") || strings.ContainsAny(key, "=\r\n\x00") || strings.ContainsAny(value, "\r\n\x00") {
				return errors.New("only valid backup.* labels with single-line values may be changed")
			}
		}
		for _, key := range request.Settings.Unset {
			if len(key) > 255 || !strings.HasPrefix(key, "backup.") || strings.ContainsAny(key, "=\r\n\x00") {
				return errors.New("only valid backup.* labels may be changed")
			}
		}
	case "forget":
		if request.Node != "" || request.Snapshot != "" || hasActionSettings(request.Settings) {
			return errors.New("forget accepts only a target")
		}
	default:
		return errors.New("unsupported action")
	}
	return nil
}

func (s *Server) actionPreflight(w http.ResponseWriter, r *http.Request, session Session, action string, request ActionRequest) {
	impact, err := s.actions.Preflight(r.Context(), action, request)
	if err != nil {
		s.writeError(w, http.StatusConflict, "PREFLIGHT_REFUSED", redactActionError(err), Refresh{Source: "preflight"})
		return
	}
	preflightID, err := randomToken()
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, "PREFLIGHT_ERROR", "Unable to create preflight", Refresh{})
		return
	}
	request.PreflightID = ""
	request.Acknowledged = false
	encoded, _ := json.Marshal(request)
	impactBytes, _ := json.Marshal(impact)
	sessionCookie, _ := r.Cookie(sessionCookieName)
	sessionID := ""
	if sessionCookie != nil {
		sessionID = sessionCookie.Value
	}
	s.actionMu.Lock()
	s.purgeActionPreflightsLocked(s.now())
	if len(s.preflights) >= maxActionPreflights {
		s.actionMu.Unlock()
		s.writeError(w, http.StatusServiceUnavailable, "PREFLIGHT_CAPACITY", "Too many pending action preflights", Refresh{})
		return
	}
	s.preflights[preflightID] = pendingPreflight{
		SessionID: sessionID, Action: action, Request: string(encoded), Impact: string(impactBytes), Expires: s.now().Add(preflightLifetime),
	}
	s.actionMu.Unlock()
	data := map[string]any{"status": "preflight", "preflight_id": preflightID, "expires_at": s.now().Add(preflightLifetime).UTC().Format(time.RFC3339), "impact": impact}
	s.writeJSON(w, http.StatusOK, data, nil, Refresh{Source: "preflight"})
}

func (s *Server) actionExecute(w http.ResponseWriter, r *http.Request, session Session, action string, request ActionRequest) {
	runID, err := randomToken()
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, "ACTION_ERROR", "Unable to start action", Refresh{})
		return
	}
	auditStatus, auditClass, auditErr := "refused", "permanent", ""
	defer func() {
		log.Printf("event=ui_action subject=%q role=%q action=%q target=%q node=%q snapshot=%q run_id=%q result=%q error_class=%q error=%q",
			auditValue(session.Subject), session.Role, action, auditValue(request.Target), auditValue(request.Node), auditValue(request.Snapshot), runID, auditStatus, auditClass, auditValue(auditErr))
	}()
	if !request.Acknowledged || request.PreflightID == "" {
		s.writeError(w, http.StatusBadRequest, "CONFIRMATION_REQUIRED", "A current preflight and checkbox acknowledgment are required", Refresh{})
		return
	}
	requestID := request.PreflightID
	request.PreflightID = ""
	request.Acknowledged = false
	encoded, _ := json.Marshal(request)
	sessionCookie, _ := r.Cookie(sessionCookieName)
	sessionID := ""
	if sessionCookie != nil {
		sessionID = sessionCookie.Value
	}
	s.actionMu.Lock()
	s.purgeActionPreflightsLocked(s.now())
	pending, ok := s.preflights[requestID]
	delete(s.preflights, requestID)
	s.actionMu.Unlock()
	if !ok || pending.SessionID != sessionID || pending.Action != action || pending.Request != string(encoded) || !s.now().Before(pending.Expires) {
		s.writeError(w, http.StatusConflict, "PREFLIGHT_STALE", "Preflight expired or no longer matches this action", Refresh{})
		return
	}
	freshImpact, err := s.actions.Preflight(r.Context(), action, request)
	if err != nil {
		s.writeError(w, http.StatusConflict, "PREFLIGHT_REFUSED", redactActionError(err), Refresh{})
		return
	}
	freshBytes, _ := json.Marshal(freshImpact)
	if string(freshBytes) != pending.Impact {
		s.writeError(w, http.StatusConflict, "PREFLIGHT_STALE", "Action impact changed; run preflight again", Refresh{})
		return
	}
	select {
	case s.actionSlots <- struct{}{}:
		defer func() { <-s.actionSlots }()
	case <-r.Context().Done():
		auditStatus, auditClass = "cancelled", "cancelled"
		s.writeError(w, http.StatusRequestTimeout, "ACTION_CANCELLED", "Action was cancelled before it started", Refresh{})
		return
	}
	result, detail, runErr := s.actions.Execute(r.Context(), action, request)
	status := "completed"
	var resultError any
	if runErr != nil {
		status = "failed"
		code := "ACTION_FAILED"
		var cliErr *cliActionError
		if errors.As(runErr, &cliErr) && cliErr.exitCode == 3 {
			code = "ACTION_REFUSED"
		}
		if errors.Is(runErr, context.Canceled) {
			status, code = "cancelled", "ACTION_CANCELLED"
		} else if errors.Is(runErr, context.DeadlineExceeded) {
			code = "ACTION_TIMEOUT"
		}
		auditErr = redactActionError(runErr)
		resultError = map[string]any{"code": code, "message": auditErr, "retryable": failure.Classify(runErr) == failure.Transient}
	} else {
		s.invalidateCache()
	}
	auditStatus, auditClass = status, actionErrorClass(runErr)
	data := actionResponse{Status: status, RunID: runID, Result: map[string]any{"output": result, "detail": detail}, Error: resultError}
	statusCode := http.StatusOK
	if runErr != nil {
		statusCode = http.StatusBadGateway
	}
	s.writeJSON(w, statusCode, data, nil, Refresh{Source: "action"})
}

func (s *Server) invalidateCache() {
	s.cacheMu.Lock()
	clear(s.cache)
	s.cacheMu.Unlock()
}

func (s *Server) purgeActionPreflightsLocked(now time.Time) {
	for id, pending := range s.preflights {
		if !now.Before(pending.Expires) {
			delete(s.preflights, id)
		}
	}
}

func auditValue(value string) string {
	value = strings.ReplaceAll(value, "\n", " ")
	value = strings.ReplaceAll(value, "\r", " ")
	if len(value) > 256 {
		return value[:256]
	}
	return value
}

func actionErrorClass(err error) string {
	if err == nil {
		return "none"
	}
	if errors.Is(err, context.Canceled) {
		return "cancelled"
	}
	return string(failure.Classify(err))
}

var (
	secretPattern = regexp.MustCompile(`(?i)(password|secret|token|access[_-]?key)=([^\s]+)`)
	urlPattern    = regexp.MustCompile(`(?i)\b(?:https?|s3)://[^\s"'<>]+`)
)

func redactActionError(err error) string {
	if err == nil {
		return ""
	}
	text := secretPattern.ReplaceAllString(err.Error(), "$1=[REDACTED]")
	text = urlPattern.ReplaceAllString(text, "[REDACTED_URL]")
	if secret := os.Getenv("SB_OIDC_CLIENT_SECRET"); secret != "" {
		text = strings.ReplaceAll(text, secret, "[REDACTED]")
	}
	paths := []string{}
	for _, name := range []string{"sb_repo_password", "sb_s3_access_key", "sb_s3_secret_key", "sb_manager_token", "sb_shoutrrr_url", "sb_oidc_client_secret"} {
		paths = append(paths, filepath.Join("/run/secrets", name))
	}
	if path := strings.TrimSpace(os.Getenv("SB_OIDC_CLIENT_SECRET_FILE")); path != "" {
		paths = append(paths, path)
	}
	for _, path := range paths {
		if data, readErr := os.ReadFile(path); readErr == nil {
			secrets := []string{
				strings.TrimSuffix(strings.TrimSuffix(string(data), "\n"), "\r"),
				strings.TrimSpace(string(data)),
			}
			for _, secret := range secrets {
				if secret != "" {
					text = strings.ReplaceAll(text, secret, "[REDACTED]")
				}
			}
		}
	}
	if len(text) > maxActionOutput {
		text = text[:maxActionOutput]
	}
	return text
}

type cliActionExecutor struct {
	binary string
	repo   ReadRepository
}

func newCLIActionExecutor(binary string, repo ReadRepository) ActionExecutor {
	if strings.TrimSpace(binary) == "" {
		binary = "/usr/local/bin/sb"
	}
	return &cliActionExecutor{binary: binary, repo: repo}
}

func (e *cliActionExecutor) SwarmNodes(ctx context.Context) ([]string, error) {
	output, err := e.run(ctx, "swarm", "nodes", "--json")
	if err != nil {
		return nil, fmt.Errorf("read Swarm node inventory: %w", err)
	}
	var nodes []string
	if err := json.Unmarshal([]byte(output), &nodes); err != nil || nodes == nil {
		return nil, errors.New("invalid Swarm node inventory")
	}
	seen := make(map[string]bool, len(nodes))
	for _, node := range nodes {
		if strings.TrimSpace(node) == "" || seen[node] {
			return nil, errors.New("invalid Swarm node inventory")
		}
		seen[node] = true
	}
	sort.Strings(nodes)
	return nodes, nil
}

func (e *cliActionExecutor) Preflight(ctx context.Context, action string, request ActionRequest) (map[string]any, error) {
	if action == "prune" {
		out, err := e.runPreflight(ctx, "prune", "--dry-run")
		if err != nil {
			return nil, fmt.Errorf("prune dry-run refused: %w", err)
		}
		return map[string]any{"operation": "Apply retention, forget eligible snapshots, compact repository packs, and run the configured data check.", "cli_preflight": out}, nil
	}
	if action == "quiesce" {
		out, err := e.runPreflight(ctx, "quiesce", request.Target, "--node", request.Node, "--purpose", request.Settings.Purpose, "--dry-run")
		if err != nil {
			return nil, fmt.Errorf("quiesce dry-run refused: %w", err)
		}
		return map[string]any{"operation": "Temporarily quiesce the listed services; the manager lease expires automatically unless released or renewed.", "target": request.Target, "node": request.Node, "purpose": request.Settings.Purpose, "cli_preflight": out}, nil
	}
	if action == "release" {
		out, err := e.runPreflight(ctx, "quiesce", "release", request.Settings.Lease, "--dry-run")
		if err != nil {
			return nil, fmt.Errorf("lease release dry-run refused: %w", err)
		}
		return map[string]any{"operation": "Release the selected quiesce lease and restore its recorded services.", "lease": request.Settings.Lease, "cli_preflight": out}, nil
	}
	if e.repo == nil {
		return nil, errors.New("repository preflight is unavailable")
	}
	targets, err := e.repo.List(ctx)
	if err != nil {
		return nil, errors.New("unable to read current targets for preflight")
	}
	var target *repository.TargetInfo
	for index := range targets {
		if targets[index].Target == request.Target {
			target = &targets[index]
			break
		}
	}
	if target == nil {
		return nil, errors.New("target is not present in the current repository view")
	}
	impact := map[string]any{"target": request.Target, "node": request.Node, "snapshot": request.Snapshot, "cli_rechecks_preconditions": true}
	switch action {
	case "backup":
		impact["operation"] = "Create a new backup snapshot for the selected target on the selected node."
	case "restore":
		args := []string{"restore", request.Target, "--node", request.Node, "--snapshot", request.Snapshot, "--dry-run"}
		if request.Settings.Overwrite {
			args = append(args, "--overwrite")
		}
		if request.Settings.SafetyCopy {
			args = append(args, "--safety-copy")
		}
		if request.Settings.Force {
			args = append(args, "--force")
		}
		if request.Settings.Quiesce {
			args = append(args, "--quiesce")
		}
		out, err := e.runPreflight(ctx, args...)
		if err != nil {
			return nil, fmt.Errorf("restore dry-run refused: %w", err)
		}
		impact["operation"] = "Restore the selected snapshot to the target volume."
		impact["cli_preflight"] = out
	case "relabel":
		impact["operation"] = "Back up, recreate and restore the target with the requested backup.* label changes. The sb relabel command repeats service, node and local-use checks before mutation."
		impact["set"] = request.Settings.Set
		impact["unset"] = request.Settings.Unset
	case "forget":
		snapshots, err := e.repo.Snapshots(ctx, request.Target)
		if err != nil {
			return nil, errors.New("unable to list snapshots for forget preflight")
		}
		impact["operation"] = "Forget every snapshot belonging to this target."
		impact["snapshot_count"] = len(snapshots)
	default:
		return nil, errors.New("unsupported action")
	}
	impact["target_status"] = map[string]any{"node": target.Node, "stale": target.Stale, "duplicate": target.Duplicate, "last_backup": target.LastBackup}
	return impact, nil
}

func (e *cliActionExecutor) Execute(ctx context.Context, action string, request ActionRequest) (string, any, error) {
	args, err := actionCLIArgs(action, request)
	if err != nil {
		return "", nil, err
	}
	output, err := e.run(ctx, args...)
	return output, nil, err
}

func actionCLIArgs(action string, request ActionRequest) ([]string, error) {
	switch action {
	case "backup":
		return []string{"backup", "now", "--target", request.Target, "--node", request.Node}, nil
	case "restore":
		args := []string{"restore", request.Target, "--node", request.Node, "--snapshot", request.Snapshot}
		if request.Settings.Overwrite {
			args = append(args, "--overwrite")
		}
		if request.Settings.SafetyCopy {
			args = append(args, "--safety-copy")
		}
		if request.Settings.Force {
			args = append(args, "--force")
		}
		if request.Settings.Quiesce {
			args = append(args, "--quiesce")
		}
		return args, nil
	case "relabel":
		volume := strings.TrimPrefix(request.Target, "volume:")
		args := []string{"relabel", volume, "--node", request.Node}
		keys := make([]string, 0, len(request.Settings.Set))
		for key := range request.Settings.Set {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		for _, key := range keys {
			args = append(args, "--set", key+"="+request.Settings.Set[key])
		}
		for _, key := range request.Settings.Unset {
			args = append(args, "--unset", key)
		}
		if request.Settings.Force {
			args = append(args, "--force")
		}
		if request.Settings.Quiesce {
			args = append(args, "--quiesce")
		}
		return args, nil
	case "forget":
		return []string{"forget-target", request.Target, "--yes"}, nil
	case "prune":
		return []string{"prune", "now"}, nil
	case "quiesce":
		return []string{"quiesce", request.Target, "--node", request.Node, "--purpose", request.Settings.Purpose}, nil
	case "release":
		return []string{"quiesce", "release", request.Settings.Lease}, nil
	default:
		return nil, errors.New("unsupported action")
	}
}

type cliActionError struct {
	exitCode int
	output   string
}

func (e *cliActionError) Error() string {
	if e.output == "" {
		return fmt.Sprintf("sb command exited with code %d", e.exitCode)
	}
	return fmt.Sprintf("sb command exited with code %d: %s", e.exitCode, e.output)
}

func (e *cliActionError) FailureClass() failure.Class {
	if e.exitCode == 4 {
		return failure.Transient
	}
	return failure.Permanent
}

func (e *cliActionExecutor) runPreflight(ctx context.Context, args ...string) (string, error) {
	output, err := e.run(ctx, args...)
	if err != nil {
		return output, err
	}
	if strings.Contains(output, "[OUTPUT TRUNCATED AT 64 KIB]") {
		return "", errors.New("preflight output exceeds the safe display limit; action refused")
	}
	return output, nil
}

func (e *cliActionExecutor) run(ctx context.Context, args ...string) (string, error) {
	if e.binary == "" || !filepath.IsAbs(e.binary) || filepath.Clean(e.binary) != e.binary || filepath.Base(e.binary) != "sb" {
		return "", errors.New("configured action binary is invalid")
	}
	commandCtx, cancel := context.WithTimeout(ctx, 24*time.Hour)
	defer cancel()
	cmd := exec.CommandContext(commandCtx, e.binary, args...)
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		err := cmd.Process.Signal(syscall.SIGTERM)
		if errors.Is(err, os.ErrProcessDone) {
			return nil
		}
		return err
	}
	cmd.WaitDelay = 45 * time.Second
	cmd.Env = actionEnvironment(os.Environ())
	writer := &limitedBuffer{limit: maxActionOutput}
	cmd.Stdout = writer
	cmd.Stderr = writer
	err := cmd.Run()
	output := redactActionError(errors.New(writer.String()))
	if err != nil {
		if commandCtx.Err() != nil {
			return output, commandCtx.Err()
		}
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return output, &cliActionError{exitCode: exitErr.ExitCode(), output: output}
		}
		return output, errors.New("sb action failed: " + output)
	}
	return output, nil
}

func actionEnvironment(env []string) []string {
	filtered := make([]string, 0, len(env))
	for _, entry := range env {
		key, _, _ := strings.Cut(entry, "=")
		if key != "SB_OIDC_CLIENT_SECRET" {
			filtered = append(filtered, entry)
		}
	}
	return filtered
}

type limitedBuffer struct {
	mu        sync.Mutex
	buffer    bytes.Buffer
	limit     int
	truncated bool
}

func (b *limitedBuffer) Write(value []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	original := len(value)
	remaining := b.limit - b.buffer.Len()
	if remaining > 0 {
		if len(value) > remaining {
			value = value[:remaining]
			b.truncated = true
		}
		_, _ = b.buffer.Write(value)
	} else if original > 0 {
		b.truncated = true
	}
	return original, nil
}
func (b *limitedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	result := b.buffer.String()
	if b.truncated {
		result += "\n[OUTPUT TRUNCATED AT 64 KIB]"
	}
	return result
}

var _ io.Writer = (*limitedBuffer)(nil)
