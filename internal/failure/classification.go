package failure

import (
	"context"
	"errors"
	"net"
)

type Class string

const (
	Transient Class = "transient"
	Permanent Class = "permanent"
)

type transientError struct {
	err error
}

func (e transientError) Error() string {
	return e.err.Error()
}

func (e transientError) Unwrap() error {
	return e.err
}

func MarkTransient(err error) error {
	if err == nil {
		return nil
	}
	return transientError{err: err}
}

func Classify(err error) Class {
	if err == nil {
		return Permanent
	}
	var classified interface {
		FailureClass() Class
	}
	if errors.As(err, &classified) {
		return classified.FailureClass()
	}
	var marked transientError
	if errors.As(err, &marked) {
		return Transient
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return Transient
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return Transient
	}
	return Permanent
}
