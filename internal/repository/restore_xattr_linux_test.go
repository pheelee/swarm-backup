//go:build linux

package repository

import (
	"context"
	"errors"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

func TestRestoreSnapshotRootXattrs(t *testing.T) {
	root := t.TempDir()
	if err := unix.Lsetxattr(root, "user.stale", []byte("old"), 0); err != nil {
		if errors.Is(err, unix.ENOTSUP) {
			t.Skip("filesystem does not support extended attributes")
		}
		t.Fatal(err)
	}
	client := &restoreWorkerRestic{tree: []byte(`{"nodes":[{"name":"_data","type":"dir","extended_attributes":[{"name":"user.saved","value":"dmFsdWU="}]}]}`)}
	if err := restoreSnapshotRootXattrs(context.Background(), client, "abc", "/source/volumes/test/_data", root); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(client.calls, ","); got != "cat tree abc:/source/volumes/test" {
		t.Fatalf("unexpected root lookup: %s", got)
	}
	if err := applyRootXattrs(root, map[string][]byte{"user.saved": []byte("value")}); err != nil {
		t.Fatal(err)
	}
}

func TestRestoreSnapshotRootXattrsRejectsInvalidTree(t *testing.T) {
	for _, tree := range []string{
		`{"nodes":[]}`,
		`{"nodes":[{"name":"_data","type":"file"}]}`,
		`{"nodes":[{"name":"_data","type":"dir"},{"name":"_data","type":"dir"}]}`,
		`{"nodes":[{"name":"_data","type":"dir","extended_attributes":[{"name":"user.x","value":""},{"name":"user.x","value":""}]}]}`,
		`{"nodes":[{"name":"_data","type":"dir","extended_attributes":[{"name":"","value":""}]}]}`,
	} {
		t.Run(tree, func(t *testing.T) {
			client := &restoreWorkerRestic{tree: []byte(tree)}
			if err := restoreSnapshotRootXattrs(context.Background(), client, "abc", "/source/volumes/test/_data", t.TempDir()); err == nil {
				t.Fatal("invalid snapshot root accepted")
			}
		})
	}
}
