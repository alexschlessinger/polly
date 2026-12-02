package httpx

import (
	"context"
	"crypto/x509"
	"errors"
	"net/http"
	"net/url"
	"testing"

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

func TestSleepBeforeRetryNotifiesObserverAndCapsRetryAfter(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	var events []retry.RetryEvent
	ctx = retry.WithObserver(ctx, func(ev retry.RetryEvent) {
		events = append(events, ev)
		if ev.Waiting {
			cancel()
		}
	})
	resp := retryResponse(429, "999999999999")
	defer resp.Body.Close()

	err := sleepBeforeRetry(ctx, resp, 0)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if len(events) != 2 || !events[0].Waiting || events[1].Waiting || !events[1].Canceled {
		t.Fatalf("events = %+v, want waiting start + canceled end", events)
	}
	if events[0].Delay != maxLegacyRetryAfter {
		t.Fatalf("delay = %v, want capped %v", events[0].Delay, maxLegacyRetryAfter)
	}
}
