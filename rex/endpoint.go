package rex

import (
	"io/fs"
	"net"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
)

type endpointKind int

const (
	endpointUnix endpointKind = iota
	endpointHTTP
	endpointCLIOnly
)

type endpoint struct {
	kind          endpointKind
	raw           string // display form (e.g. unix:///path or http://127.0.0.1:7297)
	addr          string // net.Dial address (socket path or host:port)
	hostHeader    string // HTTP Host header
	controlPath   string // WebSocket path (default /api/control)
	helpPath      string // HTTP help path (default /api/help)
	tls           bool
	tlsServerName string
	exists        bool // for default local discovery, whether a live socket was observed
}

func (e endpoint) httpBaseURL() string {
	scheme := "http"
	if e.tls {
		scheme = "https"
	}
	return scheme + "://" + e.hostHeader
}

// resolveEndpoint determines how to reach the Rex server configured on c.
func resolveEndpoint(server string, getenv func(string) string) endpoint {
	if getenv == nil {
		getenv = os.Getenv
	}
	if s := strings.TrimSpace(server); s != "" {
		return classifyEndpoint(s)
	}
	if s := strings.TrimSpace(getenv("REX_SERVER")); s != "" {
		return classifyEndpoint(s)
	}

	var candidates []string
	if dir := strings.TrimSpace(getenv("REX_RUNTIME_DIR")); dir != "" && filepath.IsAbs(dir) {
		candidates = append(candidates, filepath.Join(filepath.Clean(dir), "server.sock"))
	}
	candidates = append(candidates, defaultEndpointCandidates(getenv)...)

	if len(candidates) == 0 {
		return endpoint{kind: endpointCLIOnly}
	}

	for _, candidate := range candidates {
		if candidate == "" || !filepath.IsAbs(candidate) {
			continue
		}
		cleaned := filepath.Clean(candidate)
		if isLiveUnixSocket(cleaned) {
			return unixEndpoint(cleaned, true)
		}
	}
	// No live socket found yet; return the primary candidate so dialing
	// reports ErrUnreachable (or triggers autostart when explicitly enabled).
	return unixEndpoint(filepath.Clean(candidates[0]), false)
}

func classifyEndpoint(raw string) endpoint {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return endpoint{kind: endpointCLIOnly}
	}
	if strings.HasPrefix(raw, "unix://") {
		u, err := url.Parse(raw)
		if err != nil || u.Path == "" || !filepath.IsAbs(u.Path) {
			return endpoint{kind: endpointCLIOnly, raw: raw}
		}
		p := filepath.Clean(u.Path)
		return unixEndpoint(p, isLiveUnixSocket(p))
	}
	if filepath.IsAbs(raw) && !strings.Contains(raw, "://") {
		p := filepath.Clean(raw)
		return unixEndpoint(p, isLiveUnixSocket(p))
	}
	if strings.Contains(raw, "://") {
		u, err := url.Parse(raw)
		if err != nil || u.Host == "" {
			return endpoint{kind: endpointCLIOnly, raw: raw}
		}
		switch strings.ToLower(u.Scheme) {
		case "http", "ws":
			return httpEndpoint(u, false, raw)
		case "https", "wss":
			return httpEndpoint(u, true, raw)
		default:
			// ssh://, tailnet://, etc. are handled by the rex CLI.
			return endpoint{kind: endpointCLIOnly, raw: raw}
		}
	}
	// Bare host:port (for example "127.0.0.1:7297" or "[::1]:7297").
	if host, port, err := net.SplitHostPort(raw); err == nil && host != "" && port != "" {
		u := &url.URL{Scheme: "http", Host: raw}
		return httpEndpoint(u, false, "http://"+raw)
	}
	// Bare host label (for example "devbox") or named pipe -> CLI fallback.
	return endpoint{kind: endpointCLIOnly, raw: raw}
}

func unixEndpoint(sockPath string, exists bool) endpoint {
	u := &url.URL{Scheme: "unix", Path: sockPath}
	return endpoint{
		kind:        endpointUnix,
		raw:         u.String(),
		addr:        sockPath,
		hostHeader:  "rex",
		controlPath: "/api/control",
		helpPath:    "/api/help",
		exists:      exists,
	}
}

func httpEndpoint(u *url.URL, useTLS bool, raw string) endpoint {
	host := u.Hostname()
	port := u.Port()
	if port == "" {
		if useTLS {
			port = "443"
		} else {
			port = "80"
		}
	}
	basePath := strings.TrimSuffix(u.Path, "/")
	basePath = strings.TrimSuffix(basePath, "/api/control")
	basePath = strings.TrimSuffix(basePath, "/api/help")
	return endpoint{
		kind:          endpointHTTP,
		raw:           raw,
		addr:          net.JoinHostPort(host, port),
		hostHeader:    u.Host,
		controlPath:   path.Join("/", basePath, "api/control"),
		helpPath:      path.Join("/", basePath, "api/help"),
		tls:           useTLS,
		tlsServerName: host,
		exists:        true,
	}
}

func isLiveUnixSocket(sockPath string) bool {
	real, err := filepath.EvalSymlinks(sockPath)
	if err != nil {
		return false
	}
	info, err := os.Lstat(real)
	if err != nil {
		return false
	}
	return info.Mode()&fs.ModeSocket != 0
}
