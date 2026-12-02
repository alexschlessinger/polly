package turnfmt

import (
	"fmt"
	"strings"
	"time"
	"unicode"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/style"
	"github.com/alexschlessinger/pollytool/llm"
	"github.com/alexschlessinger/pollytool/swarm"
)

// CleanActivityText strips image markers and replaces control runes with spaces
// so single-line activity/retry text cannot inject control sequences.
func CleanActivityText(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, style.StripImageMarkers(s))
}

// RetryStatus is UI-owned and locked by the surface. OnRetry can run on a
// provider goroutine; render ticks compute countdowns without transcript writes.
type RetryStatus struct {
	Waiting bool
	Count   int
	Next    time.Time
	Reason  string
}

func (s *RetryStatus) Update(event llm.RetryEvent) {
	*s = RetryStatus{}
	if !event.Waiting {
		return
	}
	s.Waiting, s.Count, s.Next = true, event.RetryCount, event.NextRetryAt
	if event.Err != nil {
		s.Reason = style.Truncate(strings.Join(strings.Fields(CleanActivityText(event.Err.Error())), " "), 160)
	}
}

func (s RetryStatus) Label(now time.Time) string {
	label := fmt.Sprintf("retry %d in %s", s.Count, ActivityElapsed(max(0, s.Next.Sub(now))+time.Second-1))
	if s.Reason != "" {
		label += " · " + s.Reason
	}
	return label
}

const RetryPausedLabel = "paused · retry budget exhausted"
const RetryPauseMetadataKey = "retry_budget_exhausted"

// RetryPauseError accepts only a confirmed durable pause, never raw retry
// exhaustion or a joined persistence/output failure. Cancellation always wins.
func RetryPauseError(err error) bool {
	if ActivityCanceled(err) {
		return false
	}
	if _, ok := err.(*swarm.RetryPauseError); ok {
		return true
	}
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		children := joined.Unwrap()
		if len(children) == 0 {
			return false
		}
		for _, child := range children {
			if !RetryPauseError(child) {
				return false
			}
		}
		return true
	}
	if wrapped, ok := err.(interface{ Unwrap() error }); ok {
		return RetryPauseError(wrapped.Unwrap())
	}
	return false
}

func DiscardedAttemptLabel(attempt int) string {
	return fmt.Sprintf("discarded attempt %d · not saved", attempt+1)
}
