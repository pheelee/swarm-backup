package command

import (
	"bytes"
	"context"
	"encoding/json"
	"reflect"
	"testing"

	"github.com/docker/docker/api/types/swarm"
)

type fakeSwarmNodeLister struct {
	nodes []swarm.Node
}

func (f fakeSwarmNodeLister) NodeList(context.Context, swarm.NodeListOptions) ([]swarm.Node, error) {
	return f.nodes, nil
}

func TestAvailableSwarmNodeNamesIncludesOnlyReadyActiveUniqueHostnames(t *testing.T) {
	nodes := []swarm.Node{
		{Description: swarm.NodeDescription{Hostname: "worker-b"}, Status: swarm.NodeStatus{State: swarm.NodeStateReady}, Spec: swarm.NodeSpec{Availability: swarm.NodeAvailabilityActive}},
		{Description: swarm.NodeDescription{Hostname: "worker-down"}, Status: swarm.NodeStatus{State: swarm.NodeStateDown}, Spec: swarm.NodeSpec{Availability: swarm.NodeAvailabilityActive}},
		{Description: swarm.NodeDescription{Hostname: "worker-drain"}, Status: swarm.NodeStatus{State: swarm.NodeStateReady}, Spec: swarm.NodeSpec{Availability: swarm.NodeAvailabilityDrain}},
		{Description: swarm.NodeDescription{Hostname: "worker-a"}, Status: swarm.NodeStatus{State: swarm.NodeStateReady}, Spec: swarm.NodeSpec{Availability: swarm.NodeAvailabilityActive}},
		{Description: swarm.NodeDescription{Hostname: "duplicate"}, Status: swarm.NodeStatus{State: swarm.NodeStateReady}, Spec: swarm.NodeSpec{Availability: swarm.NodeAvailabilityActive}},
		{Description: swarm.NodeDescription{Hostname: "duplicate"}, Status: swarm.NodeStatus{State: swarm.NodeStateReady}, Spec: swarm.NodeSpec{Availability: swarm.NodeAvailabilityActive}},
	}
	got := availableSwarmNodeNames(nodes)
	want := []string{"worker-a", "worker-b"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("available nodes=%v want=%v", got, want)
	}
}

func TestWriteSwarmNodesReturnsSortedJSON(t *testing.T) {
	nodes := []swarm.Node{
		{Description: swarm.NodeDescription{Hostname: "worker-b"}, Status: swarm.NodeStatus{State: swarm.NodeStateReady}, Spec: swarm.NodeSpec{Availability: swarm.NodeAvailabilityActive}},
		{Description: swarm.NodeDescription{Hostname: "worker-a"}, Status: swarm.NodeStatus{State: swarm.NodeStateReady}, Spec: swarm.NodeSpec{Availability: swarm.NodeAvailabilityActive}},
	}
	var output bytes.Buffer
	if err := writeSwarmNodes(context.Background(), fakeSwarmNodeLister{nodes: nodes}, &output); err != nil {
		t.Fatal(err)
	}
	var got []string
	if err := json.Unmarshal(output.Bytes(), &got); err != nil {
		t.Fatalf("invalid JSON output %q: %v", output.String(), err)
	}
	if !reflect.DeepEqual(got, []string{"worker-a", "worker-b"}) {
		t.Fatalf("JSON nodes=%v", got)
	}
}
