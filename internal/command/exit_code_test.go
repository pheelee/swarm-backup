package command

import (
	"errors"
	"fmt"
	"testing"

	"github.com/pheelee/swarm-backup/internal/failure"
	"github.com/pheelee/swarm-backup/internal/jobs"
	"github.com/pheelee/swarm-backup/internal/repository"
)

func TestCommandExitCode(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want int
	}{
		{name: "generic failure", err: errors.New("failed"), want: 6},
		{name: "transient failure", err: failure.MarkTransient(errors.New("temporarily unavailable")), want: 4},
		{name: "usage", err: repository.ErrUsage, want: 2},
		{name: "wrapped job usage", err: fmt.Errorf("job: %w", &jobs.ExitError{Task: "init", ExitCode: 2}), want: 2},
		{name: "wrapped job failure", err: errors.Join(errors.New("cleanup"), &jobs.ExitError{Task: "backup", ExitCode: 1}), want: 1},
		{name: "precondition refusal", err: &jobs.ExitError{Task: "restore", ExitCode: 3}, want: 3},
		{name: "job transient failure", err: &jobs.ExitError{Task: "restore", ExitCode: 4}, want: 4},
		{name: "verification failure", err: &jobs.ExitError{Task: "restore", ExitCode: 5}, want: 5},
		{name: "internal failure", err: &jobs.ExitError{Task: "restore", ExitCode: 6}, want: 6},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := commandExitCode(test.err); got != test.want {
				t.Fatalf("commandExitCode(%v) = %d, want %d", test.err, got, test.want)
			}
		})
	}
}
