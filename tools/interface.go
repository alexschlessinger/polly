package tools

import (
	"context"

	"github.com/alexschlessinger/pollytool/messages"
	"github.com/alexschlessinger/pollytool/schema"
	"github.com/alexschlessinger/pollytool/tools/sandbox"
)

// Tool is the generic interface for all tools
type Tool interface {
	// Execution methods
	GetSchema() *schema.ToolSchema
	Execute(ctx context.Context, args map[string]any) (string, error)

	// Metadata methods
	GetName() string   // Returns the namespaced name (e.g., "script__toolname")
	GetType() string   // Returns the tool type: "shell", "mcp", or "native"
	GetSource() string // Returns the source path/spec (e.g., "/path/to/script.sh")
}

// ToolOutput preserves typed media without forcing it through a base64 JSON
// string. Agent callers use OutputTool when available; ordinary Tool callers
// remain source-compatible with Execute's string result.
type ToolOutput struct {
	Text string
	// Data is a machine-readable result, independent of its display text.
	// Legacy tools leave it nil. Wrappers must preserve it together with Media.
	Data  any
	Media []ToolMedia
}

type ToolMedia struct {
	Data      []byte
	MIMEType  string
	Name      string
	Reference string
}

// OutputTool is the optional rich-result extension implemented by tools such
// as MCP. Tool itself intentionally remains unchanged.
type OutputTool interface {
	Tool
	ExecuteOutput(ctx context.Context, args map[string]any) (ToolOutput, error)
}

// ToolWrapper is an optional interface implemented by wrappers that delegate
// to an inner Tool. Implementing Unwrap allows trait helpers (ReadsOnly,
// RecallStub, SandboxDetails, ParentOnly, Untimed, ExclusiveBatch,
// Coordinates) and execution binding to see through arbitrary wrappers.
type ToolWrapper interface {
	Tool
	Unwrap() Tool
}

const maxToolUnwrapDepth = 32

func unwrapOnce(t Tool) Tool {
	if w, ok := t.(ToolWrapper); ok {
		return w.Unwrap()
	}
	return nil
}

// UntimedTool is implemented by tools whose calls outlast any per-tool
// timeout by design, such as one that runs a whole child agent. The agent
// loop skips its tool timeout for them; the call still ends with the turn's
// context.
type UntimedTool interface {
	Tool
	Untimed() bool
}

// Untimed reports whether tool declares itself exempt from per-tool timeouts.
func Untimed(tool Tool) bool {
	for range maxToolUnwrapDepth {
		if tool == nil {
			return false
		}
		if untimed, ok := tool.(UntimedTool); ok {
			return untimed.Untimed()
		}
		tool = unwrapOnce(tool)
	}
	return false
}

// ExclusiveTool must be the sole call in a model tool batch. The agent checks
// the entire batch before dispatching any operation.
type ExclusiveTool interface {
	Tool
	ExclusiveBatch() bool
}

// ExclusiveBatch reports whether tool requires being the sole call in a batch.
func ExclusiveBatch(tool Tool) bool {
	for range maxToolUnwrapDepth {
		if tool == nil {
			return false
		}
		if exclusive, ok := tool.(ExclusiveTool); ok {
			return exclusive.ExclusiveBatch()
		}
		tool = unwrapOnce(tool)
	}
	return false
}

// Coordinates reports whether tool declares trusted orchestration behavior at
// the execution gate.
func Coordinates(tool Tool) bool {
	for range maxToolUnwrapDepth {
		if tool == nil {
			return false
		}
		if coordinator, ok := tool.(CoordinationTool); ok {
			return coordinator.Coordinates()
		}
		tool = unwrapOnce(tool)
	}
	return false
}

// ParentOnlyTool is implemented by tools bound to the parent session, UI, or
// caller identity (such as delegation, session title, theme, sandbox setup, or
// parent coordination tools) that derived child registries must not inherit
// when DenyParentOnly is used.
type ParentOnlyTool interface {
	Tool
	IsParentOnly() bool
}

// ParentOnly reports whether tool declares itself restricted to the parent
// session and excluded from derived child registries using DenyParentOnly.
func ParentOnly(tool Tool) bool {
	for range maxToolUnwrapDepth {
		if tool == nil {
			return false
		}
		if p, ok := tool.(ParentOnlyTool); ok {
			return p.IsParentOnly()
		}
		tool = unwrapOnce(tool)
	}
	return false
}

// ReadOnlyTool is implemented by a tool whose calls only read: they change no
// file, leave no process running, send nothing to a peer and write no
// coordination record. Repeating such a call, or never learning that it ran,
// loses nothing, so a host that journals tool batches for recovery leaves out
// a batch made only of them. A tool that does not say acts on the world.
type ReadOnlyTool interface {
	Tool
	ReadsOnly() bool
}

// ReadsOnly reports whether tool declares that its calls only read.
func ReadsOnly(tool Tool) bool {
	for range maxToolUnwrapDepth {
		if tool == nil {
			return false
		}
		if reader, ok := tool.(ReadOnlyTool); ok {
			return reader.ReadsOnly()
		}
		tool = unwrapOnce(tool)
	}
	return false
}

// RecallTool is a tool whose result is reproducible on demand: calling it
// again with the same arguments yields the same information. The agent may
// therefore elide a completed call's result under context pressure and
// replace it with RecallStub, which tells the model how to get the content
// back. An empty stub means the tool is not a recall tool.
type RecallTool interface {
	Tool
	RecallStub() string
}

// RecallStub returns the stub a tool's elided result is replaced with, and
// whether the tool is a recall tool at all.
func RecallStub(tool Tool) (string, bool) {
	for range maxToolUnwrapDepth {
		if tool == nil {
			return "", false
		}
		if recall, ok := tool.(RecallTool); ok {
			if stub := recall.RecallStub(); stub != "" {
				return stub, true
			}
			return "", false
		}
		tool = unwrapOnce(tool)
	}
	return "", false
}

// SandboxInfo describes whether a tool can be sandboxed, whether sandboxing is
// currently active, and the effective sandbox config when it is known.
type SandboxInfo struct {
	Capable  bool
	Active   bool
	OptedOut bool
	Config   *sandbox.Config
}

type sandboxDetailsTool interface {
	SandboxDetails() SandboxInfo
}

// copySandboxConfig deep-copies a config so a reader cannot alias the tool's
// own record; merging with an empty overlay clones every field.
func copySandboxConfig(cfg *sandbox.Config) *sandbox.Config {
	if cfg == nil {
		return nil
	}
	c := cfg.Merge(sandbox.Config{})
	return &c
}

func unwrapTool(t Tool) Tool {
	for range maxToolUnwrapDepth {
		inner := unwrapOnce(t)
		if inner == nil {
			return t
		}
		t = inner
	}
	return t
}

// SandboxDetails reports sandbox capability, active state, opt-out state, and
// the effective config when the tool recorded it at sandbox construction time.
func SandboxDetails(t Tool) SandboxInfo {
	for range maxToolUnwrapDepth {
		if t == nil {
			return SandboxInfo{}
		}
		if dt, ok := t.(sandboxDetailsTool); ok {
			info := dt.SandboxDetails()
			info.Config = copySandboxConfig(info.Config)
			return info
		}
		t = unwrapOnce(t)
	}
	return SandboxInfo{}
}

// SandboxState reports whether t supports sandboxing and whether it is active.
// Wrappers implementing Unwrap() Tool are unwrapped first.
func SandboxState(t Tool) (capable, active bool) {
	info := SandboxDetails(t)
	return info.Capable, info.Active
}

// ToolCall represents a request to execute a tool.
type ToolCall = messages.ToolCall

// ToolLoaderInfo stores information needed to reload a specific tool.
type ToolLoaderInfo = messages.ToolLoaderInfo
