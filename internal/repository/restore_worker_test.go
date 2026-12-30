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
	"github.com/pheelee/swarm-backup/internal/snapshot"
)

type restoreWorkerDocker struct {
	volume     dockeragent.Volume
	containers []dockeragent.Container
}

func (d restoreWorkerDocker) Info(context.Context) (dockeragent.Info, error) {
	return dockeragent.Info{}, nil
}

func (d restoreWorkerDocker) VolumeList(context.Context, map[string][]string) ([]dockeragent.Volume, error) {
	return nil, nil
}

func (d restoreWorkerDocker) VolumeInspect(context.Context, string) (dockeragent.Volume, error) {
	return d.volume, nil
}

func (d restoreWorkerDocker) ContainerList(context.Context, map[string][]string) ([]dockeragent.Container, error) {
	return d.containers, nil
}

func (d restoreWorkerDocker) ContainerInspect(context.Context, string) (dockeragent.Container, error) {
	return dockeragent.Container{}, errors.New("unexpected container inspect")
}

type restoreWorkerRestic struct {
	calls    []string
	tree     []byte
	subtrees map[string][]byte
}

func (r *restoreWorkerRestic) Run(_ context.Context, command string, args ...string) (restic.Result, error) {
	r.calls = append(r.calls, strings.Join(append([]string{command}, args...), " "))
	if command == "cat" && len(args) == 2 {
		switch args[0] {
		case "tree":
			if strings.HasSuffix(args[1], ":/") {
				return restic.Result{Stdout: []byte(`{"nodes":[{"name":"restore","type":"dir"}]}`)}, nil
			}
			if strings.HasSuffix(args[1], ":/source/volumes/db") {
				return restic.Result{Stdout: []byte(`{"nodes":[{"name":"_data","type":"dir"}]}`)}, nil
			}
			return restic.Result{Stdout: r.tree}, nil
		case "blob":
			return restic.Result{Stdout: r.subtrees[args[1]]}, nil
		}
	}
	return restic.Result{}, nil
}

func TestExecuteRestoreWorkerRestoresSafetySnapshotPath(t *testing.T) {
	targetPath := t.TempDir()
	filename := filepath.Join(targetPath, "existing")
	if err := os.WriteFile(filename, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	root, err := readRestoredRootMetadata(targetPath)
	if err != nil {
		t.Fatal(err)
	}
	resticClient := &restoreWorkerRestic{tree: restoreWorkerTreeForFile(t, filename, "existing")}
	docker := restoreWorkerDocker{volume: dockeragent.Volume{
		Name: "db", Driver: "local", CreatedAt: time.Now().UTC().Format(time.RFC3339Nano),
	}}
	selected := SnapshotInfo{ID: "0123456789abcdef", Kind: snapshot.KindSafety, Root: root}
	options := restoreWorkerOptions{
		Target: "volume:db", SnapshotID: selected.ID, Destination: "db", Overwrite: true,
	}
	if _, err := executeRestoreWorker(context.Background(), configForRestoreWorkerTest(),
		resticClient, docker, "job", "node", options, selected, targetPath); err != nil {
		t.Fatal(err)
	}
	if len(resticClient.calls) != 3 ||
		!strings.HasPrefix(resticClient.calls[0], "restore 0123456789abcdef:/restore ") ||
		resticClient.calls[1] != "cat tree 0123456789abcdef:/" ||
		resticClient.calls[2] != "cat tree 0123456789abcdef:/restore" {
		t.Fatalf("unexpected safety snapshot operations: %v", resticClient.calls)
	}
}

func (r *restoreWorkerRestic) RunJSON(_ context.Context, command string, args ...string) ([]json.RawMessage, error) {
	r.calls = append(r.calls, strings.Join(append([]string{command}, args...), " "))
	return []json.RawMessage{json.RawMessage(`{"message_type":"summary","snapshot_id":"safety123"}`)}, nil
}

func TestParseRestoreWorkerArgsRequiresSafetyForSafeOverwrite(t *testing.T) {
	tests := []struct {
		name string
		args []string
		err  bool
	}{
		{name: "basic restore", args: []string{"volume:db", "0123456789abcdef", "db"}},
		{name: "safe overwrite", args: []string{"volume:db", "0123456789abcdef", "db", "--overwrite", "--safety-copy"}},
		{name: "safety copy alone", args: []string{"volume:db", "0123456789abcdef", "db", "--safety-copy"}, err: true},
		{name: "invalid destination", args: []string{"volume:db", "0123456789abcdef", "../db"}, err: true},
		{name: "invalid snapshot ID", args: []string{"volume:db", "not-an-id", "db"}, err: true},
		{name: "duplicate flag", args: []string{"volume:db", "0123456789abcdef", "db", "--force", "--force"}, err: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, err := parseRestoreWorkerArgs(test.args)
			if (err != nil) != test.err {
				t.Fatalf("parseRestoreWorkerArgs(%v) error = %v, wantErr %t", test.args, err, test.err)
			}
		})
	}
}

func TestRestoreWorkerExitCodePreservesPreconditionAndVerificationClasses(t *testing.T) {
	if got := restoreWorkerExitCode(ErrRestorePrecondition); got != 3 {
		t.Fatalf("precondition exit code = %d, want 3", got)
	}
	if got := restoreWorkerExitCode(ErrRestoreVerification); got != 5 {
		t.Fatalf("verification exit code = %d, want 5", got)
	}
	if got := restoreWorkerExitCode(errors.New("restore failed")); got != 1 {
		t.Fatalf("ordinary failure exit code = %d, want 1", got)
	}
}

func TestExecuteRestoreWorkerSafetyCopyPrecedesVerifiedOverwrite(t *testing.T) {
	targetPath := t.TempDir()
	if err := os.WriteFile(filepath.Join(targetPath, "existing"), []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	tree := restoreWorkerTreeForFile(t, filepath.Join(targetPath, "existing"), "existing")
	root, err := readRestoredRootMetadata(targetPath)
	if err != nil {
		t.Fatal(err)
	}
	resticClient := &restoreWorkerRestic{tree: tree}
	docker := restoreWorkerDocker{volume: dockeragent.Volume{
		Name: "db", Driver: "local", CreatedAt: time.Now().UTC().Format(time.RFC3339Nano),
		Labels: map[string]string{"backup.enable": "true"},
	}}
	selected := SnapshotInfo{
		ID: "0123456789abcdef", Root: root, Labels: map[string]string{"backup.enable": "true"},
	}
	options := restoreWorkerOptions{
		Target: "volume:db", SnapshotID: selected.ID, Destination: "db",
		Overwrite: true, SafetyCopy: true,
	}
	result, err := executeRestoreWorker(
		context.Background(), configForRestoreWorkerTest(), resticClient, docker, "job", "node",
		options, selected, targetPath,
	)
	if err != nil {
		t.Fatal(err)
	}
	if result.SafetyCopyID != "safety123" || !result.ContentVerified {
		t.Fatalf("unexpected restore result: %+v", result)
	}
	if len(resticClient.calls) != 4 || !strings.HasPrefix(resticClient.calls[0], "backup ") ||
		!strings.HasPrefix(resticClient.calls[1], "restore ") ||
		resticClient.calls[2] != "cat tree 0123456789abcdef:/source/volumes/db" ||
		resticClient.calls[3] != "cat tree 0123456789abcdef:/source/volumes/db/_data" {
		t.Fatalf("restic operations were not safety-copy then restore: %v", resticClient.calls)
	}
	restoreArgs := strings.Fields(resticClient.calls[1])
	if restoreArgs[1] != "0123456789abcdef:/source/volumes/db/_data" {
		t.Errorf("restore command did not select the target subtree: %v", restoreArgs)
	}
	for _, required := range []string{"--sparse", "--verify", "--overwrite", "always", "--delete"} {
		if !containsWorkerArg(restoreArgs, required) {
			t.Errorf("restore command %v is missing %q", restoreArgs, required)
		}
	}
}

func restoreWorkerTreeForFile(t *testing.T, filename, name string) []byte {
	t.Helper()
	info, err := os.Lstat(filename)
	if err != nil {
		t.Fatal(err)
	}
	uid, gid, err := restoredEntryOwnership(info)
	if err != nil {
		t.Fatal(err)
	}
	tree, err := json.Marshal(map[string]any{
		"nodes": []any{map[string]any{
			"name": name, "type": "file", "uid": uid, "gid": gid, "mode": uint32(info.Mode()),
			"size": info.Size(), "mtime": info.ModTime(),
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return tree
}

func TestExecuteRestoreWorkerRefusesUnsafeDestinationBeforeRestic(t *testing.T) {
	tests := []struct {
		name       string
		containers []dockeragent.Container
		overwrite  bool
	}{
		{
			name: "active consumer",
			containers: []dockeragent.Container{{
				ID: "application", Mounts: []dockeragent.Mount{{Type: "volume", Name: "db"}},
			}},
			overwrite: true,
		},
		{name: "nonempty without overwrite", overwrite: false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			targetPath := t.TempDir()
			if err := os.WriteFile(filepath.Join(targetPath, "existing"), []byte("old"), 0o600); err != nil {
				t.Fatal(err)
			}
			resticClient := &restoreWorkerRestic{}
			docker := restoreWorkerDocker{
				volume:     dockeragent.Volume{Name: "db", Driver: "local"},
				containers: test.containers,
			}
			selected := SnapshotInfo{ID: "0123456789abcdef"}
			_, err := executeRestoreWorker(
				context.Background(), configForRestoreWorkerTest(), resticClient, docker, "job", "node",
				restoreWorkerOptions{Target: "volume:db", Destination: "db", Overwrite: test.overwrite},
				selected, targetPath,
			)
			if err == nil {
				t.Fatal("unsafe destination was accepted")
			}
			if len(resticClient.calls) != 0 {
				t.Fatalf("restic ran before destination checks: %v", resticClient.calls)
			}
		})
	}
}

func configForRestoreWorkerTest() config.Config {
	return config.Config{DefaultRetention: config.Retention{Daily: 1}}
}
