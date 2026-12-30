package grpcserver

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"sort"
	"sync"
	"time"

	pb "github.com/pheelee/swarm-backup/internal/gen/swarmbackup/v1"
	"github.com/pheelee/swarm-backup/internal/manager"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/keepalive"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	defaultHeartbeatInterval = 30 * time.Second
	defaultLivenessTimeout   = 90 * time.Second
	defaultMaxOperations     = 200
	defaultSendQueueSize     = 32
)

var (
	ErrAgentOffline      = errors.New("agent is offline or not connected")
	ErrOperationNotFound = errors.New("operation not found")
)

// QuiesceBackend is satisfied by *manager.Quiescer.
type QuiesceBackend interface {
	Acquire(context.Context, manager.QuiesceRequest) (manager.Lease, error)
	Renew(string) (manager.Lease, error)
	Release(context.Context, string, error) error
}

type Options struct {
	HeartbeatInterval time.Duration
	LivenessTimeout   time.Duration
	MaxOperations     int
	Now               func() time.Time
}

type AgentSnapshot struct {
	NodeID              string
	Hostname            string
	Arch                string
	AgentVersion        string
	Online              bool
	ConnectedAt         time.Time
	LastHeartbeat       time.Time
	DockerHealthy       bool
	LastScheduledRun    *pb.ScheduledRunSummary
	InventoryObservedAt time.Time
	Volumes             []*pb.LocalVolume
}

type OperationProgressEntry struct {
	Phase     string
	Message   string
	Timestamp time.Time
}

type OperationRecord struct {
	ID         string
	RequestID  string
	NodeID     string
	Hostname   string
	Status     string
	StartedAt  time.Time
	FinishedAt time.Time
	Progress   []OperationProgressEntry
	Result     *pb.OperationResult
}

type agentConn struct {
	nodeID              string
	hostname            string
	arch                string
	agentVersion        string
	connected           bool
	connectedAt         time.Time
	lastHeartbeat       time.Time
	dockerHealthy       bool
	lastScheduledRun    *pb.ScheduledRunSummary
	inventoryObservedAt time.Time
	volumes             []*pb.LocalVolume
	sendCh              chan *pb.ConnectResponse
	cancel              context.CancelFunc
}

type trackedOperation struct {
	record OperationRecord
	done   chan struct{}
}

type Server struct {
	pb.UnimplementedControlServiceServer

	quiesce           QuiesceBackend
	heartbeatInterval time.Duration
	livenessTimeout   time.Duration
	maxOperations     int
	now               func() time.Time

	mu      sync.RWMutex
	agents  map[string]*agentConn
	ops     map[string]*trackedOperation
	opOrder []string
}

func NewServer(quiesce QuiesceBackend, opts Options) *Server {
	heartbeat := opts.HeartbeatInterval
	if heartbeat <= 0 {
		heartbeat = defaultHeartbeatInterval
	}
	liveness := opts.LivenessTimeout
	if liveness <= 0 {
		liveness = defaultLivenessTimeout
	}
	maxOps := opts.MaxOperations
	if maxOps <= 0 {
		maxOps = defaultMaxOperations
	}
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	return &Server{
		quiesce:           quiesce,
		heartbeatInterval: heartbeat,
		livenessTimeout:   liveness,
		maxOperations:     maxOps,
		now:               now,
		agents:            make(map[string]*agentConn),
		ops:               make(map[string]*trackedOperation),
	}
}

// NewGRPCServer constructs an authenticated gRPC server with keepalive settings
// and registers the ControlService implementation.
func NewGRPCServer(token string, srv *Server) (*grpc.Server, error) {
	if token == "" {
		return nil, errors.New("manager gRPC token is required")
	}
	if srv == nil {
		return nil, errors.New("control service implementation is required")
	}
	grpcSrv := grpc.NewServer(
		grpc.UnaryInterceptor(unaryAuthInterceptor(token)),
		grpc.StreamInterceptor(streamAuthInterceptor(token)),
		grpc.KeepaliveParams(keepalive.ServerParameters{
			Time:    30 * time.Second,
			Timeout: 10 * time.Second,
		}),
		grpc.KeepaliveEnforcementPolicy(keepalive.EnforcementPolicy{
			MinTime:             10 * time.Second,
			PermitWithoutStream: true,
		}),
	)
	pb.RegisterControlServiceServer(grpcSrv, srv)
	return grpcSrv, nil
}

func (s *Server) Connect(stream grpc.BidiStreamingServer[pb.ConnectRequest, pb.ConnectResponse]) error {
	first, err := stream.Recv()
	if err != nil {
		if errors.Is(err, io.EOF) {
			return nil
		}
		return err
	}
	reg := first.GetRegister()
	if reg == nil || reg.GetNodeId() == "" || reg.GetHostname() == "" {
		return status.Error(codes.InvalidArgument, "first stream message must register node_id and hostname")
	}

	streamCtx, cancel := context.WithCancel(stream.Context())
	defer cancel()

	conn := &agentConn{
		nodeID:        reg.GetNodeId(),
		hostname:      reg.GetHostname(),
		arch:          reg.GetArch(),
		agentVersion:  reg.GetAgentVersion(),
		connected:     true,
		connectedAt:   s.now().UTC(),
		lastHeartbeat: s.now().UTC(),
		dockerHealthy: true,
		sendCh:        make(chan *pb.ConnectResponse, defaultSendQueueSize),
		cancel:        cancel,
	}

	s.registerConn(conn)
	defer s.disconnectConn(conn)

	ack := &pb.ConnectResponse{
		Payload: &pb.ConnectResponse_RegisterAck{
			RegisterAck: &pb.RegisterAck{
				HeartbeatIntervalSeconds: int32(s.heartbeatInterval / time.Second),
			},
		},
	}
	if err := stream.Send(ack); err != nil {
		return err
	}

	sendErrCh := make(chan error, 1)
	go func() {
		for {
			select {
			case <-streamCtx.Done():
				sendErrCh <- nil
				return
			case msg, ok := <-conn.sendCh:
				if !ok {
					sendErrCh <- nil
					return
				}
				if err := stream.Send(msg); err != nil {
					sendErrCh <- err
					return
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
		s.handleAgentMessage(conn, msg)
	}

	cancel()
	sendErr := <-sendErrCh
	if recvErr != nil {
		return recvErr
	}
	return sendErr
}

func (s *Server) registerConn(conn *agentConn) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if previous, ok := s.agents[conn.nodeID]; ok && previous != conn {
		if previous.cancel != nil {
			previous.cancel()
		}
		conn.volumes = cloneVolumes(previous.volumes)
		conn.inventoryObservedAt = previous.inventoryObservedAt
		conn.lastScheduledRun = cloneScheduledRun(previous.lastScheduledRun)
	}
	s.agents[conn.nodeID] = conn
}

func (s *Server) disconnectConn(conn *agentConn) {
	s.mu.Lock()
	defer s.mu.Unlock()
	current, ok := s.agents[conn.nodeID]
	if !ok || current != conn {
		return
	}
	current.connected = false
	current.cancel = nil
	now := s.now().UTC()
	for _, op := range s.ops {
		if op.record.NodeID == conn.nodeID && op.record.Status == "running" {
			op.record.Status = "failed"
			op.record.FinishedAt = now
			op.record.Result = &pb.OperationResult{
				OperationId: op.record.ID,
				Status:      pb.OperationStatus_OPERATION_STATUS_FAILED,
				ErrorCode:   "AGENT_DISCONNECTED",
				ErrorClass:  pb.ErrorClass_ERROR_CLASS_TRANSIENT,
				Message:     "agent disconnected while operation was running",
			}
			close(op.done)
		}
	}
}

func (s *Server) handleAgentMessage(conn *agentConn, msg *pb.ConnectRequest) {
	now := s.now().UTC()
	switch payload := msg.GetPayload().(type) {
	case *pb.ConnectRequest_Heartbeat:
		hb := payload.Heartbeat
		s.mu.Lock()
		if current := s.agents[conn.nodeID]; current == conn {
			current.lastHeartbeat = now
			current.dockerHealthy = hb.GetDockerHealthy()
			if hb.GetLastScheduledRun() != nil {
				current.lastScheduledRun = cloneScheduledRun(hb.GetLastScheduledRun())
			}
		}
		s.mu.Unlock()
	case *pb.ConnectRequest_VolumeInventory:
		inv := payload.VolumeInventory
		observed := now
		if inv.GetObservedAt() != nil {
			observed = inv.GetObservedAt().AsTime().UTC()
		}
		s.mu.Lock()
		if current := s.agents[conn.nodeID]; current == conn {
			current.lastHeartbeat = now
			current.inventoryObservedAt = observed
			current.volumes = cloneVolumes(inv.GetVolumes())
		}
		s.mu.Unlock()
	case *pb.ConnectRequest_OperationProgress:
		prog := payload.OperationProgress
		ts := now
		if prog.GetTimestamp() != nil {
			ts = prog.GetTimestamp().AsTime().UTC()
		}
		s.mu.Lock()
		if op, ok := s.ops[prog.GetOperationId()]; ok && op.record.Status == "running" {
			op.record.Progress = append(op.record.Progress, OperationProgressEntry{
				Phase:     prog.GetPhase(),
				Message:   prog.GetMessage(),
				Timestamp: ts,
			})
		}
		s.mu.Unlock()
	case *pb.ConnectRequest_OperationResult:
		res := payload.OperationResult
		s.mu.Lock()
		if op, ok := s.ops[res.GetOperationId()]; ok && op.record.Status == "running" {
			op.record.Status = operationStatusString(res.GetStatus())
			op.record.FinishedAt = now
			op.record.Result = proto.Clone(res).(*pb.OperationResult)
			close(op.done)
		}
		s.mu.Unlock()
	}
}

func (s *Server) AcquireLease(ctx context.Context, req *pb.AcquireLeaseRequest) (*pb.AcquireLeaseResponse, error) {
	if s.quiesce == nil {
		return nil, status.Error(codes.Unavailable, "quiesce coordinator is unavailable")
	}
	purpose, err := protoPurposeToString(req.GetPurpose())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	lease, err := s.quiesce.Acquire(ctx, manager.QuiesceRequest{
		Target:      req.GetTarget(),
		NodeID:      req.GetNodeId(),
		Purpose:     purpose,
		Consistency: req.GetConsistency(),
		RequestID:   req.GetRequestId(),
	})
	if err != nil {
		return nil, mapQuiesceError(err)
	}
	ttlSeconds := int32(time.Until(lease.ExpiresAt).Seconds())
	if ttlSeconds < 1 {
		ttlSeconds = int32(lease.ExpiresAt.Sub(s.now()).Seconds())
	}
	if ttlSeconds < 1 {
		ttlSeconds = 1
	}
	services := make([]*pb.LeasedService, 0, len(lease.Services))
	for _, id := range lease.Services {
		services = append(services, &pb.LeasedService{Id: id})
	}
	return &pb.AcquireLeaseResponse{
		LeaseId:    lease.ID,
		TtlSeconds: ttlSeconds,
		MaxUntil:   timestamppb.New(lease.MaxUntil.UTC()),
		Services:   services,
	}, nil
}

func (s *Server) RenewLease(_ context.Context, req *pb.RenewLeaseRequest) (*pb.RenewLeaseResponse, error) {
	if s.quiesce == nil {
		return nil, status.Error(codes.Unavailable, "quiesce coordinator is unavailable")
	}
	if req.GetLeaseId() == "" {
		return nil, status.Error(codes.InvalidArgument, "lease_id is required")
	}
	lease, err := s.quiesce.Renew(req.GetLeaseId())
	if err != nil {
		return nil, mapQuiesceError(err)
	}
	ttlSeconds := int32(lease.ExpiresAt.Sub(s.now()).Seconds())
	if ttlSeconds < 1 {
		ttlSeconds = 1
	}
	return &pb.RenewLeaseResponse{
		TtlSeconds: ttlSeconds,
		ExpiresAt:  timestamppb.New(lease.ExpiresAt.UTC()),
	}, nil
}

func (s *Server) ReleaseLease(ctx context.Context, req *pb.ReleaseLeaseRequest) (*pb.ReleaseLeaseResponse, error) {
	if s.quiesce == nil {
		return nil, status.Error(codes.Unavailable, "quiesce coordinator is unavailable")
	}
	if req.GetLeaseId() == "" {
		return nil, status.Error(codes.InvalidArgument, "lease_id is required")
	}
	var opErr error
	if req.GetResult() == pb.LeaseReleaseResult_LEASE_RELEASE_RESULT_FAILED {
		msg := req.GetMessage()
		if msg == "" {
			msg = "operation failed during quiesce lease"
		}
		opErr = errors.New(msg)
	}
	if err := s.quiesce.Release(ctx, req.GetLeaseId(), opErr); err != nil {
		return nil, mapQuiesceError(err)
	}
	return &pb.ReleaseLeaseResponse{Released: true}, nil
}

func (s *Server) Agents() []AgentSnapshot {
	s.mu.RLock()
	defer s.mu.RUnlock()
	now := s.now().UTC()
	out := make([]AgentSnapshot, 0, len(s.agents))
	for _, a := range s.agents {
		out = append(out, s.snapshotLocked(a, now))
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Hostname != out[j].Hostname {
			return out[i].Hostname < out[j].Hostname
		}
		return out[i].NodeID < out[j].NodeID
	})
	return out
}

func (s *Server) AgentByNode(node string) (AgentSnapshot, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	a := s.findAgentLocked(node)
	if a == nil {
		return AgentSnapshot{}, false
	}
	return s.snapshotLocked(a, s.now().UTC()), true
}

func (s *Server) VolumesForNode(node string) ([]*pb.LocalVolume, time.Time, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	a := s.findAgentLocked(node)
	if a == nil {
		return nil, time.Time{}, false
	}
	return cloneVolumes(a.volumes), a.inventoryObservedAt, true
}

func (s *Server) RequestInventory(node, reason string) error {
	s.mu.RLock()
	a := s.findAgentLocked(node)
	now := s.now().UTC()
	if a == nil || !s.isOnlineLocked(a, now) {
		s.mu.RUnlock()
		return fmt.Errorf("%w: %s", ErrAgentOffline, node)
	}
	sendCh := a.sendCh
	s.mu.RUnlock()

	msg := &pb.ConnectResponse{
		Payload: &pb.ConnectResponse_RequestInventory{
			RequestInventory: &pb.RequestInventory{Reason: reason},
		},
	}
	select {
	case sendCh <- msg:
		return nil
	default:
		return errors.New("agent outbound message queue is full")
	}
}

func (s *Server) Dispatch(ctx context.Context, node string, spec *pb.DispatchOperation) (OperationRecord, error) {
	if spec == nil {
		return OperationRecord{}, errors.New("dispatch operation spec is required")
	}
	opCopy := proto.Clone(spec).(*pb.DispatchOperation)
	if opCopy.GetOperationId() == "" {
		opCopy.OperationId = newOperationID()
	}
	if opCopy.GetRequestId() == "" {
		opCopy.RequestId = opCopy.GetOperationId()
	}

	s.mu.Lock()
	a := s.findAgentLocked(node)
	now := s.now().UTC()
	if a == nil || !s.isOnlineLocked(a, now) {
		s.mu.Unlock()
		return OperationRecord{}, fmt.Errorf("%w: %s", ErrAgentOffline, node)
	}
	tracked := &trackedOperation{
		record: OperationRecord{
			ID:        opCopy.GetOperationId(),
			RequestID: opCopy.GetRequestId(),
			NodeID:    a.nodeID,
			Hostname:  a.hostname,
			Status:    "running",
			StartedAt: now,
		},
		done: make(chan struct{}),
	}
	s.ops[tracked.record.ID] = tracked
	s.opOrder = append(s.opOrder, tracked.record.ID)
	s.pruneOperationsLocked()
	sendCh := a.sendCh
	snapshot := cloneOperationRecord(tracked.record)
	s.mu.Unlock()

	msg := &pb.ConnectResponse{
		Payload: &pb.ConnectResponse_DispatchOperation{
			DispatchOperation: opCopy,
		},
	}
	select {
	case sendCh <- msg:
		return snapshot, nil
	case <-ctx.Done():
		s.failOperation(tracked.record.ID, "CANCELLED", pb.OperationStatus_OPERATION_STATUS_CANCELLED, ctx.Err().Error())
		return OperationRecord{}, ctx.Err()
	}
}

func (s *Server) WaitOperation(ctx context.Context, operationID string) (OperationRecord, error) {
	s.mu.RLock()
	op, ok := s.ops[operationID]
	s.mu.RUnlock()
	if !ok {
		return OperationRecord{}, fmt.Errorf("%w: %s", ErrOperationNotFound, operationID)
	}
	select {
	case <-op.done:
		s.mu.RLock()
		defer s.mu.RUnlock()
		return cloneOperationRecord(op.record), nil
	case <-ctx.Done():
		return OperationRecord{}, ctx.Err()
	}
}

func (s *Server) CancelOperation(ctx context.Context, operationID, reason string) error {
	s.mu.RLock()
	op, ok := s.ops[operationID]
	if !ok {
		s.mu.RUnlock()
		return fmt.Errorf("%w: %s", ErrOperationNotFound, operationID)
	}
	a := s.agents[op.record.NodeID]
	now := s.now().UTC()
	if a == nil || !s.isOnlineLocked(a, now) {
		s.mu.RUnlock()
		return fmt.Errorf("%w: %s", ErrAgentOffline, op.record.NodeID)
	}
	sendCh := a.sendCh
	s.mu.RUnlock()

	msg := &pb.ConnectResponse{
		Payload: &pb.ConnectResponse_CancelOperation{
			CancelOperation: &pb.CancelOperation{
				OperationId: operationID,
				Reason:      reason,
			},
		},
	}
	select {
	case sendCh <- msg:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *Server) GetOperation(operationID string) (OperationRecord, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	op, ok := s.ops[operationID]
	if !ok {
		return OperationRecord{}, false
	}
	return cloneOperationRecord(op.record), true
}

func (s *Server) failOperation(id, code string, st pb.OperationStatus, message string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	op, ok := s.ops[id]
	if !ok || op.record.Status != "running" {
		return
	}
	op.record.Status = operationStatusString(st)
	op.record.FinishedAt = s.now().UTC()
	op.record.Result = &pb.OperationResult{
		OperationId: id,
		Status:      st,
		ErrorCode:   code,
		ErrorClass:  pb.ErrorClass_ERROR_CLASS_TRANSIENT,
		Message:     message,
	}
	close(op.done)
}

func (s *Server) pruneOperationsLocked() {
	for len(s.opOrder) > s.maxOperations {
		oldest := s.opOrder[0]
		if op, ok := s.ops[oldest]; ok && op.record.Status == "running" {
			break
		}
		delete(s.ops, oldest)
		s.opOrder = s.opOrder[1:]
	}
}

func (s *Server) findAgentLocked(node string) *agentConn {
	if a, ok := s.agents[node]; ok {
		return a
	}
	for _, a := range s.agents {
		if a.hostname == node {
			return a
		}
	}
	return nil
}

func (s *Server) isOnlineLocked(a *agentConn, now time.Time) bool {
	return a.connected && now.Sub(a.lastHeartbeat) <= s.livenessTimeout
}

func (s *Server) snapshotLocked(a *agentConn, now time.Time) AgentSnapshot {
	return AgentSnapshot{
		NodeID:              a.nodeID,
		Hostname:            a.hostname,
		Arch:                a.arch,
		AgentVersion:        a.agentVersion,
		Online:              s.isOnlineLocked(a, now),
		ConnectedAt:         a.connectedAt,
		LastHeartbeat:       a.lastHeartbeat,
		DockerHealthy:       a.dockerHealthy,
		LastScheduledRun:    cloneScheduledRun(a.lastScheduledRun),
		InventoryObservedAt: a.inventoryObservedAt,
		Volumes:             cloneVolumes(a.volumes),
	}
}

func protoPurposeToString(purpose pb.LeasePurpose) (string, error) {
	switch purpose {
	case pb.LeasePurpose_LEASE_PURPOSE_BACKUP:
		return "backup", nil
	case pb.LeasePurpose_LEASE_PURPOSE_RESTORE:
		return "restore", nil
	case pb.LeasePurpose_LEASE_PURPOSE_RELABEL:
		return "relabel", nil
	default:
		return "", errors.New("unsupported lease purpose")
	}
}

func mapQuiesceError(err error) error {
	switch {
	case errors.Is(err, manager.ErrTargetBusy):
		return status.Error(codes.AlreadyExists, err.Error())
	case errors.Is(err, manager.ErrLimitReached):
		return status.Error(codes.ResourceExhausted, err.Error())
	case errors.Is(err, manager.ErrLeaseNotFound), errors.Is(err, manager.ErrLeaseExpired):
		return status.Error(codes.NotFound, err.Error())
	case errors.Is(err, manager.ErrOwnedService):
		return status.Error(codes.PermissionDenied, err.Error())
	case errors.Is(err, manager.ErrRequestConflict):
		return status.Error(codes.FailedPrecondition, err.Error())
	default:
		return status.Error(codes.InvalidArgument, err.Error())
	}
}

func operationStatusString(st pb.OperationStatus) string {
	switch st {
	case pb.OperationStatus_OPERATION_STATUS_COMPLETED:
		return "completed"
	case pb.OperationStatus_OPERATION_STATUS_CANCELLED:
		return "cancelled"
	case pb.OperationStatus_OPERATION_STATUS_REFUSED:
		return "refused"
	default:
		return "failed"
	}
}

func newOperationID() string {
	var raw [12]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return fmt.Sprintf("op-%d", time.Now().UnixNano())
	}
	return "op-" + hex.EncodeToString(raw[:])
}

func cloneVolumes(volumes []*pb.LocalVolume) []*pb.LocalVolume {
	if len(volumes) == 0 {
		return nil
	}
	out := make([]*pb.LocalVolume, len(volumes))
	for i, v := range volumes {
		out[i] = proto.Clone(v).(*pb.LocalVolume)
	}
	return out
}

func cloneScheduledRun(summary *pb.ScheduledRunSummary) *pb.ScheduledRunSummary {
	if summary == nil {
		return nil
	}
	return proto.Clone(summary).(*pb.ScheduledRunSummary)
}

func cloneOperationRecord(rec OperationRecord) OperationRecord {
	out := rec
	if len(rec.Progress) > 0 {
		out.Progress = append([]OperationProgressEntry(nil), rec.Progress...)
	}
	if rec.Result != nil {
		out.Result = proto.Clone(rec.Result).(*pb.OperationResult)
	}
	return out
}
