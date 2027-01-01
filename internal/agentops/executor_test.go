package agentops

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/pheelee/swarm-backup/internal/agent"
	"github.com/pheelee/swarm-backup/internal/alerts"
	"github.com/pheelee/swarm-backup/internal/config"
	"github.com/pheelee/swarm-backup/internal/dockeragent"
	pb "github.com/pheelee/swarm-backup/internal/gen/swarmbackup/v1"
	"github.com/pheelee/swarm-backup/internal/restic"
	"github.com/pheelee/swarm-backup/internal/snapshot"
)

type fakeAlerts struct{}

func (fakeAlerts) Notify(context.Context, alerts.Alert) error { return nil }

type fakeVerifier struct {
	root *snapshot.RootMetadata
}

func (f fakeVerifier) Verify(_ context.Context, _ agent.Target) (agent.SourceIdentity, error) {
	return agent.SourceIdentity{Root: f.root}, nil
}

func (fakeVerifier) VerifyUnchanged(context.Context, agent.Target, agent.SourceIdentity) error {
	return nil
}

type fakeLease struct {
	ctx      context.Context
	services []string
	released bool
}

func (l *fakeLease) Context() context.Context { return l.ctx }
func (l *fakeLease) Services() []string       { return l.services }
func (l *fakeLease) Err() error               { return nil }
func (l *fakeLease) Release(context.Context, error) error {
	l.released = true
	return nil
}

type fakeQuiescer struct {
	lease   *fakeLease
	purpose pb.LeasePurpose
}

func (q *fakeQuiescer) AcquireForPurpose(
	ctx context.Context,
	_, _ string,
	purpose pb.LeasePurpose,
	_ string,
) (agent.Lease, error) {
	q.purpose = purpose
	if q.lease == nil {
		q.lease = &fakeLease{ctx: ctx}
	} else if q.lease.ctx == nil {
		q.lease.ctx = ctx
	}
	return q.lease, nil
}

type fakeRelabelDocker struct {
	root               string
	volumes            map[string]dockeragent.Volume
	containers         []dockeragent.Container
	removedContainers  []string
	removedVolumes     []string
	createdVolumes     []dockeragent.VolumeCreateOptions
	volumeCreateErr    error
}

func (d *fakeRelabelDocker) Info(context.Context) (dockeragent.Info, error) {
	return dockeragent.Info{ID: "node-1", Name: "worker-1", SwarmNodeID: "swarm-1"}, nil
}

func (d *fakeRelabelDocker) VolumeList(context.Context, map[string][]string) ([]dockeragent.Volume, error) {
	out := make([]dockeragent.Volume, 0, len(d.volumes))
	for _, v := range d.volumes {
		out = append(out, v)
	}
	return out, nil
}

func (d *fakeRelabelDocker) VolumeInspect(_ context.Context, name string) (dockeragent.Volume, error) {
	v, ok := d.volumes[name]
	if !ok {
		return dockeragent.Volume{}, errors.New("no such volume")
	}
	return v, nil
}

func (d *fakeRelabelDocker) ContainerList(context.Context, map[string][]string) ([]dockeragent.Container, error) {
	return append([]dockeragent.Container(nil), d.containers...), nil
}

func (d *fakeRelabelDocker) ContainerInspect(_ context.Context, id string) (dockeragent.Container, error) {
	for _, c := range d.containers {
		if c.ID == id {
			return c, nil
		}
	}
	return dockeragent.Container{}, errors.New("no such container")
}

func (d *fakeRelabelDocker) VolumeRemove(_ context.Context, name string) error {
	d.removedVolumes = append(d.removedVolumes, name)
	delete(d.volumes, name)
	return os.RemoveAll(filepath.Join(d.root, name))
}

func (d *fakeRelabelDocker) VolumeCreate(_ context.Context, opts dockeragent.VolumeCreateOptions) error {
	if d.volumeCreateErr != nil {
		return d.volumeCreateErr
	}
	d.createdVolumes = append(d.createdVolumes, opts)
	dataDir := filepath.Join(d.root, opts.Name, "_data")
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		return err
	}
	d.volumes[opts.Name] = dockeragent.Volume{
		Name:       opts.Name,
		Driver:     opts.Driver,
		Mountpoint: dataDir,
		Options:    copyMap(opts.Options),
		Labels:     copyMap(opts.Labels),
		CreatedAt:  time.Now().UTC().Format(time.RFC3339Nano),
	}
	return nil
}

func (d *fakeRelabelDocker) RemoveExitedLeasedContainer(_ context.Context, id, serviceID, taskID string) error {
	d.removedContainers = append(d.removedContainers, id)
	remaining := make([]dockeragent.Container, 0, len(d.containers))
	for _, c := range d.containers {
		if c.ID == id && !c.Running && c.State == "exited" &&
			c.Labels[swarmServiceIDLabelKey] == serviceID &&
			c.Labels[swarmTaskIDLabelKey] == taskID {
			continue
		}
		remaining = append(remaining, c)
	}
	d.containers = remaining
	return nil
}

type fakeOpsRestic struct {
	snapshotID   string
	snapshotTags []string
	sourcePath   string
	restoreFile  string
	restoreBody  string
	restoreMeta  *snapshot.RootMetadata
}

func (r *fakeOpsRestic) Run(_ context.Context, command string, args ...string) (restic.Result, error) {
	switch command {
	case "restore":
		var targetDir string
		for i := 0; i < len(args)-1; i++ {
			if args[i] == "--target" {
				targetDir = args[i+1]
			}
		}
		if err := os.MkdirAll(targetDir, 0o755); err != nil {
			return restic.Result{}, err
		}
		if r.restoreFile != "" {
			if err := os.WriteFile(filepath.Join(targetDir, r.restoreFile), []byte(r.restoreBody), 0o644); err != nil {
				return restic.Result{}, err
			}
		}
		return restic.Result{}, nil
	case "cat":
		// Support both parent-tree root xattr lookup and full tree verification.
		if len(args) >= 2 && strings.HasSuffix(args[len(args)-1], "/_data") {
			nodes := []map[string]any{}
			if r.restoreFile != "" {
				nodes = append(nodes, map[string]any{
					"name":  r.restoreFile,
					"type":  "file",
					"size":  len(r.restoreBody),
					"mode":  0o644,
					"uid":   os.Getuid(),
					"gid":   os.Getgid(),
					"mtime": time.Now().UTC().Format(time.RFC3339Nano),
				})
			}
			raw, _ := json.Marshal(map[string]any{"nodes": nodes})
			return restic.Result{Stdout: raw}, nil
		}
		// Parent directory tree containing the "_data" node for root xattrs.
		raw, _ := json.Marshal(map[string]any{
			"nodes": []map[string]any{{
				"name": "_data",
				"type": "dir",
				"mode": uint32(os.ModeDir | 0o755),
			}},
		})
		return restic.Result{Stdout: raw}, nil
	default:
		return restic.Result{}, nil
	}
}

func (r *fakeOpsRestic) RunJSON(_ context.Context, command string, args ...string) ([]json.RawMessage, error) {
	switch command {
	case "backup":
		r.snapshotTags = nil
		for i := 0; i < len(args)-1; i++ {
			if args[i] == "--tag" {
				r.snapshotTags = append(r.snapshotTags, args[i+1])
			}
		}
		msg, _ := json.Marshal(map[string]any{
			"message_type": "summary",
			"snapshot_id":  r.snapshotID,
		})
		return []json.RawMessage{msg}, nil
	case "snapshots":
		tags := r.snapshotTags
		if len(tags) == 0 && r.restoreMeta != nil {
			var err error
			tags, err = snapshot.BuildTags(snapshot.Metadata{
				Target:        "volume:db",
				Node:          "worker-1",
				Kind:          snapshot.KindBackup,
				VolumeCreated: time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC).Unix(),
				Retention:     config.Retention{Daily: 7, Weekly: 4},
				Consistency:   config.ConsistencyCrash,
				Labels:        map[string]string{"backup.enable": "true"},
				Root:          r.restoreMeta,
			})
			if err != nil {
				return nil, err
			}
		}
		item := map[string]any{
			"id":    r.snapshotID,
			"time":  time.Date(2026, 12, 25, 2, 0, 0, 0, time.UTC).Format(time.RFC3339),
			"paths": []string{r.sourcePath},
			"tags":  tags,
		}
		raw, _ := json.Marshal(item)
		return []json.RawMessage{raw}, nil
	case "stats":
		raw, _ := json.Marshal(map[string]any{"total_size": 1024})
		return []json.RawMessage{raw}, nil
	default:
		return nil, nil
	}
}

func TestRelabelOnboardsUnlabeledVolumeAndRemovesExitedLeasedContainer(t *testing.T) {
	root := t.TempDir()
	dataDir := filepath.Join(root, "app_data", "_data")
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		t.Fatal(err)
	}
	rootMeta, err := agent.ReadSourceRootMetadata(dataDir)
	if err != nil {
		t.Fatal(err)
	}

	docker := &fakeRelabelDocker{
		root: root,
		volumes: map[string]dockeragent.Volume{
			"app_data": {
				Name:       "app_data",
				Driver:     "local",
				Mountpoint: dataDir,
				CreatedAt:  time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC).Format(time.RFC3339Nano),
				Labels:     map[string]string{"com.docker.stack.namespace": "web"},
			},
		},
		containers: []dockeragent.Container{
			{
				ID:      "exited-task-ctr",
				State:   "exited",
				Running: false,
				Labels: map[string]string{
					swarmServiceIDLabelKey: "svc-web",
					swarmTaskIDLabelKey:    "task-1",
				},
				Mounts: []dockeragent.Mount{{Type: "volume", Name: "app_data"}},
			},
		},
	}

	resticFake := &fakeOpsRestic{
		snapshotID:  "1234567890abcdef",
		sourcePath:  "/source/volumes/app_data/_data",
		restoreMeta: rootMeta,
	}
	discoverer, err := agent.NewDiscoverer(docker, fakeAlerts{}, config.Retention{Daily: 7, Weekly: 4})
	if err != nil {
		t.Fatal(err)
	}
	quiescer := &fakeQuiescer{lease: &fakeLease{services: []string{"svc-web"}}}
	inventoryDirty := false

	exec := &Executor{
		Docker:     docker,
		Restic:     resticFake,
		Discoverer: discoverer,
		BackupRunner: &agent.BackupRunner{
			Restic:   resticFake,
			Verifier: fakeVerifier{root: rootMeta},
			Docker:   docker,
			Alerts:   fakeAlerts{},
		},
		Quiescer:         quiescer,
		SourceVerifier:   fakeVerifier{root: rootMeta},
		TargetVerifier:   fakeVerifier{root: rootMeta},
		DefaultRetention: config.Retention{Daily: 7, Weekly: 4},
		StaleAfter:       36 * time.Hour,
		NodeName:         "worker-1",
		SwarmNodeID:      "swarm-1",
		SourceRoot:       root,
		TargetRoot:       root,
		OnInventoryDirty: func() { inventoryDirty = true },
	}

	// Preflight should mark unlabeled volume as eligible and show merged labels.
	pre := exec.ExecuteOperation(context.Background(), &pb.DispatchOperation{
		OperationId: "op-pre",
		Spec: &pb.DispatchOperation_RelabelPreflight{
			RelabelPreflight: &pb.RelabelPreflightSpec{
				VolumeName: "app_data",
				SetLabels:  map[string]string{"backup.enable": "true", "backup.consistency": "stop"},
			},
		},
	}, nil)
	if pre.GetStatus() != pb.OperationStatus_OPERATION_STATUS_COMPLETED ||
		!pre.GetRelabelPreflight().GetEligible() ||
		pre.GetRelabelPreflight().GetResultingLabels()["backup.enable"] != "true" {
		t.Fatalf("unexpected relabel preflight: %+v", pre)
	}

	// Execute relabel with quiesce=true.
	res := exec.ExecuteOperation(context.Background(), &pb.DispatchOperation{
		OperationId: "op-relabel",
		Spec: &pb.DispatchOperation_Relabel{
			Relabel: &pb.RelabelSpec{
				VolumeName: "app_data",
				SetLabels:  map[string]string{"backup.enable": "true", "backup.consistency": "stop"},
				Quiesce:    true,
			},
		},
	}, nil)
	if res.GetStatus() != pb.OperationStatus_OPERATION_STATUS_COMPLETED {
		t.Fatalf("relabel failed: %+v", res)
	}
	if quiescer.purpose != pb.LeasePurpose_LEASE_PURPOSE_RELABEL || !quiescer.lease.released {
		t.Fatalf("expected relabel lease to be acquired and released: purpose=%v released=%t", quiescer.purpose, quiescer.lease.released)
	}
	if len(docker.removedContainers) != 1 || docker.removedContainers[0] != "exited-task-ctr" {
		t.Fatalf("expected exited leased container removal, got %v", docker.removedContainers)
	}
	if len(docker.createdVolumes) != 1 || docker.createdVolumes[0].Labels["backup.enable"] != "true" ||
		docker.createdVolumes[0].Labels["com.docker.stack.namespace"] != "web" {
		t.Fatalf("unexpected recreated volume labels: %+v", docker.createdVolumes)
	}
	if !inventoryDirty || !res.GetRelabel().GetVerified() || res.GetRelabel().GetConfirmedSnapshotId() != "1234567890abcdef" {
		t.Fatalf("unexpected relabel result: %+v dirty=%t", res.GetRelabel(), inventoryDirty)
	}
}

func TestRelabelReportsConfirmedSnapshotOnPostRemoveFailure(t *testing.T) {
	root := t.TempDir()
	dataDir := filepath.Join(root, "db", "_data")
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		t.Fatal(err)
	}
	rootMeta, err := agent.ReadSourceRootMetadata(dataDir)
	if err != nil {
		t.Fatal(err)
	}

	docker := &fakeRelabelDocker{
		root: root,
		volumes: map[string]dockeragent.Volume{
			"db": {Name: "db", Driver: "local", Mountpoint: dataDir, CreatedAt: time.Now().UTC().Format(time.RFC3339Nano)},
		},
		volumeCreateErr: errors.New("disk full during volume create"),
	}
	resticFake := &fakeOpsRestic{
		snapshotID:  "deadbeef12345678",
		sourcePath:  "/source/volumes/db/_data",
		restoreMeta: rootMeta,
	}
	discoverer, _ := agent.NewDiscoverer(docker, fakeAlerts{}, config.Retention{Daily: 7, Weekly: 4})
	exec := &Executor{
		Docker:     docker,
		Restic:     resticFake,
		Discoverer: discoverer,
		BackupRunner: &agent.BackupRunner{
			Restic:   resticFake,
			Verifier: fakeVerifier{root: rootMeta},
			Docker:   docker,
			Alerts:   fakeAlerts{},
		},
		SourceVerifier:   fakeVerifier{root: rootMeta},
		TargetVerifier:   fakeVerifier{root: rootMeta},
		DefaultRetention: config.Retention{Daily: 7, Weekly: 4},
		NodeName:         "worker-1",
		SourceRoot:       root,
		TargetRoot:       root,
	}

	res := exec.ExecuteOperation(context.Background(), &pb.DispatchOperation{
		OperationId: "op-relabel-fail",
		Spec: &pb.DispatchOperation_Relabel{
			Relabel: &pb.RelabelSpec{
				VolumeName: "db",
				SetLabels:  map[string]string{"backup.enable": "true"},
			},
		},
	}, nil)
	if res.GetStatus() != pb.OperationStatus_OPERATION_STATUS_FAILED ||
		!res.GetRelabel().GetVolumeRemoved() ||
		res.GetRelabel().GetConfirmedSnapshotId() != "deadbeef12345678" {
		t.Fatalf("expected post-remove failure with confirmed snapshot ID, got %+v", res)
	}
}

func TestExecuteRelabelPreflightAndRelabelRefuseSwarmBackupVolume(t *testing.T) {
	root := t.TempDir()
	cacheDir := filepath.Join(root, "sb_cache", "_data")
	if err := os.MkdirAll(cacheDir, 0o755); err != nil {
		t.Fatal(err)
	}
	docker := &fakeRelabelDocker{
		root: root,
		volumes: map[string]dockeragent.Volume{
			"sb_cache": {
				Name:       "sb_cache",
				Driver:     "local",
				Mountpoint: cacheDir,
				Labels:     map[string]string{"com.docker.stack.namespace": "backup"},
			},
		},
		containers: []dockeragent.Container{
			{
				ID:     "agent-1",
				State:  "running",
				Labels: map[string]string{"swarm-backup.component": "agent"},
				Mounts: []dockeragent.Mount{{Type: "volume", Name: "sb_cache"}},
			},
		},
	}
	exec := &Executor{
		Docker:           docker,
		DefaultRetention: config.Retention{Daily: 7, Weekly: 4},
		NodeName:         "worker-1",
		SelfContainerID:  "agent-1",
		SourceRoot:       root,
		TargetRoot:       root,
	}

	pf := exec.ExecuteOperation(context.Background(), &pb.DispatchOperation{
		OperationId: "op-pf-sb-cache",
		Spec: &pb.DispatchOperation_RelabelPreflight{
			RelabelPreflight: &pb.RelabelPreflightSpec{
				VolumeName: "sb_cache",
				SetLabels:  map[string]string{"backup.enable": "true"},
			},
		},
	}, nil)
	if pf.GetRelabelPreflight().GetEligible() {
		t.Fatalf("expected sb_cache to be ineligible for relabel preflight, got %+v", pf.GetRelabelPreflight())
	}

	rel := exec.ExecuteOperation(context.Background(), &pb.DispatchOperation{
		OperationId: "op-relabel-sb-cache",
		Spec: &pb.DispatchOperation_Relabel{
			Relabel: &pb.RelabelSpec{
				VolumeName: "sb_cache",
				SetLabels:  map[string]string{"backup.enable": "true"},
				Quiesce:    false,
				Force:      true,
			},
		},
	}, nil)
	if rel.GetStatus() != pb.OperationStatus_OPERATION_STATUS_FAILED && rel.GetStatus() != pb.OperationStatus_OPERATION_STATUS_REFUSED {
		t.Fatalf("expected relabel of sb_cache to fail/refuse, got %+v", rel)
	}
}

func TestRestoreCreatesMissingVolumeAndRefusesNonEmptyWithoutOverwrite(t *testing.T) {
	root := t.TempDir()
	existingDir := filepath.Join(root, "existing", "_data")
	if err := os.MkdirAll(existingDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(existingDir, "keep.txt"), []byte("data"), 0o644); err != nil {
		t.Fatal(err)
	}
	rootMeta, err := agent.ReadSourceRootMetadata(existingDir)
	if err != nil {
		t.Fatal(err)
	}

	docker := &fakeRelabelDocker{
		root: root,
		volumes: map[string]dockeragent.Volume{
			"existing": {Name: "existing", Driver: "local", Mountpoint: existingDir},
		},
	}
	resticFake := &fakeOpsRestic{
		snapshotID:  "abcdef1234567890",
		sourcePath:  "/source/volumes/db/_data",
		restoreMeta: rootMeta,
	}
	discoverer, _ := agent.NewDiscoverer(docker, fakeAlerts{}, config.Retention{Daily: 7, Weekly: 4})
	exec := &Executor{
		Docker:           docker,
		Restic:           resticFake,
		Discoverer:       discoverer,
		TargetVerifier:   fakeVerifier{root: rootMeta},
		DefaultRetention: config.Retention{Daily: 7, Weekly: 4},
		NodeName:         "worker-1",
		SourceRoot:       root,
		TargetRoot:       root,
	}

	// Non-empty destination without overwrite -> refused.
	refused := exec.ExecuteOperation(context.Background(), &pb.DispatchOperation{
		OperationId: "op-refuse",
		Spec: &pb.DispatchOperation_Restore{
			Restore: &pb.RestoreSpec{
				Target:            "volume:db",
				SnapshotId:        "abcdef1234567890",
				DestinationVolume: "existing",
				Overwrite:         false,
			},
		},
	}, nil)
	if refused.GetStatus() != pb.OperationStatus_OPERATION_STATUS_REFUSED || refused.GetErrorCode() != "DESTINATION_NOT_EMPTY" {
		t.Fatalf("expected DESTINATION_NOT_EMPTY refusal, got %+v", refused)
	}

	// Missing destination -> created with snapshot labels and verified.
	okRes := exec.ExecuteOperation(context.Background(), &pb.DispatchOperation{
		OperationId: "op-restore",
		Spec: &pb.DispatchOperation_Restore{
			Restore: &pb.RestoreSpec{
				Target:            "volume:db",
				SnapshotId:        "abcdef1234567890",
				DestinationVolume: "fresh_db",
				SnapshotLabels:    map[string]string{"backup.enable": "true"},
			},
		},
	}, nil)
	if okRes.GetStatus() != pb.OperationStatus_OPERATION_STATUS_COMPLETED ||
		!okRes.GetRestore().GetCreatedVolume() || !okRes.GetRestore().GetVerified() {
		t.Fatalf("expected verified restore into new volume, got %+v", okRes)
	}
}
