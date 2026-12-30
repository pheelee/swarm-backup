package repository

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/pheelee/swarm-backup/internal/config"
	"github.com/pheelee/swarm-backup/internal/dockeragent"
	"github.com/pheelee/swarm-backup/internal/restic"
)

type relabelWorkerDocker struct {
	root        string
	volume      dockeragent.Volume
	removed     bool
	createError error
}

func (d *relabelWorkerDocker) Info(context.Context) (dockeragent.Info, error) {
	return dockeragent.Info{}, nil
}

func (d *relabelWorkerDocker) VolumeList(context.Context, map[string][]string) ([]dockeragent.Volume, error) {
	return nil, nil
}

func (d *relabelWorkerDocker) VolumeInspect(context.Context, string) (dockeragent.Volume, error) {
	return d.volume, nil
}

func (d *relabelWorkerDocker) ContainerList(context.Context, map[string][]string) ([]dockeragent.Container, error) {
	return nil, nil
}

func (d *relabelWorkerDocker) ContainerInspect(context.Context, string) (dockeragent.Container, error) {
	return dockeragent.Container{}, errors.New("unexpected container inspect")
}

func (d *relabelWorkerDocker) VolumeRemove(_ context.Context, name string) error {
	if name != d.volume.Name {
		return errors.New("unexpected volume remove")
	}
	if err := os.RemoveAll(filepath.Dir(d.volume.Mountpoint)); err != nil {
		return err
	}
	d.removed = true
	return nil
}

func (d *relabelWorkerDocker) RemoveExitedLeasedContainer(context.Context, string, string, string) error {
	return nil
}

func (d *relabelWorkerDocker) VolumeCreate(_ context.Context, options dockeragent.VolumeCreateOptions) error {
	if d.createError != nil {
		return d.createError
	}
	path := filepath.Join(d.root, options.Name, "_data")
	if err := os.MkdirAll(path, 0o755); err != nil {
		return err
	}
	d.volume = dockeragent.Volume{
		Name: options.Name, Driver: options.Driver, Mountpoint: path,
		Options:   cloneRelabelLabels(options.Options),
		Labels:    cloneRelabelLabels(options.Labels),
		CreatedAt: time.Now().UTC().Format(time.RFC3339Nano),
	}
	return nil
}

type relabelWorkerRestic struct {
	snapshotID  string
	tags        []string
	tree        []byte
	content     []byte
	mtime       time.Time
	restorePath string
}

func (r *relabelWorkerRestic) Run(_ context.Context, command string, args ...string) (restic.Result, error) {
	switch command {
	case "restore":
		target := args[2]
		filename := filepath.Join(target, "data.txt")
		if err := os.WriteFile(filename, r.content, 0o600); err != nil {
			return restic.Result{}, err
		}
		if err := os.Chmod(filename, 0o640); err != nil {
			return restic.Result{}, err
		}
		if !r.mtime.IsZero() {
			if err := os.Chtimes(filename, r.mtime, r.mtime); err != nil {
				return restic.Result{}, err
			}
		}
		r.restorePath = args[0]
		return restic.Result{}, nil
	case "cat":
		if len(args) == 2 && args[0] == "tree" {
			if strings.HasSuffix(args[1], ":/source/volumes/db") {
				return restic.Result{Stdout: []byte(`{"nodes":[{"name":"_data","type":"dir"}]}`)}, nil
			}
			return restic.Result{Stdout: r.tree}, nil
		}
	}
	return restic.Result{}, nil
}

func (r *relabelWorkerRestic) RunJSON(
	_ context.Context,
	command string,
	args ...string,
) ([]json.RawMessage, error) {
	switch command {
	case "backup":
		for index := 0; index+1 < len(args); index++ {
			if args[index] == "--tag" {
				r.tags = append(r.tags, args[index+1])
			}
		}
		return []json.RawMessage{json.RawMessage(
			`{"message_type":"summary","snapshot_id":"0123456789abcdef"}`,
		)}, nil
	case "snapshots":
		message, err := json.Marshal(struct {
			ID   string    `json:"id"`
			Time time.Time `json:"time"`
			Tags []string  `json:"tags"`
		}{r.snapshotID, time.Now().UTC(), r.tags})
		if err != nil {
			return nil, err
		}
		return []json.RawMessage{message}, nil
	case "stats":
		return []json.RawMessage{json.RawMessage(`{"total_size":1}`)}, nil
	default:
		return nil, errors.New("unexpected restic JSON command")
	}
}

func TestExecuteRelabelWorkerBacksUpRecreatesAndVerifies(t *testing.T) {
	root := t.TempDir()
	dataPath := filepath.Join(root, "db", "_data")
	if err := os.MkdirAll(dataPath, 0o755); err != nil {
		t.Fatal(err)
	}
	sourceFile := filepath.Join(dataPath, "data.txt")
	content := []byte("durable volume data")
	if err := os.WriteFile(sourceFile, content, 0o640); err != nil {
		t.Fatal(err)
	}
	mtime := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	if err := os.Chtimes(sourceFile, mtime, mtime); err != nil {
		t.Fatal(err)
	}
	tree := restoreWorkerTreeForFile(t, sourceFile, "data.txt")
	resticClient := &relabelWorkerRestic{
		snapshotID: "0123456789abcdef", tree: tree, content: content, mtime: mtime,
	}
	oldCreated := time.Date(2025, 1, 2, 0, 0, 0, 0, time.UTC)
	docker := &relabelWorkerDocker{
		root: root,
		volume: dockeragent.Volume{
			Name: "db", Driver: "local", Mountpoint: dataPath,
			CreatedAt: oldCreated.Format(time.RFC3339Nano),
			Options:   map[string]string{"type": "ext4"},
			Labels: map[string]string{
				"app.owner": "database", "backup.enable": "false",
			},
		},
	}
	options := relabelWorkerOptions{
		Volume: "db", Set: map[string]string{
			"backup.enable": "true", "backup.retention": "7/4",
		},
	}
	result, err := executeRelabelWorker(
		context.Background(),
		config.Config{DefaultRetention: config.Retention{Daily: 7, Weekly: 4}},
		resticClient, docker, "job", "worker-a", root, relabelTestMountInfo, relabelTestMountInfo, options, docker.volume,
		map[string]string{
			"app.owner": "database", "backup.enable": "true", "backup.retention": "7/4",
		},
		config.VolumeSettings{
			Enabled: true, Retention: config.Retention{Daily: 7, Weekly: 4},
			Consistency: config.ConsistencyCrash,
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	if result.SnapshotID != "0123456789abcdef" || !result.VolumeRemoved ||
		!result.ContentVerified || !result.MetadataVerified || !docker.removed {
		t.Fatalf("relabel did not finish and verify: result=%+v removed=%t", result, docker.removed)
	}
	if docker.volume.Labels["backup.enable"] != "true" ||
		docker.volume.Labels["app.owner"] != "database" ||
		docker.volume.Options["type"] != "ext4" {
		t.Fatalf("re-created volume lost labels or driver options: %+v", docker.volume)
	}
	restored, err := os.ReadFile(filepath.Join(docker.volume.Mountpoint, "data.txt"))
	if err != nil || string(restored) != string(content) {
		t.Fatalf("restored file = %q, %v", restored, err)
	}
	if resticClient.restorePath != "0123456789abcdef:/source/volumes/db/_data" {
		t.Fatal("restore did not select the backed-up volume subtree")
	}
}

func TestExecuteRelabelWorkerReturnsRecoveryDataAfterRemoveFailure(t *testing.T) {
	root := t.TempDir()
	dataPath := filepath.Join(root, "db", "_data")
	if err := os.MkdirAll(dataPath, 0o755); err != nil {
		t.Fatal(err)
	}
	sourceFile := filepath.Join(dataPath, "data.txt")
	if err := os.WriteFile(sourceFile, []byte("durable"), 0o640); err != nil {
		t.Fatal(err)
	}
	sourceInfo, err := os.Stat(sourceFile)
	if err != nil {
		t.Fatal(err)
	}
	resticClient := &relabelWorkerRestic{
		snapshotID: "0123456789abcdef", tree: restoreWorkerTreeForFile(t, sourceFile, "data.txt"),
		content: []byte("durable"), mtime: sourceInfo.ModTime(),
	}
	docker := &relabelWorkerDocker{
		root: root, createError: errors.New("injected create failure"),
		volume: dockeragent.Volume{
			Name: "db", Driver: "local", Mountpoint: dataPath,
			CreatedAt: time.Now().UTC().Format(time.RFC3339Nano),
		},
	}
	result, err := executeRelabelWorker(
		context.Background(), config.Config{DefaultRetention: config.Retention{Daily: 7}},
		resticClient, docker, "job", "worker-a", root, relabelTestMountInfo, relabelTestMountInfo,
		relabelWorkerOptions{Volume: "db", Set: map[string]string{"backup.enable": "true"}},
		docker.volume, map[string]string{"backup.enable": "true"},
		config.VolumeSettings{Enabled: true, Retention: config.Retention{Daily: 7}, Consistency: config.ConsistencyCrash},
	)
	if err == nil {
		t.Fatal("injected volume-create failure was ignored")
	}
	if !result.VolumeRemoved || result.SnapshotID != "0123456789abcdef" || !docker.removed {
		t.Fatalf("failure omitted recovery metadata: result=%+v removed=%t", result, docker.removed)
	}
}

func relabelTestMountInfo() ([]byte, error) {
	return []byte("1 0 0:1 / / rw - ext4 /dev/root rw\n"), nil
}
