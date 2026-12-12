//go:build integration

package integrationtest

import (
	"context"
	"encoding/json"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/pheelee/swarm-backup/internal/snapshot"
)

type movedSnapshot struct {
	ID     string    `json:"id"`
	Time   time.Time `json:"time"`
	Tags   []string  `json:"tags"`
	Parent string    `json:"parent"`
}

func verifyScheduledMove(t *testing.T, parent context.Context, h *Harness, repository, stackName, sourceNode string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(parent, 5*time.Minute)
	defer cancel()
	worker := h.Workers()[0]
	workerName, err := h.execNode(ctx, worker, "docker", "info", "--format", "{{.Name}}")
	if err != nil {
		t.Fatalf("inspect move destination node: %v: %s", err, workerName)
	}
	destination := strings.TrimSpace(string(workerName))
	for _, node := range []string{h.Manager(), worker} {
		if output, err := h.execNode(ctx, node, "docker", "volume", "create",
			"--label", "backup.enable=true", "--label", "backup.exclude=/root-excluded;skip.tmp", "move-volume"); err != nil {
			t.Fatalf("create move volume: %v: %s", err, output)
		}
		if output, err := h.execNode(ctx, node, "sh", "-c",
			"cd /var/lib/docker/volumes/move-volume/_data && mkdir -p nested/root-excluded cache && "+
				"printf root > root-excluded && printf nested > nested/root-excluded/kept && "+
				"printf skip > skip.tmp && printf skip > nested/skip.tmp && "+
				"printf 'Signature: 8a477f597d28d172789f06886806bc55\\n' > cache/CACHEDIR.TAG && "+
				"printf cached > cache/data && ln -s /etc/passwd external-link"); err != nil {
			t.Fatalf("prepare move volume: %v: %s", err, output)
		}
	}
	agent, err := h.execNode(ctx, h.Manager(), "docker", "ps", "-q",
		"--filter", "label=com.docker.swarm.service.name="+stackName+"_agent")
	if err != nil || len(strings.Fields(string(agent))) != 1 {
		t.Fatalf("locate source agent: %v: %s", err, agent)
	}
	agentID := strings.TrimSpace(string(agent))
	mount, err := h.execNode(ctx, h.Manager(), "docker", "inspect",
		"--format", `{{range .Mounts}}{{if eq .Destination "/source/volumes"}}{{.RW}}{{end}}{{end}}`, agentID)
	if err != nil || strings.TrimSpace(string(mount)) != "false" {
		t.Fatalf("scheduled agent source mount is not read-only: %v: %s", err, mount)
	}
	workload := h.runID + "-move-workload"
	if output, err := h.execNode(ctx, h.Manager(), "docker", "service", "create",
		"--name", workload, "--replicas", "1", "--constraint", "node.hostname=="+sourceNode,
		"--mount", "type=volume,source=move-volume,target=/data",
		"--entrypoint", "/usr/local/bin/sb-fixture", testJobImage, "hold", "/data"); err != nil {
		t.Fatalf("create move workload: %v: %s", err, output)
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		_, _ = h.execNode(cleanup, h.Manager(), "docker", "service", "rm", workload)
		_, _ = h.execNode(cleanup, h.Manager(), "docker", "rm", "-f", h.runID+"-move-backup-mount")
	}()
	client := integrationRestic{h: h, repository: repository}
	readSnapshots := func() (source, destinationSnapshots []movedSnapshot) {
		t.Helper()
		messages, err := client.RunJSON(ctx, "snapshots", "--tag", "sb,target=volume:move-volume,kind=backup", "--json")
		if err != nil {
			t.Fatalf("list move snapshots: %v", err)
		}
		for _, message := range messages {
			var item movedSnapshot
			if err := json.Unmarshal(message, &item); err != nil {
				t.Fatal(err)
			}
			metadata, err := snapshot.ParseTags(item.Tags)
			if err != nil {
				t.Fatal(err)
			}
			switch metadata.Node {
			case sourceNode:
				source = append(source, item)
			case destination:
				destinationSnapshots = append(destinationSnapshots, item)
			default:
				t.Fatalf("move snapshot has unexpected node %q", metadata.Node)
			}
		}
		sort.Slice(source, func(i, j int) bool { return source[i].Time.Before(source[j].Time) })
		sort.Slice(destinationSnapshots, func(i, j int) bool { return destinationSnapshots[i].Time.Before(destinationSnapshots[j].Time) })
		return source, destinationSnapshots
	}
	deadline := time.Now().Add(2 * time.Minute)
	var source []movedSnapshot
	for {
		source, _ = readSnapshots()
		processes, err := h.execNode(ctx, h.Manager(), "docker", "top", agentID, "-eo", "pid,args")
		if len(source) > 0 && err == nil && !strings.Contains(string(processes), "/source/volumes/move-volume/_data") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("scheduled source backup did not finish: %v: %s", err, processes)
		}
		time.Sleep(2 * time.Second)
	}
	if output, err := h.execNode(ctx, h.Manager(), "docker", "run", "-d", "--pull=never",
		"--name", h.runID+"-move-backup-mount", "--label", "swarm-backup.component=job",
		"--volume", "move-volume:/data:ro", "--entrypoint", "/usr/local/bin/sb-fixture",
		testJobImage, "hold", "/data"); err != nil {
		t.Fatalf("create backup-worker mount: %v: %s", err, output)
	}
	if output, err := h.execNode(ctx, h.Manager(), "docker", "service", "update",
		"--constraint-rm", "node.hostname=="+sourceNode, "--constraint-add", "node.hostname=="+destination,
		workload); err != nil {
		t.Fatalf("move workload to destination: %v: %s", err, output)
	}
	deadline = time.Now().Add(3 * time.Minute)
	var destinationSnapshots []movedSnapshot
	for {
		currentSource, currentDestination := readSnapshots()
		if len(currentDestination) >= 2 {
			if len(currentSource) != len(source) {
				t.Fatalf("inactive source continued backing up: before=%d after=%d", len(source), len(currentSource))
			}
			destinationSnapshots = currentDestination
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("destination did not continue scheduled backups: source=%d destination=%d",
				len(currentSource), len(currentDestination))
		}
		time.Sleep(3 * time.Second)
	}
	if destinationSnapshots[0].Parent != source[len(source)-1].ID {
		t.Fatalf("destination parent = %q, want source snapshot %q", destinationSnapshots[0].Parent, source[len(source)-1].ID)
	}
	jobEnv := map[string]string{
		"DOCKER_HOST": "unix:///var/run/docker.sock", "SB_REPOSITORY": repository,
		"SB_S3_BUCKET_LOOKUP": "path", "SB_JOB_IMAGE": testRuntimeImage,
	}
	output, err := h.RunSBWithDockerSocket(ctx, h.Manager(), testRuntimeImage, jobEnv,
		"restore", "volume:move-volume", "--node", destination, "--as", "move-ambiguous-restore")
	if err == nil || !strings.Contains(string(output), "ambiguous across nodes") ||
		!strings.Contains(string(output), sourceNode) || !strings.Contains(string(output), destination) {
		t.Fatalf("ambiguous multi-node restore was not refused with both candidates: %v: %s", err, output)
	}
	if output, err := h.execNode(ctx, worker, "docker", "volume", "inspect", "move-ambiguous-restore"); err == nil {
		t.Fatalf("ambiguous restore created its destination: %s", output)
	}
	output, err = h.RunSBWithDockerSocket(ctx, h.Manager(), testRuntimeImage, jobEnv,
		"restore", "volume:move-volume", "--node", destination, "--from-node", sourceNode, "--as", "move-source-restore")
	if err != nil {
		t.Fatalf("restore from explicitly selected source node: %v: %s", err, output)
	}
	output, err = h.execNode(ctx, worker, "cat", "/var/lib/docker/volumes/move-source-restore/_data/cache/data")
	if err != nil || string(output) != "cached" {
		t.Fatalf("restore from selected source contains incorrect data: %v: %s", err, output)
	}
	listing, err := client.Run(ctx, "ls", "--json", destinationSnapshots[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	prefix := "/source/volumes/move-volume/_data/"
	for _, present := range []string{"nested/root-excluded/kept", "cache/CACHEDIR.TAG", "cache/data"} {
		if !strings.Contains(string(listing.Stdout), prefix+present) {
			t.Errorf("scheduled backup omitted %s: %s", present, listing.Stdout)
		}
	}
	for _, absent := range []string{"root-excluded", "skip.tmp", "nested/skip.tmp"} {
		if strings.Contains(string(listing.Stdout), `"path":"`+prefix+absent+`"`) {
			t.Errorf("scheduled backup included excluded %s: %s", absent, listing.Stdout)
		}
	}
	var linkFound bool
	for _, line := range strings.Split(string(listing.Stdout), "\n") {
		if strings.Contains(line, `"type":"symlink"`) &&
			strings.Contains(line, `"path":"`+prefix+`external-link"`) {
			linkFound = true
		}
	}
	if !linkFound {
		t.Fatalf("scheduled backup did not preserve the external symlink: %s", listing.Stdout)
	}
}
