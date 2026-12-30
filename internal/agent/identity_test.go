//go:build linux

package agent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/pheelee/swarm-backup/internal/dockeragent"
)

type identityDocker struct {
	volume dockeragent.Volume
}

func testHostMountInfo() ([]byte, error) {
	return []byte("1 0 0:32 / / rw - ext4 /dev/test rw\n"), nil
}

func (d identityDocker) Info(context.Context) (dockeragent.Info, error) {
	return dockeragent.Info{}, nil
}

func (d identityDocker) VolumeList(context.Context, map[string][]string) ([]dockeragent.Volume, error) {
	return nil, nil
}

func (d identityDocker) VolumeInspect(context.Context, string) (dockeragent.Volume, error) {
	return d.volume, nil
}

func (d identityDocker) ContainerList(context.Context, map[string][]string) ([]dockeragent.Container, error) {
	return nil, nil
}

func (d identityDocker) ContainerInspect(context.Context, string) (dockeragent.Container, error) {
	return dockeragent.Container{}, nil
}

func TestFilesystemVerifierProvesVolumeMountAndRechecksIdentity(t *testing.T) {
	sourceRoot := filepath.Join(t.TempDir(), "volumes")
	source := filepath.Join(sourceRoot, "db", "_data")
	if err := os.MkdirAll(source, 0o700); err != nil {
		t.Fatal(err)
	}
	createdAt := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	docker := identityDocker{volume: dockeragent.Volume{
		Name: "db", Driver: "local", CreatedAt: createdAt.Format(time.RFC3339Nano),
		Mountpoint: "/host/docker/volumes/db/_data",
	}}
	mountInfo := []byte("36 25 0:32 /host/docker/volumes " + sourceRoot + " ro,relatime - ext4 /dev/test rw\n")
	verifier := &FilesystemVerifier{
		Docker:            docker,
		VolumeRoot:        sourceRoot,
		ReadMountInfo:     func() ([]byte, error) { return mountInfo, nil },
		ReadHostMountInfo: testHostMountInfo,
	}
	target := Target{Name: "db", Identity: "volume:db", CreatedAt: createdAt}
	before, err := verifier.Verify(context.Background(), target)
	if err != nil {
		t.Fatal(err)
	}
	if err := verifier.VerifyUnchanged(context.Background(), target, before); err != nil {
		t.Fatal(err)
	}
}

func TestFilesystemVerifierRefusesWrongRootLookalike(t *testing.T) {
	sourceRoot := filepath.Join(t.TempDir(), "volumes")
	if err := os.MkdirAll(filepath.Join(sourceRoot, "db", "_data"), 0o700); err != nil {
		t.Fatal(err)
	}
	createdAt := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	verifier := &FilesystemVerifier{
		Docker: identityDocker{volume: dockeragent.Volume{
			Name: "db", Driver: "local", CreatedAt: createdAt.Format(time.RFC3339Nano),
			Mountpoint: "/host/docker/volumes-other/db/_data",
		}},
		VolumeRoot: sourceRoot,
		ReadMountInfo: func() ([]byte, error) {
			return []byte("36 25 0:32 /host/docker/volumes " + sourceRoot + " ro - ext4 /dev/test rw\n"), nil
		},
		ReadHostMountInfo: testHostMountInfo,
	}
	if _, err := verifier.Verify(context.Background(), Target{Name: "db", Identity: "volume:db", CreatedAt: createdAt}); err == nil {
		t.Fatal("Verify() accepted a lookalike source root")
	}
}

func TestFilesystemVerifierRefusesSymlinkedVolumePath(t *testing.T) {
	sourceRoot := filepath.Join(t.TempDir(), "volumes")
	outside := filepath.Join(t.TempDir(), "outside")
	if err := os.MkdirAll(filepath.Join(outside, "_data"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(sourceRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(sourceRoot, "db")); err != nil {
		t.Fatal(err)
	}
	createdAt := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	verifier := &FilesystemVerifier{
		Docker: identityDocker{volume: dockeragent.Volume{
			Name: "db", Driver: "local", CreatedAt: createdAt.Format(time.RFC3339Nano),
			Mountpoint: "/host/docker/volumes/db/_data",
		}},
		VolumeRoot: sourceRoot,
		ReadMountInfo: func() ([]byte, error) {
			return []byte("36 25 0:32 /host/docker/volumes " + sourceRoot + " ro - ext4 /dev/test rw\n"), nil
		},
		ReadHostMountInfo: testHostMountInfo,
	}
	if _, err := verifier.Verify(context.Background(), Target{Name: "db", Identity: "volume:db", CreatedAt: createdAt}); err == nil {
		t.Fatal("Verify() accepted a symlinked volume source")
	}
}

func TestFilesystemVerifierRejectsReplacementAfterCopy(t *testing.T) {
	sourceRoot := filepath.Join(t.TempDir(), "volumes")
	source := filepath.Join(sourceRoot, "db", "_data")
	if err := os.MkdirAll(source, 0o700); err != nil {
		t.Fatal(err)
	}
	createdAt := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	verifier := &FilesystemVerifier{
		Docker: identityDocker{volume: dockeragent.Volume{
			Name: "db", Driver: "local", CreatedAt: createdAt.Format(time.RFC3339Nano),
			Mountpoint: "/host/docker/volumes/db/_data",
		}},
		VolumeRoot: sourceRoot,
		ReadMountInfo: func() ([]byte, error) {
			return []byte("36 25 0:32 /host/docker/volumes " + sourceRoot + " ro - ext4 /dev/test rw\n"), nil
		},
		ReadHostMountInfo: testHostMountInfo,
	}
	target := Target{Name: "db", Identity: "volume:db", CreatedAt: createdAt}
	before, err := verifier.Verify(context.Background(), target)
	if err != nil {
		t.Fatal(err)
	}
	old := filepath.Join(sourceRoot, "db", "old")
	if err := os.Rename(source, old); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(source, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := verifier.VerifyUnchanged(context.Background(), target, before); err == nil {
		t.Fatal("VerifyUnchanged() accepted a replaced source directory")
	}
}

func TestFilesystemVerifierCapturesRootMetadata(t *testing.T) {
	sourceRoot := filepath.Join(t.TempDir(), "volumes")
	source := filepath.Join(sourceRoot, "db", "_data")
	if err := os.MkdirAll(source, 0o700); err != nil {
		t.Fatal(err)
	}
	createdAt := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	verifier := &FilesystemVerifier{
		Docker: identityDocker{volume: dockeragent.Volume{
			Name: "db", Driver: "local", CreatedAt: createdAt.Format(time.RFC3339Nano),
			Mountpoint: "/host/docker/volumes/db/_data",
		}},
		VolumeRoot: sourceRoot,
		ReadMountInfo: func() ([]byte, error) {
			return []byte("36 25 0:32 /host/docker/volumes " + sourceRoot + " ro - ext4 /dev/test rw\n"), nil
		},
		ReadHostMountInfo: testHostMountInfo,
	}
	target := Target{Name: "db", Identity: "volume:db", CreatedAt: createdAt}
	before, err := verifier.Verify(context.Background(), target)
	if err != nil {
		t.Fatal(err)
	}
	if before.Root == nil || before.Root.Mode&uint32(os.ModePerm) != 0o700 {
		t.Fatalf("source root metadata was not captured: %+v", before.Root)
	}
	info, err := os.Stat(source)
	if err != nil {
		t.Fatal(err)
	}
	if !before.Root.ModTime.Equal(info.ModTime()) {
		t.Fatalf("root mtime = %s, want %s", before.Root.ModTime, info.ModTime())
	}
	if err := os.Chmod(source, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(source, info.ModTime().Add(time.Hour), info.ModTime().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := verifier.VerifyUnchanged(context.Background(), target, before); err != nil {
		t.Fatalf("root metadata mutation was treated as volume replacement: %v", err)
	}
}

func TestFilesystemPathSelectsLongestMountAndUnescapes(t *testing.T) {
	data := []byte(strings.Join([]string{
		"1 0 0:1 /host/root /mnt ro - ext4 /dev/a rw",
		"2 1 0:2 /host/docker\\040data/volumes /mnt/volumes ro - ext4 /dev/b rw",
	}, "\n"))
	device, got, err := filesystemPath("/mnt/volumes/db/_data", data)
	if err != nil {
		t.Fatal(err)
	}
	if got != "/host/docker data/volumes/db/_data" || device != "0:2" {
		t.Fatalf("filesystemPath() = %q %q", device, got)
	}
}

func TestVerifyMountIdentityAcrossSeparateFilesystem(t *testing.T) {
	source := []byte("1 0 8:3 /docker/volumes /source/volumes ro - ext4 /dev/test rw\n")
	host := []byte("2 0 8:3 / /var/lib rw - ext4 /dev/test rw\n")
	host = append(host, []byte("3 0 0:7 net:[123] /run/docker/netns/test rw - nsfs nsfs rw\n")...)
	readSource := func() ([]byte, error) { return source, nil }
	readHost := func() ([]byte, error) { return host, nil }
	if err := verifyMountIdentity("/source/volumes/db/_data", "/var/lib/docker/volumes/db/_data",
		readSource, readHost); err != nil {
		t.Fatal(err)
	}
	for _, invalid := range []struct {
		name string
		host []byte
		path string
	}{
		{"wrong device", []byte("2 0 8:4 / /var/lib rw - ext4 /dev/other rw\n"), "/var/lib/docker/volumes/db/_data"},
		{"wrong path", host, "/var/lib/docker/volumes-other/db/_data"},
		{"ambiguous mount", append(append([]byte(nil), host...), host...), "/var/lib/docker/volumes/db/_data"},
	} {
		t.Run(invalid.name, func(t *testing.T) {
			if err := verifyMountIdentity("/source/volumes/db/_data", invalid.path, readSource,
				func() ([]byte, error) { return invalid.host, nil }); err == nil {
				t.Fatal("accepted mismatched or ambiguous mount identity")
			}
		})
	}
}
