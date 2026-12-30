package snapshot

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/pheelee/swarm-backup/internal/config"
)

var volumeNamePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*$`)

const sourceRoot = "/source/volumes/"

type Kind string

const (
	KindBackup Kind = "backup"
	KindSafety Kind = "safety"
)

type Metadata struct {
	Target        string
	Node          string
	Kind          Kind
	VolumeCreated int64
	Retention     config.Retention
	Consistency   config.Consistency
	Labels        map[string]string
	Root          *RootMetadata
}

type RootMetadata struct {
	UID     uint32
	GID     uint32
	Mode    uint32
	ModTime time.Time
}

func BuildTags(metadata Metadata) ([]string, error) {
	if _, err := PathForTarget(metadata.Target); err != nil {
		return nil, err
	}
	if metadata.Node == "" || strings.ContainsAny(metadata.Node, ",\r\n") {
		return nil, errors.New("node must be non-empty and contain no comma or line break")
	}
	if metadata.Kind != KindBackup && metadata.Kind != KindSafety {
		return nil, fmt.Errorf("unsupported snapshot kind %q", metadata.Kind)
	}
	if metadata.VolumeCreated < 0 {
		return nil, errors.New("volume creation time must not be negative")
	}
	if metadata.Retention.Daily < 0 || metadata.Retention.Weekly < 0 {
		return nil, errors.New("retention values must not be negative")
	}
	if metadata.Consistency != config.ConsistencyCrash && metadata.Consistency != config.ConsistencyStop {
		return nil, fmt.Errorf("unsupported consistency %q", metadata.Consistency)
	}
	if _, err := config.ParseVolumeLabels(metadata.Labels, metadata.Retention); err != nil {
		return nil, fmt.Errorf("invalid volume labels: %w", err)
	}
	encodedLabels, err := EncodeLabels(metadata.Labels)
	if err != nil {
		return nil, err
	}
	tags := []string{
		"sb",
		"target=" + metadata.Target,
		"node=" + metadata.Node,
		"kind=" + string(metadata.Kind),
		"vcreated=" + strconv.FormatInt(metadata.VolumeCreated, 10),
		"retention=" + metadata.Retention.String(),
		"consistency=" + string(metadata.Consistency),
		"labels=" + encodedLabels,
	}
	if metadata.Root != nil {
		tags = append(tags,
			"rootuid="+strconv.FormatUint(uint64(metadata.Root.UID), 10),
			"rootgid="+strconv.FormatUint(uint64(metadata.Root.GID), 10),
			"rootmode="+strconv.FormatUint(uint64(metadata.Root.Mode), 10),
			"rootmtime="+metadata.Root.ModTime.UTC().Format(time.RFC3339Nano),
		)
	}
	return tags, nil
}

func ParseTags(tags []string) (Metadata, error) {
	values := make(map[string]string, len(tags))
	hasMarker := false
	for _, tag := range tags {
		if tag == "sb" {
			hasMarker = true
			continue
		}
		key, value, ok := strings.Cut(tag, "=")
		if !ok || key == "" {
			continue
		}
		if _, exists := values[key]; exists {
			return Metadata{}, fmt.Errorf("duplicate snapshot tag %q", key)
		}
		values[key] = value
	}
	if !hasMarker {
		return Metadata{}, errors.New("snapshot is missing the sb tag")
	}
	created, err := strconv.ParseInt(values["vcreated"], 10, 64)
	if err != nil || created < 0 {
		return Metadata{}, errors.New("snapshot has an invalid vcreated tag")
	}
	retention, err := config.ParseRetention(values["retention"])
	if err != nil {
		return Metadata{}, fmt.Errorf("snapshot has an invalid retention tag: %w", err)
	}
	labels, err := DecodeLabels(values["labels"])
	if err != nil {
		return Metadata{}, fmt.Errorf("snapshot has an invalid labels tag: %w", err)
	}
	metadata := Metadata{
		Target:        values["target"],
		Node:          values["node"],
		Kind:          Kind(values["kind"]),
		VolumeCreated: created,
		Retention:     retention,
		Consistency:   config.Consistency(values["consistency"]),
		Labels:        labels,
	}
	rootTagCount := 0
	for _, key := range []string{"rootuid", "rootgid", "rootmode", "rootmtime"} {
		if _, exists := values[key]; exists {
			rootTagCount++
		}
	}
	if rootTagCount != 0 {
		if rootTagCount != 4 {
			return Metadata{}, errors.New("snapshot has incomplete root metadata tags")
		}
		uid, err := strconv.ParseUint(values["rootuid"], 10, 32)
		if err != nil {
			return Metadata{}, errors.New("snapshot has an invalid rootuid tag")
		}
		gid, err := strconv.ParseUint(values["rootgid"], 10, 32)
		if err != nil {
			return Metadata{}, errors.New("snapshot has an invalid rootgid tag")
		}
		mode, err := strconv.ParseUint(values["rootmode"], 10, 32)
		if err != nil {
			return Metadata{}, errors.New("snapshot has an invalid rootmode tag")
		}
		modTime, err := time.Parse(time.RFC3339Nano, values["rootmtime"])
		if err != nil {
			return Metadata{}, errors.New("snapshot has an invalid rootmtime tag")
		}
		metadata.Root = &RootMetadata{
			UID: uint32(uid), GID: uint32(gid), Mode: uint32(mode), ModTime: modTime,
		}
	}
	if _, err := BuildTags(metadata); err != nil {
		return Metadata{}, fmt.Errorf("invalid snapshot tags: %w", err)
	}
	return metadata, nil
}

// IsAnonymousVolumeName reports whether name matches Docker's auto-generated
// 64-character lowercase hexadecimal anonymous volume identifier.
func IsAnonymousVolumeName(name string) bool {
	if len(name) != 64 {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

func PathForTarget(target string) (string, error) {
	kind, name, ok := strings.Cut(target, ":")
	if !ok || kind != "volume" || !volumeNamePattern.MatchString(name) || IsAnonymousVolumeName(name) {
		return "", fmt.Errorf("invalid target identity %q", target)
	}
	return sourceRoot + name + "/_data", nil
}

func EncodeLabels(labels map[string]string) (string, error) {
	for key := range labels {
		if !strings.HasPrefix(key, "backup.") {
			return "", fmt.Errorf("snapshot label %q is outside the backup namespace", key)
		}
	}
	data, err := json.Marshal(labels)
	if err != nil {
		return "", fmt.Errorf("encode snapshot labels: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(data), nil
}

func BackupLabels(labels map[string]string) map[string]string {
	filtered := make(map[string]string)
	for key, value := range labels {
		if strings.HasPrefix(key, "backup.") {
			filtered[key] = value
		}
	}
	return filtered
}

func DecodeLabels(value string) (map[string]string, error) {
	if value == "" {
		return nil, errors.New("labels tag is empty")
	}
	data, err := base64.RawURLEncoding.DecodeString(value)
	if err != nil {
		return nil, fmt.Errorf("decode labels tag: %w", err)
	}
	labels := make(map[string]string)
	if err := json.Unmarshal(data, &labels); err != nil {
		return nil, fmt.Errorf("parse labels JSON: %w", err)
	}
	for key := range labels {
		if !strings.HasPrefix(key, "backup.") {
			return nil, fmt.Errorf("snapshot label %q is outside the backup namespace", key)
		}
	}
	return labels, nil
}
