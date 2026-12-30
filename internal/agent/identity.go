package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/pheelee/swarm-backup/internal/dockeragent"
	"github.com/pheelee/swarm-backup/internal/snapshot"
)

type SourceIdentity struct {
	CreatedAt  time.Time
	Mountpoint string
	Root       *snapshot.RootMetadata
	info       os.FileInfo
}

type SourceVerifier interface {
	Verify(context.Context, Target) (SourceIdentity, error)
	VerifyUnchanged(context.Context, Target, SourceIdentity) error
}

type FilesystemVerifier struct {
	Docker            dockeragent.AgentClient
	VolumeRoot        string
	ReadMountInfo     func() ([]byte, error)
	ReadHostMountInfo func() ([]byte, error)
}

func (v *FilesystemVerifier) Verify(ctx context.Context, target Target) (SourceIdentity, error) {
	if v == nil || v.Docker == nil {
		return SourceIdentity{}, errors.New("source verifier Docker client is required")
	}
	if !filepath.IsAbs(v.VolumeRoot) {
		return SourceIdentity{}, errors.New("source volume root must be an absolute path")
	}
	if _, err := snapshot.PathForTarget(target.Identity); err != nil {
		return SourceIdentity{}, err
	}
	if target.Identity != "volume:"+target.Name {
		return SourceIdentity{}, errors.New("target name does not match its volume identity")
	}
	volume, err := v.Docker.VolumeInspect(ctx, target.Name)
	if err != nil {
		return SourceIdentity{}, fmt.Errorf("inspect Docker volume %q: %w", target.Name, err)
	}
	if volume.Driver != "local" {
		return SourceIdentity{}, fmt.Errorf("volume %q has non-local driver %q", target.Name, volume.Driver)
	}
	createdAt, err := time.Parse(time.RFC3339Nano, volume.CreatedAt)
	if err != nil {
		return SourceIdentity{}, fmt.Errorf("parse Docker volume %q creation time: %w", target.Name, err)
	}
	if !target.CreatedAt.IsZero() && !createdAt.Equal(target.CreatedAt) {
		return SourceIdentity{}, fmt.Errorf("volume %q creation time changed", target.Name)
	}
	if !filepath.IsAbs(volume.Mountpoint) {
		return SourceIdentity{}, fmt.Errorf("volume %q has a non-absolute Docker mountpoint", target.Name)
	}
	source := filepath.Join(v.VolumeRoot, target.Name, "_data")
	if err := verifyMountIdentity(source, volume.Mountpoint, v.mountInfo, v.hostMountInfo); err != nil {
		return SourceIdentity{}, fmt.Errorf("prove source path for volume %q: %w", target.Name, err)
	}
	info, err := inspectRealDirectory(source)
	if err != nil {
		return SourceIdentity{}, err
	}
	root, err := sourceRootMetadata(info)
	if err != nil {
		return SourceIdentity{}, err
	}
	return SourceIdentity{
		CreatedAt:  createdAt,
		Mountpoint: filepath.Clean(volume.Mountpoint),
		Root:       root,
		info:       info,
	}, nil
}

func (v *FilesystemVerifier) VerifyUnchanged(ctx context.Context, target Target, before SourceIdentity) error {
	after, err := v.Verify(ctx, target)
	if err != nil {
		return err
	}
	if !after.CreatedAt.Equal(before.CreatedAt) {
		return fmt.Errorf("volume %q creation time changed during backup", target.Name)
	}
	if after.Mountpoint != before.Mountpoint {
		return fmt.Errorf("volume %q Docker mountpoint changed during backup", target.Name)
	}
	if before.info == nil || after.info == nil || !os.SameFile(before.info, after.info) {
		return fmt.Errorf("volume %q source filesystem identity changed during backup", target.Name)
	}
	return nil
}

func inspectRealDirectory(path string) (os.FileInfo, error) {
	absolute, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	current := string(filepath.Separator)
	relative := strings.TrimPrefix(absolute, current)
	for _, component := range strings.Split(relative, string(filepath.Separator)) {
		if component == "" {
			continue
		}
		current = filepath.Join(current, component)
		info, err := os.Lstat(current)
		if err != nil {
			return nil, fmt.Errorf("stat volume source component %q: %w", current, err)
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return nil, fmt.Errorf("volume source component %q is not a real directory", current)
		}
	}
	info, err := os.Lstat(absolute)
	if err != nil {
		return nil, fmt.Errorf("stat volume source %q: %w", absolute, err)
	}
	return info, nil
}

func (v *FilesystemVerifier) mountInfo() ([]byte, error) {
	if v.ReadMountInfo != nil {
		return v.ReadMountInfo()
	}
	return readMountInfo()
}

func (v *FilesystemVerifier) hostMountInfo() ([]byte, error) {
	if v.ReadHostMountInfo != nil {
		return v.ReadHostMountInfo()
	}
	return readHostMountInfo()
}
