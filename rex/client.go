// Package rex provides a programmatic Go client for the Rex terminal
// multiplexer over Rex's direct control WebSocket (/api/control, rex.control.v1)
// and HTTP (/api/help) APIs, with automatic CLI fallback for CLI-only features
// such as ad-hoc Lua evaluation ("rex do"), remote SSH/Tailscale hosts, and
// active port-forwarding tunnels.
package rex

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// DialFunc dials a network connection for direct Rex API requests (for example
// a Unix domain socket or TCP endpoint).
type DialFunc func(ctx context.Context, network, addr string) (net.Conn, error)

// Sentinel errors returned or wrapped by Client operations.
var (
	ErrBinaryNotFound        = errors.New("rex binary not found")
	ErrRemoteControlDisabled = errors.New("rex app remote control disabled")
	ErrNotFound              = errors.New("rex resource not found")
	ErrBadRequest            = errors.New("rex bad request")
	ErrConflict              = errors.New("rex conflict")
	ErrUnreachable           = errors.New("rex server unreachable")
)

// CommandSpec describes a single rex CLI invocation.
type CommandSpec struct {
	Binary string
	Args   []string
	Stdin  []byte
	Env    map[string]string
	Dir    string
}

// CommandResult holds the captured output of a completed rex CLI command.
type CommandResult struct {
	Stdout   []byte
	Stderr   []byte
	ExitCode int
}

// StreamProcess represents a long-lived rex CLI subprocess such as "rex events"
// or "rex forward". Callers consume Stdout/Stderr and finish with Wait or Kill.
type StreamProcess interface {
	Stdout() io.ReadCloser
	Stderr() io.ReadCloser
	Wait() error
	Kill() error
}

// CommandRunner executes rex CLI commands. The default runner uses os/exec;
// callers such as Polly's tool registry can supply a sandbox-backed runner.
type CommandRunner interface {
	Run(ctx context.Context, spec CommandSpec) (CommandResult, error)
	Start(ctx context.Context, spec CommandSpec) (StreamProcess, error)
}

type execRunner struct{}

func (execRunner) Run(ctx context.Context, spec CommandSpec) (CommandResult, error) {
	cmd := exec.CommandContext(ctx, spec.Binary, spec.Args...)
	if spec.Dir != "" {
		cmd.Dir = spec.Dir
	}
	if len(spec.Env) > 0 {
		cmd.Env = mergeEnv(os.Environ(), spec.Env)
	}
	if len(spec.Stdin) > 0 {
		cmd.Stdin = bytes.NewReader(spec.Stdin)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	res := CommandResult{
		Stdout: stdout.Bytes(),
		Stderr: stderr.Bytes(),
	}
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			res.ExitCode = exitErr.ExitCode()
			return res, nil
		}
		if errors.Is(err, exec.ErrNotFound) {
			return res, fmt.Errorf("%w: %w", ErrBinaryNotFound, err)
		}
		return res, err
	}
	return res, nil
}

func (execRunner) Start(ctx context.Context, spec CommandSpec) (StreamProcess, error) {
	cmd := exec.CommandContext(ctx, spec.Binary, spec.Args...)
	if spec.Dir != "" {
		cmd.Dir = spec.Dir
	}
	if len(spec.Env) > 0 {
		cmd.Env = mergeEnv(os.Environ(), spec.Env)
	}
	if len(spec.Stdin) > 0 {
		cmd.Stdin = bytes.NewReader(spec.Stdin)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("rex stdout pipe: %w", err)
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return nil, fmt.Errorf("rex stderr pipe: %w", err)
	}
	if err := cmd.Start(); err != nil {
		if errors.Is(err, exec.ErrNotFound) {
			return nil, fmt.Errorf("%w: %w", ErrBinaryNotFound, err)
		}
		return nil, err
	}
	return &execStreamProcess{cmd: cmd, stdout: stdout, stderr: stderr}, nil
}

type execStreamProcess struct {
	cmd    *exec.Cmd
	stdout io.ReadCloser
	stderr io.ReadCloser
}

func (p *execStreamProcess) Stdout() io.ReadCloser { return p.stdout }
func (p *execStreamProcess) Stderr() io.ReadCloser { return p.stderr }
func (p *execStreamProcess) Wait() error           { return p.cmd.Wait() }
func (p *execStreamProcess) Kill() error {
	if p.cmd == nil || p.cmd.Process == nil {
		return nil
	}
	if err := p.cmd.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
		return err
	}
	return nil
}

func mergeEnv(base []string, extra map[string]string) []string {
	out := make([]string, 0, len(base)+len(extra))
	for _, kv := range base {
		k, _, ok := strings.Cut(kv, "=")
		if ok {
			if _, overridden := extra[k]; overridden {
				continue
			}
		}
		out = append(out, kv)
	}
	for k, v := range extra {
		out = append(out, k+"="+v)
	}
	return out
}

// APIError captures a structured failure returned by the rex CLI or server.
type APIError struct {
	Command  []string
	Method   string
	ExitCode int
	Status   int
	Code     string
	Message  string
	Stderr   string
	Err      error
}

func (e *APIError) Error() string {
	var b strings.Builder
	b.WriteString("rex")
	if e.Method != "" {
		b.WriteString(" ")
		b.WriteString(e.Method)
	} else if len(e.Command) > 0 {
		b.WriteString(" ")
		b.WriteString(strings.Join(e.Command, " "))
	}
	b.WriteString(": ")
	if e.Message != "" {
		b.WriteString(e.Message)
	} else if e.Err != nil {
		b.WriteString(e.Err.Error())
	} else {
		fmt.Fprintf(&b, "exit status %d", e.ExitCode)
	}
	if e.Code != "" {
		fmt.Fprintf(&b, " (code=%s", e.Code)
		if e.Status != 0 {
			fmt.Fprintf(&b, " status=%d", e.Status)
		}
		b.WriteByte(')')
	}
	return b.String()
}

func (e *APIError) Unwrap() error {
	if e.Err != nil {
		return e.Err
	}
	switch e.Code {
	case "not_found", "session_not_found", "window_not_found", "block_not_found", "method_not_found":
		return ErrNotFound
	case "bad_request", "revision_too_low", "not_supported":
		return ErrBadRequest
	case "conflict", "client_unavailable":
		return ErrConflict
	case "refused":
		lower := strings.ToLower(e.Message)
		if e.Method == "client.perform" || strings.Contains(lower, "not accepting actions") || strings.Contains(lower, "remote control") {
			return ErrRemoteControlDisabled
		}
	}
	lower := strings.ToLower(e.Message)
	switch {
	case strings.Contains(lower, "not accepting actions") || strings.Contains(lower, "remote control"):
		return ErrRemoteControlDisabled
	case strings.Contains(lower, "not found"):
		return ErrNotFound
	case strings.Contains(lower, "connection refused") || strings.Contains(lower, "unreachable") || strings.Contains(lower, "no such file or directory") && strings.Contains(lower, "sock"):
		return ErrUnreachable
	case e.ExitCode == 3:
		return ErrNotFound
	}
	return nil
}

var statusCodeRe = regexp.MustCompile(`\(status=(\d+)\s+code=([a-z0-9_]+)\)`)

func parseAPIError(command []string, method string, res CommandResult) *APIError {
	raw := strings.TrimSpace(string(res.Stderr))
	if raw == "" {
		raw = strings.TrimSpace(string(res.Stdout))
	}
	msg := cleanErrorMessage(raw)
	apiErr := &APIError{
		Command:  append([]string(nil), command...),
		Method:   method,
		ExitCode: res.ExitCode,
		Message:  msg,
		Stderr:   raw,
	}
	if m := statusCodeRe.FindStringSubmatch(raw); len(m) == 3 {
		if st, err := strconv.Atoi(m[1]); err == nil {
			apiErr.Status = st
		}
		apiErr.Code = m[2]
	}
	return apiErr
}

func cleanErrorMessage(raw string) string {
	lines := strings.Split(raw, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(lines[i])
		if line == "" {
			continue
		}
		line = strings.TrimPrefix(line, "Error: ")
		line = strings.TrimPrefix(line, "error: ")
		return line
	}
	return ""
}

// Option configures a Client.
type Option func(*Client)

// WithBinary sets the rex executable name or path (defaults to "rex").
func WithBinary(binary string) Option {
	return func(c *Client) {
		if binary != "" {
			c.binary = binary
		}
	}
}

// WithServer targets a remote Rex host label or server address (-S).
// When set, ambient REX_SESSION and REX_BLOCK environment variables are ignored
// unless WithSession or WithBlock is also supplied explicitly.
func WithServer(server string) Option {
	return func(c *Client) {
		if c.server != server {
			c.server = server
			c.pool = nil
		}
	}
}

// WithClient targets a connected Rex client app by label or ID (-C).
func WithClient(clientID string) Option {
	return func(c *Client) {
		c.client = clientID
	}
}

// WithSession sets an explicit default session ID or label for calls.
func WithSession(session string) Option {
	return func(c *Client) {
		c.session = session
		c.sessionExplicit = session != ""
	}
}

// WithBlock sets an explicit default block ID or label for calls.
func WithBlock(block string) Option {
	return func(c *Client) {
		c.block = block
		c.blockExplicit = block != ""
	}
}

// WithTimeout sets the --timeout duration passed to rex for non-streaming calls.
func WithTimeout(d time.Duration) Option {
	return func(c *Client) {
		c.timeout = d
	}
}

// WithAutoStart controls whether --autostart=false is passed to rex.
func WithAutoStart(enabled bool) Option {
	return func(c *Client) {
		c.autoStartSet = true
		c.autoStart = enabled
	}
}

// WithCommandRunner installs a custom CommandRunner (e.g. sandbox-backed or fake).
// When passed without WithDialContext, the Client runs through the supplied
// CommandRunner instead of opening a direct API connection.
func WithCommandRunner(runner CommandRunner) Option {
	return func(c *Client) {
		if runner != nil {
			c.runner = runner
			c.runnerExplicit = true
		}
	}
}

// WithDialContext installs a custom network dialer for direct Rex API
// connections (Unix sockets or TCP/TLS). Passing WithDialContext enables the
// direct API even when WithCommandRunner is also supplied as a CLI fallback.
func WithDialContext(fn DialFunc) Option {
	return func(c *Client) {
		if fn != nil {
			c.dialFn = fn
			c.dialExplicit = true
			c.pool = nil
		}
	}
}

// WithClientInfo sets the client metadata advertised in the Rex control hello
// handshake (visible in "rex client ls" and client.list).
func WithClientInfo(info ClientInfo) Option {
	return func(c *Client) {
		if c.clientInfo != info {
			c.clientInfo = info
			c.pool = nil
		}
	}
}

// WithCLIFallback controls whether CLI-only operations (such as EvalLua,
// CheckHosts, active port forwards, and remote SSH/Tailscale -S targets) may
// invoke the rex binary. Defaults to true.
func WithCLIFallback(enabled bool) Option {
	return func(c *Client) {
		c.cliFallbackSet = true
		c.cliFallback = enabled
	}
}

// WithEnvLookup overrides environment variable resolution (defaults to os.Getenv).
func WithEnvLookup(lookup func(string) string) Option {
	return func(c *Client) {
		if lookup != nil {
			c.getenv = lookup
			c.pool = nil
		}
	}
}

// Client invokes a Rex server over the direct control WebSocket/HTTP API (with
// automatic CLI fallback for CLI-only features). A Client value is safe for
// concurrent use once constructed; use Clone or the scoping helpers to derive
// modified copies, and call Close when a long-lived Client is no longer needed.
type Client struct {
	binary          string
	server          string
	client          string
	session         string
	sessionExplicit bool
	block           string
	blockExplicit   bool
	timeout         time.Duration
	autoStartSet    bool
	autoStart       bool
	runner          CommandRunner
	runnerExplicit  bool
	dialFn          DialFunc
	dialExplicit    bool
	clientInfo      ClientInfo
	cliFallbackSet  bool
	cliFallback     bool
	getenv          func(string) string
	pool            *controlPool
}

// NewClient constructs a Rex Client with the given functional options.
func NewClient(opts ...Option) *Client {
	c := &Client{
		binary: "rex",
		runner: execRunner{},
		getenv: os.Getenv,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(c)
		}
	}
	c.pool = newControlPool(c.dialFn, c.clientInfo)
	return c
}

// Close closes any open direct control connection cleanly (sending a WebSocket
// close frame so Rex releases the client immediately). Safe to call multiple
// times or on CLI-only clients.
func (c *Client) Close() error {
	if c == nil || c.pool == nil {
		return nil
	}
	return c.pool.Close()
}

// Clone returns a shallow copy of c with additional options applied. Clones
// targeting the same server and transport share the underlying control
// connection pool; changing the server, dialer, env lookup, or client identity
// allocates a fresh pool for the copy.
func (c *Client) Clone(opts ...Option) *Client {
	cp := *c
	for _, opt := range opts {
		if opt != nil {
			opt(&cp)
		}
	}
	if cp.pool == nil {
		cp.pool = newControlPool(cp.dialFn, cp.clientInfo)
	}
	return &cp
}

// ForServer returns a copy scoped to a remote host label or address (-S).
// Any previously inherited ambient session/block is cleared unless set again.
func (c *Client) ForServer(server string) *Client {
	cp := *c
	cp.server = server
	if !cp.sessionExplicit {
		cp.session = ""
	}
	if !cp.blockExplicit {
		cp.block = ""
	}
	if server != c.server || cp.pool == nil {
		cp.pool = newControlPool(cp.dialFn, cp.clientInfo)
	}
	return &cp
}

// ForSession returns a copy scoped to the given session ID or label.
func (c *Client) ForSession(session string) *Client {
	return c.Clone(WithSession(session))
}

// ForBlock returns a copy scoped to the given block ID or label.
func (c *Client) ForBlock(block string) *Client {
	return c.Clone(WithBlock(block))
}

// ForClient returns a copy targeting the given connected app client (-C).
func (c *Client) ForClient(clientID string) *Client {
	return c.Clone(WithClient(clientID))
}

// EffectiveSession returns the session target to use for calls. Explicit
// WithSession wins; otherwise REX_SESSION is read only for the local server
// (when WithServer is empty).
func (c *Client) EffectiveSession() string {
	if c.session != "" {
		return c.session
	}
	if c.server != "" || c.getenv == nil {
		return ""
	}
	return strings.TrimSpace(c.getenv("REX_SESSION"))
}

// EffectiveBlock returns the block target to use for calls. Explicit WithBlock
// wins; otherwise REX_BLOCK is read only for the local server (when WithServer
// is empty).
func (c *Client) EffectiveBlock() string {
	if c.block != "" {
		return c.block
	}
	if c.server != "" || c.getenv == nil {
		return ""
	}
	return strings.TrimSpace(c.getenv("REX_BLOCK"))
}

// ServerTarget returns the configured remote server (-S), if any.
func (c *Client) ServerTarget() string { return c.server }

// ClientTarget returns the configured app client (-C), if any.
func (c *Client) ClientTarget() string { return c.client }

func (c *Client) globalArgs() []string {
	var args []string
	if c.server != "" {
		args = append(args, "-S", c.server)
	}
	if c.client != "" {
		args = append(args, "-C", c.client)
	}
	if c.autoStartSet && !c.autoStart {
		args = append(args, "--autostart=false")
	}
	if c.timeout > 0 {
		args = append(args, "--timeout", c.timeout.String())
	}
	args = append(args, "--color", "never")
	return args
}

func (c *Client) resolveSession(override string) string {
	if override != "" {
		return override
	}
	return c.EffectiveSession()
}

func (c *Client) resolveBlock(override string) string {
	if override != "" {
		return override
	}
	return c.EffectiveBlock()
}

func (c *Client) allowCLIFallback() bool {
	if c.cliFallbackSet {
		return c.cliFallback
	}
	return true
}

func (c *Client) ensurePool() *controlPool {
	if c.pool != nil {
		return c.pool
	}
	return newControlPool(c.dialFn, c.clientInfo)
}

func (c *Client) useDirectAPI() (endpoint, bool) {
	if c.runnerExplicit && !c.dialExplicit {
		return endpoint{}, false
	}
	ep := resolveEndpoint(c.server, c.getenv)
	if ep.kind == endpointCLIOnly {
		return ep, false
	}
	if ep.kind == endpointUnix && !ep.exists && c.autoStartSet && c.autoStart && c.allowCLIFallback() {
		return ep, false
	}
	return ep, true
}

func (c *Client) requireCLI(op string) error {
	if c.runnerExplicit && !c.dialExplicit {
		return nil
	}
	if !c.allowCLIFallback() {
		return fmt.Errorf("rex %s: requires the rex CLI (CLI fallback disabled)", op)
	}
	return nil
}

func (c *Client) runRaw(ctx context.Context, subArgs []string, stdin []byte, method string) (CommandResult, error) {
	if err := c.requireCLI(methodOrCommand(method, subArgs)); err != nil {
		return CommandResult{}, err
	}
	args := append(c.globalArgs(), subArgs...)
	res, err := c.runner.Run(ctx, CommandSpec{
		Binary: c.binary,
		Args:   args,
		Stdin:  stdin,
	})
	if err != nil {
		return res, fmt.Errorf("rex %s: %w", methodOrCommand(method, subArgs), err)
	}
	if res.ExitCode != 0 {
		return res, parseAPIError(subArgs, method, res)
	}
	return res, nil
}

func (c *Client) runJSON(ctx context.Context, subArgs []string, stdin []byte, method string, out any) error {
	res, err := c.runRaw(ctx, subArgs, stdin, method)
	if err != nil {
		return err
	}
	if out == nil {
		return nil
	}
	trimmed := bytes.TrimSpace(res.Stdout)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil
	}
	if err := json.Unmarshal(trimmed, out); err != nil {
		return fmt.Errorf("rex %s: decode json: %w", methodOrCommand(method, subArgs), err)
	}
	return nil
}

func (c *Client) startStream(ctx context.Context, subArgs []string, stdin []byte) (StreamProcess, error) {
	if err := c.requireCLI(methodOrCommand("", subArgs)); err != nil {
		return nil, err
	}
	args := append(c.globalArgs(), subArgs...)
	proc, err := c.runner.Start(ctx, CommandSpec{
		Binary: c.binary,
		Args:   args,
		Stdin:  stdin,
	})
	if err != nil {
		return nil, fmt.Errorf("rex %s: %w", methodOrCommand("", subArgs), err)
	}
	return proc, nil
}

func methodOrCommand(method string, subArgs []string) string {
	if method != "" {
		return method
	}
	if len(subArgs) == 0 {
		return "command"
	}
	return strings.Join(subArgs, " ")
}
