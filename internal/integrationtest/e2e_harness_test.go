//go:build linux

package integrationtest

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/docker/docker/api/types/mount"
	"github.com/docker/docker/api/types/swarm"
	"github.com/docker/docker/api/types/system"
	"github.com/pheelee/swarm-backup/internal/agent"
	"github.com/pheelee/swarm-backup/internal/agentops"
	"github.com/pheelee/swarm-backup/internal/alerts"
	"github.com/pheelee/swarm-backup/internal/config"
	"github.com/pheelee/swarm-backup/internal/dockeragent"
	"github.com/pheelee/swarm-backup/internal/dockermanager"
	"github.com/pheelee/swarm-backup/internal/failure"
	"github.com/pheelee/swarm-backup/internal/grpcclient"
	"github.com/pheelee/swarm-backup/internal/grpcserver"
	"github.com/pheelee/swarm-backup/internal/logging"
	"github.com/pheelee/swarm-backup/internal/manager"
	"github.com/pheelee/swarm-backup/internal/prune"
	"github.com/pheelee/swarm-backup/internal/resilience"
	"github.com/pheelee/swarm-backup/internal/restic"
	"github.com/pheelee/swarm-backup/internal/ui"
	"google.golang.org/grpc"
)

const testBearerToken = "e2e-manager-secret-token"

// simCluster simulates a multi-node Docker Swarm cluster in memory while
// storing real volume data on the host filesystem under per-node roots.
type simCluster struct {
	mu sync.Mutex

	nodes      map[string]swarm.Node
	nodeRoots  map[string]string // nodeName -> host volumes root
	services   map[string]swarm.Service
	volumes    map[string]map[string]dockeragent.Volume    // nodeName -> volName -> Volume
	containers map[string]map[string]dockeragent.Container // nodeName -> containerID -> Container
	nextSeq    int

	onVolumeRemove func(nodeName, volumeName string) error
	onVolumeCreate func(nodeName string, opts dockeragent.VolumeCreateOptions) error
}

func newSimCluster(t *testing.T, baseDir string, nodeNames ...string) *simCluster {
	t.Helper()
	c := &simCluster{
		nodes:      make(map[string]swarm.Node),
		nodeRoots:  make(map[string]string),
		services:   make(map[string]swarm.Service),
		volumes:    make(map[string]map[string]dockeragent.Volume),
		containers: make(map[string]map[string]dockeragent.Container),
	}
	for i, name := range nodeNames {
		nodeID := fmt.Sprintf("swarm-node-%d", i+1)
		role := swarm.NodeRoleWorker
		if i == 0 {
			role = swarm.NodeRoleManager
		}
		c.nodes[nodeID] = swarm.Node{
			ID: nodeID,
			Spec: swarm.NodeSpec{
				Role:         role,
				Availability: swarm.NodeAvailabilityActive,
			},
			Description: swarm.NodeDescription{Hostname: name},
			Status:      swarm.NodeStatus{State: swarm.NodeStateReady},
		}
		root := filepath.Join(baseDir, name, "volumes")
		if err := os.MkdirAll(root, 0o755); err != nil {
			t.Fatalf("mkdir node volume root %s: %v", root, err)
		}
		c.nodeRoots[name] = root
		c.volumes[name] = make(map[string]dockeragent.Volume)
		c.containers[name] = make(map[string]dockeragent.Container)
	}
	return c
}

func (c *simCluster) nodeIDByName(name string) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	for id, n := range c.nodes {
		if n.Description.Hostname == name {
			return id
		}
	}
	return ""
}

func (c *simCluster) volumeDataDir(nodeName, volName string) string {
	return filepath.Join(c.nodeRoots[nodeName], volName, "_data")
}

func (c *simCluster) addVolume(t *testing.T, nodeName, volName string, labels, opts map[string]string) string {
	t.Helper()
	dataDir := c.volumeDataDir(nodeName, volName)
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		t.Fatalf("mkdir volume data dir: %v", err)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.volumes[nodeName][volName] = dockeragent.Volume{
		Name:       volName,
		Driver:     "local",
		Mountpoint: dataDir,
		Labels:     cloneStringMap(labels),
		Options:    cloneStringMap(opts),
		CreatedAt:  time.Now().UTC().Format(time.RFC3339),
	}
	return dataDir
}

func (c *simCluster) addReplicatedService(name string, nodeName, volName string, replicas uint64) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.nextSeq++
	svcID := fmt.Sprintf("svc-%d", c.nextSeq)
	nodeID := ""
	for id, n := range c.nodes {
		if n.Description.Hostname == nodeName {
			nodeID = id
			break
		}
	}
	r := replicas
	svc := swarm.Service{
		ID: svcID,
		Meta: swarm.Meta{
			Version: swarm.Version{Index: 1},
		},
		Spec: swarm.ServiceSpec{
			Annotations: swarm.Annotations{
				Name:   name,
				Labels: map[string]string{},
			},
			Mode: swarm.ServiceMode{
				Replicated: &swarm.ReplicatedService{Replicas: &r},
			},
			TaskTemplate: swarm.TaskSpec{
				ContainerSpec: &swarm.ContainerSpec{
					Image: "alpine:3.21",
					Mounts: []mount.Mount{
						{Type: mount.TypeVolume, Source: volName, Target: "/data"},
					},
				},
				Placement: &swarm.Placement{
					Constraints: []string{"node.hostname==" + nodeName},
				},
			},
		},
	}
	c.services[svcID] = svc
	c.syncServiceContainersLocked(svc, nodeID)
	return svcID
}

func (c *simCluster) addGlobalService(name, volName string) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.nextSeq++
	svcID := fmt.Sprintf("svc-%d", c.nextSeq)
	svc := swarm.Service{
		ID: svcID,
		Meta: swarm.Meta{
			Version: swarm.Version{Index: 1},
		},
		Spec: swarm.ServiceSpec{
			Annotations: swarm.Annotations{
				Name:   name,
				Labels: map[string]string{},
			},
			Mode: swarm.ServiceMode{
				Global: &swarm.GlobalService{},
			},
			TaskTemplate: swarm.TaskSpec{
				ContainerSpec: &swarm.ContainerSpec{
					Image: "alpine:3.21",
					Mounts: []mount.Mount{
						{Type: mount.TypeVolume, Source: volName, Target: "/data"},
					},
				},
				Placement: &swarm.Placement{},
			},
		},
	}
	c.services[svcID] = svc
	c.syncGlobalServiceContainersLocked(svc)
	return svcID
}

func (c *simCluster) syncServiceContainersLocked(svc swarm.Service, preferredNodeID string) {
	volName := ""
	if svc.Spec.TaskTemplate.ContainerSpec != nil && len(svc.Spec.TaskTemplate.ContainerSpec.Mounts) > 0 {
		volName = svc.Spec.TaskTemplate.ContainerSpec.Mounts[0].Source
	}
	replicas := uint64(0)
	if svc.Spec.Mode.Replicated != nil && svc.Spec.Mode.Replicated.Replicas != nil {
		replicas = *svc.Spec.Mode.Replicated.Replicas
	}
	nodeName := ""
	if n, ok := c.nodes[preferredNodeID]; ok {
		nodeName = n.Description.Hostname
	}
	if nodeName == "" {
		// Infer from existing container or constraint.
		for nn, cmap := range c.containers {
			for _, ctr := range cmap {
				if ctr.Labels["com.docker.swarm.service.id"] == svc.ID {
					nodeName = nn
					break
				}
			}
		}
	}
	if nodeName == "" && svc.Spec.TaskTemplate.Placement != nil {
		for _, constraint := range svc.Spec.TaskTemplate.Placement.Constraints {
			if strings.HasPrefix(constraint, "node.hostname==") {
				nodeName = strings.TrimPrefix(constraint, "node.hostname==")
			}
		}
	}
	if nodeName == "" {
		return
	}

	// Find existing container for this service on nodeName.
	var existingID string
	for id, ctr := range c.containers[nodeName] {
		if ctr.Labels["com.docker.swarm.service.id"] == svc.ID {
			existingID = id
			break
		}
	}
	if replicas == 0 {
		if existingID != "" {
			ctr := c.containers[nodeName][existingID]
			ctr.State = "exited"
			ctr.Running = false
			c.containers[nodeName][existingID] = ctr
		}
		return
	}
	if existingID != "" {
		ctr := c.containers[nodeName][existingID]
		ctr.State = "running"
		ctr.Running = true
		c.containers[nodeName][existingID] = ctr
		return
	}
	c.nextSeq++
	taskID := fmt.Sprintf("task-%d", c.nextSeq)
	ctrID := fmt.Sprintf("ctr-%d", c.nextSeq)
	c.containers[nodeName][ctrID] = dockeragent.Container{
		ID:       ctrID,
		Hostname: ctrID,
		State:    "running",
		Running:  true,
		Labels: map[string]string{
			"com.docker.swarm.service.id":   svc.ID,
			"com.docker.swarm.service.name": svc.Spec.Name,
			"com.docker.swarm.task.id":      taskID,
		},
		Mounts: []dockeragent.Mount{
			{Type: "volume", Name: volName, Source: c.volumeDataDir(nodeName, volName), Destination: "/data"},
		},
	}
}

func (c *simCluster) syncGlobalServiceContainersLocked(svc swarm.Service) {
	volName := ""
	if svc.Spec.TaskTemplate.ContainerSpec != nil && len(svc.Spec.TaskTemplate.ContainerSpec.Mounts) > 0 {
		volName = svc.Spec.TaskTemplate.ContainerSpec.Mounts[0].Source
	}
	excluded := map[string]bool{}
	if svc.Spec.TaskTemplate.Placement != nil {
		for _, constraint := range svc.Spec.TaskTemplate.Placement.Constraints {
			if strings.HasPrefix(constraint, "node.id!=") {
				excluded[strings.TrimPrefix(constraint, "node.id!=")] = true
			}
		}
	}
	for nodeID, n := range c.nodes {
		nodeName := n.Description.Hostname
		var existingID string
		for id, ctr := range c.containers[nodeName] {
			if ctr.Labels["com.docker.swarm.service.id"] == svc.ID {
				existingID = id
				break
			}
		}
		if excluded[nodeID] {
			if existingID != "" {
				ctr := c.containers[nodeName][existingID]
				ctr.State = "exited"
				ctr.Running = false
				c.containers[nodeName][existingID] = ctr
			}
			continue
		}
		if existingID != "" {
			ctr := c.containers[nodeName][existingID]
			if !ctr.Running {
				ctr.State = "running"
				ctr.Running = true
				c.containers[nodeName][existingID] = ctr
			}
			continue
		}
		c.nextSeq++
		taskID := fmt.Sprintf("task-%d", c.nextSeq)
		ctrID := fmt.Sprintf("ctr-%d", c.nextSeq)
		c.containers[nodeName][ctrID] = dockeragent.Container{
			ID:       ctrID,
			Hostname: ctrID,
			State:    "running",
			Running:  true,
			Labels: map[string]string{
				"com.docker.swarm.service.id":   svc.ID,
				"com.docker.swarm.service.name": svc.Spec.Name,
				"com.docker.swarm.task.id":      taskID,
			},
			Mounts: []dockeragent.Mount{
				{Type: "volume", Name: volName, Source: c.volumeDataDir(nodeName, volName), Destination: "/data"},
			},
		}
	}
}

func (c *simCluster) runningContainerIDForService(nodeName, svcID string) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	for id, ctr := range c.containers[nodeName] {
		if ctr.Labels["com.docker.swarm.service.id"] == svcID && ctr.Running {
			return id
		}
	}
	return ""
}

func (c *simCluster) serviceReplicas(svcID string) uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	svc, ok := c.services[svcID]
	if !ok || svc.Spec.Mode.Replicated == nil || svc.Spec.Mode.Replicated.Replicas == nil {
		return 0
	}
	return *svc.Spec.Mode.Replicated.Replicas
}

func (c *simCluster) mutateServiceImage(svcID, newImage string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	svc := c.services[svcID]
	svc.Version.Index++
	if svc.Spec.TaskTemplate.ContainerSpec != nil {
		svc.Spec.TaskTemplate.ContainerSpec.Image = newImage
	}
	c.services[svcID] = svc
}

func (c *simCluster) removeServiceContainers(nodeName, svcID string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for id, ctr := range c.containers[nodeName] {
		if ctr.Labels["com.docker.swarm.service.id"] == svcID {
			delete(c.containers[nodeName], id)
		}
	}
}

// --- dockermanager.ManagerClient implementation ---

func (c *simCluster) Info(context.Context) (system.Info, error) {
	return system.Info{
		ID:    "sim-manager-daemon",
		Name:  "node-a",
		Swarm: swarm.Info{LocalNodeState: swarm.LocalNodeStateActive, ControlAvailable: true},
	}, nil
}

func (c *simCluster) NodeList(context.Context, swarm.NodeListOptions) ([]swarm.Node, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]swarm.Node, 0, len(c.nodes))
	for _, n := range c.nodes {
		out = append(out, n)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

func (c *simCluster) NodeInspect(_ context.Context, nodeID string) (swarm.Node, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	n, ok := c.nodes[nodeID]
	if !ok {
		return swarm.Node{}, fmt.Errorf("node %s not found", nodeID)
	}
	return n, nil
}

func (c *simCluster) ServiceList(context.Context, swarm.ServiceListOptions) ([]swarm.Service, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]swarm.Service, 0, len(c.services))
	for _, s := range c.services {
		out = append(out, cloneService(s))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

func (c *simCluster) ServiceInspect(_ context.Context, serviceID string) (swarm.Service, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	s, ok := c.services[serviceID]
	if !ok {
		return swarm.Service{}, fmt.Errorf("service %s not found", serviceID)
	}
	return cloneService(s), nil
}

func (c *simCluster) ServiceUpdate(_ context.Context, serviceID string, version uint64, patch dockermanager.ServicePatch) ([]string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	svc, ok := c.services[serviceID]
	if !ok {
		return nil, fmt.Errorf("service %s not found", serviceID)
	}
	if svc.Version.Index != version {
		return nil, dockermanager.ErrServiceVersionConflict
	}
	if patch.Replicas != nil {
		if svc.Spec.Mode.Replicated == nil {
			return nil, errors.New("cannot set replicas on non-replicated service")
		}
		r := *patch.Replicas
		svc.Spec.Mode.Replicated.Replicas = &r
	}
	if patch.PlacementConstraints != nil {
		if svc.Spec.TaskTemplate.Placement == nil {
			svc.Spec.TaskTemplate.Placement = &swarm.Placement{}
		}
		svc.Spec.TaskTemplate.Placement.Constraints = slices.Clone(*patch.PlacementConstraints)
	}
	if svc.Spec.Labels == nil {
		svc.Spec.Labels = map[string]string{}
	}
	for k, v := range patch.SetLabels {
		svc.Spec.Labels[k] = v
	}
	for _, k := range patch.RemoveLabels {
		delete(svc.Spec.Labels, k)
	}
	svc.Version.Index++
	c.services[serviceID] = svc

	if svc.Spec.Mode.Global != nil {
		c.syncGlobalServiceContainersLocked(svc)
	} else {
		c.syncServiceContainersLocked(svc, "")
	}
	return nil, nil
}

func (c *simCluster) TaskList(_ context.Context, opts swarm.TaskListOptions) ([]swarm.Task, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	filterServices := opts.Filters.Get("service")
	filterNodes := opts.Filters.Get("node")
	var tasks []swarm.Task
	for nodeID, n := range c.nodes {
		if len(filterNodes) > 0 && !slices.Contains(filterNodes, nodeID) && !slices.Contains(filterNodes, n.Description.Hostname) {
			continue
		}
		for _, ctr := range c.containers[n.Description.Hostname] {
			svcID := ctr.Labels["com.docker.swarm.service.id"]
			svcName := ctr.Labels["com.docker.swarm.service.name"]
			taskID := ctr.Labels["com.docker.swarm.task.id"]
			if svcID == "" || taskID == "" {
				continue
			}
			if len(filterServices) > 0 && !slices.Contains(filterServices, svcID) && !slices.Contains(filterServices, svcName) {
				continue
			}
			state := swarm.TaskStateShutdown
			desired := swarm.TaskStateShutdown
			if ctr.Running {
				state = swarm.TaskStateRunning
				desired = swarm.TaskStateRunning
			}
			tasks = append(tasks, swarm.Task{
				ID:           taskID,
				ServiceID:    svcID,
				NodeID:       nodeID,
				DesiredState: desired,
				Status:       swarm.TaskStatus{State: state},
			})
		}
	}
	return tasks, nil
}

// --- Per-node dockeragent.RelabelClient implementation ---

type simNodeDocker struct {
	cluster  *simCluster
	nodeName string
	nodeID   string
}

func (c *simCluster) nodeClient(nodeName string) *simNodeDocker {
	return &simNodeDocker{
		cluster:  c,
		nodeName: nodeName,
		nodeID:   c.nodeIDByName(nodeName),
	}
}

func (d *simNodeDocker) Info(context.Context) (dockeragent.Info, error) {
	return dockeragent.Info{
		ID:          "daemon-" + d.nodeName,
		Name:        d.nodeName,
		SwarmNodeID: d.nodeID,
	}, nil
}

func (d *simNodeDocker) VolumeList(context.Context, map[string][]string) ([]dockeragent.Volume, error) {
	d.cluster.mu.Lock()
	defer d.cluster.mu.Unlock()
	vols := d.cluster.volumes[d.nodeName]
	out := make([]dockeragent.Volume, 0, len(vols))
	for _, v := range vols {
		out = append(out, dockeragent.Volume{
			Name:       v.Name,
			Driver:     v.Driver,
			Mountpoint: v.Mountpoint,
			Options:    cloneStringMap(v.Options),
			Labels:     cloneStringMap(v.Labels),
			CreatedAt:  v.CreatedAt,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

func (d *simNodeDocker) VolumeInspect(_ context.Context, name string) (dockeragent.Volume, error) {
	d.cluster.mu.Lock()
	defer d.cluster.mu.Unlock()
	v, ok := d.cluster.volumes[d.nodeName][name]
	if !ok {
		return dockeragent.Volume{}, fmt.Errorf("volume %s: not found", name)
	}
	return dockeragent.Volume{
		Name:       v.Name,
		Driver:     v.Driver,
		Mountpoint: v.Mountpoint,
		Options:    cloneStringMap(v.Options),
		Labels:     cloneStringMap(v.Labels),
		CreatedAt:  v.CreatedAt,
	}, nil
}

func (d *simNodeDocker) ContainerList(_ context.Context, filters map[string][]string) ([]dockeragent.Container, error) {
	d.cluster.mu.Lock()
	defer d.cluster.mu.Unlock()
	out := make([]dockeragent.Container, 0, len(d.cluster.containers[d.nodeName]))
	for _, ctr := range d.cluster.containers[d.nodeName] {
		if statuses, ok := filters["status"]; ok && !slices.Contains(statuses, ctr.State) {
			continue
		}
		out = append(out, dockeragent.Container{
			ID:       ctr.ID,
			Hostname: ctr.Hostname,
			State:    ctr.State,
			Running:  ctr.Running,
			Labels:   cloneStringMap(ctr.Labels),
			Mounts:   slices.Clone(ctr.Mounts),
		})
	}
	return out, nil
}

func (d *simNodeDocker) ContainerInspect(_ context.Context, id string) (dockeragent.Container, error) {
	d.cluster.mu.Lock()
	defer d.cluster.mu.Unlock()
	ctr, ok := d.cluster.containers[d.nodeName][id]
	if !ok {
		return dockeragent.Container{}, fmt.Errorf("container %s not found", id)
	}
	return dockeragent.Container{
		ID:       ctr.ID,
		Hostname: ctr.Hostname,
		State:    ctr.State,
		Running:  ctr.Running,
		Labels:   cloneStringMap(ctr.Labels),
		Mounts:   slices.Clone(ctr.Mounts),
	}, nil
}

func (d *simNodeDocker) VolumeRemove(_ context.Context, name string) error {
	d.cluster.mu.Lock()
	hook := d.cluster.onVolumeRemove
	for _, ctr := range d.cluster.containers[d.nodeName] {
		for _, m := range ctr.Mounts {
			if m.Type == "volume" && m.Name == name {
				d.cluster.mu.Unlock()
				return fmt.Errorf("volume is in use - [%s]", ctr.ID)
			}
		}
	}
	delete(d.cluster.volumes[d.nodeName], name)
	d.cluster.mu.Unlock()

	if err := os.RemoveAll(filepath.Join(d.cluster.nodeRoots[d.nodeName], name)); err != nil {
		return err
	}
	if hook != nil {
		return hook(d.nodeName, name)
	}
	return nil
}

func (d *simNodeDocker) VolumeCreate(_ context.Context, opts dockeragent.VolumeCreateOptions) error {
	d.cluster.mu.Lock()
	hook := d.cluster.onVolumeCreate
	d.cluster.mu.Unlock()
	if hook != nil {
		if err := hook(d.nodeName, opts); err != nil {
			return err
		}
	}
	dataDir := d.cluster.volumeDataDir(d.nodeName, opts.Name)
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		return err
	}
	driver := opts.Driver
	if driver == "" {
		driver = "local"
	}
	d.cluster.mu.Lock()
	defer d.cluster.mu.Unlock()
	d.cluster.volumes[d.nodeName][opts.Name] = dockeragent.Volume{
		Name:       opts.Name,
		Driver:     driver,
		Mountpoint: dataDir,
		Options:    cloneStringMap(opts.Options),
		Labels:     cloneStringMap(opts.Labels),
		CreatedAt:  time.Now().UTC().Format(time.RFC3339),
	}
	return nil
}

func (d *simNodeDocker) RemoveExitedLeasedContainer(_ context.Context, containerID, expectedServiceID, expectedTaskID string) error {
	d.cluster.mu.Lock()
	defer d.cluster.mu.Unlock()
	ctr, ok := d.cluster.containers[d.nodeName][containerID]
	if !ok {
		return nil
	}
	if ctr.Running || ctr.State != "exited" {
		return fmt.Errorf("refusing to remove container %s: state=%q running=%v", containerID, ctr.State, ctr.Running)
	}
	if ctr.Labels["com.docker.swarm.service.id"] != expectedServiceID || ctr.Labels["com.docker.swarm.task.id"] != expectedTaskID {
		return fmt.Errorf("refusing to remove container %s: task/service mismatch", containerID)
	}
	delete(d.cluster.containers[d.nodeName], containerID)
	return nil
}

// --- E2E Environment (Manager + 2 Agents + Real Restic + Alert Recorder) ---

type noopVerifier struct {
	volRoot      string
	verifyErr    error
	unchangedErr error
}

func (v noopVerifier) Verify(_ context.Context, target agent.Target) (agent.SourceIdentity, error) {
	if v.verifyErr != nil {
		return agent.SourceIdentity{}, v.verifyErr
	}
	mp := filepath.Join(v.volRoot, target.Name, "_data")
	root, err := agent.ReadSourceRootMetadata(mp)
	if err != nil {
		return agent.SourceIdentity{}, err
	}
	return agent.SourceIdentity{
		CreatedAt:  time.Now().UTC(),
		Mountpoint: mp,
		Root:       root,
	}, nil
}

func (v noopVerifier) VerifyUnchanged(context.Context, agent.Target, agent.SourceIdentity) error {
	return v.unchangedErr
}

type testOIDC struct {
	role string
}

func (o testOIDC) AuthCodeURL(state, _, _ string) string {
	return "https://idp.example.test/authorize?state=" + url.QueryEscape(state)
}

func (o testOIDC) Exchange(_ context.Context, _, _, _ string) (ui.Identity, error) {
	return ui.Identity{
		Subject: "e2e-admin",
		Claims: map[string]any{
			"name":  "E2E Admin",
			"roles": []any{o.role},
		},
		Expires: time.Now().Add(time.Hour),
	}, nil
}

type quiesceGRPCBridge struct {
	q *manager.Quiescer
}

func (b quiesceGRPCBridge) Acquire(ctx context.Context, req manager.QuiesceRequest) (manager.Lease, error) {
	return b.q.Quiesce(ctx, req)
}

func (b quiesceGRPCBridge) Renew(id string) (manager.Lease, error) {
	return b.q.Renew(id)
}

func (b quiesceGRPCBridge) Release(ctx context.Context, id string, opErr error) error {
	if opErr != nil {
		return b.q.ReleaseWithMessage(ctx, id, "failed", opErr.Error())
	}
	return b.q.Release(ctx, id, "ok")
}

type e2eAgent struct {
	nodeName string
	client   *grpcclient.Client
	executor *agentops.Executor
	cancel   context.CancelFunc
	done     chan error
}

type e2eEnv struct {
	t               *testing.T
	baseDir         string
	repoDir         string
	passwordFile    string
	checkStatusPath string
	cacheDir        string
	cluster         *simCluster
	resticClient    *restic.Client
	alertClient     *alerts.Client
	alertSrv        *httptest.Server
	alertsMu        sync.Mutex
	receivedAlerts  []string

	leaseCfg    manager.LeaseConfig
	quiescer    *manager.Quiescer
	controlSrv  *grpcserver.Server
	grpcSrv     *grpc.Server
	grpcAddr    string
	uiSrv       *ui.Server
	httpSrv     *httptest.Server
	adminClient *http.Client

	agents map[string]*e2eAgent
}

func newE2EEnv(t *testing.T, leaseCfg *manager.LeaseConfig) *e2eEnv {
	t.Helper()
	if _, err := exec.LookPath("restic"); err != nil {
		t.Skipf("restic binary not found on PATH: %v", err)
	}
	baseDir := t.TempDir()
	repoDir := filepath.Join(baseDir, "repo")
	cacheDir := filepath.Join(baseDir, "cache")
	passwordFile := filepath.Join(baseDir, "repo-password")
	checkStatusPath := filepath.Join(baseDir, "data-check.json")
	if err := os.MkdirAll(cacheDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(passwordFile, []byte("e2e-test-repo-password\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	env := &e2eEnv{
		t:               t,
		baseDir:         baseDir,
		repoDir:         repoDir,
		passwordFile:    passwordFile,
		checkStatusPath: checkStatusPath,
		cacheDir:        cacheDir,
		cluster:         newSimCluster(t, baseDir, "node-a", "node-b"),
		agents:          make(map[string]*e2eAgent),
	}
	if leaseCfg != nil {
		env.leaseCfg = *leaseCfg
	} else {
		env.leaseCfg = manager.DefaultLeaseConfig()
	}

	env.alertSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		env.alertsMu.Lock()
		env.receivedAlerts = append(env.receivedAlerts, string(body))
		env.alertsMu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(env.alertSrv.Close)

	alertURL := strings.Replace(env.alertSrv.URL, "http://", "generic+http://", 1) + "/alert"
	logger := logging.New(io.Discard)
	var err error
	env.alertClient, err = alerts.New(alerts.Config{
		DeliveryURL: alertURL,
		Timeout:     5 * time.Second,
		RetryPolicy: resilience.Policy{MaxAttempts: 1, InitialDelay: 10 * time.Millisecond, MaxDelay: 20 * time.Millisecond},
		Logger:      logger,
	})
	if err != nil {
		t.Fatalf("alerts.New: %v", err)
	}

	env.resticClient, err = restic.New(restic.Config{
		Binary:          "restic",
		Repository:      repoDir,
		PasswordFile:    passwordFile,
		AccessKeyID:     "e2e-unused-key",
		SecretAccessKey: "e2e-unused-secret",
		LockWait:        30 * time.Second,
		Timeout:         2 * time.Minute,
		BaseEnvironment: []string{
			"PATH=" + os.Getenv("PATH"),
			"HOME=" + baseDir,
			"TMPDIR=" + baseDir,
			"XDG_CACHE_HOME=" + cacheDir,
		},
	})
	if err != nil {
		t.Fatalf("restic.New: %v", err)
	}

	env.startManager(t)
	env.startAgent(t, "node-a")
	env.startAgent(t, "node-b")
	env.waitAgentsOnline(t, "node-a", "node-b")

	t.Cleanup(func() {
		for name := range env.agents {
			env.stopAgent(name)
		}
		env.stopManager()
	})
	return env
}

func (e *e2eEnv) startManager(t *testing.T) {
	t.Helper()
	leaseMgr, err := manager.NewLeaseManager(e.leaseCfg)
	if err != nil {
		t.Fatalf("NewLeaseManager: %v", err)
	}
	e.quiescer, err = manager.NewQuiescer(manager.QuiescerConfig{
		Client: e.cluster,
		Leases: leaseMgr,
		Alert: func(ctx context.Context, action, target, nodeID string, alertErr error) {
			event := alerts.QuiesceFailed
			switch action {
			case "quiesce undo", "quiesce rollback":
				event = alerts.QuiesceUndoFailed
			case "recovery sweep", "lease expiry":
				event = alerts.RecoverySweepFailed
			case "restore":
				event = alerts.RestoreFailed
			case "backup":
				event = alerts.BackupFailed
			}
			_ = e.alertClient.Notify(ctx, alerts.Alert{
				Event:      event,
				Target:     target,
				Node:       nodeID,
				ErrorClass: failure.Classify(alertErr),
				Message:    alertErr.Error(),
			})
		},
	})
	if err != nil {
		t.Fatalf("NewQuiescer: %v", err)
	}

	cfg := config.Config{
		Repository:       e.repoDir,
		DefaultRetention: config.Retention{Daily: 7, Weekly: 4},
		PruneSchedule:    "0 5 * * *",
		StaleAfter:       36 * time.Hour,
		SafetyKeep:       30 * 24 * time.Hour,
		CheckDataSubsets: 30,
		CheckStatusFile:  e.checkStatusPath,
	}
	pruneSvc, err := prune.New(cfg, e.resticClient, e.alertClient, logging.New(io.Discard))
	if err != nil {
		t.Fatalf("prune.New: %v", err)
	}
	pruneSvc.CheckStatusPath = e.checkStatusPath

	e.controlSrv = grpcserver.NewServer(quiesceGRPCBridge{q: e.quiescer}, grpcserver.Options{})
	e.grpcSrv, err = grpcserver.NewGRPCServer(testBearerToken, e.controlSrv)
	if err != nil {
		t.Fatalf("NewGRPCServer: %v", err)
	}
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen gRPC: %v", err)
	}
	e.grpcAddr = lis.Addr().String()
	go func() { _ = e.grpcSrv.Serve(lis) }()

	reader := ui.NewReadRepository(e.resticClient, cfg.StaleAfter, cfg.SafetyKeep)
	e.uiSrv, err = ui.NewServer(ui.Config{
		OIDCIssuer:      "https://idp.example.test",
		OIDCClientID:    "swarm-backup",
		OIDCRedirectURL: "http://127.0.0.1/auth/callback",
		RoleClaim:       "roles",
		CacheTTL:        time.Second,
		CookieSecure:    false,
		CheckStatusPath: e.checkStatusPath,
	}, reader, testOIDC{role: "Admin"}, time.Now)
	if err != nil {
		t.Fatalf("ui.NewServer: %v", err)
	}
	controlExec := &ui.ControlActionExecutor{
		GRPC:             e.controlSrv,
		Quiescer:         e.quiescer,
		Restic:           e.resticClient,
		PruneService:     pruneSvc,
		StaleAfter:       cfg.StaleAfter,
		DefaultRetention: cfg.DefaultRetention,
	}
	e.uiSrv.SetActionExecutor(controlExec)
	e.uiSrv.SetLiveControl(controlExec)
	e.httpSrv = httptest.NewServer(e.uiSrv.Handler())
	e.adminClient = e.loginAdmin(t)
}

func (e *e2eEnv) stopManager() {
	if e.httpSrv != nil {
		e.httpSrv.Close()
		e.httpSrv = nil
	}
	if e.grpcSrv != nil {
		e.grpcSrv.Stop()
		e.grpcSrv = nil
	}
}

func (e *e2eEnv) startAgent(t *testing.T, nodeName string) {
	t.Helper()
	nodeDocker := e.cluster.nodeClient(nodeName)
	discoverer, err := agent.NewDiscoverer(nodeDocker, e.alertClient, config.Retention{Daily: 7, Weekly: 4})
	if err != nil {
		t.Fatalf("NewDiscoverer(%s): %v", nodeName, err)
	}

	volRoot := e.cluster.nodeRoots[nodeName]
	swarmNodeID := e.cluster.nodeIDByName(nodeName)

	execInst := &agentops.Executor{
		Docker:           nodeDocker,
		Restic:           e.resticClient,
		Discoverer:       discoverer,
		SourceVerifier:   noopVerifier{volRoot: volRoot},
		TargetVerifier:   noopVerifier{volRoot: volRoot},
		DefaultRetention: config.Retention{Daily: 7, Weekly: 4},
		StaleAfter:       36 * time.Hour,
		NodeName:         nodeName,
		SwarmNodeID:      swarmNodeID,
		SourceRoot:       volRoot,
		TargetRoot:       volRoot,
		CleanupTimeout:   15 * time.Second,
	}

	grpcCli, err := grpcclient.Dial(grpcclient.Config{
		Address:          e.grpcAddr,
		Token:            testBearerToken,
		NodeID:           swarmNodeID,
		Hostname:         nodeName,
		AgentVersion:     "0.1.0-e2e",
		Arch:             "amd64",
		ReconnectInitial: 100 * time.Millisecond,
		ReconnectMax:     500 * time.Millisecond,
	}, execInst)
	if err != nil {
		t.Fatalf("grpcclient.Dial(%s): %v", nodeName, err)
	}

	grpcQuiescer, err := agent.NewGRPCQuiescer(grpcCli)
	if err != nil {
		t.Fatalf("NewGRPCQuiescer(%s): %v", nodeName, err)
	}
	backupRunner := &agent.BackupRunner{
		Restic:         e.resticClient,
		Verifier:       execInst.SourceVerifier,
		Docker:         nodeDocker,
		Quiescer:       grpcQuiescer,
		Alerts:         e.alertClient,
		TempDir:        e.baseDir,
		CleanupTimeout: 15 * time.Second,
		QuiesceNodeID:  swarmNodeID,
		SourceRoot:     volRoot,
	}
	execInst.BackupRunner = backupRunner
	execInst.Quiescer = grpcQuiescer
	execInst.OnInventoryDirty = grpcCli.TriggerInventoryPush

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- grpcCli.Run(ctx)
	}()
	e.agents[nodeName] = &e2eAgent{
		nodeName: nodeName,
		client:   grpcCli,
		executor: execInst,
		cancel:   cancel,
		done:     done,
	}
}

func (e *e2eEnv) stopAgent(nodeName string) {
	a, ok := e.agents[nodeName]
	if !ok {
		return
	}
	a.cancel()
	_ = a.client.Close()
	select {
	case err := <-a.done:
		_ = err
	case <-time.After(3 * time.Second):
	}
	delete(e.agents, nodeName)
}

func (e *e2eEnv) waitAgentsOnline(t *testing.T, nodes ...string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		var resp struct {
			Data []struct {
				Node   string `json:"node"`
				Status string `json:"status"`
			} `json:"data"`
		}
		e.apiGET(t, "/api/v1/nodes?refresh=1", &resp)
		online := map[string]bool{}
		for _, n := range resp.Data {
			online[n.Node] = n.Status == "online"
		}
		allReady := true
		for _, want := range nodes {
			if !online[want] {
				allReady = false
				break
			}
		}
		if allReady {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("agents %v did not come online in time", nodes)
}

func (e *e2eEnv) loginAdmin(t *testing.T) *http.Client {
	t.Helper()
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	cli := &http.Client{
		Jar: jar,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	resp, err := cli.Get(e.httpSrv.URL + "/auth/login")
	if err != nil {
		t.Fatalf("GET /auth/login: %v", err)
	}
	_ = resp.Body.Close()
	loc, err := url.Parse(resp.Header.Get("Location"))
	if err != nil {
		t.Fatalf("parse login redirect: %v", err)
	}
	state := loc.Query().Get("state")
	if state == "" {
		t.Fatalf("missing OIDC state in redirect %q", resp.Header.Get("Location"))
	}
	cbResp, err := cli.Get(e.httpSrv.URL + "/auth/callback?state=" + url.QueryEscape(state) + "&code=test-code")
	if err != nil {
		t.Fatalf("GET /auth/callback: %v", err)
	}
	_ = cbResp.Body.Close()
	if cbResp.StatusCode != http.StatusSeeOther && cbResp.StatusCode != http.StatusFound {
		t.Fatalf("callback status = %d, want 303 or 302", cbResp.StatusCode)
	}
	return cli
}

func (e *e2eEnv) apiGET(t *testing.T, path string, out any) int {
	t.Helper()
	resp, err := e.adminClient.Get(e.httpSrv.URL + path)
	if err != nil {
		t.Fatalf("GET %s: %v", path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read GET %s: %v", path, err)
	}
	if out != nil {
		if err := json.Unmarshal(body, out); err != nil {
			t.Fatalf("decode GET %s (%d): %v\nbody=%s", path, resp.StatusCode, err, string(body))
		}
	}
	return resp.StatusCode
}

func (e *e2eEnv) apiPOST(t *testing.T, path string, payload any, out any) int {
	t.Helper()
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal POST %s: %v", path, err)
	}
	resp, err := e.adminClient.Post(e.httpSrv.URL+path, "application/json", bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("POST %s: %v", path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read POST %s: %v", path, err)
	}
	if out != nil {
		if err := json.Unmarshal(body, out); err != nil {
			t.Fatalf("decode POST %s (%d): %v\nbody=%s", path, resp.StatusCode, err, string(body))
		}
	}
	return resp.StatusCode
}

type e2eActionResult struct {
	Status string `json:"status"`
	RunID  string `json:"run_id"`
	Result any    `json:"result"`
	Error  any    `json:"error"`
}

type actionResultEnvelope struct {
	Data  *e2eActionResult `json:"data"`
	Error *ui.ErrorBody    `json:"error"`
}

func (e *e2eEnv) runAction(t *testing.T, action string, req ui.ActionRequest) (*e2eActionResult, *ui.ErrorBody) {
	t.Helper()
	var preResp struct {
		Data *struct {
			PreflightID string `json:"preflight_id"`
		} `json:"data"`
		Error *ui.ErrorBody `json:"error"`
	}
	code := e.apiPOST(t, "/api/v1/actions/"+action+"/preflight", req, &preResp)
	if code != http.StatusOK || preResp.Data == nil {
		return nil, preResp.Error
	}
	req.PreflightID = preResp.Data.PreflightID
	req.Acknowledged = true

	var actResp actionResultEnvelope
	code = e.apiPOST(t, "/api/v1/actions/"+action, req, &actResp)
	if code != http.StatusOK && code != http.StatusAccepted {
		return actResp.Data, actResp.Error
	}
	return actResp.Data, actResp.Error
}

func (e *e2eEnv) initRepo(t *testing.T) {
	t.Helper()
	res, apiErr := e.runAction(t, "init", ui.ActionRequest{})
	if apiErr != nil || res == nil || res.Status != "completed" {
		t.Fatalf("init repo failed: res=%+v err=%+v", res, apiErr)
	}
}

func (e *e2eEnv) alertsSnapshot() []string {
	e.alertsMu.Lock()
	defer e.alertsMu.Unlock()
	return slices.Clone(e.receivedAlerts)
}

func cloneStringMap(in map[string]string) map[string]string {
	if in == nil {
		return nil
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func cloneService(s swarm.Service) swarm.Service {
	out := s
	out.Spec.Labels = cloneStringMap(s.Spec.Labels)
	if s.Spec.Mode.Replicated != nil && s.Spec.Mode.Replicated.Replicas != nil {
		r := *s.Spec.Mode.Replicated.Replicas
		out.Spec.Mode.Replicated = &swarm.ReplicatedService{Replicas: &r}
	}
	if s.Spec.TaskTemplate.Placement != nil {
		out.Spec.TaskTemplate.Placement = &swarm.Placement{
			Constraints: slices.Clone(s.Spec.TaskTemplate.Placement.Constraints),
		}
	}
	if s.Spec.TaskTemplate.ContainerSpec != nil {
		cs := *s.Spec.TaskTemplate.ContainerSpec
		cs.Mounts = slices.Clone(s.Spec.TaskTemplate.ContainerSpec.Mounts)
		out.Spec.TaskTemplate.ContainerSpec = &cs
	}
	return out
}
