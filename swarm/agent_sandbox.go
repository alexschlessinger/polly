package swarm

import (
	"context"
	"fmt"
	"slices"

	"github.com/alexschlessinger/pollytool/tools"
	"github.com/alexschlessinger/pollytool/tools/sandbox"
	"github.com/alexschlessinger/pollytool/worktree"
)

// agentSandboxArgument distinguishes omission from an explicit empty value or
// a non-string. Neither null nor false may disable an inherited restriction.
func agentSandboxArgument(args map[string]any) (string, error) {
	value, present := args["sandbox"]
	if !present {
		return "", nil
	}
	spec, ok := value.(string)
	if !ok {
		return "", fail("invalid_args", "sandbox must be a preset string; omit it to inherit")
	}
	if err := tools.ValidateAgentSandboxPreset(spec); err != nil {
		return "", fail("invalid_args", "sandbox: "+err.Error())
	}
	return spec, nil
}

// sandboxPresets copies and accumulates restrictive policies. The tools host
// intersects them, rather than allowing a later request to replace a floor.
func sandboxPresets(saved []string, added ...string) []string {
	out := slices.Clone(saved)
	for _, spec := range added {
		if spec != "" && !slices.Contains(out, spec) {
			out = append(out, spec)
		}
	}
	return out
}

// restoreAgentSandboxes persists the current host floor alongside all saved
// restrictions. Members retain the policy even when their context is released;
// contexts carry the policy consumed by the tool host and the inspector.
func (r *Runtime) restoreAgentSandboxes(s *State) error {
	for _, m := range s.Members {
		presets := m.SandboxPresets
		c := s.Contexts[m.Context]
		if c != nil {
			presets = sandboxPresets(presets, c.SandboxPresets...)
		}
		presets = sandboxPresets(presets, r.config.AgentSandbox)
		for _, spec := range presets {
			if err := tools.ValidateAgentSandboxPreset(spec); err != nil {
				return fmt.Errorf("member %s sandbox: %w", m.ID, err)
			}
		}
		m.SandboxPresets = presets
		if c != nil {
			c.SandboxPresets = slices.Clone(presets)
		}
	}
	return nil
}

// contextScope is the workspace and authority a context's tools are opened
// for. It hides the source checkout, the runtime directory and every other
// context's root as private roots; the tool implementation re-grants only
// the member's own root and scratch inside them, so siblings are invisible
// structurally rather than by name. For native checkouts the Git store and the
// user's Git configuration stay readable; filesystem isolation is not
// source-code secrecy.
func (r *Runtime) contextScope(ctx context.Context, s *State, c *ExecutionContext) (tools.ToolScope, error) {
	return r.scopeOf(ctx, c, otherRoots(s, c))
}

// scopeOf is contextScope for a caller that already holds the other
// contexts' roots.
func (r *Runtime) scopeOf(ctx context.Context, c *ExecutionContext, others []string) (tools.ToolScope, error) {
	if c == nil || c.Release != "" {
		return tools.ToolScope{}, fail("context_denied", "execution context is releasing")
	}
	var manager *worktree.Manager
	if c.Checkout != nil {
		var err error
		if manager, err = r.manager(ctx); err != nil {
			return tools.ToolScope{}, err
		}
	}
	dir, err := r.runtimeDirectory()
	if err != nil {
		return tools.ToolScope{}, err
	}
	denied := append([]string(nil), r.config.PrivatePaths...)
	// The runtime directory holds every checkout and manifest. It is a no-op under
	// the private home directory and hides them all when the runtime directory
	// lives elsewhere; the member's own root is granted back inside it.
	denied = append(denied, dir)
	denied = append(denied, others...)
	if c.Checkout != nil {
		denied = append(denied, r.config.Root)
	}
	slices.Sort(denied)
	writes := []string{}
	if c.Checkout != nil && manager.GitDir != "" {
		writes = append(writes, manager.GitDir, c.Root+"/.git")
	}
	scope := tools.ToolScope{
		Root:  c.Root,
		Grant: tools.ExecutionGrant{ReadOnly: c.ReadOnly, DeniedReads: denied, DeniedWrites: writes, Scratch: c.Scratch, SourceRoot: r.config.Root, SandboxPresets: sandboxPresets(c.SandboxPresets)},
	}
	if c.Checkout != nil && manager.GitDir != "" {
		base, _, err := r.config.Registry.BaseSandboxPolicy()
		if err != nil {
			return tools.ToolScope{}, err
		}
		grants, err := checkoutReadGrants(base, r.config.PrivatePaths, manager.GitDir, manager.UserConfigPaths())
		if err != nil {
			return tools.ToolScope{}, err
		}
		scope.ReadPaths = grants
	}
	return scope, nil
}

// checkoutReadGrants lists what a checkout member reads beyond the policy's
// inheritance: the repository's shared Git directory, inside the denied
// source root by design, and the user's Git configuration. They are added
// after ExecutionPolicy filtered the inherited grants, so they are checked
// here against the operator's explicit denials (the base policy's denied
// paths and the swarm's private paths), which win over any grant: a masked
// configuration file is dropped and a masked Git directory refuses the
// member, since a checkout cannot work without it.
func checkoutReadGrants(base sandbox.Config, privatePaths []string, gitDir string, configPaths []string) ([]string, error) {
	masks := sandbox.Config{DenyPaths: append(append([]string(nil), base.DenyPaths...), privatePaths...)}
	if err := sandbox.ReadMasked(masks, gitDir); err != nil {
		return nil, fmt.Errorf("checkout member cannot read the repository's Git directory: %w", err)
	}
	grants := []string{gitDir}
	for _, path := range configPaths {
		if sandbox.ReadMasked(masks, path) == nil {
			grants = append(grants, path)
		}
	}
	return grants, nil
}
