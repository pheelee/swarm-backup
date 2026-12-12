//go:build linux

package fixture

import (
	"encoding/base64"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

func TestManifestCapturesTreeMetadata(t *testing.T) {
	root := makeTestTree(t)
	manifest, err := CreateManifest(root)
	if err != nil {
		t.Fatal(err)
	}
	file, ok := ManifestEntry(manifest, "data")
	if !ok || file.Type != TypeFile || file.SHA256 == "" ||
		file.Xattrs["user.fixture"] == "" || file.Xattrs["system.posix_acl_access"] == "" {
		t.Fatalf("manifest did not capture file metadata and xattrs: %+v", file)
	}
	first, ok := ManifestEntry(manifest, "hardlink-a")
	if !ok || first.HardlinkGroup == "" {
		t.Fatalf("manifest did not capture hardlink group: %+v", first)
	}
	second, ok := ManifestEntry(manifest, "hardlink-b")
	if !ok || second.HardlinkGroup != first.HardlinkGroup {
		t.Fatalf("hardlinks have different groups: first=%+v second=%+v", first, second)
	}
	sparse, ok := ManifestEntry(manifest, "sparse")
	if !ok || !sparse.Sparse {
		t.Fatalf("manifest did not capture sparse file: %+v", sparse)
	}
	if _, ok := ManifestEntry(manifest, "empty"); !ok {
		t.Fatal("manifest omitted empty directory")
	}
	if _, ok := ManifestEntry(manifest, "café-雪"); !ok {
		t.Fatal("manifest omitted non-ASCII path")
	}
	rootEntry, ok := ManifestEntry(manifest, ".")
	if !ok || rootEntry.Mode&0o7777 != 0o1750 || rootEntry.Xattrs["user.fixture-root"] == "" {
		t.Fatal("manifest omitted volume-root metadata")
	}
	if _, ok := ManifestEntry(manifest, "fifo"); !ok {
		t.Fatal("manifest omitted FIFO")
	}
	mode, ok := ManifestEntry(manifest, "mode-bits")
	if !ok || mode.Mode&0o7777 != 0o6751 {
		t.Fatalf("manifest did not preserve special mode bits: %+v", mode)
	}
}

func TestCompareDetectsPreservedMetadataDifferences(t *testing.T) {
	root := makeTestTree(t)
	base, err := CreateManifest(root)
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name  string
		path  string
		field string
		edit  func(*Entry)
	}{
		{name: "type", path: "data", field: "type", edit: func(entry *Entry) { entry.Type = TypeDirectory }},
		{name: "size", path: "data", field: "size", edit: func(entry *Entry) { entry.Size++ }},
		{name: "uid", path: "data", field: "uid", edit: func(entry *Entry) { entry.UID++ }},
		{name: "gid", path: "data", field: "gid", edit: func(entry *Entry) { entry.GID++ }},
		{name: "mode", path: "data", field: "mode", edit: func(entry *Entry) { entry.Mode ^= 0o001 }},
		{name: "mtime", path: "data", field: "mtime", edit: func(entry *Entry) { entry.MtimeUnixNano++ }},
		{name: "xattr", path: "data", field: "xattr:user.fixture", edit: func(entry *Entry) {
			entry.Xattrs["user.fixture"] = base64.StdEncoding.EncodeToString([]byte("changed"))
		}},
		{name: "ACL", path: "data", field: "xattr:system.posix_acl_access", edit: func(entry *Entry) {
			entry.Xattrs["system.posix_acl_access"] = base64.StdEncoding.EncodeToString([]byte("changed"))
		}},
		{name: "file capability", path: "data", field: "xattr:security.capability", edit: func(entry *Entry) {
			entry.Xattrs["security.capability"] = base64.StdEncoding.EncodeToString([]byte("changed"))
		}},
		{name: "content", path: "data", field: "sha256", edit: func(entry *Entry) { entry.SHA256 = "changed" }},
		{name: "hardlink", path: "hardlink-a", field: "hardlink_group", edit: func(entry *Entry) { entry.HardlinkGroup = "different" }},
		{name: "sparsity", path: "sparse", field: "sparse", edit: func(entry *Entry) { entry.Sparse = false }},
		{name: "symlink", path: "link", field: "link_target", edit: func(entry *Entry) { entry.LinkTarget = "different" }},
		{name: "device major", path: "data", field: "device_major", edit: func(entry *Entry) {
			entry.Type, entry.DeviceMajor = TypeCharacter, entry.DeviceMajor+1
		}},
		{name: "device minor", path: "data", field: "device_minor", edit: func(entry *Entry) {
			entry.Type, entry.DeviceMinor = TypeBlock, entry.DeviceMinor+1
		}},
		{name: "root metadata", path: ".", field: "mode", edit: func(entry *Entry) { entry.Mode ^= 0o001 }},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			expected := cloneManifest(t, base)
			entry := findEntry(t, &expected, test.path)
			test.edit(entry)
			differences, err := Compare(expected, root)
			if err != nil {
				t.Fatal(err)
			}
			if !IsDifference(differences, test.path, test.field) {
				t.Fatalf("comparison did not report %s difference: %+v", test.field, differences)
			}
		})
	}
}

func TestCompareReportsMissingAndUnexpectedEntries(t *testing.T) {
	root := makeTestTree(t)
	expected, err := CreateManifest(root)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(root, "data")); err != nil {
		t.Fatal(err)
	}
	differences, err := Compare(expected, root)
	if err != nil {
		t.Fatal(err)
	}
	if !IsDifference(differences, "data", "entry") {
		t.Fatalf("comparison did not report missing entry: %+v", differences)
	}

	if err := os.WriteFile(filepath.Join(root, "unexpected"), []byte("extra"), 0o600); err != nil {
		t.Fatal(err)
	}
	differences, err = Compare(expected, root)
	if err != nil {
		t.Fatal(err)
	}
	if !IsDifference(differences, "unexpected", "entry") {
		t.Fatalf("comparison did not report unexpected entry: %+v", differences)
	}
}

func TestCompareExcludesSourceSocketsButRejectsRestoredSockets(t *testing.T) {
	source := t.TempDir()
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: filepath.Join(source, "source-socket"), Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	listener.SetUnlinkOnClose(false)
	sourceManifest, err := CreateManifest(source)
	if err != nil {
		t.Fatal(err)
	}
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}

	restored := t.TempDir()
	expected, err := CreateManifest(restored)
	if err != nil {
		t.Fatal(err)
	}
	socket, ok := ManifestEntry(sourceManifest, "source-socket")
	if !ok || socket.Type != TypeSocket {
		t.Fatalf("source socket missing from manifest: %+v", socket)
	}
	expected.Entries = append(expected.Entries, socket)
	differences, err := Compare(expected, restored)
	if err != nil {
		t.Fatal(err)
	}
	if len(differences) != 0 {
		t.Fatalf("source socket affected restore comparison: %+v", differences)
	}

	listener, err = net.ListenUnix("unix", &net.UnixAddr{Name: filepath.Join(restored, "source-socket"), Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	listener.SetUnlinkOnClose(false)
	t.Cleanup(func() { _ = listener.Close() })
	differences, err = Compare(expected, restored)
	if err != nil {
		t.Fatal(err)
	}
	if !IsDifference(differences, "source-socket", "entry") {
		t.Fatalf("comparison accepted unexpected restored socket: %+v", differences)
	}
}

func TestManifestRoundTrip(t *testing.T) {
	root := makeTestTree(t)
	manifest, err := CreateManifest(root)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "manifest.json")
	if err := WriteManifest(path, manifest); err != nil {
		t.Fatal(err)
	}
	loaded, err := ReadManifest(path)
	if err != nil {
		t.Fatal(err)
	}
	expected, _ := json.Marshal(manifest)
	actual, _ := json.Marshal(loaded)
	if string(expected) != string(actual) {
		t.Fatalf("manifest changed on round trip:\n%s\n%s", expected, actual)
	}
}

func makeTestTree(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	write := func(name, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(root, name), []byte(content), 0o640); err != nil {
			t.Fatal(err)
		}
	}
	write("data", "fixture data")
	write("mode-bits", "special permissions")
	if err := unix.Chmod(filepath.Join(root, "mode-bits"), 0o6751); err != nil {
		t.Fatal(err)
	}
	if err := unix.Lsetxattr(filepath.Join(root, "data"), "user.fixture", []byte("value"), 0); err != nil {
		t.Fatalf("set test xattr: %v", err)
	}
	if err := unix.Lsetxattr(filepath.Join(root, "data"), "system.posix_acl_access", aclFixture(), 0); err != nil {
		t.Fatalf("set test ACL: %v", err)
	}
	write("hardlink-a", "hardlink")
	if err := os.Link(filepath.Join(root, "hardlink-a"), filepath.Join(root, "hardlink-b")); err != nil {
		t.Fatal(err)
	}
	sparse, err := os.Create(filepath.Join(root, "sparse"))
	if err != nil {
		t.Fatal(err)
	}
	if err := sparse.Truncate(4 * 1024 * 1024); err != nil {
		t.Fatal(err)
	}
	if err := sparse.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("data", filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, "empty"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, "café-雪"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := unix.Mkfifo(filepath.Join(root, "fifo"), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := unix.Lsetxattr(root, "user.fixture-root", []byte("root-value"), 0); err != nil {
		t.Fatal(err)
	}
	if err := unix.Chmod(root, 0o1750); err != nil {
		t.Fatal(err)
	}
	return root
}

func cloneManifest(t *testing.T, manifest Manifest) Manifest {
	t.Helper()
	data, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	var clone Manifest
	if err := json.Unmarshal(data, &clone); err != nil {
		t.Fatal(err)
	}
	return clone
}

func findEntry(t *testing.T, manifest *Manifest, path string) *Entry {
	t.Helper()
	for i := range manifest.Entries {
		if manifest.Entries[i].Path == path {
			return &manifest.Entries[i]
		}
	}
	t.Fatalf("manifest missing %q", path)
	return nil
}
