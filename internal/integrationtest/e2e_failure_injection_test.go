//go:build linux

package integrationtest

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/pheelee/swarm-backup/internal/agent"
	"github.com/pheelee/swarm-backup/internal/dockeragent"
	"github.com/pheelee/swarm-backup/internal/fixture"
	pb "github.com/pheelee/swarm-backup/internal/gen/swarmbackup/v1"
	"github.com/pheelee/swarm-backup/internal/manager"
	"github.com/pheelee/swarm-backup/internal/ui"
)

func TestE2EQuiesceReplicatedAndGlobalServices(t *testing.T) {
	env := newE2EEnv(t, nil)
	env.initRepo(t)

	// Replicated service on node-a with stop consistency.
	repDir := env.cluster.addVolume(t, "node-a", "rep_db", map[string]string{
		"backup.enable":      "true",
		"backup.consistency": "stop",
	}, nil)
	if err := os.WriteFile(filepath.Join(repDir, "db.bin"), []byte("replicated"), 0o644); err != nil {
		t.Fatal(err)
	}
	repSvcID := env.cluster.addReplicatedService("rep-svc", "node-a", "rep_db", 1)

	// Global service running on BOTH node-a and node-b.
	globDirA := env.cluster.addVolume(t, "node-a", "glob_vol", map[string]string{
		"backup.enable":      "true",
		"backup.consistency": "stop",
	}, nil)
	if err := os.WriteFile(filepath.Join(globDirA, "a.txt"), []byte("global-a"), 0o644); err != nil {
		t.Fatal(err)
	}
	env.cluster.addVolume(t, "node-b", "glob_vol", map[string]string{
		"backup.enable":      "true",
		"backup.consistency": "stop",
	}, nil)
	globSvcID := env.cluster.addGlobalService("glob-svc", "glob_vol")
	nodeBContainerBefore := env.cluster.runningContainerIDForService("node-b", globSvcID)
	if nodeBContainerBefore == "" {
		t.Fatal("expected global service container running on node-b")
	}

	// Backup both stop-mode targets on node-a.
	res, apiErr := env.runAction(t, "backup", ui.ActionRequest{
		Node:   "node-a",
		Target: "volume:rep_db",
	})
	if apiErr != nil || res == nil || res.Status != "completed" {
		t.Fatalf("stop backup of replicated volume failed: res=%+v err=%+v alerts=%v", res, apiErr, env.alertsSnapshot())
	}
	if got := env.cluster.serviceReplicas(repSvcID); got != 1 {
		t.Fatalf("replicated service replicas not restored: got %d", got)
	}

	res, apiErr = env.runAction(t, "backup", ui.ActionRequest{
		Node:   "node-a",
		Target: "volume:glob_vol",
	})
	if apiErr != nil || res == nil || res.Status != "completed" {
		t.Fatalf("stop backup of global volume failed: res=%+v err=%+v", res, apiErr)
	}
	// Global container on node-b must never have restarted (same container ID, still running).
	nodeBContainerAfter := env.cluster.runningContainerIDForService("node-b", globSvcID)
	if nodeBContainerAfter != nodeBContainerBefore {
		t.Fatalf("global container on node-b restarted: before=%q after=%q", nodeBContainerBefore, nodeBContainerAfter)
	}
	if env.cluster.runningContainerIDForService("node-a", globSvcID) == "" {
		t.Fatal("global container on node-a was not restored after backup")
	}

	// Rerun idempotency: second backup succeeds cleanly.
	res, apiErr = env.runAction(t, "backup", ui.ActionRequest{
		Node:   "node-a",
		Target: "volume:rep_db",
	})
	if apiErr != nil || res == nil || res.Status != "completed" {
		t.Fatalf("rerun backup failed: res=%+v err=%+v", res, apiErr)
	}
}

func TestE2EFailureAgentKilledMidLease(t *testing.T) {
	shortLease := &manager.LeaseConfig{
		TTL:           400 * time.Millisecond,
		MaxDuration:   5 * time.Second,
		MaxConcurrent: 4,
	}
	env := newE2EEnv(t, shortLease)
	env.cluster.addVolume(t, "node-a", "lease_vol", map[string]string{
		"backup.enable":      "true",
		"backup.consistency": "stop",
	}, nil)
	svcID := env.cluster.addReplicatedService("lease-app", "node-a", "lease_vol", 1)

	// Acquire a real lease via node-a's gRPC client, then kill node-a without releasing.
	resp, err := env.agents["node-a"].client.AcquireLease(t.Context(), &pb.AcquireLeaseRequest{
		RequestId:   "req-kill-mid-lease",
		Target:      "volume:lease_vol",
		NodeId:      env.cluster.nodeIDByName("node-a"),
		Purpose:     pb.LeasePurpose_LEASE_PURPOSE_BACKUP,
		Consistency: "stop",
	})
	if err != nil || resp.GetLeaseId() == "" {
		t.Fatalf("AcquireLease failed: resp=%+v err=%v", resp, err)
	}
	if got := env.cluster.serviceReplicas(svcID); got != 0 {
		t.Fatalf("expected service scaled to 0 during lease, got %d", got)
	}

	env.stopAgent("node-a")
	time.Sleep(500 * time.Millisecond)

	// Manager sweep expires the abandoned lease and restores the service.
	if err := env.quiescer.Sweep(t.Context()); err != nil {
		t.Fatalf("quiescer.Sweep: %v", err)
	}
	if got := env.cluster.serviceReplicas(svcID); got != 1 {
		t.Fatalf("expected service restored to 1 after expired lease sweep, got %d", got)
	}
}

func TestE2EFailureAgentKilledMidOperation(t *testing.T) {
	env := newE2EEnv(t, nil)
	env.initRepo(t)

	dir := env.cluster.addVolume(t, "node-a", "kill_op_vol", map[string]string{
		"backup.enable": "true",
	}, nil)
	if err := os.WriteFile(filepath.Join(dir, "file.txt"), []byte("data"), 0o644); err != nil {
		t.Fatal(err)
	}
	env.cluster.addReplicatedService("kill-op-app", "node-a", "kill_op_vol", 1)

	started := make(chan struct{})
	env.agents["node-a"].executor.BackupRunner.Verifier = blockingVerifier{started: started}

	rec, err := env.controlSrv.Dispatch(t.Context(), "node-a", &pb.DispatchOperation{
		OperationId: "op-kill-mid-run",
		Spec: &pb.DispatchOperation_BackupNow{
			BackupNow: &pb.BackupNowSpec{Targets: []string{"volume:kill_op_vol"}},
		},
	})
	if err != nil {
		t.Fatalf("Dispatch: %v", err)
	}

	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("operation did not reach agent in time")
	}

	// Kill agent mid-operation.
	env.stopAgent("node-a")

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		cur, ok := env.controlSrv.GetOperation(rec.ID)
		if ok && cur.Status == "failed" {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	cur, _ := env.controlSrv.GetOperation(rec.ID)
	t.Fatalf("expected dispatched operation to fail when agent died mid-operation, got status=%q", cur.Status)
}

type blockingVerifier struct {
	started chan struct{}
}

func (b blockingVerifier) Verify(ctx context.Context, _ agent.Target) (agent.SourceIdentity, error) {
	select {
	case b.started <- struct{}{}:
	default:
	}
	select {
	case <-ctx.Done():
		return agent.SourceIdentity{}, ctx.Err()
	case <-time.After(10 * time.Second):
		return agent.SourceIdentity{}, nil
	}
}

func (b blockingVerifier) VerifyUnchanged(context.Context, agent.Target, agent.SourceIdentity) error {
	return nil
}

func TestE2EFailureManagerRestartedMidQuiesce(t *testing.T) {
	env := newE2EEnv(t, nil)
	env.cluster.addVolume(t, "node-a", "mgr_crash_vol", map[string]string{
		"backup.enable":      "true",
		"backup.consistency": "stop",
	}, nil)
	svcID := env.cluster.addReplicatedService("mgr-crash-app", "node-a", "mgr_crash_vol", 1)

	if _, err := env.quiescer.Quiesce(t.Context(), manager.QuiesceRequest{
		RequestID:   "req-mgr-crash",
		Target:      "volume:mgr_crash_vol",
		NodeID:      env.cluster.nodeIDByName("node-a"),
		Purpose:     "backup",
		Consistency: "stop",
	}); err != nil {
		t.Fatalf("Quiesce: %v", err)
	}
	if got := env.cluster.serviceReplicas(svcID); got != 0 {
		t.Fatalf("expected service scaled to 0, got %d", got)
	}

	// Simulate manager crash & fresh restart (empty in-memory lease table, same Swarm state).
	env.stopManager()
	env.startManager(t)
	if err := env.quiescer.Recover(t.Context()); err != nil {
		t.Fatalf("new manager startup Recover: %v", err)
	}
	if got := env.cluster.serviceReplicas(svcID); got != 1 {
		t.Fatalf("expected restarted manager startup sweep to restore service to 1 replica, got %d", got)
	}
}

func TestE2EFailureConsumerRedeployDuringLease(t *testing.T) {
	env := newE2EEnv(t, nil)
	env.cluster.addVolume(t, "node-a", "drift_vol", map[string]string{
		"backup.enable":      "true",
		"backup.consistency": "stop",
	}, nil)
	svcID := env.cluster.addReplicatedService("drift-app", "node-a", "drift_vol", 1)

	lease, err := env.quiescer.Quiesce(t.Context(), manager.QuiesceRequest{
		RequestID:   "req-drift",
		Target:      "volume:drift_vol",
		NodeID:      env.cluster.nodeIDByName("node-a"),
		Purpose:     "backup",
		Consistency: "stop",
	})
	if err != nil {
		t.Fatalf("Quiesce: %v", err)
	}

	// User redeploys service with a new image while lease is held.
	env.cluster.mutateServiceImage(svcID, "alpine:3.22")

	// Release should detect spec hash drift, preserve user's new spec, and send an alert.
	_ = env.quiescer.Release(t.Context(), lease.ID, "ok")

	svc, err := env.cluster.ServiceInspect(t.Context(), svcID)
	if err != nil {
		t.Fatal(err)
	}
	if svc.Spec.TaskTemplate.ContainerSpec.Image != "alpine:3.22" {
		t.Fatalf("expected user's redeployed image to be preserved, got %q", svc.Spec.TaskTemplate.ContainerSpec.Image)
	}
	if len(env.alertsSnapshot()) == 0 {
		t.Fatal("expected alert on consumer redeploy spec drift during lease release")
	}
}

func TestE2EFailureManagerUnreachableDuringStopBackup(t *testing.T) {
	env := newE2EEnv(t, nil)
	env.initRepo(t)

	dir := env.cluster.addVolume(t, "node-a", "stop_offline_vol", map[string]string{
		"backup.enable":      "true",
		"backup.consistency": "stop",
	}, nil)
	if err := os.WriteFile(filepath.Join(dir, "db.txt"), []byte("needs-quiesce"), 0o644); err != nil {
		t.Fatal(err)
	}
	env.cluster.addReplicatedService("stop-offline-app", "node-a", "stop_offline_vol", 1)

	// Stop the manager so node-a cannot reach the gRPC lease endpoint.
	env.stopManager()

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	res := env.agents["node-a"].executor.ExecuteOperation(ctx, &pb.DispatchOperation{
		OperationId: "scheduled-offline-stop",
		Spec: &pb.DispatchOperation_BackupNow{
			BackupNow: &pb.BackupNowSpec{Targets: []string{"volume:stop_offline_vol"}},
		},
	}, func(string, string) {})
	if res.GetStatus() != pb.OperationStatus_OPERATION_STATUS_FAILED {
		t.Fatalf("expected stop-consistency backup to fail closed when manager is unreachable, got %+v", res)
	}
	if len(env.alertsSnapshot()) == 0 {
		t.Fatal("expected direct agent Shoutrrr alert when manager is unreachable during stop backup")
	}
}

func TestE2EFailureInjectedPostRemovalRelabelAndRecovery(t *testing.T) {
	env := newE2EEnv(t, nil)
	env.initRepo(t)

	dir := env.cluster.addVolume(t, "node-a", "relabel_fail_vol", nil, nil)
	if err := os.WriteFile(filepath.Join(dir, "critical.dat"), []byte("must-survive-relabel-failure\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	expectedManifest, err := fixture.CreateManifest(dir)
	if err != nil {
		t.Fatal(err)
	}
	svcID := env.cluster.addReplicatedService("relabel-fail-app", "node-a", "relabel_fail_vol", 1)

	// Inject failure right after VolumeRemove (on VolumeCreate).
	env.cluster.mu.Lock()
	env.cluster.onVolumeCreate = func(_ string, opts dockeragent.VolumeCreateOptions) error {
		if opts.Name == "relabel_fail_vol" {
			return errors.New("injected VolumeCreate failure after VolumeRemove")
		}
		return nil
	}
	env.cluster.mu.Unlock()

	res, apiErr := env.runAction(t, "relabel", ui.ActionRequest{
		Node:   "node-a",
		Target: "volume:relabel_fail_vol",
		Settings: ui.ActionSettings{
			Quiesce: true,
			Set: map[string]string{
				"backup.enable": "true",
			},
		},
	})
	errMsg := ""
	if apiErr != nil {
		errMsg = apiErr.Message
	} else if res != nil && res.Status == "failed" {
		if m, ok := res.Error.(map[string]any); ok {
			errMsg, _ = m["message"].(string)
		}
	}
	if errMsg == "" {
		t.Fatalf("expected relabel to fail when VolumeCreate fails after VolumeRemove, got res=%+v err=%+v", res, apiErr)
	}
	// Error message must include the confirmed snapshot ID so the operator can recover.
	snapMatch := regexp.MustCompile(`snapshot\s+([0-9a-f]{8,64})`).FindStringSubmatch(strings.ToLower(errMsg))
	if len(snapMatch) < 2 {
		t.Fatalf("expected confirmed snapshot ID in post-removal relabel failure message, got %q", errMsg)
	}
	confirmedSnapID := snapMatch[1]

	// Clear injected failure and restore the volume from the confirmed snapshot ID.
	env.cluster.mu.Lock()
	env.cluster.onVolumeCreate = nil
	env.cluster.mu.Unlock()
	env.cluster.removeServiceContainers("node-a", svcID)

	res, restoreErr := env.runAction(t, "restore", ui.ActionRequest{
		Node:     "node-a",
		Target:   "volume:relabel_fail_vol",
		Snapshot: confirmedSnapID,
	})
	if restoreErr != nil || res == nil || res.Status != "completed" {
		t.Fatalf("recovery restore from confirmed relabel snapshot %s failed: res=%+v err=%+v", confirmedSnapID, res, restoreErr)
	}
	diffs, err := fixture.Compare(expectedManifest, env.cluster.volumeDataDir("node-a", "relabel_fail_vol"))
	if err != nil || len(diffs) > 0 {
		t.Fatalf("recovered volume manifest mismatch: err=%v diffs=%+v", err, diffs)
	}
}
