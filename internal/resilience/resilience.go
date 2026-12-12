package resilience

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/pheelee/swarm-backup/internal/failure"
)

type Policy struct {
	MaxAttempts  int
	InitialDelay time.Duration
	MaxDelay     time.Duration
}

func (p Policy) Validate() error {
	if p.MaxAttempts < 1 {
		return errors.New("max attempts must be at least one")
	}
	if p.InitialDelay <= 0 {
		return errors.New("initial delay must be positive")
	}
	if p.MaxDelay < p.InitialDelay {
		return errors.New("max delay must be at least the initial delay")
	}
	return nil
}

func Delay(policy Policy, failedAttempt int) (time.Duration, error) {
	if err := policy.Validate(); err != nil {
		return 0, err
	}
	if failedAttempt < 1 {
		return 0, errors.New("failed attempt must be at least one")
	}
	delay := policy.InitialDelay
	for attempt := 1; attempt < failedAttempt && delay < policy.MaxDelay; attempt++ {
		if delay >= policy.MaxDelay-delay {
			return policy.MaxDelay, nil
		}
		delay *= 2
	}
	if delay > policy.MaxDelay {
		delay = policy.MaxDelay
	}
	return delay, nil
}

func Retry(ctx context.Context, policy Policy, operation func(context.Context) error) error {
	if ctx == nil {
		return errors.New("context is nil")
	}
	if err := policy.Validate(); err != nil {
		return err
	}
	if operation == nil {
		return errors.New("operation is nil")
	}
	for attempt := 1; attempt <= policy.MaxAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		err := operation(ctx)
		if err == nil {
			return nil
		}
		if failure.Classify(err) != failure.Transient || attempt == policy.MaxAttempts {
			return fmt.Errorf("operation failed after %d attempt(s): %w", attempt, err)
		}
		delay, _ := Delay(policy, attempt)
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
	return errors.New("retry loop ended unexpectedly")
}

func WithTimeout(parent context.Context, timeout time.Duration) (context.Context, context.CancelFunc, error) {
	if parent == nil {
		return nil, nil, errors.New("parent context is nil")
	}
	if timeout <= 0 {
		return nil, nil, errors.New("timeout must be positive")
	}
	ctx, cancel := context.WithTimeout(parent, timeout)
	return ctx, cancel, nil
}
