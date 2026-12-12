package repository

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

type restoreTree struct {
	Nodes []restoreTreeNode `json:"nodes"`
}

type restoreTreeNode struct {
	Name          string         `json:"name"`
	Type          string         `json:"type"`
	UID           uint32         `json:"uid"`
	GID           uint32         `json:"gid"`
	Mode          uint32         `json:"mode"`
	Size          uint64         `json:"size"`
	ModTime       time.Time      `json:"mtime"`
	LinkTarget    string         `json:"linktarget"`
	LinkTargetRaw []byte         `json:"linktarget_raw"`
	Subtree       *string        `json:"subtree"`
	Xattrs        []restoreXattr `json:"extended_attributes"`
}

type restoreXattr struct {
	Name  string `json:"name"`
	Value []byte `json:"value"`
}

const maxRestoreTreeDepth = 1024

func restoreSnapshotRootXattrs(ctx context.Context, client Restic, snapshotID, sourcePath, root string) error {
	result, err := client.Run(ctx, "cat", "tree", snapshotID+":"+path.Dir(sourcePath))
	if err != nil {
		return fmt.Errorf("read snapshot root parent: %w", err)
	}
	var tree restoreTree
	if err := json.Unmarshal(result.Stdout, &tree); err != nil {
		return fmt.Errorf("parse snapshot root parent: %w", err)
	}
	var found *restoreTreeNode
	for i := range tree.Nodes {
		if tree.Nodes[i].Name == path.Base(sourcePath) {
			if found != nil {
				return errors.New("snapshot contains duplicate volume root entries")
			}
			found = &tree.Nodes[i]
		}
	}
	if found == nil || found.Type != "dir" {
		return errors.New("snapshot volume root directory entry is missing")
	}
	attributes := make(map[string][]byte, len(found.Xattrs))
	for _, attribute := range found.Xattrs {
		if attribute.Name == "" || strings.ContainsRune(attribute.Name, 0) {
			return errors.New("snapshot volume root has an invalid extended attribute")
		}
		if _, exists := attributes[attribute.Name]; exists {
			return fmt.Errorf("snapshot volume root has duplicate extended attribute %q", attribute.Name)
		}
		attributes[attribute.Name] = attribute.Value
	}
	return applyRootXattrs(root, attributes)
}

func verifyRestoredSnapshot(
	ctx context.Context,
	client Restic,
	snapshotSelector, root string,
) error {
	if client == nil {
		return errors.New("restore verification repository client is required")
	}
	result, err := client.Run(ctx, "cat", "tree", snapshotSelector)
	if err != nil {
		return fmt.Errorf("read snapshot tree: %w", err)
	}
	expected := make(map[string]restoreTreeNode)
	if err := collectRestoreTree(ctx, client, result.Stdout, "", expected, 0); err != nil {
		return err
	}
	return verifyRestoredEntries(root, expected)
}

func collectRestoreTree(
	ctx context.Context,
	client Restic,
	data []byte,
	parent string,
	expected map[string]restoreTreeNode,
	depth int,
) error {
	if depth > maxRestoreTreeDepth {
		return fmt.Errorf("snapshot tree exceeds maximum depth %d", maxRestoreTreeDepth)
	}
	var tree restoreTree
	if err := json.Unmarshal(data, &tree); err != nil {
		return fmt.Errorf("parse snapshot tree: %w", err)
	}
	for _, entry := range tree.Nodes {
		if entry.LinkTargetRaw != nil {
			entry.LinkTarget = string(entry.LinkTargetRaw)
		}
		if entry.Name == "" || entry.Name == "." || entry.Name == ".." ||
			strings.ContainsAny(entry.Name, `/\`) {
			return fmt.Errorf("snapshot tree contains invalid entry name %q", entry.Name)
		}
		entryPath := path.Join(parent, entry.Name)
		if _, exists := expected[entryPath]; exists {
			return fmt.Errorf("snapshot tree contains duplicate entry %q", entryPath)
		}
		expected[entryPath] = entry
		if entry.Type == "dir" && entry.Subtree != nil {
			subtree, err := client.Run(ctx, "cat", "blob", *entry.Subtree)
			if err != nil {
				return fmt.Errorf("read snapshot subtree %s: %w", *entry.Subtree, err)
			}
			if err := collectRestoreTree(ctx, client, subtree.Stdout, entryPath, expected, depth+1); err != nil {
				return err
			}
		}
	}
	return nil
}

func verifyRestoredEntries(root string, expected map[string]restoreTreeNode) error {
	info, err := os.Lstat(root)
	if err != nil {
		return fmt.Errorf("inspect restored volume: %w", err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return errors.New("restored volume root is not a real directory")
	}
	actual := make(map[string]struct{}, len(expected))
	err = filepath.WalkDir(root, func(pathname string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if pathname == root {
			return nil
		}
		relative, err := filepath.Rel(root, pathname)
		if err != nil {
			return err
		}
		relative = filepath.ToSlash(relative)
		entryInfo, err := os.Lstat(pathname)
		if err != nil {
			return fmt.Errorf("inspect restored entry %s: %w", relative, err)
		}
		if entryInfo.Mode()&os.ModeSocket != 0 {
			return nil
		}
		expectedEntry, ok := expected[relative]
		if !ok {
			return fmt.Errorf("restored volume contains unexpected entry %q", relative)
		}
		if err := verifyRestoredEntry(pathname, entryInfo, expectedEntry); err != nil {
			return fmt.Errorf("verify restored entry %s: %w", relative, err)
		}
		actual[relative] = struct{}{}
		return nil
	})
	if err != nil {
		return fmt.Errorf("walk restored volume: %w", err)
	}
	var missing []string
	for relative, entry := range expected {
		if entry.Type == "socket" {
			continue
		}
		if _, ok := actual[relative]; !ok {
			missing = append(missing, relative)
		}
	}
	if len(missing) > 0 {
		sort.Strings(missing)
		return fmt.Errorf("restored volume is missing entries: %s", strings.Join(missing, ", "))
	}
	return nil
}

func verifyRestoredEntry(pathname string, info os.FileInfo, expected restoreTreeNode) error {
	actualType, err := restoreEntryType(info.Mode())
	if err != nil {
		return err
	}
	if actualType != expected.Type {
		return fmt.Errorf("type is %s, expected %s", actualType, expected.Type)
	}
	uid, gid, err := restoredEntryOwnership(info)
	if err != nil {
		return err
	}
	if uid != expected.UID || gid != expected.GID {
		return fmt.Errorf("ownership is %d:%d, expected %d:%d", uid, gid, expected.UID, expected.GID)
	}
	actualMode := uint32(info.Mode() & (os.ModePerm | os.ModeSetuid | os.ModeSetgid | os.ModeSticky))
	expectedMode := expected.Mode & uint32(os.ModePerm|os.ModeSetuid|os.ModeSetgid|os.ModeSticky)
	if actualMode != expectedMode {
		return fmt.Errorf("mode is %#o, expected %#o", actualMode, expectedMode)
	}
	if !info.ModTime().Equal(expected.ModTime) {
		return fmt.Errorf("mtime is %s, expected %s",
			info.ModTime().UTC().Format(time.RFC3339Nano), expected.ModTime.UTC().Format(time.RFC3339Nano))
	}
	if expected.Type == "file" && uint64(info.Size()) != expected.Size {
		return fmt.Errorf("size is %d, expected %d", info.Size(), expected.Size)
	}
	if expected.Type == "symlink" {
		target, err := os.Readlink(pathname)
		if err != nil {
			return fmt.Errorf("read symlink target: %w", err)
		}
		if target != expected.LinkTarget {
			return fmt.Errorf("symlink target is %q, expected %q", target, expected.LinkTarget)
		}
	}
	return nil
}

func restoreEntryType(mode os.FileMode) (string, error) {
	switch {
	case mode.IsRegular():
		return "file", nil
	case mode.IsDir():
		return "dir", nil
	case mode&os.ModeSymlink != 0:
		return "symlink", nil
	case mode&os.ModeNamedPipe != 0:
		return "fifo", nil
	case mode&os.ModeSocket != 0:
		return "socket", nil
	case mode&os.ModeDevice != 0 && mode&os.ModeCharDevice != 0:
		return "chardev", nil
	case mode&os.ModeDevice != 0:
		return "dev", nil
	default:
		return "", fmt.Errorf("unsupported restored entry mode %s", mode)
	}
}
