package httpx

import (
	"context"
	"crypto/x509"
	"errors"
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/alexschlessinger/pollytool/llm/internal/retry"
)

func TestRetrierFailsFastOnPermanentTransportErrors(t *testing.T) {
	cases := []struct {
		name string
		err  error
	}{
		{"x509 unknown authority", &url.Error{Op: "Post", URL: "https://example.invalid", Err: x509.UnknownAuthorityError{}}},
		{"unsupported scheme", &url.Error{Op: "Post", URL: "ftp://example.invalid", Err: errors.New("unsupported protocol scheme \"ftp\"")}},
		{"non-retryable classified", &classifiedError{retryable: false}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			r := Retrier{
				Prefix:            "test",
				MaxRetries:        3,
				ErrorFromResponse: testErrorFromResponse,
				Client: &http.Client{Transport: retryTransport(func(*http.Request) (*http.Response, error) {
					calls++
					return nil, tc.err
				})},
			}
			budget := fastBudget(3)
			ctx := retry.WithBudget(context.Background(), budget)
			_, err := r.Do(ctx, retryRequest(ctx))
			if err == nil {
				t.Fatal("expected transport error")
			}
			if calls != 1 {
				t.Fatalf("calls = %d, want 1 (permanent transport error should not retry)", calls)
			}
		})
	}
}

func TestSleepBeforeRetryNotifiesObserverAndHonorsHintWithinCap(t *testing.T) {
	for _, tc := range []struct {
		name string
		ms   string
		want time.Duration
	}{
		{"above 30s within cap", "120000", 120 * time.Second},
		{"at cap boundary", "300000", maxLegacyRetryAfter},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			var events []retry.RetryEvent
			ctx = retry.WithObserver(ctx, func(ev retry.RetryEvent) {
				events = append(events, ev)
				if ev.Waiting {
					cancel()
				}
			})
			apiErr := &testError{Message: "busy", Status: 429}
			resp := retryResponse(429, tc.ms)
			defer resp.Body.Close()

			err := sleepBeforeRetry(ctx, apiErr, resp, 0)
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("err = %v, want context.Canceled", err)
			}
			if len(events) != 2 || !events[0].Waiting || events[1].Waiting || !events[1].Canceled {
				t.Fatalf("events = %+v, want waiting start + canceled end", events)
			}
			if events[0].Delay != tc.want {
				t.Fatalf("delay = %v, want %v", events[0].Delay, tc.want)
			}
			if events[0].Err != apiErr || events[0].NextRetryAt.IsZero() {
				t.Fatalf("event metadata = %+v, want apiErr and NextRetryAt", events[0])
			}
		})
	}
}

func TestRetrierLegacyFailsFastWhenHintExceedsCap(t *testing.T) {
	for _, tc := range []struct {
		name string
		ms   string
	}{
		{"just over cap", "300001"},
		{"saturated", "999999999999999999999999999999999"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			r := Retrier{
				Prefix:            "test",
				MaxRetries:        2,
				ErrorFromResponse: testErrorFromResponse,
				Client: &http.Client{Transport: retryTransport(func(*http.Request) (*http.Response, error) {
					calls++
					return retryResponse(429, tc.ms), nil
				})},
			}
			var events []retry.RetryEvent
			ctx := retry.WithObserver(context.Background(), func(ev retry.RetryEvent) {
				events = append(events, ev)
			})
			_, err := r.Do(ctx, retryRequest(ctx))
			var apiErr *testError
			if !errors.As(err, &apiErr) || apiErr.Status != 429 {
				t.Fatalf("err = %v, want 429 error", err)
			}
			if calls != 1 {
				t.Fatalf("calls = %d, want 1 (oversized Retry-After must not retry early)", calls)
			}
			if len(events) != 0 {
				t.Fatalf("events = %+v, want none when retry is refused", events)
			}
		})
	}
}
