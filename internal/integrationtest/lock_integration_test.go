//go:build integration

package integrationtest

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

func verifyBackupWaitsForPrune(
	t *testing.T, ctx context.Context, h *Harness, repository, stackName string,
	runDirect func(...string) string,
) {
	t.Helper()
	gateway, err := h.outer(ctx, "network", "inspect", "--format", "{{(index .IPAM.Config 0).Gateway}}", h.network)
	if err != nil {
		t.Fatalf("inspect integration network gateway: %v: %s", err, gateway)
	}
	listener, err := net.Listen("tcp", net.JoinHostPort(strings.TrimSpace(string(gateway)), "0"))
	if err != nil {
		t.Fatalf("listen on integration network: %v", err)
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

	accessKey, secretKey := h.MinIOCredentials()
	proxiedRepository := "s3:http://" + listener.Addr().String() + strings.TrimPrefix(repository, "s3:"+h.MinIOEndpoint())
	resticArgs := []string{
		"docker", "run", "--rm", "--pull=never", "--tmpfs", "/tmp",
		"--env", "AWS_ACCESS_KEY_ID=" + accessKey, "--env", "AWS_SECRET_ACCESS_KEY=" + secretKey,
		"--env", "RESTIC_PASSWORD=disposable-repository-password",
		"--entrypoint", "/usr/local/bin/restic", testRuntimeImage,
	}
	type result struct {
		output []byte
		err    error
	}
	pruneDone := make(chan result, 1)
	go func() {
		args := append(append([]string(nil), resticArgs...),
			"-r", proxiedRepository, "-o", "s3.bucket-lookup=path", "prune")
		output, err := h.execNode(ctx, h.Manager(), args...)
		pruneDone <- result{output, err}
	}()
	select {
	case <-blocked:
	case result := <-pruneDone:
		t.Fatalf("prune exited before reaching its index: %v: %s", result.err, result.output)
	case <-time.After(60 * time.Second):
		t.Fatal("prune did not reach its index")
	}

	inspectLock := func(args ...string) []byte {
		t.Helper()
		command := append(append([]string(nil), resticArgs...),
			"-r", repository, "-o", "s3.bucket-lookup=path", "--no-lock")
		command = append(command, args...)
		output, err := h.execNode(ctx, h.Manager(), command...)
		if err != nil {
			t.Fatalf("inspect prune lock: %v: %s", err, output)
		}
		return output
	}
	locks := strings.Fields(string(inspectLock("list", "locks")))
	if len(locks) != 1 {
		t.Fatalf("expected one prune lock, got %v", locks)
	}
	var lock struct {
		Exclusive bool `json:"exclusive"`
	}
	if data := inspectLock("cat", "lock", locks[0]); json.Unmarshal(data, &lock) != nil || !lock.Exclusive {
		t.Fatalf("prune lock is not exclusive: %s", data)
	}
	agent, err := h.execNode(ctx, h.Manager(), "docker", "ps", "-q",
		"--filter", "label=com.docker.swarm.service.name="+stackName+"_agent")
	if err != nil || len(strings.Fields(string(agent))) != 1 {
		t.Fatalf("locate scheduled agent: %v: %s", err, agent)
	}
	agentID := strings.TrimSpace(string(agent))
	deadline := time.Now().Add(2 * time.Minute)
	for {
		processes, err := h.execNode(ctx, h.Manager(), "docker", "top", agentID, "-eo", "pid,args")
		if err == nil && strings.Contains(string(processes), "restic") &&
			strings.Contains(string(processes), "/source/volumes/stack-stop-volume/_data") {
			break
		}
		select {
		case result := <-pruneDone:
			t.Fatalf("prune exited while agent should wait: %v: %s", result.err, result.output)
		default:
		}
		if time.Now().After(deadline) {
			logs, _ := h.execNode(ctx, h.Manager(), "docker", "service", "logs", "--tail", "60", stackName+"_agent")
			t.Fatalf("scheduled backup did not wait for prune: %v: %s\n%s", err, processes, logs)
		}
		time.Sleep(time.Second)
	}
	time.Sleep(3 * time.Second)
	processes, err := h.execNode(ctx, h.Manager(), "docker", "top", agentID, "-eo", "pid,args")
	if err != nil || !strings.Contains(string(processes), "/source/volumes/stack-stop-volume/_data") {
		t.Fatalf("backup did not remain blocked while prune held the lock: %v: %s", err, processes)
	}
	logs, err := h.execNode(ctx, h.Manager(), "docker", "logs", agentID)
	if err != nil {
		t.Fatalf("read scheduled agent logs: %v: %s", err, logs)
	}
	var runID string
	for _, line := range strings.Split(string(logs), "\n") {
		if !strings.Contains(line, `msg="backup run started"`) {
			continue
		}
		_, value, ok := strings.Cut(line, `run_id="`)
		if ok {
			runID, _, _ = strings.Cut(value, `"`)
		}
	}
	if runID == "" {
		t.Fatalf("could not identify the waiting backup run: %s", logs)
	}
	var before []json.RawMessage
	data := inspectLock("snapshots", "--tag", "sb,target=volume:stack-stop-volume,kind=backup", "--json")
	if err := json.Unmarshal(data, &before); err != nil {
		t.Fatalf("decode snapshots before releasing prune: %v: %s", err, data)
	}
	unblock()
	select {
	case result := <-pruneDone:
		if result.err != nil {
			t.Fatalf("prune failed after release: %v: %s", result.err, result.output)
		}
	case <-time.After(60 * time.Second):
		t.Fatal("prune did not finish after release")
	}
	deadline = time.Now().Add(2 * time.Minute)
	for {
		snapshots := runDirect("snapshots", "volume:stack-stop-volume")
		logs, err := h.execNode(ctx, h.Manager(), "docker", "logs", agentID)
		if err != nil {
			t.Fatalf("read scheduled agent logs: %v: %s", err, logs)
		}
		completed := false
		for _, line := range strings.Split(string(logs), "\n") {
			if strings.Contains(line, `msg="backup run finished"`) &&
				strings.Contains(line, `run_id="`+runID+`"`) &&
				strings.Contains(line, `succeeded="1"`) && strings.Contains(line, `failed="0"`) {
				completed = true
			}
		}
		if completed && len(strings.Split(strings.TrimSpace(snapshots), "\n")) > len(before)+1 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("scheduled backup %s did not finish after prune: %s\n%s", runID, snapshots, logs)
		}
		time.Sleep(time.Second)
	}
}
