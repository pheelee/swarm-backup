//go:build linux

package integrationtest

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pheelee/swarm-backup/internal/checkstatus"
	"github.com/pheelee/swarm-backup/internal/ui"
)

func TestE2EBackupActiveCopyExcludesMoveAndPrune(t *testing.T) {
	env := newE2EEnv(t, nil)
	env.initRepo(t)

	// Idempotent second init should also succeed.
	env.initRepo(t)

	// 1. Active volume on node-a with excludes and a CACHEDIR.TAG file.
	appDir := env.cluster.addVolume(t, "node-a", "app_data", map[string]string{
		"backup.enable":      "true",
		"backup.consistency": "crash",
		"backup.retention":   "7/4",
		"backup.exclude":     "/cache;*.tmp",
	}, nil)
	if err := os.MkdirAll(filepath.Join(appDir, "cache"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(appDir, "sub", "cache"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(appDir, "keep.txt"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(appDir, "CACHEDIR.TAG"), []byte("Signature: 8a477f597d28d172789f06886806bc55\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(appDir, "cache", "drop-root.txt"), []byte("excluded\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(appDir, "sub", "cache", "keep-nested.txt"), []byte("root-anchored keeps nested\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(appDir, "sub", "scratch.tmp"), []byte("excluded tmp\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	appSvcID := env.cluster.addReplicatedService("app", "node-a", "app_data", 1)

	// 2. Inactive opted-in volume on node-a (no running consumer).
	coldDir := env.cluster.addVolume(t, "node-a", "cold_data", map[string]string{
		"backup.enable": "true",
	}, nil)
	if err := os.WriteFile(filepath.Join(coldDir, "archive.txt"), []byte("cold\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Default backup on node-a: backs up active app_data, skips inactive cold_data.
	res, apiErr := env.runAction(t, "backup", ui.ActionRequest{
		Node: "node-a",
	})
	if apiErr != nil || res == nil || res.Status != "completed" {
		t.Fatalf("backup active only failed: res=%+v err=%+v", res, apiErr)
	}

	var targetsResp struct {
		Data []struct {
			Target string `json:"target"`
			Node   string `json:"node"`
		} `json:"data"`
	}
	env.apiGET(t, "/api/v1/targets?refresh=1", &targetsResp)
	if len(targetsResp.Data) != 1 || targetsResp.Data[0].Target != "volume:app_data" {
		t.Fatalf("expected only active volume:app_data, got %+v", targetsResp.Data)
	}

	// Verify excludes & CACHEDIR.TAG preservation by inspecting restic ls on the snapshot.
	type snapshotsEnvelope struct {
		Data struct {
			Snapshots []struct {
				ID   string `json:"id"`
				Node string `json:"node"`
				Kind string `json:"kind"`
			} `json:"snapshots"`
		} `json:"data"`
	}
	var appSnaps snapshotsEnvelope
	env.apiGET(t, "/api/v1/targets/volume:app_data/snapshots?refresh=1", &appSnaps)
	if len(appSnaps.Data.Snapshots) != 1 {
		t.Fatalf("expected 1 snapshot for volume:app_data, got %d", len(appSnaps.Data.Snapshots))
	}
	snapID := appSnaps.Data.Snapshots[0].ID
	lsRes, err := env.resticClient.Run(context.Background(), "ls", snapID)
	if err != nil {
		t.Fatalf("restic ls: %v", err)
	}
	listing := string(lsRes.Stdout)
	for _, mustExist := range []string{"keep.txt", "CACHEDIR.TAG", "sub/cache/keep-nested.txt"} {
		if !strings.Contains(listing, mustExist) {
			t.Errorf("expected %q in snapshot listing, got:\n%s", mustExist, listing)
		}
	}
	for _, mustExclude := range []string{"drop-root.txt", "scratch.tmp"} {
		if strings.Contains(listing, mustExclude) {
			t.Errorf("expected %q to be excluded from snapshot, got:\n%s", mustExclude, listing)
		}
	}

	// Backup with include_inactive=true picks up cold_data.
	res, apiErr = env.runAction(t, "backup", ui.ActionRequest{
		Node:     "node-a",
		Settings: ui.ActionSettings{IncludeInactive: true},
	})
	if apiErr != nil || res == nil || res.Status != "completed" {
		t.Fatalf("backup include_inactive failed: res=%+v err=%+v", res, apiErr)
	}
	env.apiGET(t, "/api/v1/targets?refresh=1", &targetsResp)
	if len(targetsResp.Data) != 2 {
		t.Fatalf("expected 2 targets after include_inactive, got %+v", targetsResp.Data)
	}

	// 3. Wrong volume-root verification refused + post-check mismatch cleans up snapshot.
	agentA := env.agents["node-a"]
	volRootA := env.cluster.nodeRoots["node-a"]
	origVerifier := agentA.executor.BackupRunner.Verifier
	agentA.executor.BackupRunner.Verifier = noopVerifier{volRoot: volRootA, verifyErr: errors.New("wrong volume root mount")}
	res, apiErr = env.runAction(t, "backup", ui.ActionRequest{
		Node:   "node-a",
		Target: "volume:app_data",
	})
	if apiErr == nil && (res == nil || res.Status != "failed") {
		t.Fatalf("expected backup to fail when pre-check verifier rejects volume root, got res=%+v", res)
	}

	// Post-check mismatch: pre-check passes, post-check fails -> snapshot is cleaned up.
	var beforeSnaps snapshotsEnvelope
	env.apiGET(t, "/api/v1/targets/volume:app_data/snapshots?refresh=1", &beforeSnaps)
	agentA.executor.BackupRunner.Verifier = noopVerifier{volRoot: volRootA, unchangedErr: errors.New("mount changed mid-backup")}
	res, apiErr = env.runAction(t, "backup", ui.ActionRequest{
		Node:   "node-a",
		Target: "volume:app_data",
	})
	if apiErr == nil && (res == nil || res.Status != "failed") {
		t.Fatalf("expected backup to fail on post-check verification mismatch, got res=%+v", res)
	}
	var afterSnaps snapshotsEnvelope
	env.apiGET(t, "/api/v1/targets/volume:app_data/snapshots?refresh=1", &afterSnaps)
	if len(afterSnaps.Data.Snapshots) != len(beforeSnaps.Data.Snapshots) {
		t.Fatalf("post-check mismatch should have cleaned up snapshot: before=%d after=%d", len(beforeSnaps.Data.Snapshots), len(afterSnaps.Data.Snapshots))
	}
	agentA.executor.BackupRunner.Verifier = origVerifier

	// 4. Cross-node move parent continuity: stop app on node-a, start on node-b, back up on node-b.
	env.cluster.removeServiceContainers("node-a", appSvcID)
	appDirB := env.cluster.addVolume(t, "node-b", "app_data", map[string]string{
		"backup.enable":      "true",
		"backup.consistency": "crash",
		"backup.retention":   "7/4",
	}, nil)
	if err := os.WriteFile(filepath.Join(appDirB, "keep.txt"), []byte("hello on node-b\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	env.cluster.addReplicatedService("app-b", "node-b", "app_data", 1)

	res, apiErr = env.runAction(t, "backup", ui.ActionRequest{
		Node:   "node-b",
		Target: "volume:app_data",
	})
	if apiErr != nil || res == nil || res.Status != "completed" {
		t.Fatalf("backup on node-b failed: res=%+v err=%+v", res, apiErr)
	}
	env.apiGET(t, "/api/v1/targets/volume:app_data/snapshots?refresh=1", &afterSnaps)
	if len(afterSnaps.Data.Snapshots) < 2 {
		t.Fatalf("expected continuous history with >=2 snapshots for volume:app_data, got %d", len(afterSnaps.Data.Snapshots))
	}
	if afterSnaps.Data.Snapshots[0].Node != "node-b" {
		t.Fatalf("expected newest snapshot on node-b, got %q", afterSnaps.Data.Snapshots[0].Node)
	}

	// 5. Manager prune + rotating data-check persistence.
	res, apiErr = env.runAction(t, "prune", ui.ActionRequest{})
	if apiErr != nil || res == nil || res.Status != "completed" {
		t.Fatalf("prune failed: res=%+v err=%+v", res, apiErr)
	}
	rawCheck, err := os.ReadFile(env.checkStatusPath)
	if err != nil {
		t.Fatalf("read persisted check status: %v", err)
	}
	var st checkstatus.Record
	if err := json.Unmarshal(rawCheck, &st); err != nil {
		t.Fatalf("decode persisted check status: %v", err)
	}
	if st.Status != "passed" || st.Subset <= 0 || st.TotalSubsets <= 0 {
		t.Fatalf("unexpected persisted check status: %+v", st)
	}
}

func TestE2EForgetTarget(t *testing.T) {
	env := newE2EEnv(t, nil)
	env.initRepo(t)

	volDir := env.cluster.addVolume(t, "node-a", "test-backup_nginx_data", map[string]string{
		"backup.enable":      "true",
		"backup.consistency": "crash",
		"backup.retention":   "7/4",
	}, nil)
	if err := os.WriteFile(filepath.Join(volDir, "index.html"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	env.cluster.addReplicatedService("nginx", "node-a", "test-backup_nginx_data", 1)

	res, apiErr := env.runAction(t, "backup", ui.ActionRequest{
		Node:   "node-a",
		Target: "volume:test-backup_nginx_data",
	})
	if apiErr != nil || res == nil || res.Status != "completed" {
		t.Fatalf("backup failed: res=%+v err=%+v", res, apiErr)
	}

	var before struct {
		Data struct {
			Snapshots []struct {
				ID string `json:"id"`
			} `json:"snapshots"`
		} `json:"data"`
	}
	env.apiGET(t, "/api/v1/targets/volume:test-backup_nginx_data/snapshots", &before)
	if len(before.Data.Snapshots) != 1 {
		t.Fatalf("expected 1 snapshot before forget, got %d", len(before.Data.Snapshots))
	}

	res, apiErr = env.runAction(t, "forget", ui.ActionRequest{
		Target: "volume:test-backup_nginx_data",
	})
	if apiErr != nil || res == nil || res.Status != "completed" {
		t.Fatalf("forget failed: res=%+v err=%+v", res, apiErr)
	}

	// Verify cache was invalidated without needing ?refresh=1.
	var after struct {
		Data struct {
			Snapshots []struct {
				ID string `json:"id"`
			} `json:"snapshots"`
		} `json:"data"`
	}
	env.apiGET(t, "/api/v1/targets/volume:test-backup_nginx_data/snapshots", &after)
	if len(after.Data.Snapshots) != 0 {
		t.Fatalf("expected 0 snapshots after forget, got %d", len(after.Data.Snapshots))
	}
}
