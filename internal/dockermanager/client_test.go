package dockermanager

import (
	"context"
	"errors"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"testing"
	"time"

	"github.com/docker/docker/api/types/swarm"
	"github.com/docker/docker/api/types/system"
)

type fakeEngine struct {
	service        swarm.Service
	updatedSpec    swarm.ServiceSpec
	updatedVersion swarm.Version
	deadlinedCalls int
	updateErr      error
}

func (f *fakeEngine) Info(ctx context.Context) (system.Info, error) {
	f.recordDeadline(ctx)
	return system.Info{ID: "node-id"}, nil
}

func (f *fakeEngine) ServiceList(ctx context.Context, _ swarm.ServiceListOptions) ([]swarm.Service, error) {
	f.recordDeadline(ctx)
	return []swarm.Service{f.service}, nil
}

func (f *fakeEngine) ServiceInspectWithRaw(
	ctx context.Context,
	_ string,
	_ swarm.ServiceInspectOptions,
) (swarm.Service, []byte, error) {
	f.recordDeadline(ctx)
	return f.service, nil, nil
}

func (f *fakeEngine) ServiceUpdate(
	ctx context.Context,
	_ string,
	version swarm.Version,
	spec swarm.ServiceSpec,
	_ swarm.ServiceUpdateOptions,
) (swarm.ServiceUpdateResponse, error) {
	f.recordDeadline(ctx)
	f.updatedVersion = version
	f.updatedSpec = spec
	return swarm.ServiceUpdateResponse{Warnings: []string{"test warning"}}, f.updateErr
}

func (f *fakeEngine) TaskList(ctx context.Context, _ swarm.TaskListOptions) ([]swarm.Task, error) {
	f.recordDeadline(ctx)
	return nil, nil
}

func (f *fakeEngine) NodeList(ctx context.Context, _ swarm.NodeListOptions) ([]swarm.Node, error) {
	f.recordDeadline(ctx)
	return nil, nil
}

func (f *fakeEngine) NodeInspectWithRaw(ctx context.Context, _ string) (swarm.Node, []byte, error) {
	f.recordDeadline(ctx)
	return swarm.Node{}, nil, nil
}

func (f *fakeEngine) recordDeadline(ctx context.Context) {
	if _, ok := ctx.Deadline(); ok {
		f.deadlinedCalls++
	}
}

func TestManagerEngineCallAllowlist(t *testing.T) {
	engineType := reflect.TypeOf((*engineClient)(nil)).Elem()
	want := []string{
		"Info",
		"NodeInspectWithRaw",
		"NodeList",
		"ServiceInspectWithRaw",
		"ServiceList",
		"ServiceUpdate",
		"TaskList",
	}
	if engineType.NumMethod() != len(want) {
		t.Fatalf("manager engine interface has %d methods, want %d", engineType.NumMethod(), len(want))
	}
	for index, name := range want {
		if got := engineType.Method(index).Name; got != name {
			t.Errorf("manager engine method %d = %q, want %q", index, got, name)
		}
	}
}

func TestManagerAndUIDoNotImportRawDockerClient(t *testing.T) {
	for _, pkg := range []string{"manager", "ui"} {
		files, err := filepath.Glob(filepath.Join("..", pkg, "*.go"))
		if err != nil {
			t.Fatal(err)
		}
		for _, name := range files {
			source, err := os.ReadFile(name)
			if err != nil {
				t.Fatal(err)
			}
			file, err := parser.ParseFile(token.NewFileSet(), name, source, parser.ImportsOnly)
			if err != nil {
				t.Fatal(err)
			}
			for _, imported := range file.Imports {
				importPath, err := strconv.Unquote(imported.Path.Value)
				if err != nil {
					t.Fatal(err)
				}
				if importPath == "github.com/docker/docker/client" {
					t.Errorf("file %s imports the unrestricted Docker client", name)
				}
			}
		}
	}
}

func TestManagerAdapterUsesDeadlinesForEveryCall(t *testing.T) {
	engine := &fakeEngine{service: testService()}
	manager, err := newClient(engine, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := manager.Info(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := manager.NodeList(context.Background(), swarm.NodeListOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := manager.ServiceList(context.Background(), swarm.ServiceListOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := manager.ServiceInspect(context.Background(), "service-id"); err != nil {
		t.Fatal(err)
	}
	if _, err := manager.TaskList(context.Background(), swarm.TaskListOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := manager.NodeInspect(context.Background(), "node-id"); err != nil {
		t.Fatal(err)
	}
	replicas := uint64(0)
	if _, err := manager.ServiceUpdate(context.Background(), "service-id", 7, ServicePatch{
		Replicas: &replicas,
	}); err != nil {
		t.Fatal(err)
	}
	if engine.deadlinedCalls != 8 {
		t.Fatalf("only %d Docker calls received a deadline, want 8", engine.deadlinedCalls)
	}
}

func TestServiceUpdateOnlyAppliesQuiescePatch(t *testing.T) {
	engine := &fakeEngine{service: testService()}
	manager, err := newClient(engine, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	replicas := uint64(0)
	constraints := []string{"node.id!=node-1"}
	warnings, err := manager.ServiceUpdate(context.Background(), "service-id", 7, ServicePatch{
		Replicas:             &replicas,
		PlacementConstraints: &constraints,
		SetLabels:            map[string]string{"swarm-backup.quiesce.lease-a": "replicas:3"},
		RemoveLabels:         []string{"swarm-backup.quiesce.old"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(warnings, []string{"test warning"}) {
		t.Fatalf("ServiceUpdate() warnings = %v", warnings)
	}
	if engine.updatedVersion.Index != 7 {
		t.Fatalf("update version = %d, want 7", engine.updatedVersion.Index)
	}
	if got := *engine.updatedSpec.Mode.Replicated.Replicas; got != 0 {
		t.Fatalf("replica count = %d, want 0", got)
	}
	if got := engine.updatedSpec.TaskTemplate.Placement.Constraints; !reflect.DeepEqual(got, constraints) {
		t.Fatalf("placement constraints = %v, want %v", got, constraints)
	}
	if labels := engine.updatedSpec.Labels; labels["application"] != "preserved" ||
		labels["swarm-backup.quiesce.lease-a"] != "replicas:3" {
		t.Fatalf("service labels were not safely patched: %v", labels)
	}
	if _, ok := engine.updatedSpec.Labels["swarm-backup.quiesce.old"]; ok {
		t.Fatalf("removed quiesce label remains: %v", engine.updatedSpec.Labels)
	}
	if *engine.service.Spec.Mode.Replicated.Replicas != 3 ||
		!reflect.DeepEqual(engine.service.Spec.TaskTemplate.Placement.Constraints, []string{"node.role==worker"}) {
		t.Fatalf("patch mutated the inspected service: %+v", engine.service.Spec)
	}
}

func TestServiceUpdateRejectsNonQuiesceLabelAndStaleVersion(t *testing.T) {
	engine := &fakeEngine{service: testService()}
	manager, err := newClient(engine, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := manager.ServiceUpdate(context.Background(), "service-id", 7,
		ServicePatch{SetLabels: map[string]string{"application": "changed"}}); err == nil {
		t.Fatal("ServiceUpdate accepted a non-quiesce label")
	}
	if _, err := manager.ServiceUpdate(context.Background(), "service-id", 6,
		ServicePatch{SetLabels: map[string]string{"swarm-backup.quiesce.lease": "state"}}); !errors.Is(err, ErrServiceVersionConflict) {
		t.Fatal("ServiceUpdate accepted a stale service version")
	}
	if engine.updatedVersion.Index != 0 {
		t.Fatalf("ServiceUpdate wrote stale service version: %d", engine.updatedVersion.Index)
	}
}

func TestServiceUpdateClassifiesSwarmOutOfSequence(t *testing.T) {
	want := errors.New("rpc error: code = Unknown desc = update out of sequence")
	engine := &fakeEngine{service: testService(), updateErr: want}
	manager, err := newClient(engine, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	replicas := uint64(0)
	_, err = manager.ServiceUpdate(context.Background(), "service-id", 7, ServicePatch{Replicas: &replicas})
	if !errors.Is(err, ErrServiceVersionConflict) || !errors.Is(err, want) {
		t.Fatalf("ServiceUpdate did not preserve and classify the conflict: %v", err)
	}
}

func TestServiceUpdateReturnsDockerErrors(t *testing.T) {
	want := errors.New("docker update failed")
	engine := &fakeEngine{service: testService(), updateErr: want}
	manager, err := newClient(engine, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	replicas := uint64(0)
	if _, err := manager.ServiceUpdate(context.Background(), "service-id", 7,
		ServicePatch{Replicas: &replicas}); !errors.Is(err, want) {
		t.Fatalf("ServiceUpdate() error = %v, want %v", err, want)
	}
}

func testService() swarm.Service {
	replicas := uint64(3)
	return swarm.Service{
		ID:      "service-id",
		Version: swarm.Version{Index: 7},
		Spec: swarm.ServiceSpec{
			Labels: map[string]string{"application": "preserved", "swarm-backup.quiesce.old": "replicas:2"},
			Mode: swarm.ServiceMode{
				Replicated: &swarm.ReplicatedService{Replicas: &replicas},
			},
			TaskTemplate: swarm.TaskSpec{
				Placement: &swarm.Placement{Constraints: []string{"node.role==worker"}},
			},
		},
	}
}
