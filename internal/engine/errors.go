// Package engine implements the orthogonal 4-part evaluation core (Task,
// Agent+Overlay+EnvAudit, Scorer, Runner) on top of internal/infra/{meter,sandbox,store}.
package engine

import "errors"

// Trial lifecycle statuses persisted in the store.
const (
	StatusPassed         = "passed"
	StatusFailed         = "failed"
	StatusError          = "error"
	StatusInfraError     = "infra_error"
	StatusTimeout        = "timeout"
	StatusBudgetExceeded = "budget_exceeded"
	StatusCancelled      = "cancelled"
	StatusGateBlocked    = "gate_blocked"
	StatusMissing        = "missing"
)

var (
	// ErrTaskInvalid indicates a malformed or unsafe task directory.
	ErrTaskInvalid = errors.New("invalid task")
	// ErrAgentInvalid indicates a malformed or unsafe agent specification.
	ErrAgentInvalid = errors.New("invalid agent spec")
	// ErrEnvAuditFailed indicates the pre-run environment cleanliness/overlay check failed.
	ErrEnvAuditFailed = errors.New("environment audit failed")
	// ErrTaskVerifyFailed indicates verify-task failed to prove baseline-fail and gold-pass.
	ErrTaskVerifyFailed = errors.New("task verification failed")
	// ErrBudgetExceeded indicates a trial or run budget cap stopped execution.
	ErrBudgetExceeded = errors.New("budget exceeded")
)

type permanentError struct{ err error }

func (e permanentError) Error() string { return e.err.Error() }
func (e permanentError) Unwrap() error { return e.err }

// Permanent marks err as non-retryable (fail-closed).
func Permanent(err error) error {
	if err == nil {
		return nil
	}
	return permanentError{err: err}
}

// IsPermanent reports whether err represents a non-retryable failure.
func IsPermanent(err error) bool {
	if err == nil {
		return false
	}
	var pe permanentError
	return errors.As(err, &pe)
}

func isTerminalStatus(s string) bool {
	switch s {
	case StatusPassed, StatusFailed, StatusError, StatusInfraError, StatusTimeout, StatusGateBlocked:
		return true
	default:
		return false
	}
}
