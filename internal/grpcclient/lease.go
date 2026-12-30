package grpcclient

import (
	"context"
	"errors"
	"sync"
	"time"

	pb "github.com/pheelee/swarm-backup/internal/gen/swarmbackup/v1"
)

const defaultLeaseRenewInterval = 30 * time.Second

func (c *Client) AcquireLease(ctx context.Context, req *pb.AcquireLeaseRequest) (*pb.AcquireLeaseResponse, error) {
	callCtx, cancel := context.WithTimeout(ctx, c.cfg.RPCTimeout)
	defer cancel()
	return c.rpc.AcquireLease(callCtx, req)
}

func (c *Client) RenewLease(ctx context.Context, leaseID string) (*pb.RenewLeaseResponse, error) {
	if leaseID == "" {
		return nil, errors.New("lease ID is required")
	}
	callCtx, cancel := context.WithTimeout(ctx, c.cfg.RPCTimeout)
	defer cancel()
	return c.rpc.RenewLease(callCtx, &pb.RenewLeaseRequest{LeaseId: leaseID})
}

func (c *Client) ReleaseLease(ctx context.Context, leaseID string, ok bool, message string) error {
	if leaseID == "" {
		return nil
	}
	result := pb.LeaseReleaseResult_LEASE_RELEASE_RESULT_OK
	if !ok {
		result = pb.LeaseReleaseResult_LEASE_RELEASE_RESULT_FAILED
	}
	callCtx, cancel := context.WithTimeout(ctx, c.cfg.RPCTimeout)
	defer cancel()
	_, err := c.rpc.ReleaseLease(callCtx, &pb.ReleaseLeaseRequest{
		LeaseId: leaseID,
		Result:  result,
		Message: message,
	})
	return err
}

// StartLeaseRenewal runs a periodic RenewLease loop until stop is called or
// ctx is cancelled. If renewal fails, onLost is invoked immediately so the
// caller can abort the in-flight operation (fail closed).
func (c *Client) StartLeaseRenewal(
	ctx context.Context,
	leaseID string,
	interval time.Duration,
	onLost func(error),
) func() {
	if interval <= 0 {
		interval = defaultLeaseRenewInterval
	}
	renewCtx, cancel := context.WithCancel(ctx)
	var once sync.Once
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-renewCtx.Done():
				return
			case <-ticker.C:
				if _, err := c.RenewLease(renewCtx, leaseID); err != nil {
					if renewCtx.Err() != nil {
						return
					}
					if onLost != nil {
						onLost(err)
					}
					return
				}
			}
		}
	}()
	return func() {
		once.Do(func() {
			cancel()
			<-done
		})
	}
}
