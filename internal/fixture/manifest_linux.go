//go:build linux

package fixture

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

type EntryType string

const (
	TypeDirectory EntryType = "directory"
	TypeFile      EntryType = "file"
	TypeSymlink   EntryType = "symlink"
	TypeFIFO      EntryType = "fifo"
	TypeCharacter EntryType = "character_device"
	TypeBlock     EntryType = "block_device"
	TypeSocket    EntryType = "socket"
)

type Manifest struct {
	Entries []Entry `json:"entries"`
}

type Entry struct {
	Path           string            `json:"path"`
	Type           EntryType         `json:"type"`
	Size           int64             `json:"size"`
	UID            uint32            `json:"uid"`
	GID            uint32            `json:"gid"`
	Mode           uint32            `json:"mode"`
	MtimeUnixNano  int64             `json:"mtime_unix_nano"`
	Xattrs         map[string]string `json:"xattrs,omitempty"`
	SHA256         string            `json:"sha256,omitempty"`
	LinkTarget     string            `json:"link_target,omitempty"`
	HardlinkGroup  string            `json:"hardlink_group,omitempty"`
	AllocatedBytes uint64            `json:"allocated_bytes,omitempty"`
	Sparse         bool              `json:"sparse,omitempty"`
	DeviceMajor    uint32            `json:"device_major,omitempty"`
	DeviceMinor    uint32            `json:"device_minor,omitempty"`
	fileKey        fileKey
	linkCount      uint64
}

type Difference struct {
	Path     string
	Field    string
	Expected string
	Actual   string
}

type fileKey struct {
	device uint64
	inode  uint64
}

func CreateManifest(root string) (Manifest, error) {
	root, err := filepath.Abs(root)
	if err != nil {
		return Manifest{}, fmt.Errorf("resolve fixture root: %w", err)
	}
	info, err := os.Lstat(root)
	if err != nil {
		return Manifest{}, fmt.Errorf("stat fixture root: %w", err)
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return Manifest{}, errors.New("fixture root must be a real directory")
	}
	manifest := Manifest{}
	rootEntry, err := makeEntry(root, ".")
	if err != nil {
		return Manifest{}, err
	}
	manifest.Entries = append(manifest.Entries, rootEntry)
	err = filepath.WalkDir(root, func(name string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if name == root {
			return nil
		}
		relative, err := filepath.Rel(root, name)
		if err != nil {
			return err
		}
		item, err := makeEntry(name, filepath.ToSlash(relative))
		if err != nil {
			return err
		}
		manifest.Entries = append(manifest.Entries, item)
		return nil
	})
	if err != nil {
		return Manifest{}, fmt.Errorf("walk fixture root: %w", err)
	}
	sort.Slice(manifest.Entries, func(i, j int) bool {
		return manifest.Entries[i].Path < manifest.Entries[j].Path
	})
	assignHardlinkGroups(manifest.Entries)
	return manifest, nil
}

func Compare(expected Manifest, restoredRoot string) ([]Difference, error) {
	actual, err := CreateManifest(restoredRoot)
	if err != nil {
		return nil, err
	}
	expectedByPath := make(map[string]Entry, len(expected.Entries))
	actualByPath := make(map[string]Entry, len(actual.Entries))
	for _, entry := range expected.Entries {
		if entry.Type == TypeSocket {
			continue
		}
		if _, exists := expectedByPath[entry.Path]; exists {
			return nil, fmt.Errorf("manifest has duplicate path %q", entry.Path)
		}
		expectedByPath[entry.Path] = entry
	}
	for _, entry := range actual.Entries {
		actualByPath[entry.Path] = entry
	}

	var differences []Difference
	for name, wanted := range expectedByPath {
		got, exists := actualByPath[name]
		if !exists {
			differences = append(differences, Difference{Path: name, Field: "entry", Expected: "present", Actual: "missing"})
			continue
		}
		differences = append(differences, compareEntry(wanted, got)...)
	}
	for name := range actualByPath {
		if _, exists := expectedByPath[name]; !exists {
			differences = append(differences, Difference{Path: name, Field: "entry", Expected: "absent", Actual: "unexpected"})
		}
	}
	sort.Slice(differences, func(i, j int) bool {
		if differences[i].Path != differences[j].Path {
			return differences[i].Path < differences[j].Path
		}
		return differences[i].Field < differences[j].Field
	})
	return differences, nil
}

func WriteManifest(path string, manifest Manifest) error {
	data, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return fmt.Errorf("encode manifest: %w", err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		return fmt.Errorf("write manifest: %w", err)
	}
	return nil
}

func ReadManifest(path string) (Manifest, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Manifest{}, fmt.Errorf("read manifest: %w", err)
	}
	var manifest Manifest
	if err := json.Unmarshal(data, &manifest); err != nil {
		return Manifest{}, fmt.Errorf("decode manifest: %w", err)
	}
	return manifest, nil
}

func Generate(root string) error {
	if os.Geteuid() != 0 {
		return errors.New("fixture generation requires root privileges for ownership, ACL, device, and capability metadata")
	}
	if err := os.Mkdir(root, 0o700); err != nil {
		return fmt.Errorf("create fixture root: %w", err)
	}
	removeOnError := func(err error) error {
		if err != nil {
			return errors.Join(err, os.RemoveAll(root))
		}
		return nil
	}
	write := func(name string, data []byte, mode os.FileMode, uid, gid int) error {
		full := filepath.Join(root, name)
		if err := os.WriteFile(full, data, mode); err != nil {
			return err
		}
		if err := os.Chown(full, uid, gid); err != nil {
			return err
		}
		return unix.Chmod(full, uint32(mode))
	}
	if err := write("content.txt", []byte("swarm-backup fixture\n\x00bytes\n"), 0o640, 101, 202); err != nil {
		return removeOnError(fmt.Errorf("create content fixture: %w", err))
	}
	if err := write("setuid.bin", []byte{0, 1, 2, 255}, 0o4751, 303, 404); err != nil {
		return removeOnError(fmt.Errorf("create mode fixture: %w", err))
	}
	if err := write("hardlink-a", []byte("hard-linked data"), 0o600, 505, 606); err != nil {
		return removeOnError(fmt.Errorf("create hardlink fixture: %w", err))
	}
	if err := os.Link(filepath.Join(root, "hardlink-a"), filepath.Join(root, "hardlink-b")); err != nil {
		return removeOnError(fmt.Errorf("create hardlink: %w", err))
	}
	sparsePath := filepath.Join(root, "sparse.bin")
	sparse, err := os.OpenFile(sparsePath, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o600)
	if err != nil {
		return removeOnError(fmt.Errorf("create sparse fixture: %w", err))
	}
	if _, err = sparse.Write([]byte("start")); err == nil {
		_, err = sparse.Seek(8*1024*1024, io.SeekStart)
	}
	if err == nil {
		_, err = sparse.Write([]byte("end"))
	}
	if closeErr := sparse.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return removeOnError(fmt.Errorf("write sparse fixture: %w", err))
	}
	if err := os.Chown(sparsePath, 707, 808); err != nil {
		return removeOnError(fmt.Errorf("set sparse fixture ownership: %w", err))
	}
	if err := os.Mkdir(filepath.Join(root, "empty-dir"), 0o751); err != nil {
		return removeOnError(fmt.Errorf("create empty directory: %w", err))
	}
	if err := setXattr(filepath.Join(root, "empty-dir"), "system.posix_acl_default", aclFixture()); err != nil {
		return removeOnError(fmt.Errorf("set default ACL fixture: %w", err))
	}
	setgidDir := filepath.Join(root, "setgid-dir")
	if err := os.Mkdir(setgidDir, 0o750); err != nil {
		return removeOnError(fmt.Errorf("create setgid directory: %w", err))
	}
	if err := os.Chown(setgidDir, 1111, 2222); err != nil {
		return removeOnError(fmt.Errorf("set setgid directory ownership: %w", err))
	}
	if err := unix.Chmod(setgidDir, 0o2750); err != nil {
		return removeOnError(fmt.Errorf("set setgid directory mode: %w", err))
	}
	if err := os.Mkdir(filepath.Join(root, "café-雪"), 0o755); err != nil {
		return removeOnError(fmt.Errorf("create non-ASCII directory: %w", err))
	}
	if err := os.Symlink("content.txt", filepath.Join(root, "relative-link")); err != nil {
		return removeOnError(fmt.Errorf("create relative symlink: %w", err))
	}
	if err := os.Symlink("missing-target", filepath.Join(root, "dangling-link")); err != nil {
		return removeOnError(fmt.Errorf("create dangling symlink: %w", err))
	}
	if err := os.Symlink("../outside-target", filepath.Join(root, "outside-link")); err != nil {
		return removeOnError(fmt.Errorf("create outside symlink: %w", err))
	}
	if err := unix.Mkfifo(filepath.Join(root, "fifo"), 0o640); err != nil {
		return removeOnError(fmt.Errorf("create FIFO fixture: %w", err))
	}
	if err := unix.Mknod(filepath.Join(root, "char-device"), unix.S_IFCHR|0o600, int(unix.Mkdev(1, 7))); err != nil {
		return removeOnError(fmt.Errorf("create character device fixture: %w", err))
	}
	if err := unix.Mknod(filepath.Join(root, "block-device"), unix.S_IFBLK|0o600, int(unix.Mkdev(7, 0))); err != nil {
		return removeOnError(fmt.Errorf("create block device fixture: %w", err))
	}
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: filepath.Join(root, "socket"), Net: "unix"})
	if err != nil {
		return removeOnError(fmt.Errorf("create socket fixture: %w", err))
	}
	listener.SetUnlinkOnClose(false)
	if err := setXattr(filepath.Join(root, "content.txt"), "user.fixture", []byte("xattr-value")); err != nil {
		_ = listener.Close()
		return removeOnError(fmt.Errorf("set user xattr fixture: %w", err))
	}
	if err := setXattr(filepath.Join(root, "content.txt"), "system.posix_acl_access", aclFixture()); err != nil {
		_ = listener.Close()
		return removeOnError(fmt.Errorf("set ACL fixture: %w", err))
	}
	if err := setXattr(filepath.Join(root, "setuid.bin"), "security.capability", capabilityFixture()); err != nil {
		_ = listener.Close()
		return removeOnError(fmt.Errorf("set file capability fixture: %w", err))
	}
	if err := listener.Close(); err != nil {
		return removeOnError(fmt.Errorf("close socket fixture: %w", err))
	}
	if err := os.Chown(root, 901, 902); err != nil {
		return removeOnError(fmt.Errorf("set volume root ownership: %w", err))
	}
	if err := unix.Chmod(root, 0o1750); err != nil {
		return removeOnError(fmt.Errorf("set volume root mode: %w", err))
	}
	if err := setXattr(root, "user.fixture-root", []byte("root-metadata")); err != nil {
		return removeOnError(fmt.Errorf("set volume root xattr: %w", err))
	}
	if err := os.Chtimes(root, fixtureTime(), fixtureTime()); err != nil {
		return removeOnError(fmt.Errorf("set volume root mtime: %w", err))
	}
	return nil
}

func makeEntry(name, relative string) (Entry, error) {
	info, err := os.Lstat(name)
	if err != nil {
		return Entry{}, fmt.Errorf("stat fixture entry %q: %w", relative, err)
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return Entry{}, fmt.Errorf("read Linux stat metadata for %q", relative)
	}
	entry := Entry{
		Path:           relative,
		Size:           info.Size(),
		UID:            stat.Uid,
		GID:            stat.Gid,
		Mode:           uint32(stat.Mode & 0o7777),
		MtimeUnixNano:  stat.Mtim.Sec*1e9 + stat.Mtim.Nsec,
		Xattrs:         make(map[string]string),
		fileKey:        fileKey{device: uint64(stat.Dev), inode: stat.Ino},
		linkCount:      uint64(stat.Nlink),
		AllocatedBytes: uint64(stat.Blocks) * 512,
	}
	switch stat.Mode & unix.S_IFMT {
	case unix.S_IFDIR:
		entry.Type = TypeDirectory
	case unix.S_IFREG:
		entry.Type = TypeFile
		entry.Sparse = info.Size() > 0 && entry.AllocatedBytes < uint64(info.Size())
		entry.SHA256, err = hashFile(name)
		if err != nil {
			return Entry{}, err
		}
	case unix.S_IFLNK:
		entry.Type = TypeSymlink
		entry.LinkTarget, err = os.Readlink(name)
		if err != nil {
			return Entry{}, fmt.Errorf("read symlink %q: %w", relative, err)
		}
	case unix.S_IFIFO:
		entry.Type = TypeFIFO
	case unix.S_IFCHR:
		entry.Type = TypeCharacter
		entry.DeviceMajor = unix.Major(uint64(stat.Rdev))
		entry.DeviceMinor = unix.Minor(uint64(stat.Rdev))
	case unix.S_IFBLK:
		entry.Type = TypeBlock
		entry.DeviceMajor = unix.Major(uint64(stat.Rdev))
		entry.DeviceMinor = unix.Minor(uint64(stat.Rdev))
	case unix.S_IFSOCK:
		entry.Type = TypeSocket
	default:
		return Entry{}, fmt.Errorf("unsupported filesystem entry type for %q", relative)
	}
	entry.Xattrs, err = readXattrs(name)
	if err != nil {
		return Entry{}, fmt.Errorf("read xattrs for %q: %w", relative, err)
	}
	return entry, nil
}

func readXattrs(name string) (map[string]string, error) {
	size, err := unix.Llistxattr(name, nil)
	if errors.Is(err, unix.ENOTSUP) || errors.Is(err, unix.EOPNOTSUPP) {
		return map[string]string{}, nil
	}
	if err != nil {
		return nil, err
	}
	names := make([]byte, size)
	if size > 0 {
		if _, err := unix.Llistxattr(name, names); err != nil {
			return nil, err
		}
	}
	result := make(map[string]string)
	for _, xattrName := range strings.Split(string(names), "\x00") {
		if xattrName == "" || !preservedXattr(xattrName) {
			continue
		}
		valueSize, err := unix.Lgetxattr(name, xattrName, nil)
		if err != nil {
			return nil, err
		}
		value := make([]byte, valueSize)
		if valueSize > 0 {
			if _, err := unix.Lgetxattr(name, xattrName, value); err != nil {
				return nil, err
			}
		}
		result[xattrName] = base64.StdEncoding.EncodeToString(value)
	}
	return result, nil
}

func preservedXattr(name string) bool {
	return strings.HasPrefix(name, "user.") ||
		strings.HasPrefix(name, "system.posix_acl_") ||
		name == "security.capability"
}

func hashFile(name string) (digest string, returnErr error) {
	file, err := os.Open(name)
	if err != nil {
		return "", fmt.Errorf("open file for hashing: %w", err)
	}
	defer func() {
		if err := file.Close(); returnErr == nil && err != nil {
			returnErr = fmt.Errorf("close file after hashing: %w", err)
		}
	}()
	hash := sha256.New()
	if _, err := io.Copy(hash, file); err != nil {
		return "", fmt.Errorf("hash file: %w", err)
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

func assignHardlinkGroups(entries []Entry) {
	groups := make(map[fileKey][]int)
	for i := range entries {
		if entries[i].Type == TypeFile && entries[i].linkCount > 1 {
			groups[entries[i].fileKey] = append(groups[entries[i].fileKey], i)
		}
	}
	ordered := make([][]int, 0, len(groups))
	for _, indices := range groups {
		if len(indices) > 1 {
			ordered = append(ordered, indices)
		}
	}
	sort.Slice(ordered, func(i, j int) bool {
		return entries[ordered[i][0]].Path < entries[ordered[j][0]].Path
	})
	for groupIndex, indices := range ordered {
		group := fmt.Sprintf("hardlink-%04d", groupIndex+1)
		for _, index := range indices {
			entries[index].HardlinkGroup = group
		}
	}
}

func compareEntry(expected, actual Entry) []Difference {
	var differences []Difference
	add := func(field, wanted, got string) {
		if wanted != got {
			differences = append(differences, Difference{
				Path: expected.Path, Field: field, Expected: wanted, Actual: got,
			})
		}
	}
	add("type", string(expected.Type), string(actual.Type))
	add("uid", fmt.Sprint(expected.UID), fmt.Sprint(actual.UID))
	add("gid", fmt.Sprint(expected.GID), fmt.Sprint(actual.GID))
	add("mode", fmt.Sprintf("%04o", expected.Mode), fmt.Sprintf("%04o", actual.Mode))
	add("mtime", fmt.Sprint(expected.MtimeUnixNano), fmt.Sprint(actual.MtimeUnixNano))
	if expected.Type != TypeDirectory || actual.Type != TypeDirectory {
		add("size", fmt.Sprint(expected.Size), fmt.Sprint(actual.Size))
	}
	if expected.Type == TypeFile || actual.Type == TypeFile {
		add("sha256", expected.SHA256, actual.SHA256)
		add("hardlink_group", expected.HardlinkGroup, actual.HardlinkGroup)
		add("sparse", fmt.Sprint(expected.Sparse), fmt.Sprint(actual.Sparse))
	}
	if expected.Type == TypeSymlink || actual.Type == TypeSymlink {
		add("link_target", expected.LinkTarget, actual.LinkTarget)
	}
	if expected.Type == TypeCharacter || expected.Type == TypeBlock ||
		actual.Type == TypeCharacter || actual.Type == TypeBlock {
		add("device_major", fmt.Sprint(expected.DeviceMajor), fmt.Sprint(actual.DeviceMajor))
		add("device_minor", fmt.Sprint(expected.DeviceMinor), fmt.Sprint(actual.DeviceMinor))
	}
	keys := make(map[string]struct{}, len(expected.Xattrs)+len(actual.Xattrs))
	for key := range expected.Xattrs {
		keys[key] = struct{}{}
	}
	for key := range actual.Xattrs {
		keys[key] = struct{}{}
	}
	for key := range keys {
		add("xattr:"+key, expected.Xattrs[key], actual.Xattrs[key])
	}
	return differences
}

func setXattr(name, key string, value []byte) error {
	return unix.Lsetxattr(name, key, value, 0)
}

func aclFixture() []byte {
	const (
		version  = uint32(2)
		userObj  = uint16(0x01)
		user     = uint16(0x02)
		groupObj = uint16(0x04)
		mask     = uint16(0x10)
		other    = uint16(0x20)
	)
	entries := []struct {
		tag  uint16
		perm uint16
		id   uint32
	}{
		{tag: userObj, perm: 6, id: ^uint32(0)},
		{tag: user, perm: 4, id: 1234},
		{tag: groupObj, perm: 4, id: ^uint32(0)},
		{tag: mask, perm: 4, id: ^uint32(0)},
		{tag: other, perm: 0, id: ^uint32(0)},
	}
	data := make([]byte, 4+8*len(entries))
	binary.LittleEndian.PutUint32(data[:4], version)
	for i, entry := range entries {
		offset := 4 + 8*i
		binary.LittleEndian.PutUint16(data[offset:offset+2], entry.tag)
		binary.LittleEndian.PutUint16(data[offset+2:offset+4], entry.perm)
		binary.LittleEndian.PutUint32(data[offset+4:offset+8], entry.id)
	}
	return data
}

func capabilityFixture() []byte {
	data := make([]byte, 20)
	binary.LittleEndian.PutUint32(data[:4], 0x02000000)
	binary.LittleEndian.PutUint32(data[4:8], 1<<10)
	return data
}

func fixtureTime() time.Time {
	return time.Date(2020, 1, 2, 3, 4, 5, 600, time.UTC)
}

func CompareFiles(expectedPath, restoredRoot string) ([]Difference, error) {
	expected, err := ReadManifest(expectedPath)
	if err != nil {
		return nil, err
	}
	return Compare(expected, restoredRoot)
}

func IsDifference(differences []Difference, path, field string) bool {
	for _, difference := range differences {
		if difference.Path == path && difference.Field == field {
			return true
		}
	}
	return false
}

func ManifestEntry(manifest Manifest, path string) (Entry, bool) {
	for _, entry := range manifest.Entries {
		if entry.Path == path {
			return entry, true
		}
	}
	return Entry{}, false
}
