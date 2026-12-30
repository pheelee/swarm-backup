package resilience

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/pheelee/swarm-backup/internal/failure"
)

func TestDelayIsExponentialAndBounded(t *testing.T) {
	policy := Policy{MaxAttempts: 8, InitialDelay: 10 * time.Millisecond, MaxDelay: 25 * time.Millisecond}
	for _, tt := range []struct {
		attempt int
		want    time.Duration
	}{
		{attempt: 1, want: 10 * time.Millisecond},
		{attempt: 2, want: 20 * time.Millisecond},
		{attempt: 3, want: 25 * time.Millisecond},
		{attempt: 100, want: 25 * time.Millisecond},
	} {
		got, err := Delay(policy, tt.attempt)
		if err != nil {
			t.Fatalf("Delay(%d): %v", tt.attempt, err)
		}
		if got != tt.want {
			t.Errorf("Delay(%d) = %s, want %s", tt.attempt, got, tt.want)
		}
	}
}

func TestRetryRetriesTransientOnlyAndHonorsAttemptLimit(t *testing.T) {
	t.Run("transient", func(t *testing.T) {
		attempts := 0
		err := Retry(context.Background(), Policy{
			MaxAttempts: 3, InitialDelay: time.Millisecond, MaxDelay: time.Millisecond,
		}, func(context.Context) error {
			attempts++
			if attempts < 3 {
				return failure.MarkTransient(errors.New("temporary"))
			}
			return nil
		})
		if err != nil || attempts != 3 {
			t.Fatalf("Retry() = %v after %d attempts, want success after 3", err, attempts)
		}
	})

	t.Run("permanent", func(t *testing.T) {
		attempts := 0
		err := Retry(context.Background(), Policy{
			MaxAttempts: 4, InitialDelay: time.Millisecond, MaxDelay: time.Millisecond,
		}, func(context.Context) error {
			attempts++
			return errors.New("invalid")
		})
		if err == nil || attempts != 1 {
			t.Fatalf("Retry() = %v after %d attempts, want permanent failure after 1", err, attempts)
		}
	})

	t.Run("attempt limit", func(t *testing.T) {
		attempts := 0
		err := Retry(context.Background(), Policy{
			MaxAttempts: 2, InitialDelay: time.Millisecond, MaxDelay: time.Millisecond,
		}, func(context.Context) error {
			attempts++
			return failure.MarkTransient(errors.New("temporary"))
		})
		if err == nil || attempts != 2 || !strings.Contains(err.Error(), "2 attempt(s)") {
			t.Fatalf("Retry() = %v after %d attempts, want bounded failure", err, attempts)
		}
	})
}

func TestWithTimeoutProvidesDeadline(t *testing.T) {
	ctx, cancel, err := WithTimeout(context.Background(), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer cancel()
	deadline, ok := ctx.Deadline()
	if !ok || time.Until(deadline) <= 0 || time.Until(deadline) > time.Second {
		t.Fatalf("deadline = %v, present = %t", deadline, ok)
	}
}

func TestWithTimeoutRejectsNonPositiveDuration(t *testing.T) {
	for _, timeout := range []time.Duration{0, -time.Second} {
		if _, _, err := WithTimeout(context.Background(), timeout); err == nil {
			t.Errorf("WithTimeout(%s) returned no error", timeout)
		}
	}
}
