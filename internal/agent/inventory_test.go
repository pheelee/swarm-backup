package agent

import (
	"context"
	"testing"

	"github.com/pheelee/swarm-backup/internal/alerts"
	"github.com/pheelee/swarm-backup/internal/config"
	"github.com/pheelee/swarm-backup/internal/dockeragent"
	pb "github.com/pheelee/swarm-backup/internal/gen/swarmbackup/v1"
)

type inventoryFakeDocker struct {
	info       dockeragent.Info
	volumes    []dockeragent.Volume
	containers map[string][]dockeragent.Container
}

func (f *inventoryFakeDocker) Info(context.Context) (dockeragent.Info, error) { return f.info, nil }
func (f *inventoryFakeDocker) VolumeList(context.Context, map[string][]string) ([]dockeragent.Volume, error) {
	return f.volumes, nil
}
func (f *inventoryFakeDocker) VolumeInspect(context.Context, string) (dockeragent.Volume, error) {
	return dockeragent.Volume{}, nil
}
func (f *inventoryFakeDocker) ContainerList(_ context.Context, filters map[string][]string) ([]dockeragent.Container, error) {
	if vols := filters["volume"]; len(vols) > 0 {
		return f.containers[vols[0]], nil
	}
	return nil, nil
}
func (f *inventoryFakeDocker) ContainerInspect(context.Context, string) (dockeragent.Container, error) {
	return dockeragent.Container{}, nil
}

type noopInventoryAlerts struct{}

func (noopInventoryAlerts) Notify(context.Context, alerts.Alert) error { return nil }

func TestListInventoryClassifiesAllEligibleLocalVolumes(t *testing.T) {
	docker := &inventoryFakeDocker{
		info: dockeragent.Info{ID: "node-1", Name: "worker-1"},
		volumes: []dockeragent.Volume{
			{
				Name:      "opted_active",
				Driver:    "local",
				CreatedAt: "2026-12-20T01:00:00Z",
				Labels: map[string]string{
					"backup.enable":      "true",
					"backup.consistency": "stop",
					"backup.retention":   "14/8",
					"backup.exclude":     "/tmp;*.log",
				},
			},
			{
				Name:      "unlabeled_vol",
				Driver:    "local",
				CreatedAt: "2026-12-20T02:00:00Z",
				Labels:    map[string]string{"com.docker.stack.namespace": "web"},
			},
			{
				Name:      "disabled_vol",
				Driver:    "local",
				CreatedAt: "2026-12-20T03:00:00Z",
				Labels:    map[string]string{"backup.enable": "false"},
			},
			{
				Name:      "invalid_vol",
				Driver:    "local",
				CreatedAt: "2026-12-20T04:00:00Z",
				Labels:    map[string]string{"backup.enable": "true", "backup.consistency": "live"},
			},
			{
				Name:    "nfs_vol",
				Driver:  "local",
				Options: map[string]string{"type": "nfs", "device": ":/export"},
			},
			{
				Name:   "non_local",
				Driver: "ceph",
			},
		},
		containers: map[string][]dockeragent.Container{
			"opted_active": {
				{
					ID:     "app-1",
					State:  "running",
					Mounts: []dockeragent.Mount{{Type: "volume", Name: "opted_active"}},
				},
				{
					ID:     "agent-1",
					State:  "running",
					Labels: map[string]string{"swarm-backup.component": "agent"},
					Mounts: []dockeragent.Mount{{Type: "volume", Name: "opted_active"}},
				},
			},
			"unlabeled_vol": {
				{
					ID:     "app-2",
					State:  "running",
					Mounts: []dockeragent.Mount{{Type: "volume", Name: "unlabeled_vol"}},
				},
			},
			"disabled_vol": {
				{
					ID:     "stopped-1",
					State:  "exited",
					Mounts: []dockeragent.Mount{{Type: "volume", Name: "disabled_vol"}},
				},
			},
		},
	}

	discoverer, err := NewDiscoverer(docker, noopInventoryAlerts{}, config.Retention{Daily: 7, Weekly: 4})
	if err != nil {
		t.Fatal(err)
	}
	inv, err := discoverer.ListInventory(context.Background(), "self-id")
	if err != nil {
		t.Fatal(err)
	}
	if len(inv.GetVolumes()) != 4 {
		t.Fatalf("inventory count = %d, want 4 (filtered nfs + non_local): %+v", len(inv.GetVolumes()), inv.GetVolumes())
	}

	byName := make(map[string]*pb.LocalVolume, len(inv.GetVolumes()))
	for _, v := range inv.GetVolumes() {
		byName[v.GetName()] = v
	}

	opted := byName["opted_active"]
	if opted == nil || opted.GetStatus() != pb.VolumeStatus_VOLUME_STATUS_OPTED_IN ||
		!opted.GetActive() || opted.GetRunningContainers() != 1 ||
		opted.GetEffectiveRetention() != "14/8" || opted.GetEffectiveConsistency() != "stop" {
		t.Fatalf("unexpected opted_active entry: %+v", opted)
	}

	unlabeled := byName["unlabeled_vol"]
	if unlabeled == nil || unlabeled.GetStatus() != pb.VolumeStatus_VOLUME_STATUS_UNLABELED ||
		!unlabeled.GetActive() || unlabeled.GetRunningContainers() != 1 {
		t.Fatalf("unexpected unlabeled_vol entry: %+v", unlabeled)
	}

	disabled := byName["disabled_vol"]
	if disabled == nil || disabled.GetStatus() != pb.VolumeStatus_VOLUME_STATUS_DISABLED ||
		disabled.GetActive() || disabled.GetRunningContainers() != 0 {
		t.Fatalf("unexpected disabled_vol entry: %+v", disabled)
	}

	invalid := byName["invalid_vol"]
	if invalid == nil || invalid.GetStatus() != pb.VolumeStatus_VOLUME_STATUS_INVALID ||
		invalid.GetValidationError() == "" {
		t.Fatalf("unexpected invalid_vol entry: %+v", invalid)
	}
}

func TestListInventoryExcludesSwarmBackupInternalVolumes(t *testing.T) {
	docker := &inventoryFakeDocker{
		info: dockeragent.Info{ID: "node-1", Name: "worker-1"},
		volumes: []dockeragent.Volume{
			{
				Name:      "sb_cache",
				Driver:    "local",
				CreatedAt: "2026-12-20T01:00:00Z",
				Labels:    map[string]string{"com.docker.stack.namespace": "backup"},
			},
			{
				Name:      "sb_check_status",
				Driver:    "local",
				CreatedAt: "2026-12-20T01:00:00Z",
				Labels:    map[string]string{"com.docker.stack.namespace": "backup"},
			},
			{
				Name:      "app_data",
				Driver:    "local",
				CreatedAt: "2026-12-20T02:00:00Z",
			},
		},
		containers: map[string][]dockeragent.Container{
			"sb_cache": {
				{
					ID:     "agent-1",
					State:  "running",
					Labels: map[string]string{"swarm-backup.component": "agent"},
					Mounts: []dockeragent.Mount{{Type: "volume", Name: "sb_cache"}},
				},
			},
			"sb_check_status": {
				{
					ID:     "manager-1",
					State:  "running",
					Labels: map[string]string{"swarm-backup.component": "manager"},
					Mounts: []dockeragent.Mount{{Type: "volume", Name: "sb_check_status"}},
				},
			},
			"app_data": {
				{
					ID:     "app-1",
					State:  "running",
					Mounts: []dockeragent.Mount{{Type: "volume", Name: "app_data"}},
				},
			},
		},
	}

	discoverer, err := NewDiscoverer(docker, noopInventoryAlerts{}, config.Retention{Daily: 7, Weekly: 4})
	if err != nil {
		t.Fatal(err)
	}
	inv, err := discoverer.ListInventory(context.Background(), "agent-1")
	if err != nil {
		t.Fatal(err)
	}
	if len(inv.GetVolumes()) != 1 || inv.GetVolumes()[0].GetName() != "app_data" {
		t.Fatalf("expected only app_data in inventory (sb_cache and sb_check_status excluded), got %+v", inv.GetVolumes())
	}
}

func TestDiscoverAndInventoryIgnoreAnonymousVolumes(t *testing.T) {
	anonHex := "abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789"
	docker := &fakeAgentDocker{
		volumes: []dockeragent.Volume{
			{
				Name:      anonHex,
				Driver:    "local",
				CreatedAt: "2026-12-26T00:00:00Z",
				Labels:    map[string]string{"backup.enable": "true"},
			},
			{
				Name:      "labeled_anon",
				Driver:    "local",
				CreatedAt: "2026-12-26T00:00:00Z",
				Labels:    map[string]string{"com.docker.volume.anonymous": "", "backup.enable": "invalid"},
			},
			{
				Name:      "named_vol",
				Driver:    "local",
				CreatedAt: "2026-12-26T00:00:00Z",
				Labels:    map[string]string{"backup.enable": "true"},
			},
		},
	}
	alerts := &fakeAlertSink{}
	disc, err := NewDiscoverer(docker, alerts, config.Retention{Daily: 7, Weekly: 4})
	if err != nil {
		t.Fatal(err)
	}

	inv, err := disc.ListInventory(context.Background(), "")
	if err != nil {
		t.Fatalf("ListInventory: %v", err)
	}
	if len(inv.GetVolumes()) != 1 || inv.GetVolumes()[0].GetName() != "named_vol" {
		t.Fatalf("ListInventory returned %+v, want only named_vol", inv.GetVolumes())
	}

	res, err := disc.Discover(context.Background(), DiscoveryOptions{IncludeInactive: true})
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	if len(res.Targets) != 1 || res.Targets[0].Name != "named_vol" {
		t.Fatalf("Discover returned %+v, want only named_vol", res.Targets)
	}
	if len(alerts.alerts) != 0 {
		t.Fatalf("expected no alerts for ignored anonymous volumes, got %+v", alerts.alerts)
	}
}
