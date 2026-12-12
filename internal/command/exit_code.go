package command

import (
	"errors"

	"github.com/pheelee/swarm-backup/internal/failure"
	"github.com/pheelee/swarm-backup/internal/jobs"
	"github.com/pheelee/swarm-backup/internal/repository"
)

func commandExitCode(err error) int {
	if errors.Is(err, repository.ErrUsage) {
		return 2
	}
	if errors.Is(err, repository.ErrRestorePrecondition) || errors.Is(err, ErrRestoreServiceInUse) {
		return 3
	}
	if errors.Is(err, repository.ErrRestoreVerification) {
		return 5
	}
	var jobErr *jobs.ExitError
	if errors.As(err, &jobErr) && jobErr.ExitCode != 0 {
		return jobErr.ExitCode
	}
	if failure.Classify(err) == failure.Transient {
		return 4
	}
	return 6
}
