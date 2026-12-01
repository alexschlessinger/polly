package tools

import (
	"errors"
	"fmt"
	"maps"

	"github.com/alexschlessinger/pollytool/tools/sandbox"
)

// ErrNativeToolsRequired reports a registry without native tool setup asked
// to bind an execution context or to build native tools.
var ErrNativeToolsRequired = errors.New("registry has no native tool setup; construct it with WithNativeTools or supply tools through OpenTools")

// WithNativeTools installs polly's built-in tools: constructors for bash and
// the file tools, loaded by name, and view_image, registered at once and
// marked built-in. Without it a registry serves only the tools registered on
// it, which is what an independently supplied toolset needs: derivation and
// execution binding never add native tools of their own.
func WithNativeTools() RegistryOption {
	return func(o *registryOptions) {
		o.native = true
	}
}

// WithNativeToolsOptIn installs all native tool constructors (including
// view_image) without auto-registering any tool at construction time. Hosts
// that require every tool to be opted in explicitly use this instead of
// WithNativeTools followed by Remove("view_image").
func WithNativeToolsOptIn() RegistryOption {
	return func(o *registryOptions) {
		o.native = true
		o.nativeOptIn = true
	}
}

// prepareNativeProcessSandbox enforces process-sandbox requirements for a
// native command-running tool (bash, rex_*) and returns either its sandbox and
// effective config, or the unsandboxed policy env to forward to commands.
func (r *ToolRegistry) prepareNativeProcessSandbox(name string) (sandbox.Sandbox, *sandbox.Config, map[string]string, error) {
	if err := r.requireProcessSandbox(name); err != nil {
		return nil, nil, nil, err
	}
	if r.sandboxFactory == nil {
		// Without a sandbox nothing merges the context policy's env
		// (TMPDIR at the scratch, rebased layer values) into the
		// command; the tool must, or a member's $TMPDIR is the host's.
		var env map[string]string
		if r.executionPolicy != nil {
			env = maps.Clone(r.executionPolicy.Env)
		}
		return nil, nil, env, nil
	}
	// Fail closed: a process tool without its sandbox must not load.
	sb, cfg, err := r.newSandboxFor(name, nil)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("sandbox for %s: %w", name, err)
	}
	return sb, &cfg, nil, nil
}

// installNativeTools is the one place native tools enter a registry.
func installNativeTools(r *ToolRegistry, optIn bool) {
	r.native = true
	r.nativeOptIn = optIn

	r.nativeTools["bash"] = func(registry *ToolRegistry) (Tool, error) {
		sb, cfg, env, err := registry.prepareNativeProcessSandbox("bash")
		if err != nil {
			return nil, err
		}
		bt := newBashTool(registry.executionRoot)
		bt.siblingLoaded = registry.hasVisibleTool
		bt.tracker = registry.ChangeTracker
		bt.groups = registry.processGroups
		bt.env = env
		if sb != nil {
			return bt.withSandboxConfig(sb, *cfg), nil
		}
		return bt, nil
	}

	// read_file applies the base read policy in-process when sandboxing is
	// active and reads unrestricted otherwise, like view_image. The writing
	// tools fail closed without a sandbox: an in-process write grants the
	// model the caller's ambient host access exactly like an unsandboxed
	// command, so they require WithUnsafeNoSandbox to load without one.
	r.nativeTools["read_file"] = func(registry *ToolRegistry) (Tool, error) {
		return NewReadFileTool(registry), nil
	}
	r.nativeTools["list_dir"] = func(registry *ToolRegistry) (Tool, error) {
		return NewListDirTool(registry), nil
	}
	r.nativeTools["write_file"] = func(registry *ToolRegistry) (Tool, error) {
		if err := registry.requireProcessSandbox("write_file"); err != nil {
			return nil, err
		}
		return NewWriteFileTool(registry), nil
	}
	r.nativeTools["edit_file"] = func(registry *ToolRegistry) (Tool, error) {
		if err := registry.requireProcessSandbox("edit_file"); err != nil {
			return nil, err
		}
		return NewEditFileTool(registry), nil
	}
	r.nativeTools["view_image"] = func(registry *ToolRegistry) (Tool, error) {
		return NewViewImageTool(registry), nil
	}
	registerRexNativeTools(r)

	// view_image is present on every native registry, whatever a selection
	// names, unless WithNativeToolsOptIn was used: it reads under the same
	// policy as the file tools and is how the model sees an image a command
	// produced.
	if !optIn {
		viewer := NewViewImageTool(r)
		r.Register(viewer)
		r.MarkBuiltin(viewer.GetName())
	}
}
