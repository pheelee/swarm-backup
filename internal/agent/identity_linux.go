//go:build linux

package agent

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/pheelee/swarm-backup/internal/snapshot"
)

type mountInfoEntry struct {
	device     string
	root       string
	mountpoint string
}

func readMountInfo() ([]byte, error) {
	data, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return nil, fmt.Errorf("read /proc/self/mountinfo: %w", err)
	}
	return data, nil
}

func readHostMountInfo() ([]byte, error) {
	data, err := os.ReadFile("/run/swarm-backup-host-mountinfo")
	if err != nil {
		return nil, fmt.Errorf("read node mountinfo: %w", err)
	}
	return data, nil
}

func verifyMountIdentity(source, hostPath string, readSource, readHost func() ([]byte, error)) error {
	sourceData, err := readSource()
	if err != nil {
		return err
	}
	hostData, err := readHost()
	if err != nil {
		return err
	}
	sourceDevice, sourcePath, err := filesystemPath(source, sourceData)
	if err != nil {
		return err
	}
	hostDevice, resolvedHostPath, err := filesystemPath(hostPath, hostData)
	if err != nil {
		return err
	}
	if sourceDevice != hostDevice || sourcePath != resolvedHostPath {
		return fmt.Errorf("source path %q does not match Docker volume mountpoint %q", source, hostPath)
	}
	return nil
}

func filesystemPath(path string, data []byte) (string, string, error) {
	if !filepath.IsAbs(path) {
		return "", "", fmt.Errorf("mount path %q is not absolute", path)
	}
	path = filepath.Clean(path)
	entries, err := parseMountInfo(data)
	if err != nil {
		return "", "", err
	}
	var selected *mountInfoEntry
	for i := range entries {
		entry := &entries[i]
		relative, err := filepath.Rel(entry.mountpoint, path)
		if err != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
			continue
		}
		if selected == nil || len(entry.mountpoint) > len(selected.mountpoint) {
			selected = entry
		}
	}
	if selected == nil {
		return "", "", fmt.Errorf("path %q is not covered by a mount", path)
	}
	if !filepath.IsAbs(selected.root) {
		return "", "", fmt.Errorf("mount containing %q has a non-absolute filesystem root", path)
	}
	matches := 0
	for _, entry := range entries {
		if entry.mountpoint == selected.mountpoint {
			matches++
		}
	}
	if matches != 1 {
		return "", "", fmt.Errorf("path %q has ambiguous stacked mounts", path)
	}
	relative, err := filepath.Rel(selected.mountpoint, path)
	if err != nil {
		return "", "", err
	}
	return selected.device, filepath.Clean(filepath.Join(selected.root, relative)), nil
}

func parseMountInfo(data []byte) ([]mountInfoEntry, error) {
	lines := strings.Split(string(data), "\n")
	entries := make([]mountInfoEntry, 0, len(lines))
	for lineNumber, line := range lines {
		if line == "" {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 6 {
			return nil, fmt.Errorf("mountinfo line %d has fewer than six fields", lineNumber+1)
		}
		root := filepath.Clean(unescapeMountField(fields[3]))
		mountpoint := filepath.Clean(unescapeMountField(fields[4]))
		if !filepath.IsAbs(mountpoint) {
			return nil, fmt.Errorf("mountinfo line %d has a non-absolute mountpoint", lineNumber+1)
		}
		if !validMountDevice(fields[2]) {
			return nil, fmt.Errorf("mountinfo line %d has an invalid device", lineNumber+1)
		}
		entries = append(entries, mountInfoEntry{device: fields[2], root: root, mountpoint: mountpoint})
	}

	if len(entries) == 0 {
		return nil, errors.New("mountinfo contains no mount entries")
	}
	return entries, nil
}

func validMountDevice(device string) bool {
	major, minor, ok := strings.Cut(device, ":")
	if !ok || major == "" || minor == "" {
		return false
	}
	for _, part := range []string{major, minor} {
		for _, digit := range part {
			if digit < '0' || digit > '9' {
				return false
			}
		}
	}
	return true
}

func unescapeMountField(value string) string {
	replacer := strings.NewReplacer(
		`\040`, " ",
		`\011`, "\t",
		`\012`, "\n",
		`\134`, `\`,
	)
	return replacer.Replace(value)
}

func sourceRootMetadata(info os.FileInfo) (*snapshot.RootMetadata, error) {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return nil, errors.New("source directory stat does not expose numeric UID and GID")
	}
	return &snapshot.RootMetadata{
		UID:     stat.Uid,
		GID:     stat.Gid,
		Mode:    uint32(info.Mode()),
		ModTime: info.ModTime(),
	}, nil
}
