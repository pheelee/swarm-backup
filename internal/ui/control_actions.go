package ui

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/pheelee/swarm-backup/internal/config"
	pb "github.com/pheelee/swarm-backup/internal/gen/swarmbackup/v1"
	"github.com/pheelee/swarm-backup/internal/grpcserver"
	"github.com/pheelee/swarm-backup/internal/manager"
	"github.com/pheelee/swarm-backup/internal/prune"
	"github.com/pheelee/swarm-backup/internal/repository"
	"github.com/pheelee/swarm-backup/internal/snapshot"
)

// LiveControl exposes live manager state (connected gRPC agents, per-node
// local volume inventories, tracked operations, and active quiesce leases)
// directly in-process to the Web UI server.
type LiveControl interface {
	Agents() []grpcserver.AgentSnapshot
	AgentByNode(node string) (grpcserver.AgentSnapshot, bool)
	VolumesForNode(node string) ([]*pb.LocalVolume, time.Time, bool)
	GetOperation(id string) (grpcserver.OperationRecord, bool)
	ActiveLeases() []manager.Lease
}

// ControlActionExecutor executes all Web UI actions in-process (init, forget,
// prune, release) or by dispatching typed operations over gRPC to connected
// agents (backup, restore, relabel).
type ControlActionExecutor struct {
	GRPC             *grpcserver.Server
	Quiescer         *manager.Quiescer
	Restic           repository.Restic
	PruneService     *prune.Service
	StaleAfter       time.Duration
	DefaultRetention config.Retention

	pruneMu sync.Mutex
}

func (e *ControlActionExecutor) Agents() []grpcserver.AgentSnapshot {
	if e.GRPC == nil {
		return nil
	}
	return e.GRPC.Agents()
}

func (e *ControlActionExecutor) AgentByNode(node string) (grpcserver.AgentSnapshot, bool) {
	if e.GRPC == nil {
		return grpcserver.AgentSnapshot{}, false
	}
	return e.GRPC.AgentByNode(node)
}

func (e *ControlActionExecutor) VolumesForNode(node string) ([]*pb.LocalVolume, time.Time, bool) {
	if e.GRPC == nil {
		return nil, time.Time{}, false
	}
	return e.GRPC.VolumesForNode(node)
}

func (e *ControlActionExecutor) GetOperation(id string) (grpcserver.OperationRecord, bool) {
	if e.GRPC == nil {
		return grpcserver.OperationRecord{}, false
	}
	return e.GRPC.GetOperation(id)
}

func (e *ControlActionExecutor) ActiveLeases() []manager.Lease {
	if e.Quiescer == nil {
		return nil
	}
	return e.Quiescer.ActiveLeases()
}

func (e *ControlActionExecutor) SwarmNodes(_ context.Context) ([]string, error) {
	agents := e.Agents()
	names := make([]string, 0, len(agents))
	seen := make(map[string]struct{}, len(agents))
	for _, a := range agents {
		name := a.Hostname
		if name == "" {
			name = a.NodeID
		}
		if _, ok := seen[name]; !ok && name != "" {
			seen[name] = struct{}{}
			names = append(names, name)
		}
	}
	sort.Strings(names)
	return names, nil
}

func (e *ControlActionExecutor) Preflight(ctx context.Context, action string, req ActionRequest) (map[string]any, error) {
	switch action {
	case "init":
		return map[string]any{
			"action":  "init",
			"summary": "Initialize the restic repository if it does not already exist (idempotent no-op if already initialized).",
		}, nil
	case "forget":
		if _, err := snapshot.PathForTarget(req.Target); err != nil {
			return nil, err
		}
		return map[string]any{
			"action":      "forget",
			"target":      req.Target,
			"destructive": true,
			"summary":     fmt.Sprintf("Remove all snapshots of retired target %s (space is reclaimed on next prune).", req.Target),
		}, nil
	case "prune":
		return map[string]any{
			"action":      "prune",
			"destructive": true,
			"summary":     "Run unlock, per-target retention forget, exclusive repository prune, rotating data check, and stale/duplicate check.",
		}, nil
	case "release":
		if req.Settings.Lease == "" {
			return nil, errors.New("lease ID is required")
		}
		return map[string]any{
			"action":      "release",
			"lease":       req.Settings.Lease,
			"destructive": true,
			"summary":     fmt.Sprintf("Release quiesce lease %s and restore affected Swarm services.", req.Settings.Lease),
		}, nil
	case "backup":
		nodes, err := e.resolveBackupNodes(req.Node)
		if err != nil {
			return nil, err
		}
		return map[string]any{
			"action":           "backup",
			"nodes":            nodes,
			"target":           req.Target,
			"include_inactive": req.Settings.IncludeInactive,
			"summary":          fmt.Sprintf("Dispatch backup now to %d online agent(s).", len(nodes)),
		}, nil
	case "restore":
		return e.preflightRestore(ctx, req)
	case "relabel":
		return e.preflightRelabel(ctx, req)
	default:
		return nil, fmt.Errorf("unsupported action %q", action)
	}
}

func (e *ControlActionExecutor) Execute(ctx context.Context, action string, req ActionRequest) (string, any, error) {
	switch action {
	case "init":
		if e.Restic == nil {
			return "", nil, errors.New("repository client is unavailable")
		}
		created, err := repository.Initialize(ctx, e.Restic)
		if err != nil {
			return "", nil, err
		}
		return "init", map[string]any{"created": created}, nil
	case "forget":
		if e.Restic == nil {
			return "", nil, errors.New("repository client is unavailable")
		}
		count, err := repository.ForgetTarget(ctx, e.Restic, req.Target)
		if err != nil {
			return "", nil, err
		}
		return "forget", map[string]any{"target": req.Target, "forgotten": count}, nil
	case "prune":
		if e.PruneService == nil {
			return "", nil, errors.New("prune service is unavailable")
		}
		e.pruneMu.Lock()
		defer e.pruneMu.Unlock()
		analysis, err := e.PruneService.Run(ctx)
		if err != nil {
			return "", nil, err
		}
		return "prune", map[string]any{
			"status":     "completed",
			"stale":      len(analysis.Stale),
			"duplicates": len(analysis.Duplicates),
		}, nil
	case "release":
		if e.Quiescer == nil {
			return "", nil, errors.New("quiesce coordinator is unavailable")
		}
		if err := e.Quiescer.Release(ctx, req.Settings.Lease, "ok"); err != nil {
			return "", nil, err
		}
		return "release", map[string]any{"lease": req.Settings.Lease, "released": true}, nil
	case "backup":
		return e.executeBackup(ctx, req)
	case "restore":
		return e.executeRestore(ctx, req)
	case "relabel":
		return e.executeRelabel(ctx, req)
	default:
		return "", nil, fmt.Errorf("unsupported action %q", action)
	}
}

func (e *ControlActionExecutor) resolveBackupNodes(requested string) ([]string, error) {
	if e.GRPC == nil {
		return nil, errors.New("gRPC control server is unavailable")
	}
	if requested != "" {
		snap, ok := e.GRPC.AgentByNode(requested)
		if !ok || !snap.Online {
			return nil, fmt.Errorf("%w: %s", grpcserver.ErrAgentOffline, requested)
		}
		return []string{snap.Hostname}, nil
	}
	var online []string
	for _, a := range e.GRPC.Agents() {
		if a.Online {
			online = append(online, a.Hostname)
		}
	}
	if len(online) == 0 {
		return nil, errors.New("no online agents are connected")
	}
	return online, nil
}

func (e *ControlActionExecutor) executeBackup(ctx context.Context, req ActionRequest) (string, any, error) {
	nodes, err := e.resolveBackupNodes(req.Node)
	if err != nil {
		return "", nil, err
	}
	var targets []string
	if req.Target != "" {
		targets = []string{req.Target}
	}
	results := make([]map[string]any, 0, len(nodes))
	var firstOpID string
	for _, node := range nodes {
		rec, err := e.GRPC.Dispatch(ctx, node, &pb.DispatchOperation{
			Spec: &pb.DispatchOperation_BackupNow{
				BackupNow: &pb.BackupNowSpec{
					Targets:         targets,
					IncludeInactive: req.Settings.IncludeInactive,
				},
			},
		})
		if err != nil {
			return firstOpID, nil, err
		}
		if firstOpID == "" {
			firstOpID = rec.ID
		}
		final, err := e.GRPC.WaitOperation(ctx, rec.ID)
		if err != nil {
			return firstOpID, nil, err
		}
		results = append(results, map[string]any{
			"node":         node,
			"operation_id": final.ID,
			"status":       final.Status,
			"message":      final.Result.GetMessage(),
			"succeeded":    final.Result.GetBackup().GetSucceeded(),
			"failed":       final.Result.GetBackup().GetFailed(),
			"inactive":     final.Result.GetBackup().GetInactive(),
		})
		if final.Status != "completed" {
			return firstOpID, map[string]any{"runs": results}, errors.New(final.Result.GetMessage())
		}
	}
	return firstOpID, map[string]any{"runs": results}, nil
}

func (e *ControlActionExecutor) preflightRestore(ctx context.Context, req ActionRequest) (map[string]any, error) {
	if e.GRPC == nil || e.Restic == nil {
		return nil, errors.New("restore backend is unavailable")
	}
	if req.Node == "" {
		return nil, errors.New("destination node is required")
	}
	if _, err := snapshot.PathForTarget(req.Target); err != nil {
		return nil, err
	}
	agentSnap, ok := e.GRPC.AgentByNode(req.Node)
	if !ok || !agentSnap.Online {
		return nil, fmt.Errorf("%w: %s", grpcserver.ErrAgentOffline, req.Node)
	}
	dest := req.Settings.As
	if dest == "" {
		dest = strings.TrimPrefix(req.Target, "volume:")
	}

	queries := &repository.Queries{Restic: e.Restic, StaleAfter: e.StaleAfter}
	snaps, err := queries.SnapshotMetadata(ctx, req.Target)
	if err != nil {
		return nil, err
	}
	staleAfter := e.StaleAfter
	if staleAfter <= 0 {
		staleAfter = 36 * time.Hour
	}
	selected, err := repository.SelectRestoreSnapshot(snaps, req.Snapshot, "", time.Now().UTC(), staleAfter)
	if err != nil {
		return nil, err
	}

	rec, err := e.GRPC.Dispatch(ctx, agentSnap.NodeID, &pb.DispatchOperation{
		Spec: &pb.DispatchOperation_RestorePreflight{
			RestorePreflight: &pb.RestorePreflightSpec{
				Target:            req.Target,
				DestinationVolume: dest,
			},
		},
	})
	if err != nil {
		return nil, err
	}
	final, err := e.GRPC.WaitOperation(ctx, rec.ID)
	if err != nil {
		return nil, err
	}
	if final.Status != "completed" {
		return nil, errors.New(final.Result.GetMessage())
	}
	local := final.Result.GetRestorePreflight()
	var refusals []string
	if local.GetExists() && !local.GetEmpty() && !req.Settings.Overwrite {
		refusals = append(refusals, "destination volume exists and is not empty (enable overwrite or choose a new volume name)")
	}
	if len(local.GetConsumers()) > 0 && !req.Settings.Force && !req.Settings.Quiesce {
		refusals = append(refusals, fmt.Sprintf("destination volume is mounted by %d local container(s)", len(local.GetConsumers())))
	} else if req.Settings.Quiesce && !req.Settings.Force {
		if standalone := countStandaloneConsumers(local.GetConsumers(), true); standalone > 0 {
			refusals = append(refusals, fmt.Sprintf("destination volume is mounted by %d running standalone non-Swarm container(s) that cannot be quiesced", standalone))
		}
	}

	out := map[string]any{
		"action":             "restore",
		"target":             req.Target,
		"node":               agentSnap.Hostname,
		"destination_volume": dest,
		"snapshot":           selected.ID,
		"snapshot_node":      selected.Node,
		"snapshot_time":      selected.Time.UTC().Format(time.RFC3339),
		"exists":             local.GetExists(),
		"empty":              local.GetEmpty(),
		"local_consumers":    len(local.GetConsumers()),
		"overwrite":          req.Settings.Overwrite,
		"safety_copy":        req.Settings.SafetyCopy,
		"quiesce":            req.Settings.Quiesce,
		"refusals":           refusals,
	}
	if e.Quiescer != nil && req.Settings.Quiesce {
		preview, err := e.Quiescer.Preview(ctx, manager.QuiesceRequest{
			Target:    "volume:" + dest,
			NodeID:    agentSnap.NodeID,
			Purpose:   "restore",
			RequestID: rec.ID,
		})
		if err != nil {
			refusals = append(refusals, "quiesce preview failed: "+err.Error())
			out["refusals"] = refusals
		} else {
			out["quiesce_services"] = preview.Services
		}
	}
	if len(refusals) > 0 {
		return out, errors.New(strings.Join(refusals, "; "))
	}
	return out, nil
}

func (e *ControlActionExecutor) executeRestore(ctx context.Context, req ActionRequest) (string, any, error) {
	if e.GRPC == nil || e.Restic == nil {
		return "", nil, errors.New("restore backend is unavailable")
	}
	agentSnap, ok := e.GRPC.AgentByNode(req.Node)
	if !ok || !agentSnap.Online {
		return "", nil, fmt.Errorf("%w: %s", grpcserver.ErrAgentOffline, req.Node)
	}
	dest := req.Settings.As
	if dest == "" {
		dest = strings.TrimPrefix(req.Target, "volume:")
	}
	queries := &repository.Queries{Restic: e.Restic, StaleAfter: e.StaleAfter}
	snaps, err := queries.SnapshotMetadata(ctx, req.Target)
	if err != nil {
		return "", nil, err
	}
	staleAfter := e.StaleAfter
	if staleAfter <= 0 {
		staleAfter = 36 * time.Hour
	}
	selected, err := repository.SelectRestoreSnapshot(snaps, req.Snapshot, "", time.Now().UTC(), staleAfter)
	if err != nil {
		return "", nil, err
	}

	rec, err := e.GRPC.Dispatch(ctx, agentSnap.NodeID, &pb.DispatchOperation{
		Spec: &pb.DispatchOperation_Restore{
			Restore: &pb.RestoreSpec{
				Target:            req.Target,
				SnapshotId:        selected.ID,
				DestinationVolume: dest,
				Overwrite:         req.Settings.Overwrite,
				SafetyCopy:        req.Settings.SafetyCopy,
				Force:             req.Settings.Force,
				Quiesce:           req.Settings.Quiesce,
				SnapshotLabels:    selected.Labels,
			},
		},
	})
	if err != nil {
		return "", nil, err
	}
	final, err := e.GRPC.WaitOperation(ctx, rec.ID)
	if err != nil {
		return rec.ID, nil, err
	}
	if final.Status != "completed" {
		return rec.ID, nil, errors.New(final.Result.GetMessage())
	}
	res := final.Result.GetRestore()
	payload := map[string]any{
		"operation_id":       final.ID,
		"node":               agentSnap.Hostname,
		"destination_volume": res.GetDestinationVolume(),
		"snapshot_id":        res.GetSnapshotId(),
		"safety_snapshot_id": res.GetSafetySnapshotId(),
		"created_volume":     res.GetCreatedVolume(),
		"verified":           res.GetVerified(),
		"files_verified":     res.GetFilesVerified(),
	}
	if selected.Node != "" && selected.Node != agentSnap.Hostname {
		payload["move_reminder"] = fmt.Sprintf(
			"Previous snapshots came from node %s. Remove or unlabel the old volume on %s once the workload runs on %s.",
			selected.Node, selected.Node, agentSnap.Hostname,
		)
	}
	return final.ID, payload, nil
}

func (e *ControlActionExecutor) preflightRelabel(ctx context.Context, req ActionRequest) (map[string]any, error) {
	if e.GRPC == nil {
		return nil, errors.New("relabel backend is unavailable")
	}
	if req.Node == "" {
		return nil, errors.New("node is required")
	}
	volName := strings.TrimPrefix(req.Target, "volume:")
	if _, err := snapshot.PathForTarget("volume:" + volName); err != nil {
		return nil, err
	}
	agentSnap, ok := e.GRPC.AgentByNode(req.Node)
	if !ok || !agentSnap.Online {
		return nil, fmt.Errorf("%w: %s", grpcserver.ErrAgentOffline, req.Node)
	}
	rec, err := e.GRPC.Dispatch(ctx, agentSnap.NodeID, &pb.DispatchOperation{
		Spec: &pb.DispatchOperation_RelabelPreflight{
			RelabelPreflight: &pb.RelabelPreflightSpec{
				VolumeName:  volName,
				SetLabels:   req.Settings.Set,
				UnsetLabels: req.Settings.Unset,
			},
		},
	})
	if err != nil {
		return nil, err
	}
	final, err := e.GRPC.WaitOperation(ctx, rec.ID)
	if err != nil {
		return nil, err
	}
	if final.Status != "completed" {
		return nil, errors.New(final.Result.GetMessage())
	}
	local := final.Result.GetRelabelPreflight()
	var refusals []string
	if !local.GetEligible() {
		refusals = append(refusals, local.GetIneligibleReason())
	}
	if len(local.GetConsumers()) > 0 && !req.Settings.Force && !req.Settings.Quiesce {
		refusals = append(refusals, fmt.Sprintf("volume is mounted by %d local container(s) (enable quiesce or stop consuming services)", len(local.GetConsumers())))
	} else if req.Settings.Quiesce && !req.Settings.Force {
		if standalone := countStandaloneConsumers(local.GetConsumers(), false); standalone > 0 {
			refusals = append(refusals, fmt.Sprintf("volume is mounted by %d standalone non-Swarm container(s) that cannot be quiesced", standalone))
		}
	}
	out := map[string]any{
		"action":           "relabel",
		"volume":           volName,
		"node":             agentSnap.Hostname,
		"exists":           local.GetExists(),
		"eligible":         local.GetEligible(),
		"current_labels":   local.GetCurrentLabels(),
		"resulting_labels": local.GetResultingLabels(),
		"local_consumers":  len(local.GetConsumers()),
		"quiesce":          req.Settings.Quiesce,
		"refusals":         refusals,
	}
	if e.Quiescer != nil && req.Settings.Quiesce {
		preview, err := e.Quiescer.Preview(ctx, manager.QuiesceRequest{
			Target:    "volume:" + volName,
			NodeID:    agentSnap.NodeID,
			Purpose:   "relabel",
			RequestID: rec.ID,
		})
		if err != nil {
			refusals = append(refusals, "quiesce preview failed: "+err.Error())
			out["refusals"] = refusals
		} else {
			out["quiesce_services"] = preview.Services
		}
	}
	if len(refusals) > 0 {
		return out, errors.New(strings.Join(refusals, "; "))
	}
	return out, nil
}

func countStandaloneConsumers(consumers []*pb.LocalConsumer, runningOnly bool) int {
	count := 0
	for _, c := range consumers {
		if runningOnly && !c.GetRunning() {
			continue
		}
		if strings.TrimSpace(c.GetServiceId()) == "" {
			count++
		}
	}
	return count
}

func (e *ControlActionExecutor) executeRelabel(ctx context.Context, req ActionRequest) (string, any, error) {
	if e.GRPC == nil {
		return "", nil, errors.New("relabel backend is unavailable")
	}
	volName := strings.TrimPrefix(req.Target, "volume:")
	agentSnap, ok := e.GRPC.AgentByNode(req.Node)
	if !ok || !agentSnap.Online {
		return "", nil, fmt.Errorf("%w: %s", grpcserver.ErrAgentOffline, req.Node)
	}
	rec, err := e.GRPC.Dispatch(ctx, agentSnap.NodeID, &pb.DispatchOperation{
		Spec: &pb.DispatchOperation_Relabel{
			Relabel: &pb.RelabelSpec{
				VolumeName:  volName,
				SetLabels:   req.Settings.Set,
				UnsetLabels: req.Settings.Unset,
				Force:       req.Settings.Force,
				Quiesce:     req.Settings.Quiesce,
			},
		},
	})
	if err != nil {
		return "", nil, err
	}
	final, err := e.GRPC.WaitOperation(ctx, rec.ID)
	if err != nil {
		return rec.ID, nil, err
	}
	res := final.Result.GetRelabel()
	payload := map[string]any{
		"operation_id":          final.ID,
		"node":                  agentSnap.Hostname,
		"volume":                volName,
		"confirmed_snapshot_id": res.GetConfirmedSnapshotId(),
		"applied_labels":        res.GetAppliedLabels(),
		"volume_removed":        res.GetVolumeRemoved(),
		"verified":              res.GetVerified(),
	}
	if final.Status != "completed" {
		if res.GetVolumeRemoved() && res.GetConfirmedSnapshotId() != "" {
			payload["recovery_hint"] = fmt.Sprintf(
				"Volume %s was removed after snapshot %s was confirmed. Use Restore in the Web UI targeting volume:%s on node %s with snapshot %s.",
				volName, res.GetConfirmedSnapshotId(), volName, agentSnap.Hostname, res.GetConfirmedSnapshotId(),
			)
		}
		return final.ID, payload, errors.New(final.Result.GetMessage())
	}
	return final.ID, payload, nil
}

// --- Additional live-control GET handlers on *Server ---

func (s *Server) SetActionExecutor(executor ActionExecutor) {
	s.actions = executor
}

func (s *Server) SetLiveControl(control LiveControl) {
	s.live = control
}

func (s *Server) nodeVolumes(w http.ResponseWriter, r *http.Request, nodeName string) {
	if s.live == nil {
		s.writeError(w, http.StatusServiceUnavailable, "LIVE_CONTROL_UNAVAILABLE", "Live agent inventory is unavailable", Refresh{})
		return
	}
	volumes, observedAt, ok := s.live.VolumesForNode(nodeName)
	if !ok {
		s.writeError(w, http.StatusNotFound, "NODE_NOT_FOUND", "Node is not registered with the manager", Refresh{})
		return
	}
	items := make([]map[string]any, 0, len(volumes))
	for _, v := range volumes {
		var createdAt *string
		if v.GetCreatedAt() != nil {
			formatted := v.GetCreatedAt().AsTime().UTC().Format(time.RFC3339)
			createdAt = &formatted
		}
		items = append(items, map[string]any{
			"name":                  v.GetName(),
			"created_at":            createdAt,
			"labels":                v.GetLabels(),
			"status":                volumeStatusString(v.GetStatus()),
			"validation_error":      v.GetValidationError(),
			"active":                v.GetActive(),
			"running_containers":    v.GetRunningContainers(),
			"effective_retention":   v.GetEffectiveRetention(),
			"effective_consistency": v.GetEffectiveConsistency(),
		})
	}
	refreshed := s.now().UTC()
	if !observedAt.IsZero() {
		refreshed = observedAt.UTC()
	}
	s.writeJSON(w, http.StatusOK, map[string]any{
		"node":    nodeName,
		"volumes": items,
	}, nil, Refresh{RefreshedAt: refreshed.Format(time.RFC3339), Source: "live", Stale: false})
}

func (s *Server) leasesRoute(w http.ResponseWriter, _ *http.Request) {
	if s.live == nil {
		s.writeJSON(w, http.StatusOK, []any{}, nil, Refresh{RefreshedAt: s.now().UTC().Format(time.RFC3339), Source: "live", Stale: false})
		return
	}
	active := s.live.ActiveLeases()
	items := make([]map[string]any, 0, len(active))
	for _, l := range active {
		items = append(items, map[string]any{
			"lease_id":   l.ID,
			"target":     l.Target,
			"node_id":    l.NodeID,
			"purpose":    l.Purpose,
			"expires_at": l.ExpiresAt.UTC().Format(time.RFC3339),
			"max_until":  l.MaxUntil.UTC().Format(time.RFC3339),
			"services":   l.Services,
		})
	}
	s.writeJSON(w, http.StatusOK, items, nil, Refresh{RefreshedAt: s.now().UTC().Format(time.RFC3339), Source: "live", Stale: false})
}

func (s *Server) operationRoute(w http.ResponseWriter, r *http.Request) {
	if s.live == nil {
		s.writeError(w, http.StatusServiceUnavailable, "LIVE_CONTROL_UNAVAILABLE", "Operation tracker is unavailable", Refresh{})
		return
	}
	id, err := url.PathUnescape(strings.TrimPrefix(r.URL.Path, "/api/v1/operations/"))
	if err != nil || id == "" {
		s.writeError(w, http.StatusBadRequest, "INVALID_OPERATION_ID", "Invalid operation ID", Refresh{})
		return
	}
	rec, ok := s.live.GetOperation(id)
	if !ok {
		s.writeError(w, http.StatusNotFound, "OPERATION_NOT_FOUND", "Operation not found", Refresh{})
		return
	}
	s.writeJSON(w, http.StatusOK, map[string]any{
		"id":          rec.ID,
		"request_id":  rec.RequestID,
		"node_id":     rec.NodeID,
		"hostname":    rec.Hostname,
		"status":      rec.Status,
		"started_at":  rec.StartedAt.UTC().Format(time.RFC3339),
		"finished_at": formatOptionalTime(rec.FinishedAt),
		"progress":    rec.Progress,
		"message":     rec.Result.GetMessage(),
		"error_code":  rec.Result.GetErrorCode(),
	}, nil, Refresh{RefreshedAt: s.now().UTC().Format(time.RFC3339), Source: "live", Stale: false})
}

func volumeStatusString(st pb.VolumeStatus) string {
	switch st {
	case pb.VolumeStatus_VOLUME_STATUS_OPTED_IN:
		return "opted_in"
	case pb.VolumeStatus_VOLUME_STATUS_DISABLED:
		return "disabled"
	case pb.VolumeStatus_VOLUME_STATUS_UNLABELED:
		return "unlabeled"
	case pb.VolumeStatus_VOLUME_STATUS_INVALID:
		return "invalid"
	default:
		return "unknown"
	}
}

func formatOptionalTime(t time.Time) *string {
	if t.IsZero() {
		return nil
	}
	formatted := t.UTC().Format(time.RFC3339)
	return &formatted
}
