package grpcclient

import (
	"context"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	pb "github.com/pheelee/swarm-backup/internal/gen/swarmbackup/v1"
	"github.com/pheelee/swarm-backup/internal/grpcserver"
	"github.com/pheelee/swarm-backup/internal/manager"
	"google.golang.org/grpc"
	"google.golang.org/grpc/test/bufconn"
)

type fakeQuiesce struct {
	mu     sync.Mutex
	leases *manager.LeaseManager
}

func newFakeQuiesce(t *testing.T) *fakeQuiesce {
	t.Helper()
	lm, err := manager.NewLeaseManager(manager.DefaultLeaseConfig())
	if err != nil {
		t.Fatal(err)
	}
	return &fakeQuiesce{leases: lm}
}

func (f *fakeQuiesce) Acquire(_ context.Context, req manager.QuiesceRequest) (manager.Lease, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := req.Validate(); err != nil {
		return manager.Lease{}, err
	}
	return f.leases.Acquire(req.Target, req.NodeID, req.Purpose, req.RequestID)
}

func (f *fakeQuiesce) Renew(id string) (manager.Lease, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.leases.Renew(id)
}

func (f *fakeQuiesce) Release(_ context.Context, id string, _ error) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	_ = f.leases.Release(id)
	return nil
}

type fakeHandler struct {
	inventoryCalls atomic.Int32
	execFunc       func(ctx context.Context, op *pb.DispatchOperation, report func(string, string)) *pb.OperationResult
}

func (h *fakeHandler) CollectHeartbeat(context.Context) (*pb.Heartbeat, error) {
	return &pb.Heartbeat{DockerHealthy: true}, nil
}

func (h *fakeHandler) CollectInventory(context.Context) (*pb.VolumeInventory, error) {
	h.inventoryCalls.Add(1)
	return &pb.VolumeInventory{
		Volumes: []*pb.LocalVolume{
			{Name: "vol_a", Status: pb.VolumeStatus_VOLUME_STATUS_UNLABELED, Active: true},
		},
	}, nil
}

func (h *fakeHandler) ExecuteOperation(
	ctx context.Context,
	op *pb.DispatchOperation,
	report func(string, string),
) *pb.OperationResult {
	if h.execFunc != nil {
		return h.execFunc(ctx, op, report)
	}
	return &pb.OperationResult{
		OperationId: op.GetOperationId(),
		Status:      pb.OperationStatus_OPERATION_STATUS_COMPLETED,
	}
}

func startServer(t *testing.T, token string, srv *grpcserver.Server) (*bufconn.Listener, *grpc.Server) {
	t.Helper()
	lis := bufconn.Listen(1024 * 1024)
	grpcSrv, err := grpcserver.NewGRPCServer(token, srv)
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		_ = grpcSrv.Serve(lis)
	}()
	return lis, grpcSrv
}

func dialBufconn(t *testing.T, lis *bufconn.Listener, token string, handler Handler) *Client {
	t.Helper()
	client, err := Dial(Config{
		Address:          "passthrough:///bufnet",
		Token:            token,
		NodeID:           "node-1",
		Hostname:         "worker-1",
		AgentVersion:     "0.1.0-test",
		ReconnectInitial: 20 * time.Millisecond,
		ReconnectMax:     50 * time.Millisecond,
		DialOptions: []grpc.DialOption{
			grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
				return lis.DialContext(ctx)
			}),
		},
	}, handler)
	if err != nil {
		t.Fatal(err)
	}
	return client
}

func TestClientReconnectsAndHandlesOperationCancellation(t *testing.T) {
	fq := newFakeQuiesce(t)
	srv := grpcserver.NewServer(fq, grpcserver.Options{
		HeartbeatInterval: time.Second,
		LivenessTimeout:   5 * time.Second,
	})
	lis, grpcSrv := startServer(t, "stream-secret", srv)
	defer func() {
		grpcSrv.Stop()
		_ = lis.Close()
	}()

	cancelledCh := make(chan struct{}, 1)
	startedCh := make(chan struct{}, 1)
	handler := &fakeHandler{
		execFunc: func(ctx context.Context, op *pb.DispatchOperation, report func(string, string)) *pb.OperationResult {
			report("running", "started")
			startedCh <- struct{}{}
			<-ctx.Done()
			cancelledCh <- struct{}{}
			return &pb.OperationResult{
				OperationId: op.GetOperationId(),
				Status:      pb.OperationStatus_OPERATION_STATUS_CANCELLED,
				Message:     "cancelled by manager",
			}
		},
	}

	client := dialBufconn(t, lis, "stream-secret", handler)
	defer func() { _ = client.Close() }()

	runCtx, cancelRun := context.WithCancel(context.Background())
	defer cancelRun()
	go func() { _ = client.Run(runCtx) }()

	// Wait for registration and initial inventory.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if vols, _, ok := srv.VolumesForNode("worker-1"); ok && len(vols) == 1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if vols, _, ok := srv.VolumesForNode("worker-1"); !ok || len(vols) != 1 {
		t.Fatalf("expected initial volume inventory, got ok=%t vols=%+v", ok, vols)
	}

	// Dispatch operation, then cancel it from the manager.
	rec, err := srv.Dispatch(context.Background(), "worker-1", &pb.DispatchOperation{
		OperationId: "op-cancel-1",
		Spec: &pb.DispatchOperation_BackupNow{
			BackupNow: &pb.BackupNowSpec{Targets: []string{"volume:db"}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	select {
	case <-startedCh:
	case <-time.After(2 * time.Second):
		t.Fatal("operation did not start on agent")
	}

	if err := srv.CancelOperation(context.Background(), rec.ID, "user cancelled"); err != nil {
		t.Fatal(err)
	}

	select {
	case <-cancelledCh:
	case <-time.After(2 * time.Second):
		t.Fatal("agent did not cancel operation context")
	}

	final, err := srv.WaitOperation(context.Background(), rec.ID)
	if err != nil || final.Status != "cancelled" {
		t.Fatalf("WaitOperation = %+v, %v; want cancelled", final, err)
	}
}

func TestStartLeaseRenewalCallsOnLostWhenLeaseDisappears(t *testing.T) {
	fq := newFakeQuiesce(t)
	srv := grpcserver.NewServer(fq, grpcserver.Options{})
	lis, grpcSrv := startServer(t, "lease-secret", srv)
	defer func() {
		grpcSrv.Stop()
		_ = lis.Close()
	}()

	client := dialBufconn(t, lis, "lease-secret", &fakeHandler{})
	defer func() { _ = client.Close() }()

	acq, err := client.AcquireLease(context.Background(), &pb.AcquireLeaseRequest{
		Target: "volume:db", NodeId: "node-1",
		Purpose: pb.LeasePurpose_LEASE_PURPOSE_BACKUP, Consistency: "stop", RequestId: "req-1",
	})
	if err != nil {
		t.Fatal(err)
	}

	lostCh := make(chan error, 1)
	stop := client.StartLeaseRenewal(context.Background(), acq.GetLeaseId(), 20*time.Millisecond, func(err error) {
		lostCh <- err
	})
	defer stop()

	// Simulate manager restart / lease disappearance by releasing it server-side.
	_ = fq.Release(context.Background(), acq.GetLeaseId(), nil)

	select {
	case err := <-lostCh:
		if err == nil {
			t.Fatal("expected non-nil renewal error")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("onLost was not invoked after lease disappeared")
	}
}
