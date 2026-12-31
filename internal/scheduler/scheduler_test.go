package scheduler

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Sleep(ctx context.Context, duration time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	c.mu.Lock()
	c.now = c.now.Add(duration)
	c.mu.Unlock()
	return nil
}

func TestSchedulerUsesCronAndDeterministicBoundedNodeJitter(t *testing.T) {
	clock := &fakeClock{now: time.Date(2026, 12, 11, 1, 0, 0, 0, time.UTC)}
	first, err := New("0 2 * * *", "node-1", time.Hour, clock)
	if err != nil {
		t.Fatal(err)
	}
	second, err := New("0 2 * * *", "node-1", time.Hour, clock)
	if err != nil {
		t.Fatal(err)
	}
	if first.Jitter() != second.Jitter() || first.Jitter() < 0 || first.Jitter() >= time.Hour {
		t.Fatalf("jitter is not deterministic and bounded: %s, %s", first.Jitter(), second.Jitter())
	}
	next := first.NextAfter(clock.Now())
	expected := time.Date(2026, 12, 11, 2, 0, 0, 0, time.UTC).Add(first.Jitter())
	if !next.Equal(expected) {
		t.Fatalf("NextAfter() = %s, want %s", next, expected)
	}
}

func TestWaitNextUsesInjectedClock(t *testing.T) {
	clock := &fakeClock{now: time.Date(2026, 12, 11, 1, 59, 0, 0, time.UTC)}
	scheduler, err := New("0 2 * * *", "node", 0, clock)
	if err != nil {
		t.Fatal(err)
	}
	next, err := scheduler.WaitNext(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := time.Date(2026, 12, 11, 2, 0, 0, 0, time.UTC)
	if !next.Equal(want) || !clock.Now().Equal(want) {
		t.Fatalf("WaitNext() = %s at clock %s, want %s", next, clock.Now(), want)
	}
}

func TestRunGuardPreventsOverlappingRuns(t *testing.T) {
	guard := &RunGuard{}
	started := make(chan struct{})
	release := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		_, err := guard.TryRun(context.Background(), func(context.Context) error {
			close(started)
			<-release
			return nil
		})
		done <- err
	}()
	<-started
	if ran, err := guard.TryRun(context.Background(), func(context.Context) error {
		t.Fatal("overlapping callback ran")
		return nil
	}); err != nil || ran {
		t.Fatalf("overlapping TryRun() = %t, %v; want false, nil", ran, err)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if ran, err := guard.TryRun(context.Background(), func(context.Context) error { return nil }); err != nil || !ran {
		t.Fatalf("TryRun() after release = %t, %v; want true, nil", ran, err)
	}
}

func TestSchedulerRunAllowsNilHeartbeat(t *testing.T) {
	clock := &fakeClock{now: time.Date(2026, 12, 30, 4, 59, 0, 0, time.UTC)}
	s, err := New("0 5 * * *", "manager", 0, clock)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	runs := 0
	err = s.Run(ctx, &RunGuard{}, nil, func(context.Context) error {
		runs++
		cancel()
		return nil
	}, func(err error) error {
		return err
	}, func() error {
		return nil
	})
	if err != nil {
		t.Fatalf("Run() with nil heartbeat returned error: %v", err)
	}
	if runs != 1 {
		t.Fatalf("Run() executed %d times, want 1", runs)
	}
}

func TestHeartbeatIsFreshForTwiceInterval(t *testing.T) {
	clock := &fakeClock{now: time.Date(2026, 12, 11, 1, 0, 0, 0, time.UTC)}
	heartbeat, err := NewHeartbeat(filepath.Join(t.TempDir(), "heartbeat"), time.Minute, clock)
	if err != nil {
		t.Fatal(err)
	}
	if err := heartbeat.Touch(); err != nil {
		t.Fatal(err)
	}
	if healthy, err := heartbeat.Healthy(); err != nil || !healthy {
		t.Fatalf("Healthy() = %t, %v; want fresh", healthy, err)
	}
	clock.mu.Lock()
	clock.now = clock.now.Add(2*time.Minute + time.Nanosecond)
	clock.mu.Unlock()
	if healthy, err := heartbeat.Healthy(); err != nil || healthy {
		t.Fatalf("Healthy() = %t, %v; want stale", healthy, err)
	}
}

func TestHeartbeatReportsMissingOrMalformedFiles(t *testing.T) {
	path := filepath.Join(t.TempDir(), "heartbeat")
	heartbeat, err := NewHeartbeat(path, time.Minute, &fakeClock{now: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := heartbeat.Healthy(); err == nil {
		t.Fatal("Healthy() accepted a missing heartbeat file")
	}
	if err := os.WriteFile(path, []byte("not-a-timestamp"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := heartbeat.Healthy(); err == nil {
		t.Fatal("Healthy() accepted malformed heartbeat data")
	}
}

func TestSchedulerStopsCleanlyWhenContextIsCancelled(t *testing.T) {
	clock := &blockingClock{now: time.Date(2026, 12, 11, 1, 0, 0, 0, time.UTC)}
	scheduler, err := New("0 2 * * *", "node", 0, clock)
	if err != nil {
		t.Fatal(err)
	}
	heartbeat, err := NewHeartbeat(filepath.Join(t.TempDir(), "heartbeat"), time.Minute, clock)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	result := make(chan error, 1)
	go func() {
		result <- scheduler.Run(ctx, &RunGuard{}, heartbeat,
			func(context.Context) error { return nil },
			func(error) error { return nil },
			func() error { return nil },
		)
	}()
	cancel()
	if err := <-result; err != nil {
		t.Fatalf("Run() returned error on cancellation: %v", err)
	}
}

type blockingClock struct {
	now time.Time
}

func (c *blockingClock) Now() time.Time {
	return c.now
}

func (*blockingClock) Sleep(ctx context.Context, _ time.Duration) error {
	<-ctx.Done()
	return ctx.Err()
}
