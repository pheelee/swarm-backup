package manager

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/docker/docker/api/types/mount"
	"github.com/docker/docker/api/types/swarm"
	"github.com/docker/docker/api/types/system"
	"github.com/pheelee/swarm-backup/internal/dockermanager"
)

func TestQuiescerScalesReplicatedServiceAndRestoresExactReplicaCount(t *testing.T) {
	client := newFakeQuiesceClient(replicatedQuiesceService(4))
	client.afterUpdate = func(c *fakeQuiesceClient, id string, _ dockermanager.ServicePatch) {
		service := c.services[id]
		if !hasQuiesceRecord(service.Spec.Labels) || *service.Spec.Mode.Replicated.Replicas != 0 {
			t.Fatal("quiesce record and scale-down were not committed atomically")
		}
		c.afterUpdate = nil
	}
	quiescer := newTestQuiescer(t, client, 100*time.Millisecond)
	lease, err := quiescer.Quiesce(context.Background(), validQuiesceRequest())
	if err != nil {
		t.Fatal(err)
	}
	service := client.services["service-id"]
	if got := *service.Spec.Mode.Replicated.Replicas; got != 0 {
		t.Fatalf("quiesced replicas = %d, want 0", got)
	}
	if !hasQuiesceRecord(service.Spec.Labels) {
		t.Fatalf("quiesce labels were not persisted: %v", service.Spec.Labels)
	}
	if err := quiescer.Release(context.Background(), lease.ID, "failed"); err != nil {
		t.Fatal(err)
	}
	service = client.services["service-id"]
	if got := *service.Spec.Mode.Replicated.Replicas; got != 4 {
		t.Fatalf("restored replicas = %d, want 4", got)
	}
	if hasQuiesceRecord(service.Spec.Labels) || service.Spec.Labels[QuiesceVersionLabel] != "" {
		t.Fatalf("quiesce labels remain after release: %v", service.Spec.Labels)
	}
}

func TestRestoreQuiesceIgnoresJobWithoutModifyingIt(t *testing.T) {
	client := newFakeQuiesceClient(replicatedQuiesceService(2))
	job := replicatedQuiesceService(1)
	job.ID = "restore-job"
	job.Spec.Labels = map[string]string{swarmBackupComponentLabel: "job"}
	job.Spec.TaskTemplate.ContainerSpec.Labels = map[string]string{swarmBackupComponentLabel: "job"}
	client.services[job.ID] = job
	quiescer := newTestQuiescer(t, client, 100*time.Millisecond)
	request := validQuiesceRequest()
	request.Purpose = "restore"
	lease, err := quiescer.Quiesce(context.Background(), request)
	if err != nil {
		t.Fatal(err)
	}
	if got := *client.services["service-id"].Spec.Mode.Replicated.Replicas; got != 0 {
		t.Fatalf("application replicas = %d, want 0", got)
	}
	if got := client.services[job.ID]; got.Version.Index != job.Version.Index ||
		*got.Spec.Mode.Replicated.Replicas != 1 {
		t.Fatalf("restore job was modified: %+v", got)
	}
	if err := quiescer.Release(context.Background(), lease.ID, "ok"); err != nil {
		t.Fatal(err)
	}
}

func TestQuiescerStillRejectsOtherOwnedConsumers(t *testing.T) {
	for _, test := range []struct {
		name, purpose, serviceLabel, containerLabel string
	}{
		{"backup job", "backup", "job", "job"},
		{"agent during restore", "restore", "agent", "agent"},
		{"incomplete job labels", "restore", "job", ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			service := replicatedQuiesceService(1)
			service.Spec.Labels = map[string]string{swarmBackupComponentLabel: test.serviceLabel}
			service.Spec.TaskTemplate.ContainerSpec.Labels = map[string]string{swarmBackupComponentLabel: test.containerLabel}
			quiescer := newTestQuiescer(t, newFakeQuiesceClient(service), 100*time.Millisecond)
			request := validQuiesceRequest()
			request.Purpose = test.purpose
			if _, err := quiescer.Quiesce(context.Background(), request); !errors.Is(err, ErrOwnedService) {
				t.Fatalf("owned consumer error = %v", err)
			}
		})
	}
}

func TestQuiescerAddsAndRemovesOnlyItsGlobalConstraint(t *testing.T) {
	client := newFakeQuiesceClient(globalQuiesceService())
	quiescer := newTestQuiescer(t, client, 100*time.Millisecond)
	request := validQuiesceRequest()
	request.NodeID = "node-1"
	lease, err := quiescer.Quiesce(context.Background(), request)
	if err != nil {
		t.Fatal(err)
	}
	got := client.services["service-id"].Spec.TaskTemplate.Placement.Constraints
	if !contains(got, "node.id!=node-1") || !contains(got, "node.role==worker") {
		t.Fatalf("quiesced global constraints = %v", got)
	}
	if err := quiescer.Release(context.Background(), lease.ID, "ok"); err != nil {
		t.Fatal(err)
	}
	got = client.services["service-id"].Spec.TaskTemplate.Placement.Constraints
	if contains(got, "node.id!=node-1") || !contains(got, "node.role==worker") {
		t.Fatalf("restored global constraints = %v", got)
	}
}

func TestQuiescerTimeoutRollsBackServiceState(t *testing.T) {
	client := newFakeQuiesceClient(replicatedQuiesceService(2))
	client.tasks = []swarm.Task{{
		NodeID: "node-1", DesiredState: swarm.TaskStateRunning,
		Status: swarm.TaskStatus{State: swarm.TaskStateRunning},
	}}
	quiescer := newTestQuiescer(t, client, 5*time.Millisecond)
	if _, err := quiescer.Quiesce(context.Background(), validQuiesceRequest()); err == nil {
		t.Fatal("Quiesce succeeded while a local task remained running")
	}
	service := client.services["service-id"]
	if got := *service.Spec.Mode.Replicated.Replicas; got != 2 {
		t.Fatalf("timeout left replicas at %d, want rollback to 2", got)
	}
	if hasQuiesceRecord(service.Spec.Labels) {
		t.Fatalf("timeout left quiesce record labels: %v", service.Spec.Labels)
	}
}

func TestQuiescerReleaseDoesNotOverwriteServiceDrift(t *testing.T) {
	client := newFakeQuiesceClient(replicatedQuiesceService(3))
	quiescer := newTestQuiescer(t, client, 100*time.Millisecond)
	lease, err := quiescer.Quiesce(context.Background(), validQuiesceRequest())
	if err != nil {
		t.Fatal(err)
	}
	service := client.services["service-id"]
	service.Spec.Labels["application"] = "externally-changed"
	service.Version.Index++
	client.services["service-id"] = service
	if err := quiescer.Release(context.Background(), lease.ID, "ok"); err == nil {
		t.Fatal("Release succeeded after service drift")
	}
	service = client.services["service-id"]
	if got := *service.Spec.Mode.Replicated.Replicas; got != 0 {
		t.Fatalf("drifted service replicas = %d, want unchanged at 0", got)
	}
	if service.Spec.Labels["application"] != "externally-changed" {
		t.Fatalf("external change was lost: %v", service.Spec.Labels)
	}
	if hasQuiesceRecord(service.Spec.Labels) {
		t.Fatalf("quiesce record was not removed after drift: %v", service.Spec.Labels)
	}
}

func TestQuiescerReconcilesInterruptedUpdate(t *testing.T) {
	for _, applied := range []bool{false, true} {
		t.Run(fmt.Sprintf("applied=%t", applied), func(t *testing.T) {
			client := newFakeQuiesceClient(replicatedQuiesceService(3))
			client.updateErr = errors.New("update interrupted")
			client.failUpdate = 1
			client.applyFailedUpdate = applied
			quiescer := newTestQuiescer(t, client, 100*time.Millisecond)
			lease, err := quiescer.Quiesce(context.Background(), validQuiesceRequest())
			if applied {
				if err != nil {
					t.Fatalf("committed update was not recognized: %v", err)
				}
				if err := quiescer.Release(context.Background(), lease.ID, "ok"); err != nil {
					t.Fatal(err)
				}
			} else if err == nil {
				t.Fatal("Quiesce succeeded after a rejected update")
			}
			service := client.services["service-id"]
			if got := *service.Spec.Mode.Replicated.Replicas; got != 3 || hasQuiesceRecord(service.Spec.Labels) {
				t.Fatalf("interrupted update left replicas=%d labels=%v", got, service.Spec.Labels)
			}
		})
	}
}

func TestQuiescerRetriesVersionConflictOnlyWithoutSpecDrift(t *testing.T) {
	for _, drift := range []bool{false, true} {
		t.Run(fmt.Sprintf("drift=%t", drift), func(t *testing.T) {
			client := newFakeQuiesceClient(replicatedQuiesceService(3))
			service := client.services["service-id"]
			client.beforeUpdate = func(c *fakeQuiesceClient, id string) {
				c.beforeUpdate = nil
				current := c.services[id]
				current.Version.Index += 43
				if drift {
					current.Spec.Labels["application"] = "externally-changed"
				}
				c.services[id] = current
			}
			quiescer := newTestQuiescer(t, client, 100*time.Millisecond)
			zero := uint64(0)
			err := quiescer.updateService(context.Background(), service, dockermanager.ServicePatch{Replicas: &zero})
			if drift {
				if err == nil {
					t.Fatal("update succeeded despite external spec changes")
				}
				current := client.services[service.ID]
				if *current.Spec.Mode.Replicated.Replicas != 3 ||
					current.Spec.Labels["application"] != "externally-changed" {
					t.Fatal("update overwrote external changes")
				}
			} else if err != nil || *client.services[service.ID].Spec.Mode.Replicated.Replicas != 0 {
				t.Fatalf("version-only conflict was not retried safely: %v", err)
			}
		})
	}
}

func TestQuiescerRecoversBeforeScaleDown(t *testing.T) {
	service := replicatedQuiesceService(3)
	record, patch, err := makeQuiesceChange(service, validQuiesceRequest())
	if err != nil {
		t.Fatal(err)
	}
	record.At = time.Now()
	record.OriginalSpecHash, err = quiesceSpecHash(service.Spec)
	if err != nil {
		t.Fatal(err)
	}
	quiesced, err := dockermanager.ApplyPatch(service.Spec, patch)
	if err != nil {
		t.Fatal(err)
	}
	record.QuiescedSpecHash, err = quiesceSpecHash(quiesced)
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := EncodeQuiesceRecord(record)
	if err != nil {
		t.Fatal(err)
	}
	label, err := QuiesceLabel("0123456789abcdef0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	service.Spec.Labels[label] = encoded
	client := newFakeQuiesceClient(service)
	quiescer := newTestQuiescer(t, client, 100*time.Millisecond)
	if err := quiescer.Recover(context.Background()); err != nil {
		t.Fatal(err)
	}
	if hasQuiesceRecord(client.services["service-id"].Spec.Labels) {
		t.Fatal("recovery left a record on a service that was never scaled down")
	}
}

func TestQuiescerReleaseAllowsVersionChangeWithoutSpecDrift(t *testing.T) {
	client := newFakeQuiesceClient(replicatedQuiesceService(3))
	quiescer := newTestQuiescer(t, client, 100*time.Millisecond)
	lease, err := quiescer.Quiesce(context.Background(), validQuiesceRequest())
	if err != nil {
		t.Fatal(err)
	}
	service := client.services["service-id"]
	service.Version.Index += 43
	client.services[service.ID] = service
	if err := quiescer.Release(context.Background(), lease.ID, "ok"); err != nil {
		t.Fatal(err)
	}
	if got := *client.services[service.ID].Spec.Mode.Replicated.Replicas; got != 3 {
		t.Fatalf("replicas=%d, want 3", got)
	}
}

func TestQuiescerRecoversLegacyVersionRecord(t *testing.T) {
	service := replicatedQuiesceService(0)
	replicas := uint64(3)
	record, err := EncodeQuiesceRecord(QuiesceRecord{
		Kind: "replicas", Prev: &replicas, At: time.Now(), Target: "volume:db",
	})
	if err != nil {
		t.Fatal(err)
	}
	label, err := QuiesceLabel("0123456789abcdef0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	service.Spec.Labels[label] = record
	service.Spec.Labels[QuiesceVersionLabel] = EncodeQuiesceVersion(service.Version.Index)
	client := newFakeQuiesceClient(service)
	quiescer := newTestQuiescer(t, client, 100*time.Millisecond)
	if err := quiescer.Recover(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := *client.services[service.ID].Spec.Mode.Replicated.Replicas; got != 3 {
		t.Fatalf("legacy recovery restored replicas=%d, want 3", got)
	}
}

func TestQuiescerRefusesRedeployAfterRecordingState(t *testing.T) {
	for _, removeRecord := range []bool{false, true} {
		t.Run(fmt.Sprintf("remove-record=%t", removeRecord), func(t *testing.T) {
			client := newFakeQuiesceClient(replicatedQuiesceService(3))
			client.afterUpdate = func(c *fakeQuiesceClient, id string, patch dockermanager.ServicePatch) {
				if len(patch.SetLabels) == 0 {
					return
				}
				service := c.services[id]
				replicas := uint64(2)
				service.Spec.Mode.Replicated.Replicas = &replicas
				if removeRecord {
					service.Spec.Labels = nil
				}
				service.Version.Index++
				c.services[id] = service
				c.afterUpdate = nil
			}
			quiescer := newTestQuiescer(t, client, 100*time.Millisecond)
			if _, err := quiescer.Quiesce(context.Background(), validQuiesceRequest()); err == nil {
				t.Fatal("quiesce accepted a concurrent redeploy")
			}
			service := client.services["service-id"]
			if got := *service.Spec.Mode.Replicated.Replicas; got != 2 {
				t.Fatalf("concurrent replica change was overwritten: %d", got)
			}
			if hasQuiesceRecord(service.Spec.Labels) {
				t.Fatalf("quiesce record remained after refusal: %v", service.Spec.Labels)
			}
		})
	}
}

func TestQuiescerIgnoresTasksOnOtherNodesForGlobalService(t *testing.T) {
	client := newFakeQuiesceClient(globalQuiesceService())
	client.tasks = []swarm.Task{{
		ID: "remote-task", NodeID: "node-2", DesiredState: swarm.TaskStateRunning,
		Status: swarm.TaskStatus{State: swarm.TaskStateRunning},
	}}
	quiescer := newTestQuiescer(t, client, 100*time.Millisecond)
	request := validQuiesceRequest()
	lease, err := quiescer.Quiesce(context.Background(), request)
	if err != nil {
		t.Fatal(err)
	}
	if err := quiescer.Release(context.Background(), lease.ID, "ok"); err != nil {
		t.Fatal(err)
	}
}

func TestQuiescerRecoveryRestoresOrphanedService(t *testing.T) {
	client := newFakeQuiesceClient(replicatedQuiesceService(2))
	quiescer := newTestQuiescer(t, client, 100*time.Millisecond)
	if _, err := quiescer.Quiesce(context.Background(), validQuiesceRequest()); err != nil {
		t.Fatal(err)
	}
	restarted, err := NewQuiescer(QuiescerConfig{
		Client: client,
		Leases: testLeaseManager(t),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := restarted.Recover(context.Background()); err != nil {
		t.Fatal(err)
	}
	service := client.services["service-id"]
	if got := *service.Spec.Mode.Replicated.Replicas; got != 2 {
		t.Fatalf("recovered replicas = %d, want 2", got)
	}
}

func TestQuiescerSweepExpiresLeaseRestoresServiceAndAlerts(t *testing.T) {
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	leases, err := NewLeaseManager(LeaseConfig{
		TTL: time.Second, MaxDuration: time.Minute, MaxConcurrent: 2,
		Now: func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	client := newFakeQuiesceClient(replicatedQuiesceService(2))
	alerts := 0
	quiescer, err := NewQuiescer(QuiescerConfig{
		Client: client, Leases: leases, PollInterval: time.Millisecond,
		Alert: func(_ context.Context, action, _, _ string, cause error) {
			if action == "lease expiry" && errors.Is(cause, ErrLeaseExpired) {
				alerts++
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	lease, err := quiescer.Quiesce(context.Background(), validQuiesceRequest())
	if err != nil {
		t.Fatal(err)
	}
	now = lease.ExpiresAt
	if err := quiescer.Sweep(context.Background()); err != nil {
		t.Fatal(err)
	}
	service := client.services["service-id"]
	if got := *service.Spec.Mode.Replicated.Replicas; got != 2 {
		t.Fatalf("expired lease left replicas at %d, want 2", got)
	}
	if alerts != 1 {
		t.Fatalf("expiry alerts = %d, want 1", alerts)
	}
}

func TestQuiescerRunRecoverySweepsPeriodically(t *testing.T) {
	leases, err := NewLeaseManager(LeaseConfig{
		TTL: 15 * time.Millisecond, MaxDuration: 100 * time.Millisecond,
		MaxConcurrent: 2,
	})
	if err != nil {
		t.Fatal(err)
	}
	client := newFakeQuiesceClient(replicatedQuiesceService(2))
	expired := make(chan struct{}, 1)
	quiescer, err := NewQuiescer(QuiescerConfig{
		Client: client, Leases: leases, PollInterval: time.Millisecond,
		RecoveryInterval: time.Millisecond,
		Alert: func(_ context.Context, action, _, _ string, _ error) {
			if action == "lease expiry" {
				select {
				case expired <- struct{}{}:
				default:
				}
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := quiescer.Quiesce(context.Background(), validQuiesceRequest()); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- quiescer.RunRecovery(ctx) }()
	select {
	case <-expired:
	case <-time.After(time.Second):
		cancel()
		t.Fatal("periodic recovery did not expire the lease")
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("RunRecovery() = %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("RunRecovery did not stop after cancellation")
	}
	if got := *client.services["service-id"].Spec.Mode.Replicated.Replicas; got != 2 {
		t.Fatalf("periodic recovery restored %d replicas, want 2", got)
	}
}

func newTestQuiescer(t *testing.T, client *fakeQuiesceClient, timeout time.Duration) *Quiescer {
	t.Helper()
	quiescer, err := NewQuiescer(QuiescerConfig{
		Client: client, Leases: testLeaseManager(t),
		ScaleDownTimeout: timeout, PollInterval: time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	return quiescer
}

func testLeaseManager(t *testing.T) *LeaseManager {
	t.Helper()
	manager, err := NewLeaseManager(DefaultLeaseConfig())
	if err != nil {
		t.Fatal(err)
	}
	return manager
}

func validQuiesceRequest() QuiesceRequest {
	return QuiesceRequest{
		Target: "volume:db", NodeID: "node-1", Purpose: "backup",
		Consistency: "stop", RequestID: "request-1",
	}
}

func replicatedQuiesceService(replicas uint64) swarm.Service {
	return swarm.Service{
		ID:      "service-id",
		Version: swarm.Version{Index: 10},
		Spec: swarm.ServiceSpec{
			Name:   "database",
			Labels: map[string]string{"application": "keep"},
			Mode: swarm.ServiceMode{
				Replicated: &swarm.ReplicatedService{Replicas: &replicas},
			},
			TaskTemplate: swarm.TaskSpec{ContainerSpec: &swarm.ContainerSpec{
				Mounts: []mount.Mount{{Type: mount.TypeVolume, Source: "db"}},
			}},
		},
	}
}

func globalQuiesceService() swarm.Service {
	return swarm.Service{
		ID:      "service-id",
		Version: swarm.Version{Index: 20},
		Spec: swarm.ServiceSpec{
			Name: "global-database",
			Mode: swarm.ServiceMode{Global: &swarm.GlobalService{}},
			TaskTemplate: swarm.TaskSpec{
				Placement: &swarm.Placement{Constraints: []string{"node.role==worker"}},
				ContainerSpec: &swarm.ContainerSpec{
					Mounts: []mount.Mount{{Type: mount.TypeVolume, Source: "db"}},
				},
			},
		},
	}
}

type fakeQuiesceClient struct {
	services          map[string]swarm.Service
	tasks             []swarm.Task
	afterUpdate       func(*fakeQuiesceClient, string, dockermanager.ServicePatch)
	beforeUpdate      func(*fakeQuiesceClient, string)
	updates           int
	failUpdate        int
	applyFailedUpdate bool
	updateErr         error
}

func newFakeQuiesceClient(service swarm.Service) *fakeQuiesceClient {
	return &fakeQuiesceClient{services: map[string]swarm.Service{service.ID: service}}
}

func (c *fakeQuiesceClient) Info(context.Context) (system.Info, error) {
	return system.Info{}, nil
}

func (c *fakeQuiesceClient) ServiceList(context.Context, swarm.ServiceListOptions) ([]swarm.Service, error) {
	services := make([]swarm.Service, 0, len(c.services))
	for _, service := range c.services {
		services = append(services, service)
	}
	return services, nil
}

func (c *fakeQuiesceClient) ServiceInspect(_ context.Context, id string) (swarm.Service, error) {
	service, ok := c.services[id]
	if !ok {
		return swarm.Service{}, errors.New("service not found")
	}
	return service, nil
}

func (c *fakeQuiesceClient) ServiceUpdate(
	_ context.Context,
	id string,
	version uint64,
	patch dockermanager.ServicePatch,
) ([]string, error) {
	if c.beforeUpdate != nil {
		c.beforeUpdate(c, id)
	}
	service := c.services[id]
	if service.Version.Index != version {
		return nil, dockermanager.ErrServiceVersionConflict
	}
	c.updates++
	fail := c.updates == c.failUpdate
	if fail && !c.applyFailedUpdate {
		return nil, c.updateErr
	}
	if patch.Replicas != nil {
		replicas := *patch.Replicas
		service.Spec.Mode.Replicated.Replicas = &replicas
	}
	if patch.PlacementConstraints != nil {
		constraints := append([]string(nil), (*patch.PlacementConstraints)...)
		if service.Spec.TaskTemplate.Placement == nil {
			service.Spec.TaskTemplate.Placement = &swarm.Placement{}
		}
		service.Spec.TaskTemplate.Placement.Constraints = constraints
	}
	if len(patch.SetLabels) > 0 || len(patch.RemoveLabels) > 0 {
		labels := make(map[string]string, len(service.Spec.Labels)+len(patch.SetLabels))
		for key, value := range service.Spec.Labels {
			labels[key] = value
		}
		for _, key := range patch.RemoveLabels {
			delete(labels, key)
		}
		for key, value := range patch.SetLabels {
			labels[key] = value
		}
		service.Spec.Labels = labels
	}
	// Swarm versions are cluster-wide indexes, not per-service counters.
	service.Version.Index += 17
	c.services[id] = service
	if c.afterUpdate != nil {
		c.afterUpdate(c, id, patch)
	}
	if fail {
		return nil, c.updateErr
	}
	return nil, nil
}

func (c *fakeQuiesceClient) TaskList(context.Context, swarm.TaskListOptions) ([]swarm.Task, error) {
	return append([]swarm.Task(nil), c.tasks...), nil
}

func (c *fakeQuiesceClient) NodeList(context.Context, swarm.NodeListOptions) ([]swarm.Node, error) {
	return nil, nil
}

func (c *fakeQuiesceClient) NodeInspect(context.Context, string) (swarm.Node, error) {
	return swarm.Node{}, nil
}

var _ dockermanager.ManagerClient = (*fakeQuiesceClient)(nil)

func contains(values []string, value string) bool {
	for _, candidate := range values {
		if candidate == value {
			return true
		}
	}
	return false
}
