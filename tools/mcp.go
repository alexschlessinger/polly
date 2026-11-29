package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/alexschlessinger/pollytool/internal/safefile"
	"github.com/alexschlessinger/pollytool/schema"
	"github.com/alexschlessinger/pollytool/tools/sandbox"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// sandboxCleanupTransport releases parent-owned sandbox descriptors as soon
// as the stdio command has started. mcp.CommandTransport.Connect returns
// immediately after exec.Cmd.Start; the MCP discover/initialize handshake
// happens later in mcp.Client.Connect.
type sandboxCleanupTransport struct {
	transport mcp.Transport
	cleanup   func() error
	abort     context.CancelFunc // stop an owned command on setup failure
}

func (t *sandboxCleanupTransport) Connect(ctx context.Context) (mcp.Connection, error) {
	conn, connectErr := t.transport.Connect(ctx)
	cleanupErr := t.cleanup()
	if cleanupErr == nil {
		return conn, connectErr
	}

	cleanupErr = fmt.Errorf("release sandbox descriptors after command start: %w", cleanupErr)
	if conn == nil {
		return nil, errors.Join(connectErr, cleanupErr)
	}

	// Do not begin an MCP session while parent-owned sandbox descriptors may
	// still be open. Close a successfully started subprocess connection before
	// reporting the cleanup failure so the child is not orphaned.
	if t.abort != nil {
		t.abort()
	}
	closeErr := conn.Close()
	if closeErr != nil {
		closeErr = fmt.Errorf("close MCP connection after sandbox cleanup failure: %w", closeErr)
	}
	return nil, errors.Join(connectErr, cleanupErr, closeErr)
}

// MCPTool wraps an MCP tool to implement the Tool interface
type MCPTool struct {
	client       *MCPClient
	tool         *mcp.Tool
	Source       string             // Server spec that provided this tool
	schemaOnce   sync.Once          // Synchronizes lazy schema initialization
	cachedSchema *schema.ToolSchema // Cached converted schema
}

// SandboxDetails reports whether the owning MCP server process is sandboxed.
func (m *MCPTool) SandboxDetails() SandboxInfo {
	if m.client == nil || !m.client.sandboxCapable {
		return SandboxInfo{}
	}
	info := SandboxInfo{Capable: true}
	info.Active = m.client.sandboxed
	info.OptedOut = m.client.sandboxOptOut
	info.Config = copySandboxConfig(m.client.sandboxCfg)
	return info
}

// GetSchema returns a deep copy of the tool's schema (cached after first call).
func (m *MCPTool) GetSchema() *schema.ToolSchema {
	m.schemaOnce.Do(func() {
		var s *schema.ToolSchema
		if m.tool.InputSchema != nil {
			if data, err := json.Marshal(m.tool.InputSchema); err == nil {
				s = schema.ToolSchemaFromJSON(data)
			}
		}
		if s == nil {
			s = schema.Tool(m.tool.Name, m.tool.Description, nil)
		} else {
			if s.Title() == "" {
				s.SetTitle(m.tool.Name)
			}
			if s.Description() == "" {
				s.Raw["description"] = m.tool.Description
			}
		}
		m.cachedSchema = s
	})
	return cloneToolSchema(m.cachedSchema)
}

func cloneToolSchema(s *schema.ToolSchema) *schema.ToolSchema {
	if s == nil {
		return nil
	}
	return &schema.ToolSchema{
		Raw:    cloneSchemaMap(s.Raw),
		Strict: s.Strict,
	}
}

func cloneSchemaMap(src map[string]any) map[string]any {
	if src == nil {
		return nil
	}
	dst := make(map[string]any, len(src))
	for k, v := range src {
		dst[k] = cloneSchemaValue(v)
	}
	return dst
}

func cloneSchemaValue(v any) any {
	switch val := v.(type) {
	case map[string]any:
		return cloneSchemaMap(val)
	case []any:
		if val == nil {
			return []any(nil)
		}
		dst := make([]any, len(val))
		for i, item := range val {
			dst[i] = cloneSchemaValue(item)
		}
		return dst
	case []string:
		return slices.Clone(val)
	default:
		return v
	}
}

// GetName returns the name of the tool
func (m *MCPTool) GetName() string {
	return m.tool.Name
}

// GetType returns "mcp" for MCP tools
func (m *MCPTool) GetType() string {
	return "mcp"
}

// GetSource returns the server spec that provided this tool
func (m *MCPTool) GetSource() string {
	return m.Source
}

// Execute runs the MCP tool with the given arguments
func (m *MCPTool) Execute(ctx context.Context, args map[string]any) (string, error) {
	result, err := m.call(ctx, args)
	if err != nil {
		return "", err
	}
	if len(result.Content) == 0 {
		return "", nil
	}

	// Marshal the content as JSON for backward-compatible direct Tool callers.
	output, err := json.Marshal(result.Content)
	if err != nil {
		return "", fmt.Errorf("failed to marshal tool result: %v", err)
	}
	return string(output), nil
}

// ExecuteOutput preserves MCP image/audio bytes as typed media so Agent can
// externalize them rather than embedding base64 in a textual tool result.
func (m *MCPTool) ExecuteOutput(ctx context.Context, args map[string]any) (ToolOutput, error) {
	result, err := m.call(ctx, args)
	if result == nil {
		return ToolOutput{}, err
	}
	output, outputErr := mcpResultOutput(result)
	if outputErr != nil {
		return ToolOutput{}, outputErr
	}
	return output, err
}

func mcpResultOutput(result *mcp.CallToolResult) (ToolOutput, error) {
	var textParts []string
	var media []ToolMedia
	for _, content := range result.Content {
		if err := appendMCPContent(content, &textParts, &media); err != nil {
			return ToolOutput{}, err
		}
	}
	// Structured content reaches the model as text and is kept nowhere else.
	// Data is for records Polly's own tools produce: a server's payload there
	// would be a second, unbounded copy that a host could read as one of them.
	if err := appendStructuredText(&textParts, 0, result.StructuredContent); err != nil {
		return ToolOutput{}, fmt.Errorf("failed to marshal structured tool result: %v", err)
	}
	return ToolOutput{Text: strings.Join(textParts, "\n"), Media: media}, nil
}

// appendStructuredText adds a result's structured content to its text as
// JSON, unless one of the result's own text parts, those from index own on,
// already is that JSON. Servers repeat structured content in a text block for
// clients that read only text, and the model should read it once. Values are
// compared, not bytes: the server's text may differ in spacing, key order and
// number spelling.
func appendStructuredText(textParts *[]string, own int, structured any) error {
	if structured == nil {
		return nil
	}
	encoded, err := json.Marshal(structured)
	if err != nil {
		return err
	}
	var want any
	if err := json.Unmarshal(encoded, &want); err != nil {
		return err
	}
	for _, text := range (*textParts)[own:] {
		var got any
		if json.Unmarshal([]byte(text), &got) == nil && reflect.DeepEqual(got, want) {
			return nil
		}
	}
	*textParts = append(*textParts, string(encoded))
	return nil
}

func appendMCPContent(content mcp.Content, textParts *[]string, media *[]ToolMedia) error {
	switch part := content.(type) {
	case *mcp.TextContent:
		*textParts = append(*textParts, part.Text)
	// The result is decoded fresh for each call and never reused, so media
	// bytes are handed over rather than copied.
	case *mcp.ImageContent:
		*media = append(*media, ToolMedia{Data: part.Data, MIMEType: part.MIMEType})
	case *mcp.AudioContent:
		*media = append(*media, ToolMedia{Data: part.Data, MIMEType: part.MIMEType})
	case *mcp.EmbeddedResource:
		if part.Resource == nil {
			*textParts = append(*textParts, "[empty embedded MCP resource]")
			return nil
		}
		if part.Resource.Text != "" {
			*textParts = append(*textParts, part.Resource.Text)
		}
		if len(part.Resource.Blob) > 0 {
			*media = append(*media, ToolMedia{
				Data:      part.Resource.Blob,
				MIMEType:  part.Resource.MIMEType,
				Name:      part.Resource.URI,
				Reference: part.Resource.URI,
			})
		}
	case *mcp.ToolResultContent:
		own := len(*textParts)
		for _, nested := range part.Content {
			if err := appendMCPContent(nested, textParts, media); err != nil {
				return err
			}
		}
		if err := appendStructuredText(textParts, own, part.StructuredContent); err != nil {
			return fmt.Errorf("failed to marshal nested structured MCP content: %v", err)
		}
	default:
		encoded, err := json.Marshal(content)
		if err != nil {
			return fmt.Errorf("failed to marshal MCP content: %v", err)
		}
		*textParts = append(*textParts, string(encoded))
	}
	return nil
}

// argumentKeys lists argument names for debug logs without their values,
// which may carry credentials or private content.
func argumentKeys(args map[string]any) []string {
	return slices.Sorted(maps.Keys(args))
}

func (m *MCPTool) call(ctx context.Context, args map[string]any) (*mcp.CallToolResult, error) {
	// Log the tool execution for debugging
	slog.Debug("mcp_tool_executing", "tool_name", m.tool.Name, "argument_keys", argumentKeys(args))

	// Ensure args is not nil (some tools expect empty object instead of nil)
	if args == nil {
		args = make(map[string]any)
	}

	// Create the call parameters
	params := &mcp.CallToolParams{
		Name:      m.tool.Name,
		Arguments: args,
	}

	// Call the tool via MCP
	result, err := m.client.session.CallTool(ctx, params)
	if err != nil {
		return nil, fmt.Errorf("MCP tool execution failed: %v", err)
	}

	// Handle the result
	if result.IsError {
		if len(result.Content) > 0 {
			description, describeErr := mcpErrorDescription(result)
			if describeErr != nil {
				return result, fmt.Errorf("tool returned error (and its content could not be described): %v", describeErr)
			}
			return result, fmt.Errorf("tool returned error: %s", description)
		}
		return result, fmt.Errorf("tool returned error without content")
	}
	return result, nil
}

func mcpErrorDescription(result *mcp.CallToolResult) (string, error) {
	output, err := mcpResultOutput(result)
	if err != nil {
		return "", err
	}
	parts := make([]string, 0, 1+len(output.Media))
	if output.Text != "" {
		parts = append(parts, output.Text)
	}
	for _, media := range output.Media {
		parts = append(parts, fmt.Sprintf("[%s binary media, %d bytes]", media.MIMEType, len(media.Data)))
	}
	if len(parts) == 0 {
		return "no textual error detail", nil
	}
	return strings.Join(parts, "\n"), nil
}

// MCPConfig represents the JSON configuration for an MCP server
type MCPConfig struct {
	ContextIndependent bool   `json:"contextIndependent,omitempty"`
	WorkDir            string `json:"-"`
	// Local/stdio transport fields
	Command string            `json:"command,omitempty"`
	Args    []string          `json:"args,omitempty"`
	Env     map[string]string `json:"env,omitempty"`

	// Remote transport fields
	URL       string            `json:"url,omitempty"`       // Remote server URL
	Transport string            `json:"transport,omitempty"` // "stdio" | "sse" | "streamable"
	Headers   map[string]string `json:"headers,omitempty"`   // Auth headers, API keys
	Timeout   string            `json:"timeout,omitempty"`   // Connection timeout (e.g., "30s")

	// Sandboxing (stdio only): true for the base policy, an object such as
	// {"allowNetwork":true,"writablePaths":[...]} for overrides, false to
	// opt out.
	Sandbox sandbox.Declaration `json:"sandbox,omitzero"`
}

// SandboxConfig returns the server's declared sandbox overrides, or nil
// when it declared none.
func (c *MCPConfig) SandboxConfig() (*sandbox.Config, error) {
	return c.Sandbox.Config()
}

// SandboxOptOut reports whether this server requested sandbox:false. The
// registry honors that request only after an explicit WithUnsafeNoSandbox.
func (c *MCPConfig) SandboxOptOut() bool {
	return c.Sandbox.OptOut()
}

// MCPServersConfig represents the Claude Desktop format with multiple servers
type MCPServersConfig struct {
	MCPServers map[string]MCPConfig `json:"mcpServers"`
}

// ParseServerSpec splits a server spec into file path and server name
// Format: "path/to/config.json" or "path/to/config.json#servername"
func ParseServerSpec(spec string) (jsonFile string, serverName string) {
	// Handle #servername suffix
	if idx := strings.LastIndex(spec, "#"); idx != -1 {
		// Make sure # is after the .json extension
		if strings.HasSuffix(spec[:idx], ".json") {
			return spec[:idx], spec[idx+1:]
		}
	}
	return spec, ""
}

// LoadMCPConfigFile parses a config file and returns server configs
// Requires mcpServers format: {"mcpServers": {"name": {...}}}
func LoadMCPConfigFile(jsonFile string) (map[string]MCPConfig, error) {
	data, err := os.ReadFile(jsonFile)
	if err != nil {
		return nil, fmt.Errorf("failed to read MCP config file %s: %v", jsonFile, err)
	}
	return parseMCPConfigBytes(data)
}

// loadMCPConfigRegular opens an absolute, policy-checked config path without
// following symbolic links and parses server definitions from that descriptor
// so a concurrent symlink swap cannot redirect the read after policy approval.
func loadMCPConfigRegular(jsonFile string) (map[string]MCPConfig, error) {
	f, err := safefile.OpenRegular(jsonFile, os.O_RDONLY, 0)
	if err != nil {
		return nil, fmt.Errorf("failed to read MCP config file %s: %w", jsonFile, err)
	}
	defer f.Close()

	data, err := io.ReadAll(f)
	if err != nil {
		return nil, fmt.Errorf("failed to read MCP config file %s: %w", jsonFile, err)
	}
	return parseMCPConfigBytes(data)
}

func parseMCPConfigBytes(data []byte) (map[string]MCPConfig, error) {
	var multiConfig MCPServersConfig
	if err := json.Unmarshal(data, &multiConfig); err != nil {
		return nil, fmt.Errorf("failed to parse MCP config: %v", err)
	}

	if len(multiConfig.MCPServers) == 0 {
		return nil, fmt.Errorf("no servers defined in mcpServers (use format: {\"mcpServers\": {\"name\": {...}}})")
	}

	return multiConfig.MCPServers, nil
}

// headerRoundTripper injects the configured headers into requests bound for
// the configured endpoint's origin only. Go drops sensitive headers when it
// follows a redirect to another host; re-adding them on every request would
// undo that and hand a bearer token or API key to the redirect target.
type headerRoundTripper struct {
	base    http.RoundTripper
	headers map[string]string
	origin  string // scheme://host of the configured endpoint
}

func (h *headerRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	if len(h.headers) == 0 || req.URL == nil || requestOrigin(req.URL) != h.origin {
		return h.base.RoundTrip(req)
	}
	// RoundTrippers must not modify the caller's request.
	req = req.Clone(req.Context())
	for k, v := range h.headers {
		req.Header.Set(k, v)
	}
	return h.base.RoundTrip(req)
}

func requestOrigin(u *url.URL) string {
	return strings.ToLower(u.Scheme) + "://" + strings.ToLower(u.Host)
}

// mcpHTTPClient builds the HTTP client for a remote MCP transport. The timeout
// bounds connection setup and the wait for response headers, not the body:
// both SSE and streamable HTTP keep response bodies open as long-lived event
// streams, which a whole-request http.Client.Timeout would sever once it
// elapsed on a perfectly healthy session.
func mcpHTTPClient(endpoint string, headers map[string]string, timeout time.Duration) *http.Client {
	base := http.DefaultTransport
	if transport, ok := base.(*http.Transport); ok {
		transport = transport.Clone()
		transport.ResponseHeaderTimeout = timeout
		base = transport
	}
	origin := ""
	if u, err := url.Parse(endpoint); err == nil {
		origin = requestOrigin(u)
	}
	return &http.Client{
		Transport: &headerRoundTripper{
			base:    base,
			headers: headers,
			origin:  origin,
		},
	}
}

// MCPClient manages connection to an MCP server
type MCPClient struct {
	session        *mcp.ClientSession
	client         *mcp.Client
	serverSpec     string // The server spec (JSON file path) for this client
	sandboxCapable bool   // local stdio subprocess can be OS-sandboxed
	sandboxed      bool   // server process runs inside a sandbox (stdio only)
	sandboxCfg     *sandbox.Config
	sandboxOptOut  bool

	abort     context.CancelFunc // owned stdio lifetime, independent of the opening context
	closeOnce sync.Once
	closeErr  error
	closed    atomic.Bool
}

// NewUnsafeMCPClient creates an unsandboxed MCP client from a server spec.
// Prefer ToolRegistry.LoadMCPServer, which applies the registry sandbox policy
// before starting stdio servers.
func NewUnsafeMCPClient(serverSpec string) (*MCPClient, error) {
	return NewUnsafeMCPClientContext(context.Background(), serverSpec)
}

// NewUnsafeMCPClientContext is NewUnsafeMCPClient with cancellable connection
// and initialization. After success the caller owns the client until Close;
// cancellation of ctx does not close a successfully opened client.
func NewUnsafeMCPClientContext(ctx context.Context, serverSpec string) (*MCPClient, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	jsonFile, serverName := ParseServerSpec(serverSpec)

	// Require JSON file
	if !strings.HasSuffix(jsonFile, ".json") {
		return nil, fmt.Errorf("MCP servers must be defined in JSON files (got %s)", jsonFile)
	}

	config, namespace, err := loadMCPServerConfig(jsonFile, serverName)
	if err != nil {
		return nil, err
	}

	slog.Debug("mcp_config_loading", "config_file", jsonFile, "server_name", namespace)
	client, err := newMCPClientFromConfig(ctx, &config, nil, nil)
	if err != nil {
		return nil, err
	}

	// Set the serverSpec for persistence (include #servername for multi-server)
	if serverName != "" {
		client.serverSpec = serverSpec
	} else {
		client.serverSpec = jsonFile
	}

	return client, nil
}

// mcpServerNames lists a config file's server names in stable order for
// error messages.
func mcpServerNames(configs map[string]MCPConfig) []string {
	return slices.Sorted(maps.Keys(configs))
}

// loadMCPServerConfig loads a config file and selects the server a spec
// names, returning the config with its namespace.
func loadMCPServerConfig(jsonFile, serverName string) (MCPConfig, string, error) {
	configs, err := LoadMCPConfigFile(jsonFile)
	if err != nil {
		return MCPConfig{}, "", err
	}
	return selectMCPServer(configs, jsonFile, serverName)
}

// selectMCPServer picks the server a spec names, or the only server when the
// spec names none, and returns it with its namespace.
func selectMCPServer(configs map[string]MCPConfig, jsonFile, serverName string) (MCPConfig, string, error) {
	if serverName != "" {
		config, ok := configs[serverName]
		if !ok {
			return MCPConfig{}, "", fmt.Errorf("server %q not found in config (available: %v)", serverName, mcpServerNames(configs))
		}
		return config, serverName, nil
	}
	if len(configs) != 1 {
		return MCPConfig{}, "", fmt.Errorf("config has multiple servers, specify one: %s#<servername> (available: %v)", jsonFile, mcpServerNames(configs))
	}
	name := mcpServerNames(configs)[0]
	return configs[name], name, nil
}

// newMCPClientFromConfig creates a client after the registry has decided and
// constructed the effective sandbox policy.
func newMCPClientFromConfig(ctx context.Context, config *MCPConfig, sb sandbox.Sandbox, effectiveCfg *sandbox.Config) (*MCPClient, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	// Create the MCP client
	client := mcp.NewClient(&mcp.Implementation{
		Name:    "pollytool",
		Version: "1.0.0",
	}, nil)

	// Parse timeout (default 30s for remote transports)
	timeout := 30 * time.Second
	if config.Timeout != "" {
		if t, err := time.ParseDuration(config.Timeout); err == nil {
			timeout = t
		}
	}

	var transport mcp.Transport
	var sandboxed bool
	abort := context.CancelFunc(func() {}) // only a local server has a process to stop

	switch config.Transport {
	case "sse":
		if config.URL == "" {
			return nil, fmt.Errorf("SSE transport requires a URL")
		}
		slog.Debug("mcp_sse_connecting", "url", config.URL)
		transport = &mcp.SSEClientTransport{
			Endpoint:   config.URL,
			HTTPClient: mcpHTTPClient(config.URL, config.Headers, timeout),
		}

	case "streamable":
		if config.URL == "" {
			return nil, fmt.Errorf("streamable transport requires a URL")
		}
		slog.Debug("mcp_http_connecting", "url", config.URL)
		transport = &mcp.StreamableClientTransport{
			Endpoint:   config.URL,
			HTTPClient: mcpHTTPClient(config.URL, config.Headers, timeout),
		}

	case "stdio", "":
		// Default: local subprocess via stdio
		if config.Command == "" {
			return nil, fmt.Errorf("stdio transport requires a command")
		}

		// The process outlives setup on success. During setup, cancellation
		// kills the owned child before SDK Close waits for graceful shutdown.
		// Keep the existing sandbox wrapper, including Linux namespace teardown.
		var lifetime context.Context
		lifetime, abort = context.WithCancel(context.Background())
		cmd := exec.CommandContext(lifetime, config.Command, config.Args...)
		cmd.Dir = config.WorkDir

		// Set up stderr to see any error output from the server
		cmd.Stderr = os.Stderr

		// Treat config.Env as an explicit target-process grant. The sandbox
		// filters inherited variables, merges these configured values into the
		// target environment, and keeps them out of any pre-containment wrapper.
		closeSandboxFiles, err := sandbox.WrapCmdWithEnvManaged(sb, cmd, config.Env)
		if err != nil {
			abort()
			return nil, fmt.Errorf("sandbox: %w", err)
		}
		sandboxed = sb != nil

		slog.Debug("mcp_stdio_connecting", "command", config.Command, "arguments", config.Args)
		transport = &sandboxCleanupTransport{
			transport: &mcp.CommandTransport{Command: cmd},
			cleanup:   closeSandboxFiles,
			abort:     abort,
		}

	default:
		return nil, fmt.Errorf("unknown transport type: %s (supported: stdio, sse, streamable)", config.Transport)
	}

	stop := context.AfterFunc(ctx, abort)
	session, err := client.Connect(ctx, transport, nil)
	stop()
	if err = errors.Join(err, ctx.Err()); err != nil {
		abort()
		if session != nil {
			_ = session.Close()
		}
		return nil, fmt.Errorf("failed to connect to MCP server: %w", err)
	}

	return &MCPClient{
		session:        session,
		abort:          abort,
		client:         client,
		sandboxCapable: config.Transport == "" || config.Transport == "stdio",
		sandboxed:      sandboxed,
		sandboxCfg:     copySandboxConfig(effectiveCfg),
		sandboxOptOut:  config.SandboxOptOut(),
		// serverSpec will be set by caller if needed
	}, nil
}

// ListTools returns all tools available from the MCP server
func (c *MCPClient) ListTools() ([]Tool, error) {
	return c.ListToolsContext(context.Background())
}

// ListToolsContext discovers tools using ctx, without transferring ownership
// of the client or closing it when the request is cancelled.
func (c *MCPClient) ListToolsContext(ctx context.Context) ([]Tool, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	// List available tools using the Tools iterator
	var tools []Tool
	for tool, err := range c.session.Tools(ctx, nil) {
		if err != nil {
			return nil, fmt.Errorf("error listing tools: %w", err)
		}
		if tool != nil {
			slog.Debug("mcp_tool_loaded", "tool_name", tool.Name, "description", tool.Description)
			// Source is the server spec so the tool can be persisted.
			tools = append(tools, &MCPTool{client: c, tool: tool, Source: c.serverSpec})
		}
	}

	return tools, nil
}

// Close closes the MCP client connection. It is safe to call more than once;
// later calls return the first result.
func (c *MCPClient) Close() error {
	c.closeOnce.Do(func() {
		c.closed.Store(true)
		defer c.kill()
		if c.session != nil {
			c.closeErr = c.session.Close()
		}
	})
	return c.closeErr
}

// discard releases a client whose construction did not commit. A partial
// stdio server is not entitled to a graceful-shutdown wait before cancellation.
func (c *MCPClient) discard() {
	c.kill()
	_ = c.Close()
}

// kill stops an owned local server at once. A remote one has no process.
func (c *MCPClient) kill() {
	if c.abort != nil {
		c.abort()
	}
}

// Closed reports whether Close has been called.
func (c *MCPClient) Closed() bool {
	return c.closed.Load()
}
