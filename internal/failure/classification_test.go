package failure

import (
	"context"
	"errors"
	"testing"
)

func TestClassify(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want Class
	}{
		{name: "nil", err: nil, want: Permanent},
		{name: "permanent", err: errors.New("invalid request"), want: Permanent},
		{name: "marked transient", err: MarkTransient(errors.New("service unavailable")), want: Transient},
		{name: "wrapped marker", err: errors.Join(errors.New("call failed"), MarkTransient(errors.New("timeout"))), want: Transient},
		{name: "deadline", err: context.DeadlineExceeded, want: Transient},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := Classify(tt.err); got != tt.want {
				t.Fatalf("Classify() = %q, want %q", got, tt.want)
			}
		})
	}
}
