//go:build linux

package integrationtest

import (
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/pheelee/swarm-backup/internal/fixture"
	"github.com/pheelee/swarm-backup/internal/ui"
	"golang.org/x/sys/unix"
)

func populatePortableFixture(t *testing.T, root string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(root, "nested", "empty"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "data.bin"), []byte("swarm-backup\x00binary\npayload"), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "hardlink-a"), []byte("shared-inode-content"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(filepath.Join(root, "hardlink-a"), filepath.Join(root, "hardlink-b")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("data.bin", filepath.Join(root, "link-to-data")); err != nil {
		t.Fatal(err)
	}
	if err := unix.Mkfifo(filepath.Join(root, "pipe.fifo"), 0o620); err != nil {
		t.Fatal(err)
	}
	sparsePath := filepath.Join(root, "sparse.bin")
	f, err := os.OpenFile(sparsePath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write([]byte("head")); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	if _, err := f.Seek(4*1024*1024, io.SeekStart); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	if _, err := f.Write([]byte("tail")); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	_ = unix.Setxattr(filepath.Join(root, "data.bin"), "user.sb_test", []byte("test-xattr"), 0)
	_ = unix.Setxattr(root, "user.sb_root", []byte("root-meta"), 0)

	fixed := time.Date(2025, 6, 15, 10, 30, 0, 0, time.UTC)
	for _, p := range []string{
		filepath.Join(root, "data.bin"),
		filepath.Join(root, "nested", "empty"),
		filepath.Join(root, "nested"),
		root,
	} {
		if err := os.Chtimes(p, fixed, fixed); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chmod(root, 0o750); err != nil {
		t.Fatal(err)
	}
}

func TestE2ECrossNodeRestoreAndFidelity(t *testing.T) {
	env := newE2EEnv(t, nil)
	env.initRepo(t)

	srcDir := env.cluster.addVolume(t, "node-a", "fidelity", map[string]string{
		"backup.enable":      "true",
		"backup.consistency": "crash",
		"backup.retention":   "14/8",
	}, nil)
	populatePortableFixture(t, srcDir)
	env.cluster.addReplicatedService("fidelity-app", "node-a", "fidelity", 1)

	expectedManifest, err := fixture.CreateManifest(srcDir)
	if err != nil {
		t.Fatalf("CreateManifest(source): %v", err)
	}

	// Back up on node-a via Web UI API -> gRPC dispatch.
	res, apiErr := env.runAction(t, "backup", ui.ActionRequest{
		Node:   "node-a",
		Target: "volume:fidelity",
	})
	if apiErr != nil || res == nil || res.Status != "completed" {
		t.Fatalf("backup failed: res=%+v err=%+v", res, apiErr)
	}

	var snapsResp struct {
		Data struct {
			Snapshots []struct {
				ID   string `json:"id"`
				Kind string `json:"kind"`
			} `json:"snapshots"`
		} `json:"data"`
	}
	env.apiGET(t, "/api/v1/targets/volume:fidelity/snapshots?refresh=1", &snapsResp)
	if len(snapsResp.Data.Snapshots) != 1 {
		t.Fatalf("expected 1 snapshot, got %d", len(snapsResp.Data.Snapshots))
	}
	snapID := snapsResp.Data.Snapshots[0].ID

	// Restore onto node-b via Web UI API -> gRPC dispatch.
	res, apiErr = env.runAction(t, "restore", ui.ActionRequest{
		Node:     "node-b",
		Target:   "volume:fidelity",
		Snapshot: snapID,
	})
	if apiErr != nil || res == nil || res.Status != "completed" {
		t.Fatalf("cross-node restore failed: res=%+v err=%+v", res, apiErr)
	}

	// Verify restored volume labels and full filesystem manifest fidelity.
	volB, err := env.cluster.nodeClient("node-b").VolumeInspect(t.Context(), "fidelity")
	if err != nil {
		t.Fatalf("inspect restored volume on node-b: %v", err)
	}
	if volB.Labels["backup.enable"] != "true" || volB.Labels["backup.retention"] != "14/8" {
		t.Fatalf("restored volume labels mismatch: %+v", volB.Labels)
	}
	destDir := env.cluster.volumeDataDir("node-b", "fidelity")
	diffs, err := fixture.Compare(expectedManifest, destDir)
	if err != nil {
		t.Fatalf("fixture.Compare: %v", err)
	}
	if len(diffs) > 0 {
		t.Fatalf("cross-node restore manifest differences: %+v", diffs)
	}

	// Refusal on non-empty volume without overwrite=true.
	extraFile := filepath.Join(destDir, "extra-untracked.txt")
	if err := os.WriteFile(extraFile, []byte("should be deleted on overwrite\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	res, apiErr = env.runAction(t, "restore", ui.ActionRequest{
		Node:     "node-b",
		Target:   "volume:fidelity",
		Snapshot: snapID,
	})
	if apiErr == nil && (res == nil || res.Status != "failed") {
		t.Fatalf("expected restore onto non-empty volume without overwrite to be refused, got res=%+v", res)
	}

	// Overwrite with safety_copy=true deletes extra file and creates a kind=safety snapshot.
	res, apiErr = env.runAction(t, "restore", ui.ActionRequest{
		Node:     "node-b",
		Target:   "volume:fidelity",
		Snapshot: snapID,
		Settings: ui.ActionSettings{Overwrite: true, SafetyCopy: true},
	})
	if apiErr != nil || res == nil || res.Status != "completed" {
		t.Fatalf("restore overwrite+safety_copy failed: res=%+v err=%+v", res, apiErr)
	}
	if _, err := os.Stat(extraFile); !os.IsNotExist(err) {
		t.Fatalf("expected extra file to be deleted by --delete restore, stat err=%v", err)
	}
	env.apiGET(t, "/api/v1/targets/volume:fidelity/snapshots?refresh=1", &snapsResp)
	hasSafety := false
	for _, s := range snapsResp.Data.Snapshots {
		if s.Kind == "safety" {
			hasSafety = true
		}
	}
	if !hasSafety {
		t.Fatalf("expected kind=safety snapshot after overwrite with safety_copy=true, got %+v", snapsResp.Data.Snapshots)
	}
}

func TestE2EWebUIRelabelUnlabeledAndLabeledVolumes(t *testing.T) {
	env := newE2EEnv(t, nil)
	env.initRepo(t)

	// Create an UNLABELED volume with driver opts mounted by a running replicated service.
	legacyDir := env.cluster.addVolume(t, "node-a", "legacy_db", nil, map[string]string{"type": "tmpfs"})
	if err := os.WriteFile(filepath.Join(legacyDir, "pg.dat"), []byte("important-db-state\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	svcID := env.cluster.addReplicatedService("legacy-postgres", "node-a", "legacy_db", 1)
	expectedManifest, err := fixture.CreateManifest(legacyDir)
	if err != nil {
		t.Fatal(err)
	}

	// Trigger inventory refresh and verify Web UI sees legacy_db as unlabeled.
	env.agents["node-a"].client.TriggerInventoryPush()
	var invResp struct {
		Data struct {
			Node    string `json:"node"`
			Volumes []struct {
				Name  string `json:"name"`
				State string `json:"status"`
			} `json:"volumes"`
		} `json:"data"`
	}
	deadline := time.Now().Add(5 * time.Second)
	foundUnlabeled := false
	for time.Now().Before(deadline) {
		env.apiGET(t, "/api/v1/nodes/node-a/volumes", &invResp)
		for _, v := range invResp.Data.Volumes {
			if v.Name == "legacy_db" && v.State == "unlabeled" {
				foundUnlabeled = true
				break
			}
		}
		if foundUnlabeled {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if !foundUnlabeled {
		t.Fatalf("expected legacy_db to appear as unlabeled in node-a inventory, got %+v", invResp.Data.Volumes)
	}

	// Onboard via quiesced Relabel.
	res, apiErr := env.runAction(t, "relabel", ui.ActionRequest{
		Node:   "node-a",
		Target: "volume:legacy_db",
		Settings: ui.ActionSettings{
			Quiesce: true,
			Set: map[string]string{
				"backup.enable":      "true",
				"backup.consistency": "stop",
				"backup.retention":   "14/8",
			},
		},
	})
	if apiErr != nil || res == nil || res.Status != "completed" {
		t.Fatalf("relabel unlabeled volume failed: res=%+v err=%+v", res, apiErr)
	}
	if got := env.cluster.serviceReplicas(svcID); got != 1 {
		t.Fatalf("expected service replicas restored to 1 after relabel, got %d", got)
	}
	vol, err := env.cluster.nodeClient("node-a").VolumeInspect(t.Context(), "legacy_db")
	if err != nil {
		t.Fatal(err)
	}
	if vol.Labels["backup.enable"] != "true" || vol.Labels["backup.consistency"] != "stop" || vol.Labels["backup.retention"] != "14/8" {
		t.Fatalf("unexpected relabeled volume labels: %+v", vol.Labels)
	}
	if vol.Options["type"] != "tmpfs" {
		t.Fatalf("expected driver opts to be preserved across relabel, got %+v", vol.Options)
	}
	diffs, err := fixture.Compare(expectedManifest, env.cluster.volumeDataDir("node-a", "legacy_db"))
	if err != nil || len(diffs) > 0 {
		t.Fatalf("relabel content fidelity mismatch: err=%v diffs=%+v", err, diffs)
	}

	// Verify live inventory now reports legacy_db as opted_in.
	deadline = time.Now().Add(5 * time.Second)
	foundOptedIn := false
	for time.Now().Before(deadline) {
		env.apiGET(t, "/api/v1/nodes/node-a/volumes", &invResp)
		for _, v := range invResp.Data.Volumes {
			if v.Name == "legacy_db" && v.State == "opted_in" {
				foundOptedIn = true
				break
			}
		}
		if foundOptedIn {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if !foundOptedIn {
		t.Fatalf("expected legacy_db to be opted_in after relabel, got %+v", invResp.Data.Volumes)
	}

	// Relabel already-labeled volume (update retention to 30/12).
	res, apiErr = env.runAction(t, "relabel", ui.ActionRequest{
		Node:   "node-a",
		Target: "volume:legacy_db",
		Settings: ui.ActionSettings{
			Quiesce: true,
			Set: map[string]string{
				"backup.retention": "30/12",
			},
		},
	})
	if apiErr != nil || res == nil || res.Status != "completed" {
		t.Fatalf("relabel existing labeled volume failed: res=%+v err=%+v", res, apiErr)
	}
	vol, err = env.cluster.nodeClient("node-a").VolumeInspect(t.Context(), "legacy_db")
	if err != nil {
		t.Fatal(err)
	}
	if vol.Labels["backup.retention"] != "30/12" || vol.Labels["backup.enable"] != "true" {
		t.Fatalf("expected merged labels after second relabel, got %+v", vol.Labels)
	}
}
