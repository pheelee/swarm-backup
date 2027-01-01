package agent

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/pheelee/swarm-backup/internal/config"
	"github.com/pheelee/swarm-backup/internal/dockeragent"
	pb "github.com/pheelee/swarm-backup/internal/gen/swarmbackup/v1"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// ListInventory discovers all eligible local Docker volumes on this node
// (opted-in, disabled, unlabeled, and invalid-label volumes) so the manager
// and Web UI can display live node state and target any local volume for
// relabelling (R1.5).
func (d *Discoverer) ListInventory(ctx context.Context, selfContainerID string) (*pb.VolumeInventory, error) {
	volumes, err := d.docker.VolumeList(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("list local Docker volumes: %w", err)
	}
	items := make([]*pb.LocalVolume, 0, len(volumes))
	for _, volume := range volumes {
		if volume.Driver != "local" || IsRemoteVolumeOptions(volume.Options) || IsAnonymousVolume(volume) {
			continue
		}
		item := &pb.LocalVolume{
			Name:       volume.Name,
			Labels:     cloneStringMap(volume.Labels),
			DriverOpts: cloneStringMap(volume.Options),
		}
		if createdAt, err := time.Parse(time.RFC3339Nano, volume.CreatedAt); err == nil {
			item.CreatedAt = timestamppb.New(createdAt.UTC())
		}
		settings, parseErr := config.ParseVolumeLabels(volume.Labels, d.defaultRetention)
		switch {
		case parseErr != nil:
			item.Status = pb.VolumeStatus_VOLUME_STATUS_INVALID
			item.ValidationError = parseErr.Error()
		case settings.Enabled:
			item.Status = pb.VolumeStatus_VOLUME_STATUS_OPTED_IN
			item.EffectiveRetention = settings.Retention.String()
			item.EffectiveConsistency = string(settings.Consistency)
			item.EffectiveExcludes = append([]string(nil), settings.Excludes...)
		case hasAnyBackupLabel(volume.Labels):
			item.Status = pb.VolumeStatus_VOLUME_STATUS_DISABLED
		default:
			item.Status = pb.VolumeStatus_VOLUME_STATUS_UNLABELED
		}

		running, mountedByOwn, err := d.inspectVolumeContainers(ctx, volume.Name, selfContainerID)
		if err != nil {
			return nil, fmt.Errorf("count running application containers for volume %q: %w", volume.Name, err)
		}
		if mountedByOwn && running == 0 {
			continue
		}
		item.RunningContainers = int32(running)
		item.Active = running > 0
		items = append(items, item)
	}
	sort.Slice(items, func(i, j int) bool {
		return items[i].GetName() < items[j].GetName()
	})
	return &pb.VolumeInventory{
		ObservedAt: timestamppb.Now(),
		Volumes:    items,
	}, nil
}

func (d *Discoverer) inspectVolumeContainers(ctx context.Context, volumeName, selfContainerID string) (runningApp int, mountedBySwarmBackup bool, err error) {
	containers, err := d.docker.ContainerList(ctx, map[string][]string{
		"volume": {volumeName},
		"status": {"running"},
	})
	if err != nil {
		return 0, false, err
	}
	for _, ctr := range containers {
		if ctr.State != "running" {
			continue
		}
		if !mountsNamedVolume(ctr.Mounts, volumeName) {
			continue
		}
		if (selfContainerID != "" && ctr.ID == selfContainerID) || isSwarmBackupContainer(ctr) {
			mountedBySwarmBackup = true
			continue
		}
		runningApp++
	}
	return runningApp, mountedBySwarmBackup, nil
}

func hasAnyBackupLabel(labels map[string]string) bool {
	for key := range labels {
		if strings.HasPrefix(key, "backup.") {
			return true
		}
	}
	return false
}

func cloneStringMap(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func isSwarmBackupContainer(ctr dockeragent.Container) bool {
	_, ok := ctr.Labels["swarm-backup.component"]
	return ok
}

func mountsNamedVolume(mounts []dockeragent.Mount, volumeName string) bool {
	for _, m := range mounts {
		if m.Type == "volume" && m.Name == volumeName {
			return true
		}
	}
	return false
}
