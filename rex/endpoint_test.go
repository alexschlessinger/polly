package rex

import (
	"net"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestClassifyEndpoint(t *testing.T) {
	cases := []struct {
		raw      string
		wantKind endpointKind
		wantAddr string
		wantTLS  bool
		wantPath string
	}{
		{raw: "unix:///tmp/rex/server.sock", wantKind: endpointUnix, wantAddr: "/tmp/rex/server.sock", wantPath: "/api/control"},
		{raw: "/tmp/rex/server.sock", wantKind: endpointUnix, wantAddr: "/tmp/rex/server.sock", wantPath: "/api/control"},
		{raw: "ws://127.0.0.1:7297/api/control", wantKind: endpointHTTP, wantAddr: "127.0.0.1:7297", wantPath: "/api/control"},
		{raw: "wss://rex.example.com", wantKind: endpointHTTP, wantAddr: "rex.example.com:443", wantTLS: true, wantPath: "/api/control"},
		{raw: "http://127.0.0.1:8080/sub", wantKind: endpointHTTP, wantAddr: "127.0.0.1:8080", wantPath: "/sub/api/control"},
		{raw: "127.0.0.1:7297", wantKind: endpointHTTP, wantAddr: "127.0.0.1:7297", wantPath: "/api/control"},
		{raw: "devbox", wantKind: endpointCLIOnly},
		{raw: "ssh://devbox", wantKind: endpointCLIOnly},
		{raw: "tailnet://devbox", wantKind: endpointCLIOnly},
	}

	for _, tc := range cases {
		t.Run(tc.raw, func(t *testing.T) {
			ep := classifyEndpoint(tc.raw)
			if ep.kind != tc.wantKind {
				t.Fatalf("kind = %v, want %v (ep=%+v)", ep.kind, tc.wantKind, ep)
			}
			if tc.wantAddr != "" && ep.addr != tc.wantAddr {
				t.Fatalf("addr = %q, want %q", ep.addr, tc.wantAddr)
			}
			if ep.tls != tc.wantTLS {
				t.Fatalf("tls = %v, want %v", ep.tls, tc.wantTLS)
			}
			if tc.wantPath != "" && ep.controlPath != tc.wantPath {
				t.Fatalf("controlPath = %q, want %q", ep.controlPath, tc.wantPath)
			}
		})
	}
}

func TestResolveEndpointLiveUnixSocket(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix sockets only")
	}
	dir, err := os.MkdirTemp("/tmp", "polly-rex-ep-*")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })

	sock := filepath.Join(dir, "server.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatalf("net.Listen unix: %v", err)
	}
	defer ln.Close()

	ep := resolveEndpoint("", envMap(map[string]string{
		"REX_RUNTIME_DIR": dir,
	}))
	if ep.kind != endpointUnix || !ep.exists || ep.addr != sock {
		t.Fatalf("resolveEndpoint = %+v, want live unix socket %q", ep, sock)
	}

	// Regular file is not treated as an existing live socket.
	missingDir := t.TempDir()
	epMissing := resolveEndpoint("", envMap(map[string]string{
		"REX_RUNTIME_DIR": missingDir,
	}))
	if epMissing.kind != endpointUnix || epMissing.exists {
		t.Fatalf("missing socket resolveEndpoint = %+v, want exists=false", epMissing)
	}
}
