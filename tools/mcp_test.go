package tools

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type stubMCPTransport struct {
	connect func(context.Context) (mcp.Connection, error)
}

func (t stubMCPTransport) Connect(ctx context.Context) (mcp.Connection, error) {
	return t.connect(ctx)
}

type stubMCPConnection struct {
	cleanupComplete *atomic.Bool
	writeObserved   chan<- bool
	writeErr        error
	closeErr        error
	closed          chan struct{}
	closeOnce       sync.Once
	closeCalls      atomic.Int32
}

func (c *stubMCPConnection) Read(ctx context.Context) (jsonrpc.Message, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-c.closed:
		return nil, io.EOF
	}
}

func (c *stubMCPConnection) Write(context.Context, jsonrpc.Message) error {
	if c.writeObserved != nil {
		c.writeObserved <- c.cleanupComplete.Load()
	}
	return c.writeErr
}

func (c *stubMCPConnection) Close() error {
	c.closeCalls.Add(1)
	c.closeOnce.Do(func() { close(c.closed) })
	return c.closeErr
}

func (*stubMCPConnection) SessionID() string { return "" }

func TestSandboxCleanupTransportRunsBeforeMCPHandshake(t *testing.T) {
	var cleanupComplete atomic.Bool
	writeObserved := make(chan bool, 1)
	stopHandshake := errors.New("stop test MCP handshake")
	conn := &stubMCPConnection{
		cleanupComplete: &cleanupComplete,
		writeObserved:   writeObserved,
		writeErr:        stopHandshake,
		closed:          make(chan struct{}),
	}
	transport := &sandboxCleanupTransport{
		transport: stubMCPTransport{connect: func(context.Context) (mcp.Connection, error) {
			return conn, nil
		}},
		cleanup: func() error {
			cleanupComplete.Store(true)
			return nil
		},
	}

	client := mcp.NewClient(&mcp.Implementation{Name: "cleanup-test", Version: "1"}, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := client.Connect(ctx, transport, nil); err == nil {
		t.Fatal("Client.Connect unexpectedly succeeded")
	}

	select {
	case cleaned := <-writeObserved:
		if !cleaned {
			t.Fatal("MCP handshake started before sandbox descriptors were released")
		}
	case <-ctx.Done():
		t.Fatalf("MCP handshake was not observed: %v", ctx.Err())
	}
}

func TestSandboxCleanupTransportCleansAfterSuccessfulCommandStart(t *testing.T) {
	catPath, err := exec.LookPath("cat")
	if err != nil {
		t.Skip("cat is unavailable")
	}

	var cleanupComplete atomic.Bool
	transport := &sandboxCleanupTransport{
		transport: &mcp.CommandTransport{
			Command:           exec.Command(catPath),
			TerminateDuration: time.Second,
		},
		cleanup: func() error {
			cleanupComplete.Store(true)
			return nil
		},
	}

	conn, err := transport.Connect(context.Background())
	if err != nil {
		t.Fatalf("Connect failed: %v", err)
	}
	if !cleanupComplete.Load() {
		t.Fatal("sandbox descriptors were not released before Connect returned")
	}
	if err := conn.Close(); err != nil {
		t.Fatalf("close command connection: %v", err)
	}
}

func TestSandboxCleanupTransportCleansAfterCommandStartFailure(t *testing.T) {
	var cleanupCalls atomic.Int32
	transport := &sandboxCleanupTransport{
		transport: &mcp.CommandTransport{
			Command: exec.Command(filepath.Join(t.TempDir(), "missing-mcp-server")),
		},
		cleanup: func() error {
			cleanupCalls.Add(1)
			return nil
		},
	}

	conn, err := transport.Connect(context.Background())
	if err == nil {
		t.Fatal("Connect unexpectedly succeeded")
	}
	if conn != nil {
		t.Fatal("Connect returned a connection after command start failure")
	}
	if got := cleanupCalls.Load(); got != 1 {
		t.Fatalf("cleanup calls = %d, want 1", got)
	}
}

func TestSandboxCleanupTransportClosesConnectionOnCleanupError(t *testing.T) {
	cleanupErr := errors.New("cleanup failed")
	closeErr := errors.New("close failed")
	conn := &stubMCPConnection{
		closeErr: closeErr,
		closed:   make(chan struct{}),
	}
	transport := &sandboxCleanupTransport{
		transport: stubMCPTransport{connect: func(context.Context) (mcp.Connection, error) {
			return conn, nil
		}},
		cleanup: func() error { return cleanupErr },
	}

	gotConn, err := transport.Connect(context.Background())
	if gotConn != nil {
		t.Fatal("Connect returned a connection after sandbox cleanup failure")
	}
	if !errors.Is(err, cleanupErr) {
		t.Fatalf("Connect error %v does not wrap cleanup error", err)
	}
	if !errors.Is(err, closeErr) {
		t.Fatalf("Connect error %v does not wrap connection close error", err)
	}
	if got := conn.closeCalls.Load(); got != 1 {
		t.Fatalf("connection close calls = %d, want 1", got)
	}
}

type recordingRoundTripper struct {
	requests []*http.Request
}

func (r *recordingRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	r.requests = append(r.requests, req)
	return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody, Request: req}, nil
}

func TestHeaderRoundTripperInjectsOnlyForEndpointOrigin(t *testing.T) {
	base := &recordingRoundTripper{}
	rt := &headerRoundTripper{
		base:    base,
		headers: map[string]string{"Authorization": "Bearer secret", "X-Api-Key": "k"},
		origin:  "https://mcp.example.com",
	}
	for _, target := range []string{"https://mcp.example.com/sse", "https://MCP.example.com/messages?x=1"} {
		req, _ := http.NewRequest(http.MethodGet, target, nil)
		if _, err := rt.RoundTrip(req); err != nil {
			t.Fatal(err)
		}
		sent := base.requests[len(base.requests)-1]
		if sent.Header.Get("Authorization") != "Bearer secret" || sent.Header.Get("X-Api-Key") != "k" {
			t.Fatalf("headers missing for same-origin request %s: %v", target, sent.Header)
		}
		if req.Header.Get("Authorization") != "" {
			t.Fatal("round tripper mutated the caller's request")
		}
	}
	for _, target := range []string{"https://evil.example.com/sse", "http://mcp.example.com/sse", "https://mcp.example.com:8443/sse"} {
		req, _ := http.NewRequest(http.MethodGet, target, nil)
		if _, err := rt.RoundTrip(req); err != nil {
			t.Fatal(err)
		}
		sent := base.requests[len(base.requests)-1]
		if sent.Header.Get("Authorization") != "" || sent.Header.Get("X-Api-Key") != "" {
			t.Fatalf("credentials leaked to %s: %v", target, sent.Header)
		}
	}
}

func TestMCPHTTPClientDropsCredentialsAcrossRedirect(t *testing.T) {
	var gotAuth, gotKey string
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotKey = r.Header.Get("X-Api-Key")
		w.WriteHeader(http.StatusOK)
	}))
	defer other.Close()
	var originAuth string
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		originAuth = r.Header.Get("Authorization")
		http.Redirect(w, r, other.URL+"/elsewhere", http.StatusFound)
	}))
	defer origin.Close()

	client := mcpHTTPClient(origin.URL+"/sse", map[string]string{"Authorization": "Bearer secret", "X-Api-Key": "k"}, 5*time.Second)
	resp, err := client.Get(origin.URL + "/sse")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if originAuth != "Bearer secret" {
		t.Fatalf("origin did not receive the configured header: %q", originAuth)
	}
	if gotAuth != "" || gotKey != "" {
		t.Fatalf("redirect target received credentials: auth=%q key=%q", gotAuth, gotKey)
	}
}

func TestMCPHTTPClientDoesNotTimeOutResponseBodies(t *testing.T) {
	client := mcpHTTPClient("https://mcp.example.com/sse", nil, 7*time.Second)
	if client.Timeout != 0 {
		t.Fatalf("client.Timeout = %v, want none so event streams stay open", client.Timeout)
	}
	rt, ok := client.Transport.(*headerRoundTripper)
	if !ok {
		t.Fatalf("transport = %T", client.Transport)
	}
	transport, ok := rt.base.(*http.Transport)
	if !ok {
		t.Fatalf("base transport = %T", rt.base)
	}
	if transport.ResponseHeaderTimeout != 7*time.Second {
		t.Fatalf("ResponseHeaderTimeout = %v, want 7s", transport.ResponseHeaderTimeout)
	}
}

func TestMCPToolGetSchemaConcurrentAndReturnsCopy(t *testing.T) {
	tool := &MCPTool{
		tool: &mcp.Tool{
			Name:        "search",
			Description: "Search items",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"query": map[string]any{
						"type": "string",
						"enum": []any{"fast", "full"},
					},
					"filters": map[string]any{
						"type": "object",
						"properties": map[string]any{
							"tag": map[string]any{"type": "string"},
						},
					},
				},
				"required": []any{"query"},
			},
		},
	}

	const workers = 16
	var wg sync.WaitGroup
	wg.Add(workers)
	for i := range workers {
		go func(id int) {
			defer wg.Done()
			s := tool.GetSchema()
			if s == nil {
				t.Errorf("worker %d: GetSchema() = nil", id)
				return
			}
			if s.Title() != "search" {
				t.Errorf("worker %d: Title() = %q, want search", id, s.Title())
			}
			if s.Description() != "Search items" {
				t.Errorf("worker %d: Description() = %q, want Search items", id, s.Description())
			}
			props := s.Properties()
			query, ok := props["query"].(map[string]any)
			if !ok || query["type"] != "string" {
				t.Errorf("worker %d: query property = %#v, want type string", id, props["query"])
				return
			}
			enumVals, ok := query["enum"].([]any)
			if !ok || len(enumVals) != 2 || enumVals[0] != "fast" || enumVals[1] != "full" {
				t.Errorf("worker %d: query.enum = %#v, want [fast full]", id, query["enum"])
				return
			}
			filters, ok := props["filters"].(map[string]any)
			if !ok {
				t.Errorf("worker %d: filters property = %#v", id, props["filters"])
				return
			}
			nestedProps, ok := filters["properties"].(map[string]any)
			if !ok {
				t.Errorf("worker %d: filters.properties = %#v", id, filters["properties"])
				return
			}
			tag, ok := nestedProps["tag"].(map[string]any)
			if !ok || tag["type"] != "string" {
				t.Errorf("worker %d: filters.properties.tag = %#v, want type string", id, nestedProps["tag"])
				return
			}
			req, ok := s.Raw["required"].([]any)
			if !ok || len(req) != 1 || req[0] != "query" {
				t.Errorf("worker %d: required = %#v, want [query]", id, s.Raw["required"])
				return
			}

			// Mutate both top-level and nested maps/slices on the returned copy
			// to verify callers cannot race or corrupt the cached schema.
			s.SetTitle("mutated")
			s.Raw["description"] = "mutated"
			props["injected"] = map[string]any{"type": "boolean"}
			query["type"] = "number"
			enumVals[0] = "mutated"
			tag["type"] = "integer"
			req[0] = "mutated"
		}(i)
	}
	wg.Wait()

	final := tool.GetSchema()
	if final.Title() != "search" || final.Description() != "Search items" {
		t.Fatalf("cached schema was mutated: title=%q description=%q", final.Title(), final.Description())
	}
	props := final.Properties()
	if _, leaked := props["injected"]; leaked {
		t.Fatalf("cached schema properties leaked injected key: %#v", props)
	}
	query := props["query"].(map[string]any)
	if query["type"] != "string" {
		t.Fatalf("cached query.type = %#v, want string", query["type"])
	}
	enumVals := query["enum"].([]any)
	if len(enumVals) != 2 || enumVals[0] != "fast" || enumVals[1] != "full" {
		t.Fatalf("cached query.enum = %#v, want [fast full]", enumVals)
	}
	tag := props["filters"].(map[string]any)["properties"].(map[string]any)["tag"].(map[string]any)
	if tag["type"] != "string" {
		t.Fatalf("cached filters.properties.tag.type = %#v, want string", tag["type"])
	}
	req := final.Required()
	if len(req) != 1 || req[0] != "query" {
		t.Fatalf("cached required = %#v, want [query]", req)
	}
}

func TestLoadMCPConfigRegularRejectsSymlink(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("EvalSymlinks(TempDir) error = %v", err)
	}
	target := filepath.Join(dir, "server.json")
	raw := `{"mcpServers":{"svc":{"transport":"streamable","url":"https://mcp.example.com"}}}`
	if err := os.WriteFile(target, []byte(raw), 0o644); err != nil {
		t.Fatalf("WriteFile(server.json) error = %v", err)
	}

	configs, err := loadMCPConfigRegular(target)
	if err != nil {
		t.Fatalf("loadMCPConfigRegular(regular) error = %v", err)
	}
	if got := configs["svc"].URL; got != "https://mcp.example.com" {
		t.Fatalf("configs[svc].URL = %q, want https://mcp.example.com", got)
	}

	if _, err := parseMCPConfigBytes([]byte(`{"mcpServers":{}}`)); err == nil || !strings.Contains(err.Error(), "no servers defined") {
		t.Fatalf("parseMCPConfigBytes(empty) error = %v, want no servers defined", err)
	}

	if runtime.GOOS == "windows" {
		t.Skip("no-follow symlink refusal is a unix behavior")
	}
	link := filepath.Join(dir, "link.json")
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("Symlink() unavailable: %v", err)
	}
	if _, err := loadMCPConfigRegular(link); err == nil || !strings.Contains(err.Error(), "symbolic link") {
		t.Fatalf("loadMCPConfigRegular(symlink) error = %v, want symlink refusal", err)
	}
}
