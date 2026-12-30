package manager

import (
	"errors"
	"fmt"
	"reflect"
	"sync"
	"testing"
	"time"
)

func TestLeaseAcquireIdempotencyTargetLockAndGlobalLimit(t *testing.T) {
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	manager := newTestLeaseManager(t, &now, 30*time.Second, time.Minute, 1)
	first, err := manager.Acquire("volume:db", "node-1", "backup", "request-1")
	if err != nil {
		t.Fatal(err)
	}
	retry, err := manager.Acquire("volume:db", "node-1", "backup", "request-1")
	if err != nil || retry.ID != first.ID {
		t.Fatalf("idempotent acquire = %+v, %v; want lease %q", retry, err, first.ID)
	}
	if _, err := manager.Acquire("volume:db", "node-1", "backup", "request-2"); !errors.Is(err, ErrTargetBusy) {
		t.Fatalf("same-target acquire error = %v, want %v", err, ErrTargetBusy)
	}
	if _, err := manager.Acquire("volume:cache", "node-1", "backup", "request-3"); !errors.Is(err, ErrLimitReached) {
		t.Fatalf("over-limit acquire error = %v, want %v", err, ErrLimitReached)
	}
	if _, err := manager.Acquire("volume:db", "node-2", "backup", "request-1"); !errors.Is(err, ErrRequestConflict) {
		t.Fatalf("reused request ID error = %v, want %v", err, ErrRequestConflict)
	}
	result := manager.Release(first.ID)
	if result.AlreadyReleased || result.Lease.ID != first.ID {
		t.Fatalf("release result = %+v", result)
	}
	if again := manager.Release(first.ID); !again.AlreadyReleased {
		t.Fatalf("second release = %+v, want idempotent result", again)
	}
	if _, err := manager.Acquire("volume:db", "node-1", "backup", "request-1"); !errors.Is(err, ErrLeaseExpired) {
		t.Fatalf("replayed completed request error = %v, want %v", err, ErrLeaseExpired)
	}
	if _, err := manager.Acquire("volume:cache", "node-1", "backup", "request-4"); err != nil {
		t.Fatalf("acquire after release = %v", err)
	}
}

func TestConcurrentAcquireSerializesPerTarget(t *testing.T) {
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	manager := newTestLeaseManager(t, &now, 30*time.Second, time.Minute, 10)
	const callers = 20
	var wait sync.WaitGroup
	var mu sync.Mutex
	successes := 0
	busy := 0
	unexpected := make([]error, 0)
	for i := range callers {
		wait.Add(1)
		go func(i int) {
			defer wait.Done()
			_, err := manager.Acquire("volume:db", "node-1", "backup", fmt.Sprintf("request-%d", i))
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil:
				successes++
			case errors.Is(err, ErrTargetBusy):
				busy++
			default:
				unexpected = append(unexpected, err)
			}
		}(i)
	}
	wait.Wait()
	if successes != 1 || busy != callers-1 || len(unexpected) != 0 {
		t.Fatalf("concurrent acquire results: successes=%d busy=%d unexpected=%v",
			successes, busy, unexpected)
	}
}

func TestLeaseRenewHonorsTTLAndHardMaximum(t *testing.T) {
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	manager := newTestLeaseManager(t, &now, 30*time.Second, 65*time.Second, 2)
	lease, err := manager.Acquire("volume:db", "node-1", "restore", "request")
	if err != nil {
		t.Fatal(err)
	}
	now = now.Add(20 * time.Second)
	renewed, err := manager.Renew(lease.ID)
	if err != nil {
		t.Fatal(err)
	}
	if want := now.Add(30 * time.Second); !renewed.ExpiresAt.Equal(want) {
		t.Fatalf("renewed expiry = %s, want %s", renewed.ExpiresAt, want)
	}
	now = now.Add(29 * time.Second)
	renewed, err = manager.Renew(lease.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !renewed.ExpiresAt.Equal(lease.MaxUntil) {
		t.Fatalf("renewed expiry = %s, want hard maximum %s", renewed.ExpiresAt, lease.MaxUntil)
	}
	now = lease.MaxUntil
	if _, err := manager.Renew(lease.ID); !errors.Is(err, ErrLeaseExpired) {
		t.Fatalf("renew at hard maximum error = %v, want %v", err, ErrLeaseExpired)
	}
}

func TestLeaseServiceReferencesRestoreOnlyAfterLastRelease(t *testing.T) {
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	manager := newTestLeaseManager(t, &now, 30*time.Second, time.Hour, 2)
	first, err := manager.Acquire("volume:db", "node-1", "backup", "request-1")
	if err != nil {
		t.Fatal(err)
	}
	second, err := manager.Acquire("volume:cache", "node-1", "backup", "request-2")
	if err != nil {
		t.Fatal(err)
	}
	newly, err := manager.AttachServices(first.ID, []string{"service-b", "service-a", "service-a"})
	if err != nil || !reflect.DeepEqual(newly, []string{"service-a", "service-b"}) {
		t.Fatalf("first AttachServices() = %v, %v", newly, err)
	}
	newly, err = manager.AttachServices(second.ID, []string{"service-a"})
	if err != nil || len(newly) != 0 {
		t.Fatalf("shared AttachServices() = %v, %v; want no newly referenced service", newly, err)
	}
	if _, err := manager.AttachServices(second.ID, []string{"service-c", ""}); err == nil {
		t.Fatal("AttachServices accepted an empty service ID")
	}
	if got := manager.ServiceRefCount("service-c"); got != 0 {
		t.Fatalf("invalid service batch partially attached service-c: refcount=%d", got)
	}
	if got := manager.ServiceRefCount("service-a"); got != 2 {
		t.Fatalf("service refcount = %d, want 2", got)
	}
	firstRelease := manager.Release(first.ID)
	if len(firstRelease.RestoreServices) != 1 || firstRelease.RestoreServices[0] != "service-b" {
		t.Fatalf("first release restore list = %v", firstRelease.RestoreServices)
	}
	secondRelease := manager.Release(second.ID)
	if len(secondRelease.RestoreServices) != 1 || secondRelease.RestoreServices[0] != "service-a" {
		t.Fatalf("second release restore list = %v", secondRelease.RestoreServices)
	}
}

func TestLeaseExpiryReleasesCapacityAndServiceReferences(t *testing.T) {
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	manager := newTestLeaseManager(t, &now, 30*time.Second, time.Minute, 1)
	lease, err := manager.Acquire("volume:db", "node-1", "backup", "request-1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := manager.AttachServices(lease.ID, []string{"service-a"}); err != nil {
		t.Fatal(err)
	}
	now = lease.ExpiresAt
	expired := manager.Expire()
	if len(expired) != 1 || expired[0].Lease.ID != lease.ID ||
		!reflect.DeepEqual(expired[0].RestoreServices, []string{"service-a"}) {
		t.Fatalf("Expire() = %+v", expired)
	}
	next, err := manager.Acquire("volume:cache", "node-1", "backup", "request-2")
	if err != nil {
		t.Fatalf("capacity was not released after expiration: %v", err)
	}
	if _, err := manager.Renew(lease.ID); !errors.Is(err, ErrLeaseNotFound) {
		t.Fatalf("Renew(expired) = %v, want %v", err, ErrLeaseNotFound)
	}
	if next.ID == lease.ID {
		t.Fatal("new lease reused expired lease ID")
	}
	if got := manager.ActiveLeases(); len(got) != 1 || got[0].ID != next.ID {
		t.Fatalf("ActiveLeases() = %+v, want only %s", got, next.ID)
	}
}

func TestAcquireRelabelPurposeAndActiveLeases(t *testing.T) {
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	manager := newTestLeaseManager(t, &now, 90*time.Second, 4*time.Hour, 2)
	first, err := manager.Acquire("volume:z", "node-1", "relabel", "req-z")
	if err != nil {
		t.Fatalf("Acquire(relabel) = %v", err)
	}
	second, err := manager.Acquire("volume:a", "node-2", "restore", "req-a")
	if err != nil {
		t.Fatalf("Acquire(restore) = %v", err)
	}
	active := manager.ActiveLeases()
	if len(active) != 2 || active[0].ID != second.ID || active[1].ID != first.ID {
		t.Fatalf("ActiveLeases() = %+v, want sorted [volume:a, volume:z]", active)
	}
	now = first.ExpiresAt
	if got := manager.ActiveLeases(); len(got) != 0 {
		t.Fatalf("ActiveLeases() after expiry = %+v, want empty", got)
	}
}

func TestLeaseConfigValidation(t *testing.T) {
	for _, config := range []LeaseConfig{
		{TTL: 0, MaxDuration: time.Minute, MaxConcurrent: 1},
		{TTL: time.Minute, MaxDuration: time.Second, MaxConcurrent: 1},
		{TTL: time.Second, MaxDuration: time.Minute, MaxConcurrent: 0},
	} {
		if _, err := NewLeaseManager(config); err == nil {
			t.Errorf("NewLeaseManager(%+v) returned no error", config)
		}
	}
}

func TestDefaultLeaseConfigMatchesDesign(t *testing.T) {
	config := DefaultLeaseConfig()
	if config.TTL != 90*time.Second || config.MaxDuration != 4*time.Hour || config.MaxConcurrent != 2 {
		t.Fatalf("DefaultLeaseConfig() = %+v", config)
	}
}

func newTestLeaseManager(
	t *testing.T,
	now *time.Time,
	ttl, maximum time.Duration,
	concurrency int,
) *LeaseManager {
	t.Helper()
	manager, err := NewLeaseManager(LeaseConfig{
		TTL: ttl, MaxDuration: maximum, MaxConcurrent: concurrency,
		Now: func() time.Time { return *now },
	})
	if err != nil {
		t.Fatal(err)
	}
	return manager
}
