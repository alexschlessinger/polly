package tools

import (
	"bufio"
	"context"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/alexschlessinger/pollytool/rex"
	"github.com/alexschlessinger/pollytool/tools/sandbox"
)

type fakeRexToolRunner struct {
	last rex.CommandSpec
	fn   func(ctx context.Context, spec rex.CommandSpec) (rex.CommandResult, error)
}

func (f *fakeRexToolRunner) Run(ctx context.Context, spec rex.CommandSpec) (rex.CommandResult, error) {
	f.last = spec
	if f.fn != nil {
		return f.fn(ctx, spec)
	}
	return rex.CommandResult{Stdout: []byte("{}")}, nil
}

func (f *fakeRexToolRunner) Start(context.Context, rex.CommandSpec) (rex.StreamProcess, error) {
	return nil, errors.New("unused")
}

func TestRexToolsOptInAndSandboxFailClosed(t *testing.T) {
	// Generic registry must not offer or install any Rex tools.
	generic := NewToolRegistry(nil)
	defer generic.Close()
	for _, name := range RexToolNames {
		if generic.HasNativeTool(name) {
			t.Fatalf("generic registry unexpectedly offers %s", name)
		}
	}

	// Native registry without sandbox or WithUnsafeNoSandbox fails closed.
	strict := NewToolRegistry(nil, WithNativeTools())
	defer strict.Close()
	for _, name := range RexToolNames {
		if !strict.HasNativeTool(name) {
			t.Fatalf("native registry missing %s", name)
		}
		if _, err := strict.LoadToolAuto(name); err == nil {
			t.Fatalf("LoadToolAuto(%s) succeeded without sandbox or WithUnsafeNoSandbox", name)
		}
	}

	// Native registry with sandbox factory loads Rex tools with active sandbox metadata.
	factory := mockSandboxFactory(&mockSandbox{})
	sandboxed := NewToolRegistry(nil, WithNativeTools(), WithSandboxFactory(factory, sandbox.DefaultConfig()))
	defer sandboxed.Close()
	for _, name := range RexToolNames {
		loaded, err := sandboxed.LoadToolAuto(name)
		if err != nil {
			t.Fatalf("LoadToolAuto(%s) with sandbox: %v", name, err)
		}
		if loaded.Type != "native" || len(loaded.Servers) != 1 || len(loaded.Servers[0].ToolNames) != 1 {
			t.Fatalf("LoadToolAuto(%s) = %+v, want 1 native tool", name, loaded)
		}
		tool, ok := sandboxed.Get(name)
		if !ok {
			t.Fatalf("registry missing loaded tool %s", name)
		}
		capable, active := SandboxState(tool)
		if !capable || !active {
			t.Fatalf("%s SandboxState = (%v, %v), want (true, true)", name, capable, active)
		}
		if name == "rex_inspect" && !ReadsOnly(tool) {
			t.Fatalf("rex_inspect must implement ReadOnlyTool")
		}
		if name != "rex_inspect" && ReadsOnly(tool) {
			t.Fatalf("%s must not claim ReadsOnly", name)
		}
	}
}

func TestRexToolsExecuteWithFakeRunner(t *testing.T) {
	runner := &fakeRexToolRunner{}
	inspect := &rexInspectTool{rexToolBase: rexToolBase{name: "rex_inspect", runner: runner}}
	layout := &rexLayoutTool{rexToolBase: rexToolBase{name: "rex_layout", runner: runner}}
	term := &rexTerminalTool{rexToolBase: rexToolBase{name: "rex_terminal", runner: runner}}
	luaTool := &rexLuaTool{rexToolBase: rexToolBase{name: "rex_lua", runner: runner}}
	apiTool := &rexAPITool{rexToolBase: rexToolBase{name: "rex_api", runner: runner}}
	clientTool := &rexClientTool{rexToolBase: rexToolBase{name: "rex_client", runner: runner}}

	// 1. rex_inspect version
	runner.fn = func(_ context.Context, _ rex.CommandSpec) (rex.CommandResult, error) {
		return rex.CommandResult{Stdout: []byte(`{"rex_version":"0.1.0-preview.21","api_revision":18}`)}, nil
	}
	out, err := inspect.ExecuteOutput(context.Background(), map[string]any{"action": "version"})
	if err != nil {
		t.Fatalf("rex_inspect version: %v", err)
	}
	if !strings.Contains(out.Text, "0.1.0-preview.21") {
		t.Fatalf("unexpected inspect output: %s", out.Text)
	}

	// 2. rex_layout new_split
	runner.fn = func(_ context.Context, spec rex.CommandSpec) (rex.CommandResult, error) {
		if !strings.Contains(string(spec.Stdin), `"direction":"horizontal"`) {
			t.Fatalf("unexpected split stdin: %s", string(spec.Stdin))
		}
		return rex.CommandResult{Stdout: []byte(`{"anchor_id":"b1","block_ids":["b2"],"split_ids":["sp1"],"revision":3}`)}, nil
	}
	if _, err := layout.ExecuteOutput(context.Background(), map[string]any{
		"action":    "new_split",
		"session":   "s1",
		"anchor_id": "b1",
		"direction": "horizontal",
		"side":      "after",
		"label":     "tests",
		"command":   []any{"go", "test", "./..."},
		"keep_open": true,
	}); err != nil {
		t.Fatalf("rex_layout new_split: %v", err)
	}

	// 3. rex_terminal capture returns raw text
	runner.fn = func(_ context.Context, _ rex.CommandSpec) (rex.CommandResult, error) {
		return rex.CommandResult{Stdout: []byte(`{"content":"PASS\n","eof":true,"total":5}`)}, nil
	}
	capOut, err := term.ExecuteOutput(context.Background(), map[string]any{
		"action":  "capture",
		"session": "s1",
		"block":   "b2",
		"trim":    true,
	})
	if err != nil {
		t.Fatalf("rex_terminal capture: %v", err)
	}
	if capOut.Text != "PASS\n" {
		t.Fatalf("capture text = %q, want %q", capOut.Text, "PASS\n")
	}

	// 4. rex_lua
	runner.fn = func(_ context.Context, spec rex.CommandSpec) (rex.CommandResult, error) {
		if string(spec.Stdin) != "return {ok = true}" {
			t.Fatalf("lua stdin = %q", string(spec.Stdin))
		}
		return rex.CommandResult{Stdout: []byte(`{"ok":true}`)}, nil
	}
	luaOut, err := luaTool.ExecuteOutput(context.Background(), map[string]any{
		"script": "return {ok = true}",
		"args":   map[string]any{"k": "v"},
	})
	if err != nil {
		t.Fatalf("rex_lua: %v", err)
	}
	if !strings.Contains(luaOut.Text, `"ok": true`) {
		t.Fatalf("unexpected lua output: %s", luaOut.Text)
	}

	// 5. rex_api injects block_id when block is supplied
	runner.fn = func(_ context.Context, spec rex.CommandSpec) (rex.CommandResult, error) {
		var body map[string]any
		if err := json.Unmarshal(spec.Stdin, &body); err != nil {
			t.Fatalf("decode api stdin: %v", err)
		}
		if body["block_id"] != "b2" {
			t.Fatalf("expected injected block_id=b2, got %v", body)
		}
		return rex.CommandResult{Stdout: []byte(`{"status":"ok"}`)}, nil
	}
	if _, err := apiTool.ExecuteOutput(context.Background(), map[string]any{
		"method":  "com.superlogical.terminal.ports",
		"session": "s1",
		"block":   "b2",
	}); err != nil {
		t.Fatalf("rex_api: %v", err)
	}

	// 6. rex_client Remote Control refusal maps to structured ToolError
	runner.fn = func(_ context.Context, _ rex.CommandSpec) (rex.CommandResult, error) {
		return rex.CommandResult{
			ExitCode: 1,
			Stderr:   []byte("Error: Rex.app is not accepting actions. Turn on Remote Control.\n"),
		}, nil
	}
	_, err = clientTool.ExecuteOutput(context.Background(), map[string]any{
		"action":    "perform",
		"client_id": "client:1",
		"name":      "client.sidebar.toggle",
	})
	var toolErr *ToolError
	if !errors.As(err, &toolErr) {
		t.Fatalf("expected *ToolError, got %T: %v", err, err)
	}
	if toolErr.Code != "remote_control_disabled" {
		t.Fatalf("ToolError.Code = %q, want remote_control_disabled", toolErr.Code)
	}
}

func TestRexToolRebindsAcrossExecutionContext(t *testing.T) {
	parent := NewToolRegistry(nil, WithNativeTools(), WithUnsafeNoSandbox())
	defer parent.Close()
	if _, err := parent.LoadToolAuto("rex_inspect"); err != nil {
		t.Fatalf("LoadToolAuto: %v", err)
	}
	bound, omitted, err := parent.BindExecutionContext(ExecutionContext{Root: t.TempDir()}, nil)
	if err != nil {
		t.Fatalf("BindExecutionContext: %v", err)
	}
	defer bound.Close()
	if len(omitted) != 0 {
		t.Fatalf("unexpected omitted tools: %v", omitted)
	}
	if _, ok := bound.Get("rex_inspect"); !ok {
		t.Fatalf("bound registry missing rex_inspect")
	}
}

func TestRexToolsRebuildOnSandboxPolicyChange(t *testing.T) {
	extraDir := realTempDir(t)
	layerDir := realTempDir(t)
	factory := func(cfg sandbox.Config) (sandbox.Sandbox, error) {
		return &mockSandbox{}, nil
	}
	reg := NewToolRegistry(nil, WithNativeTools(), WithSandboxFactory(factory, sandbox.Config{}))
	defer reg.Close()

	for _, name := range RexToolNames {
		if _, err := reg.LoadToolAuto(name); err != nil {
			t.Fatalf("LoadToolAuto(%s): %v", name, err)
		}
	}

	// Widening via SetSandboxLayer must rebuild every loaded rex_* tool.
	change, err := reg.SetSandboxLayer("workspace-profile", &SandboxLayer{
		Config: sandbox.Config{ReadPaths: []string{layerDir}},
	})
	if err != nil {
		t.Fatalf("SetSandboxLayer(add): %v", err)
	}
	for _, name := range RexToolNames {
		if !slices.Contains(change.Rebuilt, name) {
			t.Fatalf("expected %s in Rebuilt %v", name, change.Rebuilt)
		}
		tool, ok := reg.Get(name)
		if !ok {
			t.Fatalf("missing tool %s", name)
		}
		info := SandboxDetails(tool)
		if !info.Active || info.Config == nil || !slices.Contains(info.Config.ReadPaths, layerDir) {
			t.Fatalf("%s did not receive layer ReadPaths %q: %+v", name, layerDir, info.Config)
		}
	}

	// Removing the layer must revoke the grant from every loaded rex_* tool.
	change, err = reg.SetSandboxLayer("workspace-profile", nil)
	if err != nil {
		t.Fatalf("SetSandboxLayer(remove): %v", err)
	}
	for _, name := range RexToolNames {
		if !slices.Contains(change.Rebuilt, name) {
			t.Fatalf("expected %s in Rebuilt on revoke: %v", name, change.Rebuilt)
		}
		tool, _ := reg.Get(name)
		info := SandboxDetails(tool)
		if info.Config == nil || slices.Contains(info.Config.ReadPaths, layerDir) {
			t.Fatalf("%s retained revoked layer ReadPaths %q: %+v", name, layerDir, info.Config)
		}
	}

	// AppendBaseReadPaths must rebuild every loaded rex_* tool as well.
	change, err = reg.AppendBaseReadPaths(extraDir)
	if err != nil {
		t.Fatalf("AppendBaseReadPaths: %v", err)
	}
	for _, name := range RexToolNames {
		if !slices.Contains(change.Rebuilt, name) {
			t.Fatalf("expected %s in Rebuilt after AppendBaseReadPaths: %v", name, change.Rebuilt)
		}
		tool, _ := reg.Get(name)
		info := SandboxDetails(tool)
		if info.Config == nil || !slices.Contains(info.Config.ReadPaths, extraDir) {
			t.Fatalf("%s missing appended base ReadPaths %q: %+v", name, extraDir, info.Config)
		}
	}
}

// testRexDirectDialer returns an in-process mock Rex control WebSocket dialer
// over net.Pipe() so direct-API tool tests run hermetically without needing
// a rex binary on PATH or host socket connect permissions.
func testRexDirectDialer(version string) rex.DialFunc {
	return func(_ context.Context, _, _ string) (net.Conn, error) {
		clientConn, serverConn := net.Pipe()
		go serveMockRexControl(serverConn, version)
		return clientConn, nil
	}
}

func serveMockRexControl(conn net.Conn, version string) {
	defer conn.Close()
	br := bufio.NewReader(conn)
	req, err := http.ReadRequest(br)
	if err != nil {
		return
	}
	h := sha1.New()
	_, _ = io.WriteString(h, req.Header.Get("Sec-WebSocket-Key")+"258EAFA5-E914-47DA-95CA-C5AB0DC85B11")
	accept := base64.StdEncoding.EncodeToString(h.Sum(nil))
	fmt.Fprintf(conn, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: %s\r\nSec-WebSocket-Protocol: rex.control.v1\r\n\r\n", accept)

	writeText := func(v any) error {
		b, _ := json.Marshal(v)
		var hdr [4]byte
		hdr[0] = 0x81
		hdrLen := 2
		if len(b) <= 125 {
			hdr[1] = byte(len(b))
		} else {
			hdr[1] = 126
			binary.BigEndian.PutUint16(hdr[2:4], uint16(len(b)))
			hdrLen = 4
		}
		_, err := conn.Write(append(hdr[:hdrLen], b...))
		return err
	}
	readFrame := func() (byte, []byte, error) {
		var hdr [2]byte
		if _, err := io.ReadFull(br, hdr[:]); err != nil {
			return 0, nil, err
		}
		op := hdr[0] & 0x0f
		masked := hdr[1]&0x80 != 0
		n := uint64(hdr[1] & 0x7f)
		if n == 126 {
			var ext [2]byte
			if _, err := io.ReadFull(br, ext[:]); err != nil {
				return 0, nil, err
			}
			n = uint64(binary.BigEndian.Uint16(ext[:]))
		}
		var mask [4]byte
		if masked {
			if _, err := io.ReadFull(br, mask[:]); err != nil {
				return 0, nil, err
			}
		}
		buf := make([]byte, n)
		if n > 0 {
			if _, err := io.ReadFull(br, buf); err != nil {
				return 0, nil, err
			}
			if masked {
				for i := range buf {
					buf[i] ^= mask[i&3]
				}
			}
		}
		return op, buf, nil
	}

	// Consume hello, reply with welcome.
	if _, _, err := readFrame(); err != nil {
		return
	}
	_ = writeText(map[string]any{
		"type":         "welcome",
		"protocol":     "rex.control.v1",
		"limits":       map[string]any{"max_message_bytes": 1 << 20},
		"api_revision": 24,
	})

	for {
		op, payload, err := readFrame()
		if err != nil || op == 0x8 {
			return
		}
		if op != 0x1 {
			continue
		}
		var reqMsg struct {
			ID     string `json:"id"`
			Method string `json:"method"`
		}
		if err := json.Unmarshal(payload, &reqMsg); err != nil {
			return
		}
		var res any = map[string]any{}
		switch reqMsg.Method {
		case "session.attach_all":
			res = map[string]any{"sessions": []any{}}
		case "server.version":
			res = map[string]any{"rex_version": version, "api_revision": 24}
		}
		_ = writeText(map[string]any{"type": "response", "id": reqMsg.ID, "seq": 0, "payload": res})
	}
}

func TestRexToolsDirectAPIAndSandboxPolicyEnforcement(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix socket policy test requires Unix")
	}
	dir, err := os.MkdirTemp("/tmp", "polly-rex-tool-*")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })

	sockPath := filepath.Join(dir, "server.sock")
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("net.Listen unix: %v", err)
	}
	defer ln.Close()

	// Empty PATH proves the direct API path never invokes any rex binary.
	t.Setenv("PATH", "")
	t.Setenv("REX_SERVER", "")
	t.Setenv("REX_RUNTIME_DIR", dir)

	dialed := 0
	mockDial := func(ctx context.Context, network, addr string) (net.Conn, error) {
		dialed++
		return testRexDirectDialer("0.1.0-direct")(ctx, network, addr)
	}

	// 1. Unsandboxed tool succeeds via direct API with empty PATH.
	unsandboxed := &rexInspectTool{rexToolBase: rexToolBase{
		name:   "rex_inspect",
		dialFn: mockDial,
	}}
	out, err := unsandboxed.ExecuteOutput(context.Background(), map[string]any{"action": "version"})
	if err != nil {
		t.Fatalf("unsandboxed direct API version: %v", err)
	}
	if !strings.Contains(out.Text, "0.1.0-direct") {
		t.Fatalf("unexpected version output: %s", out.Text)
	}

	// 2. Sandboxed WITHOUT AllowUnixSockets fails closed before dialing.
	dialed = 0
	deniedCfg, err := sandbox.PrepareConfig(sandbox.Config{PassEnv: []string{"REX_RUNTIME_DIR"}})
	if err != nil {
		t.Fatalf("PrepareConfig denied: %v", err)
	}
	deniedTool := &rexInspectTool{rexToolBase: rexToolBase{
		name:       "rex_inspect",
		sandbox:    &mockSandbox{},
		sandboxCfg: &deniedCfg,
		dialFn:     mockDial,
	}}
	_, err = deniedTool.ExecuteOutput(context.Background(), map[string]any{"action": "version"})
	var toolErr *ToolError
	if !errors.As(err, &toolErr) || toolErr.Code != "sandbox_denied" {
		t.Fatalf("sandboxed without socket grant err = %v, want sandbox_denied", err)
	}
	if dialed != 0 {
		t.Fatalf("dialer was invoked %d times despite sandbox denial", dialed)
	}

	// 3. Sandboxed WITH AllowUnixSockets + PassEnv succeeds via direct API.
	grantedCfg, err := sandbox.PrepareConfig(sandbox.Config{
		AllowUnixSockets: []string{sockPath},
		PassEnv:          []string{"REX_RUNTIME_DIR", "REX_SESSION", "REX_BLOCK"},
	})
	if err != nil {
		t.Fatalf("PrepareConfig granted: %v", err)
	}
	grantedTool := &rexInspectTool{rexToolBase: rexToolBase{
		name:       "rex_inspect",
		sandbox:    &mockSandbox{},
		sandboxCfg: &grantedCfg,
		dialFn:     mockDial,
	}}
	out, err = grantedTool.ExecuteOutput(context.Background(), map[string]any{"action": "version"})
	if err != nil {
		t.Fatalf("sandboxed with socket grant version: %v", err)
	}
	if !strings.Contains(out.Text, "0.1.0-direct") {
		t.Fatalf("unexpected granted output: %s", out.Text)
	}

	// 4. Sandboxed WITHOUT AllowNetwork blocks direct ws:// TCP targets.
	dialed = 0
	_, err = grantedTool.ExecuteOutput(context.Background(), map[string]any{
		"action": "version",
		"server": "ws://127.0.0.1:7297",
	})
	if !errors.As(err, &toolErr) || toolErr.Code != "sandbox_denied" {
		t.Fatalf("sandboxed ws:// without AllowNetwork err = %v, want sandbox_denied", err)
	}
	if dialed != 0 {
		t.Fatalf("dialer was invoked %d times despite network denial", dialed)
	}

	// 5. Sandboxed WITH AllowNetwork allows direct ws:// targets.
	netCfg, err := sandbox.PrepareConfig(sandbox.Config{AllowNetwork: true})
	if err != nil {
		t.Fatalf("PrepareConfig net: %v", err)
	}
	netTool := &rexInspectTool{rexToolBase: rexToolBase{
		name:       "rex_inspect",
		sandbox:    &mockSandbox{},
		sandboxCfg: &netCfg,
		dialFn:     mockDial,
	}}
	out, err = netTool.ExecuteOutput(context.Background(), map[string]any{
		"action": "version",
		"server": "ws://127.0.0.1:7297",
	})
	if err != nil {
		t.Fatalf("sandboxed ws:// with AllowNetwork: %v", err)
	}
	if !strings.Contains(out.Text, "0.1.0-direct") {
		t.Fatalf("unexpected ws:// output: %s", out.Text)
	}

	// 6. Revoking socket grant via SetSandboxLayer immediately blocks subsequent calls.
	factory := func(cfg sandbox.Config) (sandbox.Sandbox, error) {
		return &mockSandbox{}, nil
	}
	reg := NewToolRegistry(nil, WithNativeTools(), WithSandboxFactory(factory, sandbox.Config{
		PassEnv: []string{"REX_RUNTIME_DIR"},
	}))
	defer reg.Close()
	if _, err := reg.LoadToolAuto("rex_inspect"); err != nil {
		t.Fatalf("LoadToolAuto: %v", err)
	}
	if _, err := reg.SetSandboxLayer("rex-grant", &SandboxLayer{
		Config: sandbox.Config{AllowUnixSockets: []string{sockPath}},
	}); err != nil {
		t.Fatalf("SetSandboxLayer(add): %v", err)
	}
	loadedTool, _ := reg.Get("rex_inspect")
	loadedTool.(*rexInspectTool).dialFn = mockDial
	if _, err := loadedTool.(*rexInspectTool).ExecuteOutput(context.Background(), map[string]any{"action": "version"}); err != nil {
		t.Fatalf("version with layer grant: %v", err)
	}
	if _, err := reg.SetSandboxLayer("rex-grant", nil); err != nil {
		t.Fatalf("SetSandboxLayer(revoke): %v", err)
	}
	revokedTool, _ := reg.Get("rex_inspect")
	revokedTool.(*rexInspectTool).dialFn = mockDial
	_, err = revokedTool.(*rexInspectTool).ExecuteOutput(context.Background(), map[string]any{"action": "version"})
	if !errors.As(err, &toolErr) || toolErr.Code != "sandbox_denied" {
		t.Fatalf("version after layer revoke err = %v, want sandbox_denied", err)
	}
}

// Direct calls read the environment the sandboxed rex command would have
// inherited, by the sandbox's own rules: explicit Env first, then a strict
// AllowEnv alone when one is set, otherwise everything but the sensitive
// names plus PassEnv's.
func TestRexPolicyEnvLookupFollowsTheSandboxEnvRules(t *testing.T) {
	t.Setenv("REX_SERVER", "unix:///run/selected.sock")
	t.Setenv("REX_SESSION", "session:ambient")
	t.Setenv("SERVICE_TOKEN", "secret")
	t.Setenv("HOME", "/home/someone")
	for _, tc := range []struct {
		name string
		cfg  sandbox.Config
		want map[string]string
	}{
		{"default filter passes a selected server and holds a secret", sandbox.Config{},
			map[string]string{"REX_SERVER": "unix:///run/selected.sock", "REX_SESSION": "session:ambient", "SERVICE_TOKEN": ""}},
		{"passEnv exempts a sensitive name", sandbox.Config{PassEnv: []string{"SERVICE_TOKEN"}},
			map[string]string{"REX_SERVER": "unix:///run/selected.sock", "SERVICE_TOKEN": "secret"}},
		{"allowEnv passes what it names", sandbox.Config{AllowEnv: []string{"PATH", "REX_SERVER"}},
			map[string]string{"REX_SERVER": "unix:///run/selected.sock", "REX_SESSION": "", "SERVICE_TOKEN": ""}},
		{"allowEnv ignores passEnv", sandbox.Config{AllowEnv: []string{"PATH"}, PassEnv: []string{"REX_SESSION", "SERVICE_TOKEN"}},
			map[string]string{"REX_SERVER": "", "REX_SESSION": "", "SERVICE_TOKEN": ""}},
		{"explicit Env wins", sandbox.Config{AllowEnv: []string{"PATH"}, Env: map[string]string{"REX_SERVER": "unix:///run/configured.sock"}},
			map[string]string{"REX_SERVER": "unix:///run/configured.sock"}},
		{"socket base directories stay readable for discovery", sandbox.Config{AllowEnv: []string{"PATH"}},
			map[string]string{"HOME": "/home/someone"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := tc.cfg
			b := &rexToolBase{name: "rex_inspect", sandbox: &mockSandbox{}, sandboxCfg: &cfg}
			for key, want := range tc.want {
				if got := b.policyEnvLookup(key); got != want {
					t.Errorf("policyEnvLookup(%s) = %q, want %q", key, got, want)
				}
			}
		})
	}
	if got := (&rexToolBase{name: "rex_inspect", sandbox: &mockSandbox{}}).policyEnvLookup("REX_SERVER"); got != "" {
		t.Fatalf("lookup without a policy = %q, want nothing", got)
	}
}
