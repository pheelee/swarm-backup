package agent

import (
	"context"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/pheelee/swarm-backup/internal/grpcclient"
	"github.com/pheelee/swarm-backup/internal/grpcserver"
	"github.com/pheelee/swarm-backup/internal/manager"
	"google.golang.org/grpc"
	"google.golang.org/grpc/test/bufconn"
)

type fakeGRPCQuiesceBackend struct {
	mu     sync.Mutex
	leases *manager.LeaseManager
}

func (f *fakeGRPCQuiesceBackend) Acquire(_ context.Context, req manager.QuiesceRequest) (manager.Lease, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := req.Validate(); err != nil {
		return manager.Lease{}, err
	}
	lease, err := f.leases.Acquire(req.Target, req.NodeID, req.Purpose, req.RequestID)
	if err != nil {
		return manager.Lease{}, err
	}
	_, _ = f.leases.AttachServices(lease.ID, []string{"svc-app"})
	lease.Services = []string{"svc-app"}
	return lease, nil
}

func (f *fakeGRPCQuiesceBackend) Renew(id string) (manager.Lease, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.leases.Renew(id)
}

func (f *fakeGRPCQuiesceBackend) Release(_ context.Context, id string, _ error) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	_ = f.leases.Release(id)
	return nil
}

func TestGRPCQuiescerAcquiresRenewsAndFailsClosedOnLostLease(t *testing.T) {
	lm, err := manager.NewLeaseManager(manager.DefaultLeaseConfig())
	if err != nil {
		t.Fatal(err)
	}
	backend := &fakeGRPCQuiesceBackend{leases: lm}
	srv := grpcserver.NewServer(backend, grpcserver.Options{})
	lis := bufconn.Listen(1024 * 1024)
	grpcSrv, err := grpcserver.NewGRPCServer("test-token", srv)
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = grpcSrv.Serve(lis) }()
	defer func() {
		grpcSrv.Stop()
		_ = lis.Close()
	}()

	client, err := grpcclient.Dial(grpcclient.Config{
		Address:  "passthrough:///bufnet",
		Token:    "test-token",
		NodeID:   "node-1",
		Hostname: "worker-1",
		DialOptions: []grpc.DialOption{
			grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
				return lis.DialContext(ctx)
			}),
		},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = client.Close() }()

	quiescer, err := NewGRPCQuiescer(client)
	if err != nil {
		t.Fatal(err)
	}
	quiescer.renewInterval = 20 * time.Millisecond

	lease, err := quiescer.Acquire(context.Background(), "volume:db", "node-1")
	if err != nil {
		t.Fatal(err)
	}
	if len(lease.Services()) != 1 || lease.Services()[0] != "svc-app" {
		t.Fatalf("unexpected lease metadata: services=%v", lease.Services())
	}

	// Simulate manager losing the lease -> context cancels and Err() is populated.
	gl := lease.(*grpcLease)
	_ = backend.Release(context.Background(), gl.ID(), nil)
	select {
	case <-lease.Context().Done():
	case <-time.After(2 * time.Second):
		t.Fatal("lease context did not cancel after renewal failure")
	}
	if lease.Err() == nil {
		t.Fatal("expected non-nil lease Err()")
	}
	if err := lease.Release(context.Background(), nil); err != nil {
		t.Fatalf("Release() = %v", err)
	}
}
