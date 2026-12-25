package command

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"time"

	"github.com/docker/docker/api/types/swarm"
	"github.com/pheelee/swarm-backup/internal/dockeroperator"
	"github.com/pheelee/swarm-backup/internal/repository"
)

const swarmNodeListTimeout = 10 * time.Second

type swarmNodeLister interface {
	NodeList(context.Context, swarm.NodeListOptions) ([]swarm.Node, error)
}

func runSwarmNodes(ctx context.Context, args []string) error {
	if ctx == nil || len(args) != 2 || args[0] != "nodes" || args[1] != "--json" {
		return fmt.Errorf("%w: expected swarm nodes --json", repository.ErrUsage)
	}
	docker, err := dockeroperator.NewClient()
	if err != nil {
		return fmt.Errorf("create Docker client for Swarm node inventory: %w", err)
	}
	defer func() { _ = docker.Close() }()
	return writeSwarmNodes(ctx, docker, os.Stdout)
}

// writeSwarmNodes emits only ready, active nodes with unambiguous hostnames.
// This fixed JSON command is used by the UI to populate node selectors.
func writeSwarmNodes(ctx context.Context, docker swarmNodeLister, output io.Writer) error {
	if ctx == nil || docker == nil || output == nil {
		return errors.New("Swarm node inventory requires context, Docker client, and output")
	}
	callCtx, cancel := context.WithTimeout(ctx, swarmNodeListTimeout)
	defer cancel()
	nodes, err := docker.NodeList(callCtx, swarm.NodeListOptions{})
	if err != nil {
		return fmt.Errorf("list Swarm nodes: %w", err)
	}
	hostnames := availableSwarmNodeNames(nodes)
	if err := json.NewEncoder(output).Encode(hostnames); err != nil {
		return fmt.Errorf("encode Swarm node inventory: %w", err)
	}
	return nil
}

func availableSwarmNodeNames(nodes []swarm.Node) []string {
	readyCounts := make(map[string]int)
	activeCounts := make(map[string]int)
	for _, node := range nodes {
		if node.Status.State != swarm.NodeStateReady {
			continue
		}
		if hostname := node.Description.Hostname; hostname != "" {
			readyCounts[hostname]++
			if node.Spec.Availability == swarm.NodeAvailabilityActive {
				activeCounts[hostname]++
			}
		}
	}
	hostnames := make([]string, 0, len(activeCounts))
	for hostname, count := range activeCounts {
		if count == 1 && readyCounts[hostname] == 1 {
			hostnames = append(hostnames, hostname)
		}
	}
	sort.Strings(hostnames)
	return hostnames
}
