package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"path/filepath"
	"strings"
	"time"

	"github.com/alexschlessinger/pollytool/schema"
	"github.com/alexschlessinger/pollytool/tools/sandbox"
)

// ShellTool wraps external commands/scripts as tools
type ShellTool struct {
	workDir       string
	Command       string
	schema        *schema.ToolSchema
	sandbox       sandbox.Sandbox
	sandboxCfg    *sandbox.Config // parsed from the script's schema "sandbox" field
	effectiveCfg  *sandbox.Config // merged config used for the sandbox, when known
	sandboxOptOut bool            // user set "sandbox": false
	// env is the explicit target environment of an unsandboxed bound tool
	// (see BashTool.env); a sandboxed tool leaves it nil and WithSandbox
	// does not copy it.
	env map[string]string
	// groups records the process group of every run of a bound tool, for
	// the registry to reap; nil on an unbound tool.
	groups *processGroups
}

// SandboxConfig returns sandbox override config parsed from the script's schema,
// or nil if the tool didn't declare any overrides.
func (s *ShellTool) SandboxConfig() *sandbox.Config { return s.sandboxCfg }

// SandboxOptOut reports whether the script requested sandbox:false. The
// registry honors that request only after an explicit WithUnsafeNoSandbox.
func (s *ShellTool) SandboxOptOut() bool { return s.sandboxOptOut }

// WantsSandbox reports whether the script's schema declared sandbox overrides.
func (s *ShellTool) WantsSandbox() bool { return s.sandboxCfg != nil }

// WithSandbox returns a copy with sandboxing enabled.
func (s *ShellTool) WithSandbox(sb sandbox.Sandbox) *ShellTool {
	return &ShellTool{
		workDir:       s.workDir,
		Command:       s.Command,
		schema:        s.schema,
		sandbox:       sb,
		sandboxCfg:    copySandboxConfig(s.sandboxCfg),
		sandboxOptOut: s.sandboxOptOut,
		groups:        s.groups,
	}
}

func (s *ShellTool) withSandboxConfig(sb sandbox.Sandbox, cfg sandbox.Config) *ShellTool {
	out := s.WithSandbox(sb)
	out.effectiveCfg = copySandboxConfig(&cfg)
	return out
}

func (s *ShellTool) rebuildSandbox(r *ToolRegistry, policy sandbox.Config) (Tool, error) {
	if s.sandbox == nil {
		return nil, nil
	}
	sb, cfg, err := r.buildSandbox(policy, s.Command, s.SandboxConfig(), s.Command)
	if err != nil {
		return nil, err
	}
	return s.withSandboxConfig(sb, cfg), nil
}

// SandboxDetails reports shell tool sandbox posture and the effective config if known.
func (s *ShellTool) SandboxDetails() SandboxInfo {
	return SandboxInfo{
		Capable:  true,
		Active:   s.sandbox != nil,
		OptedOut: s.sandboxOptOut,
		Config:   copySandboxConfig(s.effectiveCfg),
	}
}

// BindExecutionContext runs the script in the context's root under the
// context's policy. The script's own sandbox entry may only narrow that
// policy: its restrictions are kept and its grants dropped.
func (s *ShellTool) BindExecutionContext(bound *ToolRegistry, ec ExecutionContext) (Tool, error) {
	cfg := ec.Sandbox
	var err error
	if s.sandboxCfg != nil {
		if len(bound.executionSandboxPresets) != 0 {
			cfg, err = restrictAgentToolSandbox(cfg, *s.sandboxCfg)
			if err != nil {
				return nil, err
			}
		} else {
			cfg = cfg.Merge(restrictiveSandboxConfig(*s.sandboxCfg))
		}
	}
	if cfg.DenyWrite {
		// A tool-local denial can turn an editing context read-only. Keep
		// its selected checkout visible inside Linux private temp.
		if len(bound.executionSandboxPresets) != 0 {
			if err := sandbox.ReadAllowed(ec.Sandbox, ec.Root); err != nil {
				return nil, err
			}
			if err := sandbox.ReadMasked(cfg, ec.Root); err != nil {
				return nil, err
			}
		}
		if cfg, err = sandbox.ExposeReadOnlyPaths(cfg, ec.Root); err != nil {
			return nil, err
		}
	}
	command := rebindSourcePath(s.Command, ec.SourceRoot, ec.Root)
	// Preserve executable visibility without enlarging an explicit child's
	// authority. An incompatible script is omitted by the context binder.
	if cfg, err = bound.exposeToolExecutable(cfg, cfg, command); err != nil {
		return nil, err
	}
	var sb sandbox.Sandbox
	if bound.HasSandbox() {
		if err := sandbox.ReadAllowed(cfg, command); err != nil {
			return nil, err
		}
		if sb, err = bound.NewSandboxDirect(cfg); err != nil {
			return nil, err
		}
	} else if err := bound.requireProcessSandbox("shell tool"); err != nil {
		return nil, err
	}
	clone := s.withSandboxConfig(sb, cfg)
	clone.workDir = ec.Root
	clone.Command = command
	clone.groups = bound.processGroups
	if sb == nil {
		// No sandbox will merge the policy env into the script; the tool
		// exports it itself so the context's scratch is its TMPDIR.
		clone.env = maps.Clone(cfg.Env)
	}
	return clone, nil
}

// newShellTool creates a shell tool, running its --schema command inside
// schemaSandbox when one is given. Public callers should load process-backed
// tools through ToolRegistry, which enforces either a sandbox factory or an
// explicit unsafe opt-out.
func newShellTool(command string, schemaSandbox sandbox.Sandbox) (*ShellTool, error) {
	tool := &ShellTool{Command: command}

	schemaJSON, err := tool.runCommand("--schema", schemaSandbox)
	if err != nil {
		return nil, fmt.Errorf("failed to get schema from %s: %w", command, err)
	}

	// Extract the sandbox spec before parsing the standard schema.
	var meta struct {
		Sandbox sandbox.Declaration `json:"sandbox"`
	}
	_ = json.Unmarshal([]byte(schemaJSON), &meta)
	tool.sandboxOptOut = meta.Sandbox.OptOut()
	tool.sandboxCfg, err = meta.Sandbox.Config()
	if err != nil {
		return nil, fmt.Errorf("invalid sandbox config in %s: %w", command, err)
	}

	tool.schema = schema.ToolSchemaFromString(schemaJSON)
	if tool.schema == nil {
		return nil, fmt.Errorf("failed to parse schema from %s", command)
	}

	return tool, nil
}

// newUnsafeShellTool loads a shell tool without containing its --schema
// command or future executions. Prefer ToolRegistry.LoadShellTool.
func newUnsafeShellTool(command string) (*ShellTool, error) {
	return newShellTool(command, nil)
}

// GetSchema returns the tool's schema, annotated with [sandboxed] if applicable
func (s *ShellTool) GetSchema() *schema.ToolSchema {
	c := s.schema.Copy()
	if c == nil {
		return nil
	}
	if s.sandbox != nil {
		c.Raw["description"] = c.Description() + " [sandboxed]"
	}
	return c
}

// GetName returns the name of the tool
func (s *ShellTool) GetName() string {
	if s.schema != nil {
		return s.schema.Title()
	}
	return ""
}

// GetType returns "shell" for shell tools
func (s *ShellTool) GetType() string {
	return "shell"
}

// GetSource returns the command/script path
func (s *ShellTool) GetSource() string {
	return s.Command
}

// Execute runs the tool with the given arguments
func (s *ShellTool) Execute(ctx context.Context, args map[string]any) (string, error) {
	// Convert args to JSON
	argsJSON, err := json.Marshal(args)
	if err != nil {
		return "", fmt.Errorf("failed to marshal arguments: %w", err)
	}

	output := newBoundedBuffer(capturedOutputLimit)
	state, err := runFiniteCommand(ctx, s.sandbox, finiteCommand{
		name: s.Command, args: []string{"--execute", string(argsJSON)}, dir: s.workDir, env: s.env, groups: s.groups,
		stdout: output, stderr: output,
	})

	if state != nil {
		slog.Debug("shell_tool_completed",
			"tool_name", s.GetName(),
			"user_time", state.UserTime(),
			"system_time", state.SystemTime(),
			"exit_code", state.ExitCode())
	}

	result := strings.TrimSpace(output.String())
	if err != nil {
		return result, fmt.Errorf("tool execution failed: %w (output: %s)", err, result)
	}

	return result, nil
}

// Schema discovery runs a tool binary the model never sees the output of, so
// it gets a fixed deadline and a small output bound instead of the agent's
// per-call timeout: a hung or chatty --schema must not stall or bloat startup.
const (
	schemaDiscoveryTimeout = 30 * time.Second
	schemaOutputLimit      = 1 << 20
)

// runCommand executes the shell tool with a single argument, inside sb when
// it is non-nil, bounded by schemaDiscoveryTimeout and schemaOutputLimit.
func (s *ShellTool) runCommand(arg string, sb sandbox.Sandbox) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), schemaDiscoveryTimeout)
	defer cancel()
	stdout := newBoundedBuffer(schemaOutputLimit)
	stderr := newBoundedBuffer(schemaOutputLimit)
	// Discovery runs in the script's own directory: polly's working directory
	// may be invisible under the schema policy (a private home), and a shell
	// started there complains before it prints the schema.
	dir := ""
	if abs, err := filepath.Abs(s.Command); err == nil {
		dir = filepath.Dir(abs)
	}
	_, err := runFiniteCommand(ctx, sb, finiteCommand{
		name: s.Command, args: []string{arg}, dir: dir, stdout: stdout, stderr: stderr,
	})
	if err != nil {
		if ctx.Err() == context.DeadlineExceeded {
			return stdout.String(), fmt.Errorf("%s %s timed out after %v: %w", s.Command, arg, schemaDiscoveryTimeout, err)
		}
		if msg := strings.TrimSpace(stderr.String()); msg != "" {
			return stdout.String(), fmt.Errorf("%w: %s", err, msg)
		}
		return stdout.String(), err
	}
	if stdout.Truncated() {
		return "", fmt.Errorf("%s %s produced more than %d bytes", s.Command, arg, schemaOutputLimit)
	}
	return strings.TrimSpace(stdout.String()), nil
}

// LoadShellToolsWithRegistry prepares every shell tool under registry policy,
// then registers the whole batch under one lock. A preparation failure leaves
// the registry unchanged.
func LoadShellToolsWithRegistry(registry *ToolRegistry, paths []string) ([]Tool, error) {
	if registry == nil {
		return nil, fmt.Errorf("tool registry is nil")
	}
	records := make([]stagedToolRecord, 0, len(paths))
	for _, path := range paths {
		record, _, err := registry.prepareShellToolWithNamespace(path, "")
		if err != nil {
			return nil, err
		}
		records = append(records, record)
	}

	registry.installStaged(records)
	loaded := make([]Tool, 0, len(records))
	for _, record := range records {
		loaded = append(loaded, record.tool)
	}
	return loaded, nil
}
