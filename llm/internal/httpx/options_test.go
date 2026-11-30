package httpx

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestDefaultClientUsesSharedTunedTransport(t *testing.T) {
	c1 := HTTPClient()
	c2 := HTTPClient(WithHTTPClient(nil), nil)
	if c1 != DefaultClient() || c2 != DefaultClient() {
		t.Fatalf("HTTPClient() did not return shared DefaultClient: %p %p %p", c1, c2, DefaultClient())
	}
	if c1.Transport != DefaultTransport() {
		t.Fatalf("DefaultClient().Transport = %T, want DefaultTransport()", c1.Transport)
	}
	tr, ok := DefaultTransport().(*http.Transport)
	if !ok {
		t.Fatalf("DefaultTransport() = %T, want *http.Transport", DefaultTransport())
	}
	if base, ok := http.DefaultTransport.(*http.Transport); ok && tr == base {
		t.Fatal("DefaultTransport() aliases http.DefaultTransport instead of a clone")
	}
	if tr.MaxIdleConns != 512 {
		t.Errorf("MaxIdleConns = %d, want 512", tr.MaxIdleConns)
	}
	if tr.MaxIdleConnsPerHost != 256 {
		t.Errorf("MaxIdleConnsPerHost = %d, want 256", tr.MaxIdleConnsPerHost)
	}
	if !tr.ForceAttemptHTTP2 {
		t.Error("ForceAttemptHTTP2 = false, want true")
	}
	if tr.Proxy == nil {
		t.Error("Proxy = nil, want ProxyFromEnvironment preserved")
	}
	if tr.IdleConnTimeout != 90*time.Second {
		t.Errorf("IdleConnTimeout = %v, want 90s", tr.IdleConnTimeout)
	}
	if base, ok := http.DefaultTransport.(*http.Transport); ok && base.MaxIdleConnsPerHost == 256 {
		t.Fatal("http.DefaultTransport was mutated")
	}
}

type noopRoundTripper struct{}

func (noopRoundTripper) RoundTrip(*http.Request) (*http.Response, error) { return nil, nil }

func TestWithHTTPClientReusesCallerClientWithoutMutation(t *testing.T) {
	rt := noopRoundTripper{}
	custom := &http.Client{Timeout: 7 * time.Second, Transport: rt}
	got := HTTPClient(WithHTTPClient(custom))
	if got != custom {
		t.Fatalf("HTTPClient(WithHTTPClient(custom)) = %p, want %p", got, custom)
	}
	if custom.Timeout != 7*time.Second || custom.Transport != rt {
		t.Fatal("custom HTTP client was mutated")
	}
	if TerminalError(nil) != nil {
		t.Fatal("TerminalError(nil) != nil")
	}
}

func TestDefaultClientReusesConnectionsAcrossConcurrentRounds(t *testing.T) {
	const (
		workers = 32
		rounds  = 5
	)

	var (
		acceptedConns atomic.Int64
		totalRequests atomic.Int64
		roundMu       sync.Mutex
		roundReady    = make(chan struct{})
		roundInFlight int
	)

	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		totalRequests.Add(1)
		// Hold all workers of a round in flight together so peak concurrency
		// reaches `workers` on every round.
		roundMu.Lock()
		ch := roundReady
		roundInFlight++
		if roundInFlight == workers {
			roundInFlight = 0
			roundReady = make(chan struct{})
			close(ch)
		}
		roundMu.Unlock()

		select {
		case <-ch:
		case <-r.Context().Done():
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, "{\"ok\":true}\n")
	}))
	server.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			acceptedConns.Add(1)
		}
	}
	server.Start()
	defer server.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	for round := range rounds {
		var wg sync.WaitGroup
		errCh := make(chan error, workers)
		for range workers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				req, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL, nil)
				if err != nil {
					errCh <- err
					return
				}
				resp, err := HTTPClient().Do(req)
				if err != nil {
					errCh <- err
					return
				}
				_, readErr := io.Copy(io.Discard, resp.Body)
				closeErr := resp.Body.Close()
				if readErr != nil {
					errCh <- readErr
				} else if closeErr != nil {
					errCh <- closeErr
				}
			}()
		}
		wg.Wait()
		close(errCh)
		for err := range errCh {
			t.Fatalf("round %d request failed: %v", round, err)
		}
	}

	if got := totalRequests.Load(); got != workers*rounds {
		t.Fatalf("totalRequests = %d, want %d", got, workers*rounds)
	}
	if got := acceptedConns.Load(); got > workers {
		t.Fatalf("accepted TCP connections = %d across %d requests (%d rounds x %d concurrent), want <= %d (connection reuse broken)", got, workers*rounds, rounds, workers, workers)
	}
}
