package repository

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestVerifyRestoredSnapshotChecksNestedEntriesAndSymlinkTargets(t *testing.T) {
	root := t.TempDir()
	nested := filepath.Join(root, "nested")
	if err := os.Mkdir(nested, 0o750); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(nested, "file")
	if err := os.WriteFile(file, []byte("contents"), 0o640); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "link")
	if err := os.Symlink("nested/file", link); err != nil {
		t.Fatal(err)
	}
	rootTree := marshalRestoreTree(t, []map[string]any{
		restoreTreeNodeForPath(t, nested, "nested", "dir", ""),
		restoreTreeNodeForPath(t, link, "link", "symlink", "nested/file"),
	})
	subtree := marshalRestoreTree(t, []map[string]any{
		restoreTreeNodeForPath(t, file, "file", "file", ""),
	})
	client := &restoreWorkerRestic{
		tree:     rootTree,
		subtrees: map[string][]byte{"nested-tree": subtree},
	}
	// The root tree fixture references the nested tree fetched through cat blob.
	var rootData map[string][]map[string]any
	if err := json.Unmarshal(rootTree, &rootData); err != nil {
		t.Fatal(err)
	}
	rootData["nodes"][0]["subtree"] = "nested-tree"
	client.tree = marshalRestoreTree(t, rootData["nodes"])
	if err := verifyRestoredSnapshot(context.Background(), client, "snapshot-id", root); err != nil {
		t.Fatal(err)
	}

	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("nested/other", link); err != nil {
		t.Fatal(err)
	}
	if err := verifyRestoredSnapshot(context.Background(), client, "snapshot-id", root); err == nil {
		t.Fatal("accepted a symlink with a different target")
	}
}

func restoreTreeNodeForPath(t *testing.T, pathname string, name, entryType, linkTarget string) map[string]any {
	t.Helper()
	info, err := os.Lstat(pathname)
	if err != nil {
		t.Fatal(err)
	}
	uid, gid, err := restoredEntryOwnership(info)
	if err != nil {
		t.Fatal(err)
	}
	return map[string]any{
		"name": name, "type": entryType, "uid": uid, "gid": gid,
		"mode": uint32(info.Mode()), "size": info.Size(), "mtime": info.ModTime(), "linktarget": linkTarget,
	}
}

func marshalRestoreTree(t *testing.T, nodes []map[string]any) []byte {
	t.Helper()
	result, err := json.Marshal(map[string]any{"nodes": nodes})
	if err != nil {
		t.Fatal(err)
	}
	return result
}
