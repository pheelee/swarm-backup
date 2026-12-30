package agent

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/pheelee/swarm-backup/internal/alerts"
	"github.com/pheelee/swarm-backup/internal/config"
	"github.com/pheelee/swarm-backup/internal/dockeragent"
	"github.com/pheelee/swarm-backup/internal/failure"
	"github.com/pheelee/swarm-backup/internal/snapshot"
)

type AlertSink interface {
	Notify(context.Context, alerts.Alert) error
}

type DiscoveryOptions struct {
	IncludeInactive bool
	SelfContainerID string
}

type Target struct {
	Name      string
	Identity  string
	CreatedAt time.Time
	Settings  config.VolumeSettings
	Labels    map[string]string
	Active    bool
}

type DiscoveryResult struct {
	Node            string
	Targets         []Target
	Inactive        int
	InactiveTargets []string
}

type Discoverer struct {
	docker           dockeragent.AgentClient
	alerts           AlertSink
	defaultRetention config.Retention
}

func NewDiscoverer(docker dockeragent.AgentClient, alertSink AlertSink, defaultRetention config.Retention) (*Discoverer, error) {
	if docker == nil {
		return nil, errors.New("agent Docker client is required")
	}
	if alertSink == nil {
		return nil, errors.New("agent alert client is required")
	}
	if defaultRetention.Daily < 0 || defaultRetention.Weekly < 0 {
		return nil, errors.New("default retention values must not be negative")
	}
	return &Discoverer{
		docker:           docker,
		alerts:           alertSink,
		defaultRetention: defaultRetention,
	}, nil
}

// IsAnonymousVolume reports whether a Docker volume is an unnamed/anonymous
// volume (marked by Docker's com.docker.volume.anonymous label or matching
// Docker's 64-character lowercase hex anonymous volume name).
func IsAnonymousVolume(volume dockeragent.Volume) bool {
	if _, ok := volume.Labels["com.docker.volume.anonymous"]; ok {
		return true
	}
	return snapshot.IsAnonymousVolumeName(volume.Name)
}

func (d *Discoverer) Discover(ctx context.Context, options DiscoveryOptions) (DiscoveryResult, error) {
	info, err := d.docker.Info(ctx)
	if err != nil {
		return DiscoveryResult{}, fmt.Errorf("read local Docker node info: %w", err)
	}
	if info.Name == "" {
		return DiscoveryResult{}, errors.New("local Docker node name is empty")
	}
	volumes, err := d.docker.VolumeList(ctx, nil)
	if err != nil {
		return DiscoveryResult{}, fmt.Errorf("list local Docker volumes: %w", err)
	}
	result := DiscoveryResult{Node: info.Name}
	for _, volume := range volumes {
		if volume.Driver != "local" || IsRemoteVolumeOptions(volume.Options) || IsAnonymousVolume(volume) {
			continue
		}
		settings, err := config.ParseVolumeLabels(volume.Labels, d.defaultRetention)
		if err != nil {
			if alertErr := d.notifyInvalid(ctx, info.Name, volume.Name, err); alertErr != nil {
				return DiscoveryResult{}, alertErr
			}
			continue
		}
		if !settings.Enabled {
			continue
		}
		createdAt, err := time.Parse(time.RFC3339Nano, volume.CreatedAt)
		if err != nil {
			if alertErr := d.notifyInvalid(ctx, info.Name, volume.Name, fmt.Errorf("invalid Docker volume creation time: %w", err)); alertErr != nil {
				return DiscoveryResult{}, alertErr
			}
			continue
		}
		active := options.IncludeInactive
		if !options.IncludeInactive {
			active, err = d.isActive(ctx, volume.Name, options.SelfContainerID)
			if err != nil {
				return DiscoveryResult{}, fmt.Errorf("check active application mounts for volume %q: %w", volume.Name, err)
			}
			if !active {
				result.Inactive++
				result.InactiveTargets = append(result.InactiveTargets, "volume:"+volume.Name)
				continue
			}
		}
		result.Targets = append(result.Targets, Target{
			Name:      volume.Name,
			Identity:  "volume:" + volume.Name,
			CreatedAt: createdAt,
			Settings:  settings,
			Labels:    snapshot.BackupLabels(volume.Labels),
			Active:    active,
		})
	}
	return result, nil
}

func (d *Discoverer) isActive(ctx context.Context, volumeName, selfContainerID string) (bool, error) {
	containers, err := d.docker.ContainerList(ctx, map[string][]string{
		"volume": {volumeName},
		"status": {"running"},
	})
	if err != nil {
		return false, err
	}
	for _, container := range containers {
		if container.ID == selfContainerID ||
			container.Labels["swarm-backup.component"] == "agent" ||
			container.Labels["swarm-backup.component"] == "job" {
			continue
		}
		if container.State != "running" {
			continue
		}
		for _, mount := range container.Mounts {
			if mount.Type == "volume" && mount.Name == volumeName {
				return true, nil
			}
		}
	}
	return false, nil
}

func (d *Discoverer) notifyInvalid(ctx context.Context, node, volume string, reason error) error {
	err := d.alerts.Notify(ctx, alerts.Alert{
		Event:      alerts.TargetSkippedInvalid,
		Target:     "volume:" + volume,
		Node:       node,
		ErrorClass: failure.Permanent,
		Message:    reason.Error(),
	})
	if err != nil {
		return fmt.Errorf("notify invalid volume %q: %w", volume, err)
	}
	return nil
}

func IsRemoteVolumeOptions(options map[string]string) bool {
	value := strings.ToLower(strings.TrimSpace(options["type"]))
	if value == "" {
		return false
	}
	switch value {
	case "ext2", "ext3", "ext4", "xfs", "btrfs", "zfs", "tmpfs", "none", "local":
		return false
	default:
		return true
	}
}
