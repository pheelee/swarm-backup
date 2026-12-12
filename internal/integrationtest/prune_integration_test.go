//go:build integration

package integrationtest

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pheelee/swarm-backup/internal/alerts"
	"github.com/pheelee/swarm-backup/internal/config"
	"github.com/pheelee/swarm-backup/internal/logging"
	"github.com/pheelee/swarm-backup/internal/prune"
	"github.com/pheelee/swarm-backup/internal/restic"
	"github.com/pheelee/swarm-backup/internal/snapshot"
)

type integrationRestic struct {
	h          *Harness
	repository string
}

func (c integrationRestic) Run(ctx context.Context, command string, args ...string) (restic.Result, error) {
	accessKey, secretKey := c.h.MinIOCredentials()
	run := []string{
		"docker", "run", "--rm", "--pull=never", "--tmpfs", "/tmp",
		"--env", "AWS_ACCESS_KEY_ID=" + accessKey, "--env", "AWS_SECRET_ACCESS_KEY=" + secretKey,
		"--env", "RESTIC_PASSWORD=disposable-repository-password",
		"--entrypoint", "/usr/local/bin/restic", testRuntimeImage,
		"-r", c.repository, "-o", "s3.bucket-lookup=path", "--retry-lock", "1m", command,
	}
	output, err := c.h.execNode(ctx, c.h.Manager(), append(run, args...)...)
	if err != nil {
		return restic.Result{}, fmt.Errorf("restic %s: %w: %s", command, err, output)
	}
	return restic.Result{Stdout: output}, nil
}

func (c integrationRestic) RunJSON(ctx context.Context, command string, args ...string) ([]json.RawMessage, error) {
	result, err := c.Run(ctx, command, args...)
	if err != nil {
		return nil, err
	}
	return restic.ParseJSONOutput(result.Stdout)
}

type integrationPruneAlerts struct {
	received []alerts.Alert
}

type interruptedPruneRestic struct {
	integrationRestic
	repository string
	name       string
}

func (c interruptedPruneRestic) Run(ctx context.Context, command string, args ...string) (restic.Result, error) {
	if command != "prune" {
		return c.integrationRestic.Run(ctx, command, args...)
	}
	accessKey, secretKey := c.h.MinIOCredentials()
	run := []string{
		"docker", "run", "--rm", "--pull=never", "--name", c.name, "--tmpfs", "/tmp",
		"--env", "AWS_ACCESS_KEY_ID=" + accessKey, "--env", "AWS_SECRET_ACCESS_KEY=" + secretKey,
		"--env", "RESTIC_PASSWORD=disposable-repository-password",
		"--entrypoint", "/usr/local/bin/restic", testRuntimeImage,
		"-r", c.repository, "-o", "s3.bucket-lookup=path", "--retry-lock", "1m", command,
	}
	output, err := c.h.execNode(ctx, c.h.Manager(), append(run, args...)...)
	if err != nil {
		return restic.Result{}, fmt.Errorf("interrupted restic prune: %w: %s", err, output)
	}
	return restic.Result{Stdout: output}, nil
}

func (a *integrationPruneAlerts) Notify(_ context.Context, alert alerts.Alert) error {
	a.received = append(a.received, alert)
	return nil
}

func TestPruneRetentionAndMoveOverlap(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	h := integrationHarness
	accessKey, secretKey := h.MinIOCredentials()
	output, err := h.outer(ctx, "run", "--rm",
		"--label", testLabel+"=true", "--label", runLabel+"="+h.runID,
		"--network", h.network, curlImage,
		"--fail", "--silent", "--show-error", "--aws-sigv4", "aws:amz:us-east-1:s3",
		"--user", accessKey+":"+secretKey, "-X", "PUT", "http://minio:9000/sbtest-prune")
	if err != nil {
		t.Fatalf("create prune test bucket: %v: %s", err, output)
	}
	client := integrationRestic{h: h, repository: "s3:" + h.MinIOEndpoint() + "/sbtest-prune/repo"}
	if _, err := client.Run(ctx, "init"); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"retention-short", "retention-long", "move-overlap"} {
		if output, err := h.execNode(ctx, h.Manager(), "docker", "volume", "create", name); err != nil {
			t.Fatalf("create %s: %v: %s", name, err, output)
		}
		if output, err := h.execNode(ctx, h.Manager(), "sh", "-c",
			"printf data > \"$1\"", "sh", "/var/lib/docker/volumes/"+name+"/_data/data"); err != nil {
			t.Fatalf("write %s: %v: %s", name, err, output)
		}
	}
	now := time.Now().UTC()
	seed := func(name, node string, created int64, when time.Time, retention config.Retention) {
		t.Helper()
		tags, err := snapshot.BuildTags(snapshot.Metadata{
			Target: "volume:" + name, Node: node, Kind: snapshot.KindBackup,
			VolumeCreated: created, Retention: retention, Consistency: config.ConsistencyCrash,
			Labels: map[string]string{"backup.enable": "true"},
		})
		if err != nil {
			t.Fatal(err)
		}
		source := "/source/volumes/" + name + "/_data"
		run := []string{
			"docker", "run", "--rm", "--pull=never", "--tmpfs", "/tmp",
			"--env", "AWS_ACCESS_KEY_ID=" + accessKey, "--env", "AWS_SECRET_ACCESS_KEY=" + secretKey,
			"--env", "RESTIC_PASSWORD=disposable-repository-password",
			"--volume", name + ":" + source + ":ro", "--entrypoint", "/usr/local/bin/restic", testRuntimeImage,
			"-r", client.repository, "-o", "s3.bucket-lookup=path", "backup",
			"--time", when.Format("2006-01-02 15:04:05"),
		}
		for _, tag := range tags {
			run = append(run, "--tag", tag)
		}
		output, err := h.execNode(ctx, h.Manager(), append(run, source)...)
		if err != nil {
			t.Fatalf("seed %s: %v: %s", name, err, output)
		}
	}
	for day := 3; day >= 0; day-- {
		short, long := config.Retention{Daily: 3}, config.Retention{Daily: 1}
		if day == 0 {
			short, long = long, short
		}
		when := now.Add(-time.Duration(day) * 24 * time.Hour)
		seed("retention-short", "node-a", 1, when, short)
		seed("retention-long", "node-a", 2, when, long)
	}
	seed("move-overlap", "node-a", 3, now.Add(-2*time.Hour), config.Retention{Daily: 7})
	seed("move-overlap", "node-a", 3, now.Add(-time.Hour), config.Retention{Daily: 7})
	seed("move-overlap", "node-b", 4, now, config.Retention{Daily: 7})
	moveSnapshots, err := client.RunJSON(ctx, "snapshots", "--tag", "sb,target=volume:move-overlap,kind=backup", "--json")
	if err != nil || len(moveSnapshots) != 3 {
		t.Fatalf("move overlap fixture has %d snapshots, want 3: %v", len(moveSnapshots), err)
	}

	sink := &integrationPruneAlerts{}
	var logs bytes.Buffer
	service, err := prune.New(config.Config{
		PruneSchedule: "0 5 * * *", SafetyKeep: 30 * 24 * time.Hour,
		CheckDataSubsets: 30, StaleAfter: 36 * time.Hour,
	}, client, sink, logging.New(&logs))
	if err != nil {
		t.Fatal(err)
	}
	verifyInterruptedPruneRerun(t, ctx, h, client)
	analysis, err := service.Run(ctx)
	if err != nil {
		t.Fatalf("run real repository prune: %v: %s", err, logs.String())
	}
	verifyPruneResults(t, ctx, client, analysis, sink, &logs)
}

func verifyInterruptedPruneRerun(t *testing.T, ctx context.Context, h *Harness, client integrationRestic) {
	t.Helper()
	gateway, err := h.outer(ctx, "network", "inspect", "--format", "{{(index .IPAM.Config 0).Gateway}}", h.network)
	if err != nil {
		t.Fatalf("inspect integration gateway: %v: %s", err, gateway)
	}
	listener, err := net.Listen("tcp", net.JoinHostPort(strings.TrimSpace(string(gateway)), "0"))
	if err != nil {
		t.Fatal(err)
	}
	upstream, err := url.Parse(h.MinIOEndpoint())
	if err != nil {
		t.Fatal(err)
	}
	proxy := httputil.NewSingleHostReverseProxy(upstream)
	blocked, release := make(chan struct{}), make(chan struct{})
	var blockOnce, releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	server := &http.Server{
		ReadHeaderTimeout: 5 * time.Second,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.Contains(r.URL.Path, "/index/") || strings.Contains(r.URL.Query().Get("prefix"), "/index/") {
				blockOnce.Do(func() { close(blocked) })
				select {
				case <-release:
				case <-r.Context().Done():
					return
				}
			}
			proxy.ServeHTTP(w, r)
		}),
	}
	go func() { _ = server.Serve(listener) }()
	defer func() {
		unblock()
		_ = server.Close()
	}()
	sink := &integrationPruneAlerts{}
	var logs bytes.Buffer
	wrapped := interruptedPruneRestic{
		integrationRestic: client,
		repository:        "s3:http://" + listener.Addr().String() + strings.TrimPrefix(client.repository, "s3:"+h.MinIOEndpoint()),
		name:              h.runID + "-interrupted-prune",
	}
	service, err := prune.New(config.Config{
		PruneSchedule: "0 5 * * *", SafetyKeep: 30 * 24 * time.Hour,
		CheckDataSubsets: 30, StaleAfter: 36 * time.Hour,
	}, wrapped, sink, logging.New(&logs))
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, runErr := service.Run(ctx)
		done <- runErr
	}()
	select {
	case <-blocked:
	case runErr := <-done:
		t.Fatalf("prune exited before interruption: %v: %s", runErr, logs.String())
	case <-time.After(90 * time.Second):
		t.Fatal("prune did not reach its locked index read")
	}
	if output, err := h.execNode(ctx, h.Manager(), "docker", "kill", "--signal", "TERM", wrapped.name); err != nil {
		t.Fatalf("interrupt prune: %v: %s", err, output)
	}
	unblock()
	select {
	case runErr := <-done:
		if runErr == nil {
			t.Fatalf("interrupted prune reported success: %s", logs.String())
		}
	case <-time.After(90 * time.Second):
		t.Fatal("interrupted prune did not finish")
	}
	if result, err := client.Run(ctx, "check", "--read-data"); err != nil {
		t.Fatalf("repository corrupt after interrupted prune: %v: %s", err, result.Stdout)
	}
}

func verifyPruneResults(
	t *testing.T, ctx context.Context, client integrationRestic, analysis prune.Analysis,
	sink *integrationPruneAlerts, logs *bytes.Buffer,
) {
	t.Helper()
	if len(analysis.Duplicates) != 0 {
		t.Fatalf("one-run move overlap was reported as duplicate: %+v", analysis.Duplicates)
	}
	for _, alert := range sink.received {
		if alert.Event == alerts.TargetDuplicate {
			t.Fatalf("one-run move overlap sent duplicate alert: %+v", alert)
		}
	}
	for name, want := range map[string]int{"retention-short": 1, "retention-long": 3} {
		messages, err := client.RunJSON(ctx, "snapshots", "--tag", "sb,target=volume:"+name+",kind=backup", "--json")
		if err != nil || len(messages) != want {
			t.Errorf("%s retained %d snapshots, want %d: %v (%s)", name, len(messages), want, err, strings.TrimSpace(logs.String()))
		}
	}
}
