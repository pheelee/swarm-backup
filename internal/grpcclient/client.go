package grpcclient

import (
	"context"
	"errors"
	"fmt"
	"io"
	"runtime"
	"sync"
	"time"

	pb "github.com/pheelee/swarm-backup/internal/gen/swarmbackup/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/keepalive"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	defaultRPCTimeout        = 30 * time.Second
	defaultReconnectInitial  = time.Second
	defaultReconnectMax      = 30 * time.Second
	defaultHeartbeatInterval = 30 * time.Second
)

// Handler is implemented by the agent to supply heartbeats, local volume
// inventories, and execute operations dispatched by the manager.
type Handler interface {
	CollectHeartbeat(context.Context) (*pb.Heartbeat, error)
	CollectInventory(context.Context) (*pb.VolumeInventory, error)
	ExecuteOperation(ctx context.Context, op *pb.DispatchOperation, reportProgress func(phase, message string)) *pb.OperationResult
}

type Config struct {
	Address          string
	Token            string
	NodeID           string
	Hostname         string
	Arch             string
	AgentVersion     string
	RPCTimeout       time.Duration
	ReconnectInitial time.Duration
	ReconnectMax     time.Duration
	DialOptions      []grpc.DialOption
	OnHeartbeat      func()
	OnDisconnect     func(error)
}

type Client struct {
	cfg     Config
	conn    *grpc.ClientConn
	rpc     pb.ControlServiceClient
	handler Handler

	streamMu    sync.Mutex
	activeSend  chan *pb.ConnectRequest
	opMu        sync.Mutex
	opCancels   map[string]context.CancelFunc
	inventoryCh chan struct{}
}

func Dial(cfg Config, handler Handler) (*Client, error) {
	if cfg.Address == "" {
		return nil, errors.New("manager gRPC address is required")
	}
	if cfg.Token == "" {
		return nil, errors.New("manager gRPC token is required")
	}
	if cfg.NodeID == "" || cfg.Hostname == "" {
		return nil, errors.New("agent node ID and hostname are required")
	}
	if cfg.Arch == "" {
		cfg.Arch = runtime.GOARCH
	}
	if cfg.RPCTimeout <= 0 {
		cfg.RPCTimeout = defaultRPCTimeout
	}
	if cfg.ReconnectInitial <= 0 {
		cfg.ReconnectInitial = defaultReconnectInitial
	}
	if cfg.ReconnectMax < cfg.ReconnectInitial {
		cfg.ReconnectMax = defaultReconnectMax
	}

	opts := []grpc.DialOption{
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithPerRPCCredentials(bearerCredentials{token: cfg.Token}),
		grpc.WithKeepaliveParams(keepalive.ClientParameters{
			Time:                30 * time.Second,
			Timeout:             10 * time.Second,
			PermitWithoutStream: true,
		}),
	}
	opts = append(opts, cfg.DialOptions...)

	conn, err := grpc.NewClient(cfg.Address, opts...)
	if err != nil {
		return nil, fmt.Errorf("create manager gRPC client: %w", err)
	}
	return &Client{
		cfg:         cfg,
		conn:        conn,
		rpc:         pb.NewControlServiceClient(conn),
		handler:     handler,
		opCancels:   make(map[string]context.CancelFunc),
		inventoryCh: make(chan struct{}, 1),
	}, nil
}

func (c *Client) Close() error {
	if c.conn == nil {
		return nil
	}
	return c.conn.Close()
}

// TriggerInventoryPush schedules an immediate VolumeInventory push on the
// active control stream if connected.
func (c *Client) TriggerInventoryPush() {
	select {
	case c.inventoryCh <- struct{}{}:
	default:
	}
}

// Run maintains the outbound bidirectional control stream, reconnecting with
// bounded exponential backoff until ctx is cancelled.
func (c *Client) Run(ctx context.Context) error {
	if c.handler == nil {
		return errors.New("agent gRPC handler is required")
	}
	backoff := c.cfg.ReconnectInitial
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		connectedAt := time.Now()
		err := c.runSession(ctx)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if c.cfg.OnDisconnect != nil && err != nil {
			c.cfg.OnDisconnect(err)
		}
		if time.Since(connectedAt) > 2*c.cfg.ReconnectInitial {
			backoff = c.cfg.ReconnectInitial
		}
		timer := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
		backoff *= 2
		if backoff > c.cfg.ReconnectMax {
			backoff = c.cfg.ReconnectMax
		}
	}
}

func (c *Client) runSession(ctx context.Context) error {
	sessionCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	stream, err := c.rpc.Connect(sessionCtx)
	if err != nil {
		return err
	}

	if err := stream.Send(&pb.ConnectRequest{
		Payload: &pb.ConnectRequest_Register{
			Register: &pb.RegisterRequest{
				NodeId:       c.cfg.NodeID,
				Hostname:     c.cfg.Hostname,
				Arch:         c.cfg.Arch,
				AgentVersion: c.cfg.AgentVersion,
			},
		},
	}); err != nil {
		return err
	}

	first, err := stream.Recv()
	if err != nil {
		return err
	}
	ack := first.GetRegisterAck()
	if ack == nil {
		return errors.New("expected RegisterAck as first manager message")
	}
	interval := time.Duration(ack.GetHeartbeatIntervalSeconds()) * time.Second
	if interval <= 0 {
		interval = defaultHeartbeatInterval
	}

	sendCh := make(chan *pb.ConnectRequest, 32)
	c.setActiveSend(sendCh)
	defer c.clearActiveSend(sendCh)

	sendErrCh := make(chan error, 1)
	go func() {
		for {
			select {
			case <-sessionCtx.Done():
				sendErrCh <- nil
				return
			case msg := <-sendCh:
				if err := stream.Send(msg); err != nil {
					sendErrCh <- err
					return
				}
			}
		}
	}()

	// Push initial inventory right after registration.
	c.pushInventory(sessionCtx, sendCh)
	if c.cfg.OnHeartbeat != nil {
		c.cfg.OnHeartbeat()
	}

	// Periodic heartbeat + inventory loop.
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-sessionCtx.Done():
				return
			case <-c.inventoryCh:
				c.pushInventory(sessionCtx, sendCh)
			case <-ticker.C:
				c.pushHeartbeat(sessionCtx, sendCh)
				c.pushInventory(sessionCtx, sendCh)
				if c.cfg.OnHeartbeat != nil {
					c.cfg.OnHeartbeat()
				}
			}
		}
	}()

	var recvErr error
	for {
		msg, err := stream.Recv()
		if err != nil {
			if !errors.Is(err, io.EOF) {
				recvErr = err
			}
			break
		}
		c.handleManagerMessage(sessionCtx, sendCh, msg)
	}

	cancel()
	sendErr := <-sendErrCh
	if recvErr != nil {
		return recvErr
	}
	return sendErr
}

func (c *Client) handleManagerMessage(ctx context.Context, sendCh chan *pb.ConnectRequest, msg *pb.ConnectResponse) {
	switch payload := msg.GetPayload().(type) {
	case *pb.ConnectResponse_RequestInventory:
		go c.pushInventory(ctx, sendCh)
	case *pb.ConnectResponse_DispatchOperation:
		op := payload.DispatchOperation
		if op == nil || op.GetOperationId() == "" {
			return
		}
		opCtx, cancel := context.WithCancel(ctx)
		c.registerOpCancel(op.GetOperationId(), cancel)
		go func() {
			defer c.unregisterOpCancel(op.GetOperationId())
			defer cancel()
			reportProgress := func(phase, message string) {
				c.enqueue(opCtx, sendCh, &pb.ConnectRequest{
					Payload: &pb.ConnectRequest_OperationProgress{
						OperationProgress: &pb.OperationProgress{
							OperationId: op.GetOperationId(),
							Phase:       phase,
							Message:     message,
							Timestamp:   timestamppb.Now(),
						},
					},
				})
			}
			result := c.handler.ExecuteOperation(opCtx, op, reportProgress)
			if result == nil {
				result = &pb.OperationResult{
					OperationId: op.GetOperationId(),
					Status:      pb.OperationStatus_OPERATION_STATUS_FAILED,
					ErrorCode:   "INTERNAL_ERROR",
					ErrorClass:  pb.ErrorClass_ERROR_CLASS_PERMANENT,
					Message:     "operation handler returned nil result",
				}
			}
			result.OperationId = op.GetOperationId()
			c.enqueue(ctx, sendCh, &pb.ConnectRequest{
				Payload: &pb.ConnectRequest_OperationResult{
					OperationResult: result,
				},
			})
		}()
	case *pb.ConnectResponse_CancelOperation:
		c.cancelOp(payload.CancelOperation.GetOperationId())
	}
}

func (c *Client) pushHeartbeat(ctx context.Context, sendCh chan *pb.ConnectRequest) {
	hb, err := c.handler.CollectHeartbeat(ctx)
	if err != nil || hb == nil {
		return
	}
	if hb.SentAt == nil {
		hb.SentAt = timestamppb.Now()
	}
	c.enqueue(ctx, sendCh, &pb.ConnectRequest{
		Payload: &pb.ConnectRequest_Heartbeat{Heartbeat: hb},
	})
}

func (c *Client) pushInventory(ctx context.Context, sendCh chan *pb.ConnectRequest) {
	inv, err := c.handler.CollectInventory(ctx)
	if err != nil || inv == nil {
		return
	}
	if inv.ObservedAt == nil {
		inv.ObservedAt = timestamppb.Now()
	}
	c.enqueue(ctx, sendCh, &pb.ConnectRequest{
		Payload: &pb.ConnectRequest_VolumeInventory{VolumeInventory: inv},
	})
}

func (c *Client) enqueue(ctx context.Context, sendCh chan *pb.ConnectRequest, msg *pb.ConnectRequest) {
	select {
	case sendCh <- msg:
	case <-ctx.Done():
	}
}

func (c *Client) setActiveSend(ch chan *pb.ConnectRequest) {
	c.streamMu.Lock()
	c.activeSend = ch
	c.streamMu.Unlock()
}

func (c *Client) clearActiveSend(ch chan *pb.ConnectRequest) {
	c.streamMu.Lock()
	if c.activeSend == ch {
		c.activeSend = nil
	}
	c.streamMu.Unlock()
}

func (c *Client) registerOpCancel(id string, cancel context.CancelFunc) {
	c.opMu.Lock()
	c.opCancels[id] = cancel
	c.opMu.Unlock()
}

func (c *Client) unregisterOpCancel(id string) {
	c.opMu.Lock()
	delete(c.opCancels, id)
	c.opMu.Unlock()
}

func (c *Client) cancelOp(id string) {
	c.opMu.Lock()
	cancel := c.opCancels[id]
	c.opMu.Unlock()
	if cancel != nil {
		cancel()
	}
}
