package result

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/alexschlessinger/pollytool/llm"
	"github.com/alexschlessinger/pollytool/subagent"
	swarmstate "github.com/alexschlessinger/pollytool/swarm/internal/state"
	"github.com/alexschlessinger/pollytool/workflow"
)

// RetryPauseError is returned only after the session's accepted checkpoint and
// pause receipt are confirmed. Execution is empty for a parent turn. The
// underlying provider error remains inspectable until the receipt is reopened.
type RetryPauseError struct {
	Session   string
	Execution string
	Pause     swarmstate.RetryPause
	Err       error
}

func (e *RetryPauseError) Error() string {
	return fmt.Sprintf("session %s paused: %s; saved work is retained", e.Session, RetryPauseDescription(&e.Pause))
}

func (e *RetryPauseError) Unwrap() error        { return e.Err }
func (e *RetryPauseError) Is(target error) bool { return target == subagent.ErrRetryPaused }

// RetryCanceled reports whether err carries a root cancellation outside a
// request-local exhausted-retry timeout.
func RetryCanceled(err error) bool {
	if err == nil {
		return false
	}
	if _, ok := err.(*llm.RetryExhaustedError); ok {
		return errors.Is(err, context.Canceled)
	}
	if err == context.Canceled || err == context.DeadlineExceeded {
		return true
	}
	switch e := err.(type) {
	case interface{ Unwrap() []error }:
		for _, cause := range e.Unwrap() {
			if RetryCanceled(cause) {
				return true
			}
		}
	case interface{ Unwrap() error }:
		return RetryCanceled(e.Unwrap())
	}
	return false
}

// RetryPauseFromError extracts a RetryPause from an exhausted-retry error
// unless root cancellation also occurred.
func RetryPauseFromError(err error) *swarmstate.RetryPause {
	// Cancellation always wins, including when joined with an exhausted retry.
	if RetryCanceled(err) {
		return nil
	}
	var exhausted *llm.RetryExhaustedError
	if !errors.As(err, &exhausted) {
		return nil
	}
	reason := exhausted.Error()
	if exhausted.Err != nil {
		reason = exhausted.Err.Error()
	}
	return &swarmstate.RetryPause{
		Reason:      reason,
		Attempts:    exhausted.Attempts,
		RetryCount:  exhausted.RetryCount,
		NextRetryAt: exhausted.NextRetryAt,
	}
}

// RetryPauseResumeError refuses continuation before p.NextRetryAt.
func RetryPauseResumeError(p *swarmstate.RetryPause) error {
	if p == nil || !time.Now().Before(p.NextRetryAt) {
		return nil
	}
	return &workflow.Error{
		Code:    "retry_not_ready",
		Message: fmt.Sprintf("retry budget exhausted; explicit continuation is available at %s (no automatic retry)", p.NextRetryAt.UTC().Format(time.RFC3339Nano)),
	}
}

// RetryPauseDescription formats a human-readable retry-pause summary.
func RetryPauseDescription(p *swarmstate.RetryPause) string {
	text := fmt.Sprintf("retry budget exhausted after %d attempts: %s", p.Attempts, p.Reason)
	if !p.NextRetryAt.IsZero() {
		text += "; eligible for explicit continuation at " + p.NextRetryAt.UTC().Format(time.RFC3339Nano)
	}
	return text + "; no automatic retry"
}

// IterationLimitError is a recoverable pause with saved execution identity.
// The host can continue it with ResumeWithIterations after an explicit grant.
type IterationLimitError struct {
	Session   string
	Execution string
	Used      int
	Limit     int
}

func (e *IterationLimitError) Error() string {
	return fmt.Sprintf("member %s paused: iteration limit reached (%d/%d model calls); saved work is retained. Grant additional calls with /swarm resume %s N", e.Session, e.Used, e.Limit, e.Session)
}

func (e *IterationLimitError) Unwrap() error { return llm.ErrMaxIterations }

// NewIterationLimitError builds an IterationLimitError for execution e.
func NewIterationLimitError(e *swarmstate.Execution) *IterationLimitError {
	return &IterationLimitError{
		Session:   e.Member,
		Execution: e.ID,
		Used:      e.Iterations,
		Limit:     e.Request.MaxIterations,
	}
}
