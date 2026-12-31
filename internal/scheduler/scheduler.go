package scheduler

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/robfig/cron/v3"
)

type Clock interface {
	Now() time.Time
	Sleep(context.Context, time.Duration) error
}

const (
	DefaultHeartbeatPath     = "/tmp/swarm-backup-heartbeat"
	DefaultHeartbeatInterval = 30 * time.Second
)

type realClock struct{}

func (realClock) Now() time.Time {
	return time.Now()
}

func (realClock) Sleep(ctx context.Context, duration time.Duration) error {
	timer := time.NewTimer(duration)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

type Scheduler struct {
	schedule cron.Schedule
	offset   time.Duration
	clock    Clock
}

func New(expression, nodeID string, jitterWindow time.Duration, clock Clock) (*Scheduler, error) {
	if nodeID == "" {
		return nil, errors.New("node ID is required for scheduler jitter")
	}
	if jitterWindow < 0 {
		return nil, errors.New("jitter window must not be negative")
	}
	parser := cron.NewParser(cron.Minute | cron.Hour | cron.Dom | cron.Month | cron.Dow)
	schedule, err := parser.Parse(expression)
	if err != nil {
		return nil, fmt.Errorf("invalid cron schedule: %w", err)
	}
	if clock == nil {
		clock = realClock{}
	}
	return &Scheduler{
		schedule: schedule,
		offset:   nodeOffset(nodeID, jitterWindow),
		clock:    clock,
	}, nil
}

func (s *Scheduler) Jitter() time.Duration {
	return s.offset
}

func (s *Scheduler) NextAfter(after time.Time) time.Time {
	return s.schedule.Next(after).Add(s.offset)
}

func (s *Scheduler) WaitNext(ctx context.Context) (time.Time, error) {
	now := s.clock.Now()
	next := s.NextAfter(now)
	if err := s.clock.Sleep(ctx, next.Sub(now)); err != nil {
		return time.Time{}, err
	}
	return next, nil
}

func (s *Scheduler) Run(
	ctx context.Context,
	guard *RunGuard,
	heartbeat *Heartbeat,
	run func(context.Context) error,
	onError func(error) error,
	onSkip func() error,
) error {
	if ctx == nil || s == nil || guard == nil || run == nil || onSkip == nil {
		return errors.New("scheduler, run guard, callbacks, and context are required")
	}
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	heartbeatErrors := make(chan error, 1)
	if heartbeat != nil {
		go func() {
			if err := heartbeat.Run(runCtx); err != nil {
				heartbeatErrors <- err
				cancel()
			}
		}()
	}
	for {
		_, err := s.WaitNext(runCtx)
		if err != nil {
			select {
			case heartbeatErr := <-heartbeatErrors:
				return heartbeatErr
			default:
				if ctx.Err() != nil && errors.Is(err, context.Canceled) {
					return nil
				}
				return err
			}
		}
		started, err := guard.TryRun(runCtx, run)
		if !started && err == nil {
			if err := onSkip(); err != nil {
				return err
			}
		}
		if err != nil {
			if onError == nil {
				return err
			}
			if logErr := onError(err); logErr != nil {
				return logErr
			}
		}
	}
}

func nodeOffset(nodeID string, window time.Duration) time.Duration {
	if window == 0 {
		return 0
	}
	hash := sha256.Sum256([]byte(nodeID))
	value := binary.BigEndian.Uint64(hash[:8])
	return time.Duration(value % uint64(window))
}

type RunGuard struct {
	running atomic.Bool
}

func (g *RunGuard) TryRun(ctx context.Context, run func(context.Context) error) (bool, error) {
	if g == nil {
		return false, errors.New("run guard is nil")
	}
	if run == nil {
		return false, errors.New("run callback is nil")
	}
	if !g.running.CompareAndSwap(false, true) {
		return false, nil
	}
	defer g.running.Store(false)
	return true, run(ctx)
}

type Heartbeat struct {
	path     string
	interval time.Duration
	clock    Clock
}

func NewHeartbeat(path string, interval time.Duration, clock Clock) (*Heartbeat, error) {
	if path == "" {
		return nil, errors.New("heartbeat path is required")
	}
	if interval <= 0 {
		return nil, errors.New("heartbeat interval must be positive")
	}
	if clock == nil {
		clock = realClock{}
	}
	return &Heartbeat{path: path, interval: interval, clock: clock}, nil
}

func CheckHeartbeat(path string, interval time.Duration) error {
	heartbeat, err := NewHeartbeat(path, interval, nil)
	if err != nil {
		return err
	}
	healthy, err := heartbeat.Healthy()
	if err != nil {
		return err
	}
	if !healthy {
		return errors.New("scheduler heartbeat is stale")
	}
	return nil
}

func (h *Heartbeat) Touch() error {
	if h == nil {
		return errors.New("heartbeat is nil")
	}
	value := strconv.FormatInt(h.clock.Now().UTC().UnixNano(), 10)
	if err := os.WriteFile(h.path, []byte(value), 0o600); err != nil {
		return fmt.Errorf("write scheduler heartbeat: %w", err)
	}
	return nil
}

func (h *Heartbeat) Healthy() (bool, error) {
	if h == nil {
		return false, errors.New("heartbeat is nil")
	}
	data, err := os.ReadFile(h.path)
	if err != nil {
		return false, fmt.Errorf("read scheduler heartbeat: %w", err)
	}
	timestamp, err := strconv.ParseInt(string(data), 10, 64)
	if err != nil {
		return false, fmt.Errorf("parse scheduler heartbeat: %w", err)
	}
	age := h.clock.Now().Sub(time.Unix(0, timestamp))
	return age >= 0 && age <= 2*h.interval, nil
}

func (h *Heartbeat) Run(ctx context.Context) error {
	if h == nil {
		return errors.New("heartbeat is nil")
	}
	for {
		if err := h.Touch(); err != nil {
			return err
		}
		if err := h.clock.Sleep(ctx, h.interval); err != nil {
			if errors.Is(err, context.Canceled) {
				return nil
			}
			return err
		}
	}
}
