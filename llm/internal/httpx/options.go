package httpx

import (
	"fmt"
	"net"
	"net/http"
	"runtime"
	"runtime/debug"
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

func resolveOptions(opts ...ClientOption) clientOptions {
	var o clientOptions
	for _, opt := range opts {
		if opt != nil {
			opt(&o)
		}
	}
	return o
}

// TerminalError resolves the terminal-error predicate, nil when none was
// given.
func TerminalError(opts ...ClientOption) func(error) bool {
	return resolveOptions(opts...).terminal
}

// HTTPClient resolves options once during construction.
func HTTPClient(opts ...ClientOption) *http.Client {
	if client := resolveOptions(opts...).client; client != nil {
		return client
	}
	return DefaultClient()
}

// UserAgent identifies the harness build in provider HTTP logs.
var UserAgent = sync.OnceValue(func() string {
	return fmt.Sprintf("polly/%s (%s %s)", buildVersion(), runtime.GOOS, runtime.GOARCH)
})

// buildVersion is the module version when the binary was built from a
// tagged release, else the commit it was built from, else "dev".
func buildVersion() string {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return "dev"
	}
	if v := info.Main.Version; v != "" && v != "(devel)" {
		return v
	}
	for _, setting := range info.Settings {
		if setting.Key == "vcs.revision" && setting.Value != "" {
			return setting.Value[:min(8, len(setting.Value))]
		}
	}
	return "dev"
}
