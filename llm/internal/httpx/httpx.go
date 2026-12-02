// Package httpx holds the HTTP plumbing every provider client shares: a
// retrying POST with the official SDKs' backoff policy, bounded error-body
// decoding, and a server-sent-events scanner. Each provider keeps its own
// request shapes, headers, and error type; only the transport rules live
// here, so a fix to one lands for all of them.
package httpx

import (
	"bufio"
	"bytes"
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"iter"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/alexschlessinger/pollytool/llm/internal/retry"
)

// DefaultMaxRetries is how many times a transient failure is retried, like
// the official SDKs.
const DefaultMaxRetries = 2

// Retrier shares the context's retry.Budget when present, without an additional
// retry loop budget. Otherwise it uses the official SDKs' legacy policy:
// transport errors and 408/409/429/5xx responses are retried up to MaxRetries
// times with exponential backoff (0.5s doubling, 8s cap), honoring Retry-After
// and Retry-After-Ms hints up to maxLegacyRetryAfter and returning the error
// when a server hint exceeds that cap instead of retrying early. Typed errors
// may rule out retrying a transient status.
type Retrier struct {
	Client     *http.Client
	MaxRetries int
	// Prefix labels transport errors ("anthropic", "openai").
	Prefix string
	// ErrorFromResponse converts a non-2xx response, body still open, into
	// the provider's error type.
	ErrorFromResponse func(*http.Response) error
	// Terminal reports a converted error whose status would be retried but
	// which no retry can fix, such as an exhausted usage allowance: it is
	// returned at once instead of waiting out a Retry-After hint. This hook
	// takes precedence over the error's Retryable method, when present.
	Terminal func(error) bool
}

// Do sends the request newRequest builds, rebuilding it for every attempt so
// each carries a fresh body, and returns the first 2xx response with its
// body still open. A non-2xx status that survives the retry budget is
// drained and returned through ErrorFromResponse.
func (r Retrier) Do(ctx context.Context, newRequest func() (*http.Request, error)) (*http.Response, error) {
	budget := retry.FromContext(ctx)
	wait := func(err error, resp *http.Response, attempt int) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if budget != nil {
			return budget.Wait(retry.WithSource(ctx, "http"), err, retryAfter(resp, time.Now()))
		}
		if attempt >= r.MaxRetries {
			return err
		}
		return sleepBeforeRetry(ctx, err, resp, attempt)
	}
	for attempt := 0; ; attempt++ {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		req, err := newRequest()
		if err != nil {
			return nil, fmt.Errorf("%s: building request: %w", r.Prefix, err)
		}
		req.Header.Set("User-Agent", UserAgent())
		resp, err := r.Client.Do(req)
		if err != nil {
			err = fmt.Errorf("%s: request failed: %w", r.Prefix, err)
			if r.isTerminal(err) || isPermanentTransportError(err) {
				return nil, err
			}
			if err := wait(err, nil, attempt); err != nil {
				return nil, err
			}
			continue
		}

		if ctx.Err() != nil {
			resp.Body.Close()
			return nil, ctx.Err()
		}
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			return resp, nil
		}

		apiErr := r.ErrorFromResponse(resp)
		resp.Body.Close()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if !retryableStatus(resp.StatusCode) || r.isTerminal(apiErr) {
			return nil, apiErr
		}
		if err := wait(apiErr, resp, attempt); err != nil {
			return nil, err
		}
	}
}

func (r Retrier) isTerminal(err error) bool {
	if r.Terminal != nil && r.Terminal(err) {
		return true
	}
	if classified, ok := errors.AsType[interface {
		error
		Retryable() bool
	}](err); ok && !classified.Retryable() {
		return true
	}
	return false
}

// isPermanentTransportError identifies client-side transport errors (TLS
// certificate verification failures, invalid URL schemes) that no retry can
// resolve.
func isPermanentTransportError(err error) bool {
	if _, ok := errors.AsType[x509.UnknownAuthorityError](err); ok {
		return true
	}
	if _, ok := errors.AsType[x509.HostnameError](err); ok {
		return true
	}
	if _, ok := errors.AsType[x509.CertificateInvalidError](err); ok {
		return true
	}
	if _, ok := errors.AsType[x509.SystemRootsError](err); ok {
		return true
	}
	if urlErr, ok := errors.AsType[*url.Error](err); ok && urlErr.Err != nil {
		msg := urlErr.Err.Error()
		if strings.Contains(msg, "unsupported protocol scheme") || strings.Contains(msg, "missing protocol scheme") {
			return true
		}
	}
	return false
}

func retryableStatus(code int) bool {
	return code == http.StatusRequestTimeout ||
		code == http.StatusConflict ||
		code == http.StatusTooManyRequests ||
		code >= 500
}

// maxErrorBody bounds how much of a failing response is read for its
// message.
const maxErrorBody = 1 << 20

// maxDrainTail bounds trailing bytes drained after a response is logically
// finished so HTTP/1.1 keep-alive returns the connection to the idle pool.
const maxDrainTail = 4 << 10

// DrainTail consumes a bounded trailing remainder (such as whitespace after a
// decoded JSON body or the terminating chunk of an SSE stream after [DONE])
// so HTTP/1.1 keep-alive reuses the underlying TCP connection on Close.
func DrainTail(r io.Reader) {
	_, _ = io.Copy(io.Discard, io.LimitReader(r, maxDrainTail))
}

// drainTailWait bounds DrainTailBounded: the terminating chunk of a finished
// stream is already in flight or it is not coming.
const drainTailWait = 100 * time.Millisecond

// DrainTailBounded is DrainTail for a stream whose server may hold the
// response open after its last event: it gives up after a moment, and the
// caller's Close of the body then ends the read it left behind.
func DrainTailBounded(r io.Reader) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		DrainTail(r)
	}()
	timer := time.NewTimer(drainTailWait)
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
	}
}

// ReadError drains a non-2xx body and decodes the providers' shared error
// envelope {"error": E}. When the envelope is present it is returned with ok
// set; otherwise the raw body (empty when it could not be read) is returned
// for the caller's fallback error.
func ReadError[E any](resp *http.Response) (envelope *E, body string, ok bool) {
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxErrorBody))
	if err != nil {
		return nil, "", false
	}
	if e, ok := ParseEnvelope[E](raw); ok {
		return e, string(raw), true
	}
	return nil, string(raw), false
}

// ParseEnvelope decodes {"error": E} from raw, reporting whether an error
// object was present.
func ParseEnvelope[E any](raw []byte) (*E, bool) {
	var envelope struct {
		Error *E `json:"error"`
	}
	if json.Unmarshal(raw, &envelope) == nil && envelope.Error != nil {
		return envelope.Error, true
	}
	return nil, false
}

// maxSSELine bounds one stream line. Thinking deltas, tool-input JSON, and
// inline image data can make very long lines; the official SDKs allow far
// more than this costs.
const maxSSELine = 256 << 20

// ScanSSE yields the data payload of each server-sent event on r: data:
// lines accumulate, joined by newlines, until the blank line that ends the
// event. Comment lines (keep-alives) and the event:, id:, and retry: fields
// are skipped; payload type fields are authoritative. Any other line is
// handed to stray, whose non-nil error is yielded in place and the stream
// continues; a nil stray ignores such lines. A read failure ends the stream
// with an error wrapped as "reading stream". Yielded payload slices may reuse
// an internal buffer across events; callers that retain raw bytes past the
// current iteration must copy them.
func ScanSSE(r io.Reader, stray func(line []byte) error) iter.Seq2[[]byte, error] {
	return func(yield func([]byte, error) bool) {
		var data []byte
		flush := func() bool {
			if len(data) == 0 {
				return true
			}
			payload := data
			if cap(data) > 64<<10 {
				data = nil
			} else {
				data = data[:0]
			}
			return yield(payload, nil)
		}

		scanner := bufio.NewScanner(r)
		scanner.Buffer(make([]byte, 1024), maxSSELine)
		for scanner.Scan() {
			line := scanner.Bytes()
			switch {
			case len(line) == 0:
				if !flush() {
					return
				}
			case line[0] == ':':
			default:
				field, value, _ := bytes.Cut(line, []byte(":"))
				switch string(field) {
				case "data":
					value = bytes.TrimPrefix(value, []byte(" "))
					if len(data) > 0 {
						data = append(data, '\n')
					}
					data = append(data, value...)
				case "event", "id", "retry":
				default:
					if stray != nil {
						if err := stray(line); err != nil && !yield(nil, err) {
							return
						}
					}
				}
			}
		}
		if err := scanner.Err(); err != nil {
			yield(nil, fmt.Errorf("reading stream: %w", err))
			return
		}
		flush()
	}
}

// retryAfter returns the longest valid server hint, or -1 if absent. A huge
// positive hint saturates rather than overflowing into a short or negative wait.
func retryAfter(resp *http.Response, now time.Time) time.Duration {
	if resp == nil {
		return -1
	}
	delay := durationHint(resp.Header.Get("Retry-After-Ms"), time.Millisecond)
	raw := strings.TrimSpace(resp.Header.Get("Retry-After"))
	if seconds := durationHint(raw, time.Second); seconds >= 0 {
		delay = max(delay, seconds)
	} else if at, err := http.ParseTime(raw); err == nil {
		delay = max(delay, max(at.Sub(now), 0))
	}
	return delay
}

func durationHint(raw string, unit time.Duration) time.Duration {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return -1
	}
	const maxDuration = time.Duration(1<<63 - 1)
	limit := maxDuration / unit
	var n time.Duration
	overflow := false
	for _, r := range raw {
		if r < '0' || r > '9' {
			return -1
		}
		digit := time.Duration(r - '0')
		if n > limit/10 || n == limit/10 && digit > limit%10 {
			overflow = true
		}
		if !overflow {
			n = n*10 + digit
		}
	}
	if overflow {
		return maxDuration
	}
	return n * unit
}

// maxLegacyRetryAfter bounds Retry-After waits when no shared retry.Budget is
// in context, matching retry.DefaultPolicy().MaxElapsed so a huge or saturated
// header cannot stall a caller indefinitely. Hints above this cap fail fast
// with the response error rather than retrying early inside the server's window.
const maxLegacyRetryAfter = 5 * time.Minute

// sleepBeforeRetry retains the legacy policy when no shared budget is present.
func sleepBeforeRetry(ctx context.Context, err error, resp *http.Response, attempt int) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	now := time.Now()
	delay := 500 * time.Millisecond * time.Duration(1<<min(max(attempt, 0), 4))
	if hint := retryAfter(resp, now); hint >= 0 {
		if hint > maxLegacyRetryAfter {
			return err
		}
		delay = hint
	}
	observer := retry.Observer(ctx)
	event := retry.RetryEvent{
		Waiting:     true,
		Err:         err,
		RetryCount:  attempt + 1,
		Delay:       delay,
		NextRetryAt: now.Add(delay),
		Source:      "http",
	}
	if observer != nil {
		observer(event)
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	var waitErr error
	select {
	case <-ctx.Done():
		waitErr = ctx.Err()
	case <-timer.C:
		waitErr = ctx.Err()
	}
	if observer != nil {
		event.Waiting = false
		event.WaitError = waitErr
		if ctx.Err() != nil {
			event.Canceled = true
			event.WaitError = context.Cause(ctx)
		}
		observer(event)
	}
	return waitErr
}
