package httpx

import (
	"net"
	"net/http"
	"sync"
	"time"
)

const (
	defaultMaxIdleConns        = 512
	defaultMaxIdleConnsPerHost = 256
)

// The shared transport is built on first use, not at package init, so a host
// that installs its own http.DefaultTransport before making a request has it
// cloned here.
var (
	defaultOnce      sync.Once
	defaultTransport http.RoundTripper
	defaultClient    *http.Client
)

func initDefaults() {
	defaultTransport = newDefaultTransport()
	defaultClient = &http.Client{Transport: defaultTransport}
}

func newDefaultTransport() http.RoundTripper {
	if base, ok := http.DefaultTransport.(*http.Transport); ok && base != nil {
		t := base.Clone()
		t.MaxIdleConns = defaultMaxIdleConns
		t.MaxIdleConnsPerHost = defaultMaxIdleConnsPerHost
		return t
	}
	return &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: (&net.Dialer{
			Timeout:   30 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          defaultMaxIdleConns,
		MaxIdleConnsPerHost:   defaultMaxIdleConnsPerHost,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
	}
}

// DefaultTransport returns the shared pooled RoundTripper used by DefaultClient.
// Callers must not mutate it.
func DefaultTransport() http.RoundTripper {
	defaultOnce.Do(initDefaults)
	return defaultTransport
}

// DefaultClient returns the shared pooled HTTP client used when no custom
// client is supplied. Callers must not mutate it.
func DefaultClient() *http.Client {
	defaultOnce.Do(initDefaults)
	return defaultClient
}

// ClientOption configures the HTTP client used for provider requests.
type ClientOption func(*clientOptions)
type clientOptions struct {
	client   *http.Client
	terminal func(error) bool
}

// WithHTTPClient supplies a caller-owned client. It is reused without mutation;
// nil uses a default client. The caller must not mutate it while requests run.
func WithHTTPClient(client *http.Client) ClientOption {
	return func(o *clientOptions) { o.client = client }
}

// WithTerminalError marks converted non-2xx errors that no retry can fix,
// so the retrier returns them at once instead of waiting out the server's
// Retry-After hint.
func WithTerminalError(fn func(error) bool) ClientOption {
	return func(o *clientOptions) { o.terminal = fn }
}

// TerminalError resolves the terminal-error predicate, nil when none was
// given.
func TerminalError(opts ...ClientOption) func(error) bool {
	var o clientOptions
	for _, opt := range opts {
		if opt != nil {
			opt(&o)
		}
	}
	return o.terminal
}

// HTTPClient resolves options once during construction.
func HTTPClient(opts ...ClientOption) *http.Client {
	var o clientOptions
	for _, opt := range opts {
		if opt != nil {
			opt(&o)
		}
	}
	if o.client != nil {
		return o.client
	}
	return DefaultClient()
}
