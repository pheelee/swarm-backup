package agent

import (
	"context"
	"errors"
	"testing"

	"github.com/pheelee/swarm-backup/internal/alerts"
	"github.com/pheelee/swarm-backup/internal/config"
	"github.com/pheelee/swarm-backup/internal/dockeragent"
)

type fakeAgentDocker struct {
	volumes    []dockeragent.Volume
	containers []dockeragent.Container
	listQuery  map[string][]string
	infoErr    error
}

func (f *fakeAgentDocker) Info(context.Context) (dockeragent.Info, error) {
	return dockeragent.Info{ID: "node-id", Name: "worker-a"}, f.infoErr
}

func (f *fakeAgentDocker) VolumeList(context.Context, map[string][]string) ([]dockeragent.Volume, error) {
	return f.volumes, nil
}

func (f *fakeAgentDocker) VolumeInspect(context.Context, string) (dockeragent.Volume, error) {
	panic("VolumeInspect should not be called during discovery")
}

func (f *fakeAgentDocker) ContainerList(_ context.Context, query map[string][]string) ([]dockeragent.Container, error) {
	f.listQuery = query
	return f.containers, nil
}

func (f *fakeAgentDocker) ContainerInspect(context.Context, string) (dockeragent.Container, error) {
	panic("ContainerInspect should not be called during discovery")
}

type fakeAlertSink struct {
	alerts []alerts.Alert
	err    error
}

func (f *fakeAlertSink) Notify(_ context.Context, alert alerts.Alert) error {
	f.alerts = append(f.alerts, alert)
	return f.err
}

func TestDiscoverFiltersVolumesAndActiveApplicationMounts(t *testing.T) {
	docker := &fakeAgentDocker{
		volumes: []dockeragent.Volume{
			{Name: "active", Driver: "local", CreatedAt: "2026-01-01T00:00:00Z", Labels: map[string]string{
				"backup.enable": "true", "app.owner": "database",
			}},
			{Name: "inactive", Driver: "local", CreatedAt: "2026-01-02T00:00:00Z", Labels: map[string]string{"backup.enable": "true"}},
			{Name: "other-driver", Driver: "nfs", CreatedAt: "2026-01-03T00:00:00Z", Labels: map[string]string{"backup.enable": "true"}},
			{Name: "remote", Driver: "local", Options: map[string]string{"type": "nfs"}, CreatedAt: "2026-01-04T00:00:00Z", Labels: map[string]string{"backup.enable": "true"}},
			{Name: "opted-out", Driver: "local", CreatedAt: "2026-01-05T00:00:00Z"},
		},
		containers: []dockeragent.Container{
			{ID: "app", State: "running", Mounts: []dockeragent.Mount{{Type: "volume", Name: "active"}}},
			{ID: "self", State: "running", Mounts: []dockeragent.Mount{{Type: "volume", Name: "inactive"}}},
			{ID: "job", State: "running", Labels: map[string]string{"swarm-backup.component": "job"}, Mounts: []dockeragent.Mount{{Type: "volume", Name: "inactive"}}},
			{ID: "agent", State: "running", Labels: map[string]string{"swarm-backup.component": "agent"}, Mounts: []dockeragent.Mount{{Type: "volume", Name: "inactive"}}},
			{ID: "stopped", State: "exited", Mounts: []dockeragent.Mount{{Type: "volume", Name: "inactive"}}},
			{ID: "other-volume", State: "running", Mounts: []dockeragent.Mount{{Type: "volume", Name: "elsewhere"}}},
		},
	}
	alertSink := &fakeAlertSink{}
	discoverer, err := NewDiscoverer(docker, alertSink, config.Retention{Daily: 7, Weekly: 4})
	if err != nil {
		t.Fatal(err)
	}
	result, err := discoverer.Discover(context.Background(), DiscoveryOptions{SelfContainerID: "self"})
	if err != nil {
		t.Fatal(err)
	}
	if result.Node != "worker-a" || len(result.Targets) != 1 || result.Targets[0].Name != "active" ||
		result.Targets[0].Identity != "volume:active" || !result.Targets[0].Active || result.Inactive != 1 ||
		len(result.InactiveTargets) != 1 || result.InactiveTargets[0] != "volume:inactive" {
		t.Fatalf("unexpected discovery result: %+v", result)
	}
	if result.Targets[0].Labels["app.owner"] != "" || result.Targets[0].Labels["backup.enable"] != "true" {
		t.Fatalf("target snapshot labels include non-backup labels: %v", result.Targets[0].Labels)
	}
	if docker.listQuery["volume"][0] != "inactive" || docker.listQuery["status"][0] != "running" {
		t.Fatalf("unexpected active-copy filters: %+v", docker.listQuery)
	}
	if len(alertSink.alerts) != 0 {
		t.Fatalf("unexpected alerts: %+v", alertSink.alerts)
	}
}

func TestIncludeInactiveBypassesContainerFilter(t *testing.T) {
	docker := &fakeAgentDocker{volumes: []dockeragent.Volume{{
		Name: "unused", Driver: "local", CreatedAt: "2026-01-01T00:00:00Z",
		Labels: map[string]string{"backup.enable": "true"},
	}}}
	discoverer, err := NewDiscoverer(docker, &fakeAlertSink{}, config.Retention{Daily: 7, Weekly: 4})
	if err != nil {
		t.Fatal(err)
	}
	result, err := discoverer.Discover(context.Background(), DiscoveryOptions{IncludeInactive: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Targets) != 1 || !result.Targets[0].Active || docker.listQuery != nil {
		t.Fatalf("include-inactive discovery = %+v, query = %+v", result, docker.listQuery)
	}
}

func TestInvalidVolumeLabelsAreSkippedAndAlerted(t *testing.T) {
	docker := &fakeAgentDocker{volumes: []dockeragent.Volume{{
		Name: "bad", Driver: "local", CreatedAt: "2026-01-01T00:00:00Z",
		Labels: map[string]string{"backup.enable": "sometimes"},
	}}}
	alertSink := &fakeAlertSink{}
	discoverer, err := NewDiscoverer(docker, alertSink, config.Retention{Daily: 7, Weekly: 4})
	if err != nil {
		t.Fatal(err)
	}
	result, err := discoverer.Discover(context.Background(), DiscoveryOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Targets) != 0 || len(alertSink.alerts) != 1 {
		t.Fatalf("discovery = %+v, alerts = %+v", result, alertSink.alerts)
	}
	alert := alertSink.alerts[0]
	if alert.Event != alerts.TargetSkippedInvalid || alert.Target != "volume:bad" ||
		alert.Node != "worker-a" || alert.ErrorClass != "permanent" {
		t.Fatalf("unexpected invalid-target alert: %+v", alert)
	}
}

func TestInvalidVolumeCreationTimeIsSkippedAndAlerted(t *testing.T) {
	docker := &fakeAgentDocker{volumes: []dockeragent.Volume{{
		Name: "bad-time", Driver: "local", CreatedAt: "not-a-time",
		Labels: map[string]string{"backup.enable": "true"},
	}}}
	alertSink := &fakeAlertSink{}
	discoverer, err := NewDiscoverer(docker, alertSink, config.Retention{Daily: 7, Weekly: 4})
	if err != nil {
		t.Fatal(err)
	}
	result, err := discoverer.Discover(context.Background(), DiscoveryOptions{IncludeInactive: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Targets) != 0 || len(alertSink.alerts) != 1 {
		t.Fatalf("discovery = %+v, alerts = %+v", result, alertSink.alerts)
	}
}

func TestAlertFailureIsReturnedInsteadOfSilentlySkippingInvalidVolume(t *testing.T) {
	docker := &fakeAgentDocker{volumes: []dockeragent.Volume{{
		Name: "bad", Driver: "local", CreatedAt: "2026-01-01T00:00:00Z",
		Labels: map[string]string{"backup.enable": "invalid"},
	}}}
	discoverer, err := NewDiscoverer(docker, &fakeAlertSink{err: errors.New("invalid alert")}, config.Retention{Daily: 7, Weekly: 4})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := discoverer.Discover(context.Background(), DiscoveryOptions{}); err == nil {
		t.Fatal("Discover() ignored alert failure")
	}
}
