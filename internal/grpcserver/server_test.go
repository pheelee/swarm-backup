package grpcserver

import (
	"context"
	"errors"
	"net"
	"sync"
	"testing"
	"time"

	pb "github.com/pheelee/swarm-backup/internal/gen/swarmbackup/v1"
	"github.com/pheelee/swarm-backup/internal/manager"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/types/known/timestamppb"
)

type fakeQuiesce struct {
	mu          sync.Mutex
	leases      *manager.LeaseManager
	acquireErr  error
	releasedErr error
}

func newFakeQuiesce(t *testing.T, now func() time.Time) *fakeQuiesce {
	t.Helper()
	lm, err := manager.NewLeaseManager(manager.LeaseConfig{
		TTL:           90 * time.Second,
		MaxDuration:   4 * time.Hour,
		MaxConcurrent: 2,
		Now:           now,
	})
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
	if f.acquireErr != nil {
		return manager.Lease{}, f.acquireErr
	}
	lease, err := f.leases.Acquire(req.Target, req.NodeID, req.Purpose, req.RequestID)
	if err != nil {
		return manager.Lease{}, err
	}
	_, _ = f.leases.AttachServices(lease.ID, []string{"svc-1"})
	lease.Services = []string{"svc-1"}
	return lease, nil
}

func (f *fakeQuiesce) Renew(id string) (manager.Lease, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.leases.Renew(id)
}

func (f *fakeQuiesce) Release(_ context.Context, id string, opErr error) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.releasedErr = opErr
	_ = f.leases.Release(id)
	return nil
}

func startTestGRPCServer(t *testing.T, token string, srv *Server) (pb.ControlServiceClient, func()) {
	t.Helper()
	lis := bufconn.Listen(1024 * 1024)
	grpcSrv, err := NewGRPCServer(token, srv)
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		_ = grpcSrv.Serve(lis)
	}()

	conn, err := grpc.NewClient(
		"passthrough:///bufnet",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return lis.DialContext(ctx)
		}),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	if err != nil {
		grpcSrv.Stop()
		t.Fatal(err)
	}
	cleanup := func() {
		_ = conn.Close()
		grpcSrv.Stop()
		_ = lis.Close()
	}
	return pb.NewControlServiceClient(conn), cleanup
}

func authCtx(token string) context.Context {
	return metadata.NewOutgoingContext(context.Background(), metadata.Pairs("authorization", "Bearer "+token))
}

func TestAuthRejectsMissingAndInvalidBearerTokens(t *testing.T) {
	now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	srv := NewServer(newFakeQuiesce(t, func() time.Time { return now }), Options{Now: func() time.Time { return now }})
	client, cleanup := startTestGRPCServer(t, "top-secret-token", srv)
	defer cleanup()

	// Missing token on unary RPC.
	if _, err := client.RenewLease(context.Background(), &pb.RenewLeaseRequest{LeaseId: "l1"}); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("unary missing token code = %v, want Unauthenticated", status.Code(err))
	}
	// Wrong token on unary RPC.
	if _, err := client.RenewLease(authCtx("wrong-token"), &pb.RenewLeaseRequest{LeaseId: "l1"}); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("unary wrong token code = %v, want Unauthenticated", status.Code(err))
	}
	// Missing token on Connect stream.
	stream, err := client.Connect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := stream.Recv(); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("stream missing token code = %v, want Unauthenticated", status.Code(err))
	}
}

func TestConnectRegistrationHeartbeatLivenessInventoryAndDispatch(t *testing.T) {
	var clockMu sync.Mutex
	now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		clockMu.Unlock()
	}

	srv := NewServer(newFakeQuiesce(t, clock), Options{
		HeartbeatInterval: 30 * time.Second,
		LivenessTimeout:   90 * time.Second,
		Now:               clock,
	})
	client, cleanup := startTestGRPCServer(t, "secret-token", srv)
	defer cleanup()

	// Offline dispatch refused immediately.
	if _, err := srv.Dispatch(context.Background(), "worker-1", &pb.DispatchOperation{}); !errors.Is(err, ErrAgentOffline) {
		t.Fatalf("Dispatch(offline) = %v, want ErrAgentOffline", err)
	}

	stream, err := client.Connect(authCtx("secret-token"))
	if err != nil {
		t.Fatal(err)
	}
	if err := stream.Send(&pb.ConnectRequest{
		Payload: &pb.ConnectRequest_Register{
			Register: &pb.RegisterRequest{
				NodeId: "node-1", Hostname: "worker-1", Arch: "arm64", AgentVersion: "0.1.0",
			},
		},
	}); err != nil {
		t.Fatal(err)
	}
	ack, err := stream.Recv()
	if err != nil || ack.GetRegisterAck().GetHeartbeatIntervalSeconds() != 30 {
		t.Fatalf("RegisterAck = %+v, %v", ack, err)
	}

	// Send inventory including an unlabeled local volume.
	if err := stream.Send(&pb.ConnectRequest{
		Payload: &pb.ConnectRequest_VolumeInventory{
			VolumeInventory: &pb.VolumeInventory{
				ObservedAt: timestamppb.New(clock()),
				Volumes: []*pb.LocalVolume{
					{Name: "app_data", Status: pb.VolumeStatus_VOLUME_STATUS_UNLABELED, Active: true, RunningContainers: 1},
				},
			},
		},
	}); err != nil {
		t.Fatal(err)
	}

	// Wait briefly for server goroutine to process inventory.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if vols, _, ok := srv.VolumesForNode("worker-1"); ok && len(vols) == 1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	vols, _, ok := srv.VolumesForNode("worker-1")
	if !ok || len(vols) != 1 || vols[0].GetName() != "app_data" || vols[0].GetStatus() != pb.VolumeStatus_VOLUME_STATUS_UNLABELED {
		t.Fatalf("VolumesForNode = %+v, ok=%t", vols, ok)
	}

	// Dispatch an operation and stream progress + result back.
	rec, err := srv.Dispatch(context.Background(), "worker-1", &pb.DispatchOperation{
		OperationId: "op-relabel-1",
		RequestId:   "req-1",
		Spec: &pb.DispatchOperation_Relabel{
			Relabel: &pb.RelabelSpec{VolumeName: "app_data", Quiesce: true},
		},
	})
	if err != nil || rec.Status != "running" {
		t.Fatalf("Dispatch = %+v, %v", rec, err)
	}
	msg, err := stream.Recv()
	if err != nil || msg.GetDispatchOperation().GetOperationId() != "op-relabel-1" {
		t.Fatalf("stream.Recv(dispatch) = %+v, %v", msg, err)
	}

	// Test CancelOperation delivery.
	if err := srv.CancelOperation(context.Background(), "op-relabel-1", "operator cancelled"); err != nil {
		t.Fatal(err)
	}
	cancelMsg, err := stream.Recv()
	if err != nil || cancelMsg.GetCancelOperation().GetOperationId() != "op-relabel-1" {
		t.Fatalf("stream.Recv(cancel) = %+v, %v", cancelMsg, err)
	}

	if err := stream.Send(&pb.ConnectRequest{
		Payload: &pb.ConnectRequest_OperationProgress{
			OperationProgress: &pb.OperationProgress{
				OperationId: "op-relabel-1", Phase: "backup", Message: "backing up volume",
			},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := stream.Send(&pb.ConnectRequest{
		Payload: &pb.ConnectRequest_OperationResult{
			OperationResult: &pb.OperationResult{
				OperationId: "op-relabel-1",
				Status:      pb.OperationStatus_OPERATION_STATUS_COMPLETED,
				Detail: &pb.OperationResult_Relabel{
					Relabel: &pb.RelabelResult{
						VolumeName: "app_data", ConfirmedSnapshotId: "abcdef12", Verified: true,
					},
				},
			},
		},
	}); err != nil {
		t.Fatal(err)
	}

	final, err := srv.WaitOperation(context.Background(), "op-relabel-1")
	if err != nil || final.Status != "completed" || final.Result.GetRelabel().GetConfirmedSnapshotId() != "abcdef12" {
		t.Fatalf("WaitOperation = %+v, %v", final, err)
	}

	// Advance clock past liveness timeout -> agent appears offline.
	advance(2 * time.Minute)
	snap, ok := srv.AgentByNode("node-1")
	if !ok || snap.Online {
		t.Fatalf("AgentByNode after liveness expiry = %+v, ok=%t; want offline", snap, ok)
	}
}

func TestUnaryLeaseRPCsAcquireRenewAndRelease(t *testing.T) {
	now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	fq := newFakeQuiesce(t, func() time.Time { return now })
	srv := NewServer(fq, Options{Now: func() time.Time { return now }})
	client, cleanup := startTestGRPCServer(t, "lease-token", srv)
	defer cleanup()

	ctx := authCtx("lease-token")
	acquired, err := client.AcquireLease(ctx, &pb.AcquireLeaseRequest{
		Target: "volume:db", NodeId: "node-1",
		Purpose: pb.LeasePurpose_LEASE_PURPOSE_RELABEL, RequestId: "req-1",
	})
	if err != nil || acquired.GetLeaseId() == "" || len(acquired.GetServices()) != 1 {
		t.Fatalf("AcquireLease = %+v, %v", acquired, err)
	}

	// Duplicate target lease -> AlreadyExists.
	if _, err := client.AcquireLease(ctx, &pb.AcquireLeaseRequest{
		Target: "volume:db", NodeId: "node-1",
		Purpose: pb.LeasePurpose_LEASE_PURPOSE_RELABEL, RequestId: "req-2",
	}); status.Code(err) != codes.AlreadyExists {
		t.Fatalf("duplicate AcquireLease code = %v, want AlreadyExists", status.Code(err))
	}

	renewed, err := client.RenewLease(ctx, &pb.RenewLeaseRequest{LeaseId: acquired.GetLeaseId()})
	if err != nil || renewed.GetTtlSeconds() < 1 {
		t.Fatalf("RenewLease = %+v, %v", renewed, err)
	}

	released, err := client.ReleaseLease(ctx, &pb.ReleaseLeaseRequest{
		LeaseId: acquired.GetLeaseId(),
		Result:  pb.LeaseReleaseResult_LEASE_RELEASE_RESULT_FAILED,
		Message: "backup failed",
	})
	if err != nil || !released.GetReleased() {
		t.Fatalf("ReleaseLease = %+v, %v", released, err)
	}
	if fq.releasedErr == nil || fq.releasedErr.Error() != "backup failed" {
		t.Fatalf("releasedErr = %v, want 'backup failed'", fq.releasedErr)
	}
}
