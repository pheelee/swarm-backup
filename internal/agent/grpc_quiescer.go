package agent

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"sync"
	"time"

	pb "github.com/pheelee/swarm-backup/internal/gen/swarmbackup/v1"
	"github.com/pheelee/swarm-backup/internal/grpcclient"
)

// GRPCQuiescer adapts *grpcclient.Client to the agent.Quiescer interface
// (and supports restore/relabel purposes) with automatic 30 s lease renewal
// and fail-closed context cancellation when renewal fails (R7.4, R7.6).
type GRPCQuiescer struct {
	client        *grpcclient.Client
	renewInterval time.Duration
}

func NewGRPCQuiescer(client *grpcclient.Client) (*GRPCQuiescer, error) {
	if client == nil {
		return nil, errors.New("gRPC client is required for quiescing")
	}
	return &GRPCQuiescer{
		client:        client,
		renewInterval: defaultManagerRenewInterval,
	}, nil
}

func (q *GRPCQuiescer) Acquire(ctx context.Context, target, nodeID string) (Lease, error) {
	return q.AcquireForPurpose(ctx, target, nodeID, pb.LeasePurpose_LEASE_PURPOSE_BACKUP, "stop")
}

func (q *GRPCQuiescer) AcquireForPurpose(
	ctx context.Context,
	target, nodeID string,
	purpose pb.LeasePurpose,
	consistency string,
) (Lease, error) {
	reqID, err := newGRPCRequestID()
	if err != nil {
		return nil, err
	}
	resp, err := q.client.AcquireLease(ctx, &pb.AcquireLeaseRequest{
		Target:      target,
		NodeId:      nodeID,
		Purpose:     purpose,
		Consistency: consistency,
		RequestId:   reqID,
	})
	if err != nil {
		return nil, err
	}
	serviceIDs := make([]string, 0, len(resp.GetServices()))
	for _, svc := range resp.GetServices() {
		if svc.GetId() != "" {
			serviceIDs = append(serviceIDs, svc.GetId())
		}
	}

	leaseCtx, cancel := context.WithCancelCause(ctx)
	interval := q.renewInterval
	if ttl := time.Duration(resp.GetTtlSeconds()) * time.Second; ttl > 0 && ttl/3 < interval {
		interval = ttl / 3
		if interval < 10*time.Millisecond {
			interval = 10 * time.Millisecond
		}
	}

	gl := &grpcLease{
		id:         resp.GetLeaseId(),
		serviceIDs: serviceIDs,
		client:     q.client,
		ctx:        leaseCtx,
		cancel:     cancel,
	}
	gl.stopRenew = q.client.StartLeaseRenewal(leaseCtx, gl.id, interval, func(renewErr error) {
		gl.setRenewalError(renewErr)
		cancel(renewErr)
	})
	return gl, nil
}

type grpcLease struct {
	id         string
	serviceIDs []string
	client     *grpcclient.Client
	ctx        context.Context
	cancel     context.CancelCauseFunc
	stopRenew  func()

	mu       sync.Mutex
	renewErr error
	released bool
}

func (l *grpcLease) ID() string {
	return l.id
}

func (l *grpcLease) Services() []string {
	return append([]string(nil), l.serviceIDs...)
}

func (l *grpcLease) Context() context.Context {
	return l.ctx
}

func (l *grpcLease) Err() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.renewErr
}

func (l *grpcLease) setRenewalError(err error) {
	l.mu.Lock()
	if l.renewErr == nil {
		l.renewErr = err
	}
	l.mu.Unlock()
}

func (l *grpcLease) Release(ctx context.Context, runErr error) error {
	l.mu.Lock()
	if l.released {
		l.mu.Unlock()
		return nil
	}
	l.released = true
	l.mu.Unlock()

	if l.stopRenew != nil {
		l.stopRenew()
	}
	l.cancel(nil)

	ok := runErr == nil
	msg := ""
	if runErr != nil {
		msg = runErr.Error()
	}
	return l.client.ReleaseLease(ctx, l.id, ok, msg)
}

func newGRPCRequestID() (string, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", fmt.Errorf("generate gRPC lease request ID: %w", err)
	}
	return hex.EncodeToString(raw[:]), nil
}
