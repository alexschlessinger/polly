package tools

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"

	"github.com/alexschlessinger/pollytool/schema"
	"github.com/alexschlessinger/pollytool/skills"
	"github.com/alexschlessinger/pollytool/tools/sandbox"
)

// LoadResult contains information about tools that were loaded
type LoadResult struct {
	Type    string         // "native", "shell", "mcp"
	Servers []ServerResult // For MCP, one per server loaded; for shell/native, single entry
}

// ServerResult contains information about tools loaded from a single source
type ServerResult struct {
	Name      string   // Server/tool name (e.g., "git", "filesystem", "datetime")
	ToolNames []string // Fully namespaced tool names loaded
}

// NamespacedTool wraps a tool to provide a namespaced schema
type NamespacedTool struct {
	Tool
	namespacedName string
}

// namespaceSeparator joins a namespace and a tool's bare title into the name
// the model sees.
const namespaceSeparator = "__"

func namespacedToolName(namespace, title string) string {
	return namespace + namespaceSeparator + title
}

// splitNamespace splits a namespaced name into its namespace and bare title.
func splitNamespace(name string) (namespace, title string, ok bool) {
	return strings.Cut(name, namespaceSeparator)
}

// ExecuteOutput preserves an optional rich result through the namespace
// wrapper. Without this forwarding method, wrapping an MCP tool would narrow
// it back to Tool and force image bytes through Execute's textual JSON path.
func (n *NamespacedTool) ExecuteOutput(ctx context.Context, args map[string]any) (ToolOutput, error) {
	if rich, ok := n.Tool.(OutputTool); ok {
		return rich.ExecuteOutput(ctx, args)
	}
	text, err := n.Tool.Execute(ctx, args)
	return ToolOutput{Text: text}, err
}

func (n *NamespacedTool) Unwrap() Tool { return n.Tool }

func (n *NamespacedTool) ExclusiveBatch() bool { return ExclusiveBatch(n.Tool) }
func (n *NamespacedTool) Untimed() bool        { return Untimed(n.Tool) }
func (n *NamespacedTool) RecallStub() string {
	stub, _ := RecallStub(n.Tool)
	return stub
}

func (n *NamespacedTool) Coordinates() bool  { return Coordinates(n.Tool) }
func (n *NamespacedTool) ReadsOnly() bool    { return ReadsOnly(n.Tool) }
func (n *NamespacedTool) IsParentOnly() bool { return ParentOnly(n.Tool) }

// GetSchema returns a schema with the namespaced title
func (n *NamespacedTool) GetSchema() *schema.ToolSchema {
	c := n.Tool.GetSchema().Copy()
	if c == nil {
		return nil
	}
	c.SetTitle(n.namespacedName)
	return c
}

// GetName returns the namespaced name
func (n *NamespacedTool) GetName() string {
	return n.namespacedName
}

// ToolRegistry manages available tools
type ToolRegistry struct {
	environmentGate     *ExecutionGate
	executionGate       *ExecutionGate
	executionSkills     *skills.Catalog
	executionSourceRoot string
	executionRoot       string
	executionPolicy     *sandbox.Config
	// processGroups tracks the process groups of a bound registry's
	// commands (see process_groups.go); nil on an unbound registry, and a
	// derived view shares the bound tools that report to it.
	processGroups *processGroups
	changeTracker ChangeTracker
	mu            sync.RWMutex
	tools         map[string]Tool
	// Versions fence staged MCP installation against Close and changes to
	// the names being replaced, without serializing unrelated construction.
	closeGeneration uint64
	closeDone       chan struct{} // concurrent Close calls await earlier cleanup outside locks
	nextToolVersion uint64
	toolVersions    map[string]uint64
	mcpLoads        map[*mcpLoadState]struct{} // live optimistic reservations
	retirements     map[chan struct{}]struct{} // detached cleanup still owned by this registry

	// Native tool constructors, installed by WithNativeTools (see
	// installNativeTools) or RegisterNative. Each is invoked with the
	// registry loading the tool, so a derived registry reaches the
	// constructors through its parent without carrying a table of its own.
	nativeTools map[string]func(*ToolRegistry) (Tool, error) // toolName -> constructor
	// native marks a registry set up for native tools; only such a registry
	// binds execution contexts.
	native bool
	// builtinTools names the tools that stay visible through every derived
	// view's allow-list and every execution binding, whatever they select of
	// the other tools (view_image, say). Built-ins are always allowed too.
	builtinTools map[string]bool

	// MCP tracking
	toolClients map[string]*MCPClient // toolName -> client
	serverTools map[string][]string   // serverSpec -> toolNames

	// Runtime activation state
	pendingTools       map[string]Tool
	pendingToolClients map[string]*MCPClient
	pendingServerTools map[string][]string

	alwaysAllowedTools map[string]bool
	policyActive       bool
	allowedPatterns    []string
	autoAllowedTools   map[string]bool

	pendingPolicyActive    bool
	pendingAllowedPatterns []string
	pendingAutoAllowed     map[string]bool

	// Sandbox factory and base config
	sandboxFactory        func(sandbox.Config) (sandbox.Sandbox, error)
	sandboxConfigMu       sync.Mutex
	sandboxPolicyRevision uint64
	baseSandboxCfg        sandbox.Config
	baseSandboxPrepared   bool
	baseSandboxPrepareErr error
	unsafeNoSandbox       bool
	// Explicit child presets are immutable and remain a floor for descendants.
	executionSandboxPresets []string
	// sandboxLayers are the named overlays of the policy (see
	// SetSandboxLayer), prepared and in name order. Guarded by
	// sandboxConfigMu.
	sandboxLayers []sandboxLayer
	// sandboxParent is the registry whose sandbox policy and native tool
	// constructors a derived registry uses (see Derive). It is set once at
	// Derive and never cleared, so a policy change on the parent reaches
	// every registry derived from it, before and after Close.
	sandboxParent *ToolRegistry
	// sandboxDependents tracks derived registries using this owner's policy.
	// Guarded by sandboxConfigMu; Close removes a dependent, and another
	// policy lookup registers it again if it is reused.
	sandboxDependents map[*ToolRegistry]struct{}

	// parent makes this a derived registry (see Derive): a lookup that misses
	// the registry's own tools continues in the parent, whose tools and MCP
	// clients are shared rather than loaded again, and narrowed by
	// viewAllowed. Both are fixed at Derive and cleared by Close. A parent
	// never holds its tool lock while locking a derived registry: lookups
	// may call the parent while holding the derived registry's lock.
	parent         *ToolRegistry
	viewAllowed    func(name string) bool
	denyParentOnly bool
}

type registryOptions struct {
	sandboxFactory        func(sandbox.Config) (sandbox.Sandbox, error)
	baseSandboxCfg        sandbox.Config
	baseSandboxPrepared   bool
	baseSandboxPrepareErr error
	sandboxLayers         []sandboxLayer
	unsafeNoSandbox       bool
	changeTracker         ChangeTracker
	native                bool
}

// RegistryOption configures a ToolRegistry.
type RegistryOption func(*registryOptions)

// WithSandboxFactory sets the sandbox factory and snapshots the prepared base
// config immediately. Preparation errors surface when the registry first
// constructs a process sandbox because RegistryOption cannot return an error.
func WithSandboxFactory(factory func(sandbox.Config) (sandbox.Sandbox, error), baseCfg sandbox.Config) RegistryOption {
	preparedBase, prepareErr := sandbox.PrepareConfig(baseCfg.Merge(sandbox.Config{}))
	return func(o *registryOptions) {
		o.sandboxFactory = factory
		// Snapshot both the slices and filesystem identities when the option is
		// created. Registry construction and native-tool loading may be delayed;
		// neither caller mutation nor path replacement during that gap may change
		// which authority was approved.
		o.baseSandboxCfg = preparedBase.Merge(sandbox.Config{})
		o.baseSandboxPrepared = true
		o.baseSandboxPrepareErr = prepareErr
	}
}

// SandboxLayer is a named overlay of a registry's sandbox policy that can be
// set, replaced and removed while the registry runs (see SetSandboxLayer).
type SandboxLayer struct {
	// Config is merged over the base for the registry's own commands and
	// in-process file checks, and for the registries derived from it.
	Config sandbox.Config
	// Members is what a context bound by ExecutionPolicy takes from the
	// layer; the zero value gives it nothing. ExecutionPolicy judges it the
	// way it judges the base: a read or socket grant the context's denials
	// cover is dropped, write grants reach only a writable context, and an
	// env value inside the context's source root is rebased into its root.
	Members     sandbox.Config
	Environment *SandboxEnvironment
}

// WithSandboxLayer adds the named layer to the registry's sandbox policy from
// the start; SetSandboxLayer says what a layer reaches. Like
// WithSandboxFactory it prepares the layer when the option is created, and a
// preparation error surfaces when the registry first builds a process tool's
// sandbox. A later option with the same name replaces the layer.
func WithSandboxLayer(name string, layer SandboxLayer) RegistryOption {
	prepared, err := prepareSandboxLayer(name, layer)
	prepared.name, prepared.err = name, err
	return func(o *registryOptions) {
		o.sandboxLayers = withSandboxLayer(o.sandboxLayers, prepared)
	}
}

// sandboxLayer is one named overlay of a registry's sandbox policy, both of
// its parts prepared once, with the preparation error WithSandboxLayer could
// not return.
type sandboxLayer struct {
	name        string
	cfg         sandbox.Config
	members     sandbox.Config
	err         error
	environment *SandboxEnvironment
}

// prepareSandboxLayer freezes a copy of both parts of layer, so neither
// caller mutation nor a later path replacement changes the authority that
// was approved.
func prepareSandboxLayer(name string, layer SandboxLayer) (sandboxLayer, error) {
	if name == "" {
		return sandboxLayer{}, errors.New("sandbox layer needs a name")
	}
	cfg, err := sandbox.PrepareConfig(layer.Config.Merge(sandbox.Config{}))
	if err != nil {
		return sandboxLayer{}, fmt.Errorf("prepare sandbox layer %q: %w", name, err)
	}
	members, err := sandbox.PrepareConfig(layer.Members.Merge(sandbox.Config{}))
	if err != nil {
		return sandboxLayer{}, fmt.Errorf("prepare sandbox layer %q for members: %w", name, err)
	}
	if layer.Environment != nil {
		if err := layer.Environment.Storage.Validate(); err != nil {
			return sandboxLayer{}, err
		}
		for _, ref := range layer.Environment.Env {
			if _, _, err := layer.Environment.Storage.Lookup(ref); err != nil {
				return sandboxLayer{}, err
			}
		}
	}
	return sandboxLayer{name: name, cfg: cfg, members: members, environment: layer.Environment.clone()}, nil
}

// withSandboxLayer returns layers with layer in place of any of the same name,
// in name order, without mutating layers.
func withSandboxLayer(layers []sandboxLayer, layer sandboxLayer) []sandboxLayer {
	out := append(withoutSandboxLayer(layers, layer.name), layer)
	slices.SortFunc(out, func(a, b sandboxLayer) int { return strings.Compare(a.name, b.name) })
	return out
}

// withoutSandboxLayer returns layers without the named one, without mutating
// layers.
func withoutSandboxLayer(layers []sandboxLayer, name string) []sandboxLayer {
	out := make([]sandboxLayer, 0, len(layers)+1)
	for _, layer := range layers {
		if layer.name != name {
			out = append(out, layer)
		}
	}
	return out
}

// sandboxPolicy is one consistent view of a registry's prepared authority:
// the base every sandbox starts from and the layers merged over it.
type sandboxPolicy struct {
	base   sandbox.Config
	layers []sandboxLayer
}

// processConfig returns the policy a process tool starts from: the base with
// every layer merged in name order.
func (p sandboxPolicy) processConfig() (sandbox.Config, error) {
	cfg := p.base
	for _, layer := range p.layers {
		if layer.err != nil {
			return sandbox.Config{}, layer.err
		}
		cfg = cfg.Merge(layer.cfg)
	}
	return cfg, nil
}

// memberConfig returns what a bound context takes from the layers: their
// member parts merged in name order.
func (p sandboxPolicy) memberConfig() (sandbox.Config, error) {
	var cfg sandbox.Config
	for _, layer := range p.layers {
		if layer.err != nil {
			return sandbox.Config{}, layer.err
		}
		cfg = cfg.Merge(layer.members)
	}
	return cfg, nil
}

// WithUnsafeNoSandbox explicitly permits process-backed tools to run without
// an OS sandbox. Without this option, registries that lack a sandbox factory
// reject bash, shell tools, and stdio MCP servers instead of silently running
// them with ambient host access.
func WithUnsafeNoSandbox() RegistryOption {
	return func(o *registryOptions) {
		o.unsafeNoSandbox = true
	}
}

// HasNativeTool reports whether name is a built-in tool this registry can
// load, loaded or not. Session restoration uses it to drop a tool that a
// saved session names but Polly no longer ships.
func (r *ToolRegistry) HasNativeTool(name string) bool {
	_, ok := r.nativeConstructor(name)
	return ok
}

// nativeConstructor finds the constructor registered for a built-in tool
// here or in the parent chain.
func (r *ToolRegistry) nativeConstructor(name string) (func(*ToolRegistry) (Tool, error), bool) {
	r.mu.RLock()
	construct, ok := r.nativeTools[name]
	r.mu.RUnlock()
	if ok || r.sandboxParent == nil {
		return construct, ok
	}
	return r.sandboxParent.nativeConstructor(name)
}

// nativeFactory returns the factory for a built-in tool bound to this
// registry: the tool it builds closes over r, whichever registry in the
// chain supplied the constructor.
func (r *ToolRegistry) nativeFactory(name string) (func() (Tool, error), bool) {
	construct, ok := r.nativeConstructor(name)
	if !ok {
		return nil, false
	}
	return func() (Tool, error) { return construct(r) }, true
}

// HasSandbox reports whether sandboxing is available.
func (r *ToolRegistry) HasSandbox() bool {
	return r.sandboxFactory != nil
}

func (r *ToolRegistry) requireProcessSandbox(kind string) error {
	if r.sandboxFactory != nil || r.unsafeNoSandbox {
		return nil
	}
	return fmt.Errorf("%s requires sandboxing; configure WithSandboxFactory or explicitly use WithUnsafeNoSandbox", kind)
}

// NewSandbox creates a sandbox with the policy a process tool starts from —
// the base config and its layers — merged with optional per-tool overrides.
func (r *ToolRegistry) NewSandbox(overlay *sandbox.Config) (sandbox.Sandbox, error) {
	sb, _, err := r.newSandboxFor("", overlay)
	return sb, err
}

func (r *ToolRegistry) constructPreparedSandbox(cfg sandbox.Config) (sandbox.Sandbox, error) {
	if r.sandboxFactory == nil {
		return nil, fmt.Errorf("sandboxing not available")
	}
	sb, err := r.sandboxFactory(cfg)
	if err != nil {
		return nil, err
	}
	if sb == nil {
		return nil, fmt.Errorf("sandbox factory returned no sandbox")
	}
	return sb, nil
}

// preparedBaseSandboxConfig freezes the caller-approved base authority once
// for the lifetime of the registry. Backends are constructed lazily, so
// re-preparing the original path spellings for each tool would let an earlier
// sandbox retarget a symlink before a later tool is loaded. A derived
// registry reads its root's.
func (r *ToolRegistry) preparedBaseSandboxConfig() (sandbox.Config, error) {
	r = r.sandboxPolicyOwner()
	r.sandboxConfigMu.Lock()
	defer r.sandboxConfigMu.Unlock()
	return r.preparedBaseLocked()
}

// preparedBaseLocked is preparedBaseSandboxConfig for the registry holding
// the policy. Caller must hold r.sandboxConfigMu.
func (r *ToolRegistry) preparedBaseLocked() (sandbox.Config, error) {
	if !r.baseSandboxPrepared {
		r.baseSandboxCfg, r.baseSandboxPrepareErr = sandbox.PrepareConfig(r.baseSandboxCfg)
		r.baseSandboxPrepared = true
	}
	return r.baseSandboxCfg, r.baseSandboxPrepareErr
}

// sandboxPolicyOwner returns the registry holding this registry's sandbox
// policy: itself, or the root of the registries it was derived from.
func (r *ToolRegistry) sandboxPolicyOwner() *ToolRegistry {
	for r.sandboxParent != nil {
		r = r.sandboxParent
	}
	return r
}

// currentSandboxPolicy returns the prepared base and the layers of the
// registry holding this registry's policy.
func (r *ToolRegistry) currentSandboxPolicy() (sandboxPolicy, error) {
	owner := r.sandboxPolicyOwner()
	owner.sandboxConfigMu.Lock()
	defer owner.sandboxConfigMu.Unlock()
	owner.trackSandboxDependentLocked(r)
	base, err := owner.preparedBaseLocked()
	if err != nil {
		return sandboxPolicy{}, fmt.Errorf("prepare base sandbox config: %w", err)
	}
	// Changes replace the layer slice and never write into it.
	return sandboxPolicy{base: base, layers: owner.sandboxLayers}, nil
}

// trackSandboxDependentLocked includes dependent's own tools in changes to
// r's policy. Caller must hold r.sandboxConfigMu.
func (r *ToolRegistry) trackSandboxDependentLocked(dependent *ToolRegistry) {
	if dependent == r {
		return
	}
	if r.sandboxDependents == nil {
		r.sandboxDependents = make(map[*ToolRegistry]struct{})
	}
	r.sandboxDependents[dependent] = struct{}{}
}

// SandboxReadPolicy returns the policy in-process reads and writes are
// checked against, via sandbox.ReadAllowed and sandbox.WriteAllowed, when
// process sandboxing is active: the prepared base with every sandbox layer
// merged in name order, which is also the policy a bash or shell tool starts
// from before its own overlay, so a file tool reaches what a command
// reaches. A registry bound to an execution context returns the context's
// policy. active is false when no sandbox factory is configured, in which
// case in-process access is unrestricted just like wrapped commands.
func (r *ToolRegistry) SandboxReadPolicy() (cfg sandbox.Config, active bool, err error) {
	if r.executionPolicy != nil {
		return *r.executionPolicy, true, nil
	}
	if r.sandboxFactory == nil {
		return sandbox.Config{}, false, nil
	}
	policy, err := r.currentSandboxPolicy()
	if err != nil {
		return sandbox.Config{}, true, err
	}
	cfg, err = policy.processConfig()
	return cfg, true, err
}

// BaseSandboxPolicy is SandboxReadPolicy without the sandbox layers: the
// prepared base, which Polly's own processes, such as the worktree package's
// runtime Git, start from. A registry bound to an execution context returns
// the context's policy.
func (r *ToolRegistry) BaseSandboxPolicy() (cfg sandbox.Config, active bool, err error) {
	if r.executionPolicy != nil {
		return *r.executionPolicy, true, nil
	}
	if r.sandboxFactory == nil {
		return sandbox.Config{}, false, nil
	}
	cfg, err = r.preparedBaseSandboxConfig()
	return cfg, true, err
}

// SandboxPolicyRevision changes after a successful base or layer update.
// Derived views share the owner's revision. Reading it does not prepare a
// sandbox; hosts can invalidate cached bindings without native construction.
func (r *ToolRegistry) SandboxPolicyRevision() uint64 {
	owner := r.sandboxPolicyOwner()
	owner.sandboxConfigMu.Lock()
	defer owner.sandboxConfigMu.Unlock()
	return owner.sandboxPolicyRevision
}

// SetSandboxLayer replaces the named layer of the registry's sandbox policy,
// or removes it when layer is nil, then rebuilds the loaded and staged bash
// and shell tools, including derived registries' own tools, under the result
// the way AppendBaseReadPaths does. A layer's Config
// is merged over the base, in name order and before a tool's own overlay,
// into the sandboxes of bash, shell tools and NewSandbox and into
// SandboxReadPolicy, which the in-process file tools check, so it can widen
// or narrow what the registry's commands and file tools reach and be taken
// back mid-session. Registries derived via Derive share it. Its Members part
// reaches the contexts ExecutionPolicy binds from then on; a context bound
// earlier keeps the policy it was bound with. A layer never reaches stdio
// MCP servers, which a narrowing change could not rebuild, shell-tool schema
// discovery, or BaseSandboxPolicy. Without a sandbox factory, or under
// WithUnsafeNoSandbox, the call does nothing.
func (r *ToolRegistry) SetSandboxLayer(name string, layer *SandboxLayer) (SandboxChange, error) {
	return r.SetSandboxLayerAndCommit(name, layer, nil)
}

// SetSandboxLayerAndCommit stages the same rebuild as SetSandboxLayer, calls
// commit, then publishes the rebuilt policy and tools. A commit failure leaves
// the previous policy and tool instances intact. The callback must not call
// registry methods: it runs under the policy lock. Without an active sandbox
// factory the callback is not called, matching SetSandboxLayer's no-op behavior.
func (r *ToolRegistry) SetSandboxLayerAndCommit(name string, layer *SandboxLayer, commit func() error) (SandboxChange, error) {
	if name == "" {
		return SandboxChange{}, errors.New("sandbox layer needs a name")
	}
	return r.changeSandboxPolicy(func(policy sandboxPolicy) (sandboxPolicy, error) {
		if layer == nil {
			policy.layers = withoutSandboxLayer(policy.layers, name)
			return policy, nil
		}
		prepared, err := prepareSandboxLayer(name, *layer)
		if err != nil {
			return sandboxPolicy{}, err
		}
		policy.layers = withSandboxLayer(policy.layers, prepared)
		return policy, nil
	}, commit)
}

// SandboxChange reports how a change to a registry's sandbox policy reached
// the tools it has loaded.
type SandboxChange struct {
	// Rebuilt names, once each, the loaded or staged bash and shell tools
	// rebuilt here or in a derived registry under the changed policy.
	Rebuilt []string
	// StaleServers names, by tool namespace, the loaded stdio MCP servers a
	// change to the base did not reach: a running server keeps the policy it
	// started with until it is loaded again. Layers never reach servers, so
	// a layer change leaves it empty.
	StaleServers []string
}

// AppendBaseReadPaths adds canonical extra read directories to the frozen
// base sandbox config as read-only grants. The registry freezes the
// caller-approved base authority once (see preparedBaseSandboxConfig) and
// never re-prepares the original spellings, so a mid-session add must
// prepare the new paths on their own and merge: the merged entries are
// frozen exactly once here, and Config.Merge preserves every identity
// already frozen. After the call, SandboxReadPolicy, the loaded bash and
// shell tools (rebuilt, see SandboxChange), every later sandbox, and every
// registry derived via Derive, before or after, see the new paths; a stdio
// MCP server already running keeps its snapshot until it is loaded again.
// Missing paths are dropped by preparation and grant nothing, without error.
// Without a sandbox factory — or under WithUnsafeNoSandbox — there is no
// policy to widen, so the call is a documented no-op; the caller still
// records the list on the session. A derived registry shares its parent's
// policy and refuses the call. The merged grant list is not re-minimized:
// overlapping grants are harmless because the deepest rule wins, and the
// persisted session list is deduplicated by sandbox.MergeExtraReadDirs.
func (r *ToolRegistry) AppendBaseReadPaths(paths ...string) (SandboxChange, error) {
	if len(paths) == 0 {
		return SandboxChange{}, nil
	}
	change, err := r.changeSandboxPolicy(func(policy sandboxPolicy) (sandboxPolicy, error) {
		prepared, err := sandbox.PrepareConfig(sandbox.Config{ReadPaths: append([]string(nil), paths...)})
		if err != nil {
			return sandboxPolicy{}, fmt.Errorf("prepare appended read paths: %w", err)
		}
		policy.base = policy.base.Merge(prepared)
		return policy, nil
	})
	if err != nil {
		return SandboxChange{}, err
	}
	r.mu.RLock()
	change.StaleServers = r.sandboxedServersLocked()
	r.mu.RUnlock()
	return change, nil
}

// changeSandboxPolicy applies change to the prepared policy and rebuilds the
// loaded and staged bash and shell tools here and in every derived registry
// under the result. Every replacement is built before any is installed,
// and a change the factory refuses for any of them
// is dropped whole, so the policy and the sandboxes of the loaded tools never
// disagree; a call already running finishes on the instance it started with.
// Callers serialize tool loads with policy changes: a tool whose load
// overlaps a change may be built under either policy. Without a sandbox
// factory, or under WithUnsafeNoSandbox, there is no policy and the call does
// nothing. A derived registry shares its parent's policy and a registry bound
// to an execution context has a fixed one; both refuse.
func (r *ToolRegistry) changeSandboxPolicy(change func(sandboxPolicy) (sandboxPolicy, error), commits ...func() error) (SandboxChange, error) {
	if r.sandboxFactory == nil || r.unsafeNoSandbox {
		return SandboxChange{}, nil
	}
	if r.sandboxParent != nil {
		return SandboxChange{}, errors.New("a derived registry shares its parent's sandbox policy; change the parent's")
	}
	if r.executionPolicy != nil {
		return SandboxChange{}, errors.New("a registry bound to an execution context has a fixed sandbox policy")
	}
	r.sandboxConfigMu.Lock()
	defer r.sandboxConfigMu.Unlock()
	// baseSandboxPrepared is always true when a sandbox factory is
	// configured: WithSandboxFactory prepares the base at option time.
	if r.baseSandboxPrepareErr != nil {
		return SandboxChange{}, fmt.Errorf("prepare base sandbox config: %w", r.baseSandboxPrepareErr)
	}
	next, err := change(sandboxPolicy{base: r.baseSandboxCfg, layers: r.sandboxLayers})
	if err != nil {
		return SandboxChange{}, err
	}
	process, err := next.processConfig()
	if err != nil {
		return SandboxChange{}, err
	}
	// Construct the changed policy once, so the factory's refusal fails the
	// change even when no loaded tool needs a rebuild.
	if _, _, err := r.buildSandbox(process, "changed policy", nil); err != nil {
		return SandboxChange{}, err
	}
	rebuilds, err := r.rebuildProcessTools(process)
	if err != nil {
		return SandboxChange{}, err
	}
	for dependent := range r.sandboxDependents {
		replacements, err := dependent.rebuildProcessTools(process)
		if err != nil {
			return SandboxChange{}, err
		}
		rebuilds = append(rebuilds, replacements...)
	}
	for _, commit := range commits {
		if commit != nil {
			if err := commit(); err != nil {
				return SandboxChange{}, err
			}
		}
	}
	var result SandboxChange
	for _, rebuild := range rebuilds {
		owner := rebuild.registry
		owner.mu.Lock()
		loaded := owner.tools
		if rebuild.pending {
			loaded = owner.pendingTools
		}
		if loaded[rebuild.name] == rebuild.old {
			loaded[rebuild.name] = rebuild.tool
			result.Rebuilt = append(result.Rebuilt, rebuild.name)
		}
		owner.mu.Unlock()
	}
	slices.Sort(result.Rebuilt)
	result.Rebuilt = slices.Compact(result.Rebuilt)
	r.baseSandboxCfg = next.base
	r.sandboxLayers = next.layers
	r.sandboxPolicyRevision++
	return result, nil
}

// processToolRebuild pairs a loaded or staged process tool with its replacement.
type processToolRebuild struct {
	registry  *ToolRegistry
	pending   bool
	name      string
	old, tool Tool
}

// rebuildProcessTools builds a replacement under policy for every loaded or
// staged tool that runs a sandboxed process of its own, in name order, and
// installs none of them.
func (r *ToolRegistry) rebuildProcessTools(policy sandbox.Config) ([]processToolRebuild, error) {
	r.mu.RLock()
	loaded := make([]processToolRebuild, 0, len(r.tools)+len(r.pendingTools))
	for name, tool := range r.tools {
		loaded = append(loaded, processToolRebuild{registry: r, name: name, old: tool})
	}
	for name, tool := range r.pendingTools {
		loaded = append(loaded, processToolRebuild{registry: r, pending: true, name: name, old: tool})
	}
	r.mu.RUnlock()
	sort.Slice(loaded, func(i, j int) bool { return loaded[i].name < loaded[j].name })
	var rebuilds []processToolRebuild
	for _, rebuild := range loaded {
		tool, err := r.rebuildProcessTool(policy, rebuild.old)
		if err != nil {
			return nil, fmt.Errorf("rebuild %s under the changed sandbox policy: %w", rebuild.name, err)
		}
		if tool != nil {
			rebuild.tool = tool
			rebuilds = append(rebuilds, rebuild)
		}
	}
	return rebuilds, nil
}

// rebuildableProcessTool is implemented by process-backed tools whose sandbox
// can be rebuilt in place when the registry's sandbox policy changes.
type rebuildableProcessTool interface {
	Tool
	rebuildSandbox(r *ToolRegistry, policy sandbox.Config) (Tool, error)
}

func (n *NamespacedTool) rebuildSandbox(r *ToolRegistry, policy sandbox.Config) (Tool, error) {
	rt, ok := n.Tool.(rebuildableProcessTool)
	if !ok {
		return nil, nil
	}
	inner, err := rt.rebuildSandbox(r, policy)
	if inner == nil || err != nil {
		return nil, err
	}
	return &NamespacedTool{Tool: inner, namespacedName: n.namespacedName}, nil
}

// rebuildProcessTool returns tool with a sandbox built under policy the way
// its first was built, or nil when tool runs no sandboxed process of its
// own.
func (r *ToolRegistry) rebuildProcessTool(policy sandbox.Config, tool Tool) (Tool, error) {
	rt, ok := tool.(rebuildableProcessTool)
	if !ok {
		return nil, nil
	}
	return rt.rebuildSandbox(r, policy)
}

// sandboxedServersLocked names, by tool namespace and in order, the
// sandboxed stdio MCP servers whose tools the registry holds, loaded or
// staged. Caller must hold r.mu.
func (r *ToolRegistry) sandboxedServersLocked() []string {
	var names []string
	for _, clients := range []map[string]*MCPClient{r.toolClients, r.pendingToolClients} {
		for name, client := range clients {
			if !client.sandboxed {
				continue
			}
			namespace, _, _ := splitNamespace(name)
			if !slices.Contains(names, namespace) {
				names = append(names, namespace)
			}
		}
	}
	sort.Strings(names)
	return names
}

// newSandboxFor is NewSandbox with a tool identity for debug logging of the
// effective merged config (names and flags only, never env values).
// executables are the tool's own script, kept readable inside private roots.
func (r *ToolRegistry) newSandboxFor(name string, overlay *sandbox.Config, executables ...string) (sandbox.Sandbox, sandbox.Config, error) {
	if r.sandboxFactory == nil {
		return nil, sandbox.Config{}, fmt.Errorf("sandboxing not available")
	}
	policy, err := r.currentSandboxPolicy()
	if err != nil {
		return nil, sandbox.Config{}, err
	}
	process, err := policy.processConfig()
	if err != nil {
		return nil, sandbox.Config{}, err
	}
	return r.buildSandbox(process, name, overlay, executables...)
}

// newServerSandbox builds a stdio MCP server's sandbox from the base alone:
// a server outlives policy changes, so a layer that could later be narrowed
// or removed never reaches it. executables are the server's own binary.
func (r *ToolRegistry) newServerSandbox(name string, overlay *sandbox.Config, executables ...string) (sandbox.Sandbox, sandbox.Config, error) {
	if r.sandboxFactory == nil {
		return nil, sandbox.Config{}, fmt.Errorf("sandboxing not available")
	}
	base, err := r.preparedBaseSandboxConfig()
	if err != nil {
		return nil, sandbox.Config{}, fmt.Errorf("prepare base sandbox config: %w", err)
	}
	return r.buildSandbox(base, name, overlay, executables...)
}

// buildSandbox merges overlay over the prepared policy, keeps executables
// readable, prepares the result, and constructs its sandbox.
func (r *ToolRegistry) buildSandbox(policy sandbox.Config, name string, overlay *sandbox.Config, executables ...string) (sandbox.Sandbox, sandbox.Config, error) {
	cfg := policy
	var err error
	if overlay != nil {
		if len(r.executionSandboxPresets) != 0 {
			// Tools loaded later (including skill activation) have the same
			// ceiling as tools rebound at launch. Metadata can only restrict.
			cfg, err = restrictAgentToolSandbox(cfg, *overlay)
			if err != nil {
				return nil, sandbox.Config{}, fmt.Errorf("restrict %s sandbox: %w", name, err)
			}
		} else {
			cfg = cfg.Merge(*overlay)
		}
	}
	for _, executable := range executables {
		if cfg, err = r.exposeToolExecutable(cfg, cfg, executable); err != nil {
			return nil, sandbox.Config{}, fmt.Errorf("expose %s executable: %w", name, err)
		}
	}
	cfg, err = sandbox.PrepareConfig(cfg)
	if err != nil {
		return nil, sandbox.Config{}, fmt.Errorf("prepare effective sandbox config: %w", err)
	}
	slog.Debug("sandbox_config",
		"tool", name,
		"network", cfg.AllowNetwork,
		"deny_dns", cfg.DenyDNS,
		"deny_write", cfg.DenyWrite,
		"writable_paths", cfg.WritablePaths,
		"read_paths", cfg.ReadPaths,
		"deny_paths", cfg.DenyPaths,
		"allow_env", cfg.AllowEnv,
		"pass_env", cfg.PassEnv,
		"allow_unix_sockets", cfg.AllowUnixSockets)
	sb, err := r.constructPreparedSandbox(cfg)
	if err != nil {
		return nil, cfg, err
	}
	return sb, cfg, nil
}

// NewSandboxDirect creates a sandbox from an explicit config, ignoring the base config.
func (r *ToolRegistry) NewSandboxDirect(cfg sandbox.Config) (sandbox.Sandbox, error) {
	if _, err := r.preparedBaseSandboxConfig(); err != nil {
		return nil, fmt.Errorf("prepare base sandbox config: %w", err)
	}
	prepared, err := sandbox.PrepareConfig(cfg)
	if err != nil {
		return nil, err
	}
	return r.constructPreparedSandbox(prepared)
}

// newSchemaSandbox constructs a deliberately narrower policy for executable
// --schema discovery of script. Discovery never inherits workspace writes,
// network, credential exemptions, environment allowances or passthroughs, or
// Unix-socket grants from the normal execution policy. It does retain deny
// rules so a policy cannot become weaker while metadata is being inspected,
// and the read grants that keep interpreters under the private home usable.
func (r *ToolRegistry) newSchemaSandbox(script string) (sandbox.Sandbox, error) {
	baseCfg, err := r.preparedBaseSandboxConfig()
	if err != nil {
		return nil, fmt.Errorf("prepare base sandbox config: %w", err)
	}
	cfg := sandbox.DefaultConfig().Merge(restrictiveSandboxConfig(baseCfg))
	cfg.ReadPaths = inheritableReadPaths(baseCfg, nil)
	if cfg.DenyHostTemp {
		// The default policy names the host temp directory explicitly; a
		// withheld temp grant must not return through it.
		cfg.WritablePaths = nil
	}
	if len(r.executionSandboxPresets) != 0 {
		// Discovery drops credential allowances but must not restore ambient
		// names withheld by the child policy's strict allowlist.
		cfg, err = cfg.RestrictAllowEnv(baseCfg.AllowEnv)
		if err != nil {
			return nil, err
		}
	}
	if cfg, err = r.exposeToolExecutable(cfg, baseCfg, script); err != nil {
		return nil, err
	}
	return r.NewSandboxDirect(cfg)
}

type stagedToolRecord struct {
	name       string
	tool       Tool
	client     *MCPClient
	serverSpec string
}

// closeStagedToolRecords closes the clients behind records that will not be
// installed; Close is idempotent, so shared clients need no bookkeeping.
func closeStagedToolRecords(records []stagedToolRecord) {
	for _, record := range records {
		if record.client != nil {
			record.client.discard()
		}
	}
}

// NewToolRegistry creates a registry. Process-backed tools are rejected unless
// the registry has a sandbox factory or the caller explicitly selects
// WithUnsafeNoSandbox; in-process tools can be registered without either.
// Native tools (bash, the file tools, view_image) come only with
// WithNativeTools; a registry without it serves the tools registered on it.
func NewToolRegistry(tools []Tool, opts ...RegistryOption) *ToolRegistry {
	var o registryOptions
	for _, opt := range opts {
		opt(&o)
	}

	registry := newRegistry(o)
	for _, tool := range tools {
		registry.Register(tool)
	}
	return registry
}

// newRegistry builds an empty registry. It installs nothing on its own:
// native tools arrive through the native option, so derivation and generic
// construction stay free of native effects.
func newRegistry(o registryOptions) *ToolRegistry {
	registry := &ToolRegistry{
		environmentGate:       NewExecutionGate(),
		tools:                 make(map[string]Tool),
		nativeTools:           make(map[string]func(*ToolRegistry) (Tool, error)),
		builtinTools:          make(map[string]bool),
		toolClients:           make(map[string]*MCPClient),
		serverTools:           make(map[string][]string),
		pendingTools:          make(map[string]Tool),
		pendingToolClients:    make(map[string]*MCPClient),
		pendingServerTools:    make(map[string][]string),
		alwaysAllowedTools:    make(map[string]bool),
		autoAllowedTools:      make(map[string]bool),
		pendingAutoAllowed:    make(map[string]bool),
		sandboxFactory:        o.sandboxFactory,
		baseSandboxCfg:        o.baseSandboxCfg,
		baseSandboxPrepared:   o.baseSandboxPrepared,
		baseSandboxPrepareErr: o.baseSandboxPrepareErr,
		sandboxLayers:         o.sandboxLayers,
		unsafeNoSandbox:       o.unsafeNoSandbox,
		changeTracker:         o.changeTracker,
	}
	if o.native {
		installNativeTools(registry)
	}
	return registry
}

// DeriveOption narrows a derived registry.
type DeriveOption func(*deriveOptions)

type deriveOptions struct {
	allow          []string
	deny           []string
	denyParentOnly bool
}

// AllowTools limits the tools a derived registry sees to those matching one
// of the patterns (filepath.Match globs, or exact names). It bounds the
// tools the derived registry loads itself as well as the parent's; only its
// always-allowed built-ins pass regardless. Repeated options accumulate.
func AllowTools(patterns ...string) DeriveOption {
	return func(o *deriveOptions) {
		o.allow = appendUniqueStrings(o.allow, patterns)
	}
}

// DenyTools hides the parent tools matching any of the patterns from a
// derived registry, after AllowTools. Repeated options accumulate.
func DenyTools(patterns ...string) DeriveOption {
	return func(o *deriveOptions) {
		o.deny = appendUniqueStrings(o.deny, patterns)
	}
}

// DenyParentOnly hides every inherited parent tool that declares itself
// parent-only (via ParentOnlyTool, including through ToolWrapper layers) from
// the derived registry, even if AllowTools matches it or the parent marked it
// always-allowed or built-in. Tools the derived registry registers directly on
// itself remain visible.
func DenyParentOnly() DeriveOption {
	return func(o *deriveOptions) {
		o.denyParentOnly = true
	}
}

func (o deriveOptions) filter() func(name string) bool {
	if len(o.allow) == 0 && len(o.deny) == 0 {
		return nil
	}
	return func(name string) bool {
		if len(o.allow) > 0 && !matchesAnyToolPattern(o.allow, name) {
			return false
		}
		return !matchesAnyToolPattern(o.deny, name)
	}
}

func matchesAnyToolPattern(patterns []string, name string) bool {
	for _, pattern := range patterns {
		if MatchesToolPattern(pattern, name) {
			return true
		}
	}
	return false
}

// Derive returns a registry that sees this registry's tools through the
// options' allow-list and shares its MCP clients and sandbox policy, for a
// caller that needs a narrower or separately governed tool set (a subagent,
// say) without starting the servers again. The derived registry is a full
// registry of its own: tools it registers or loads are private to it and
// shadow the parent's, its skill policy and always-allowed set are its own,
// and closing it releases only what it loaded itself. A parent tool stays
// subject to the parent's policy as well, and the parent closing empties
// every registry derived from it. The allow-list bounds every tool but the
// derived registry's own always-allowed built-ins. The sandbox policy is the
// parent's own, not a copy: a later change to it (AppendBaseReadPaths or
// SetSandboxLayer) reaches the derived registry's policy checks and rebuilds
// its loaded and staged process tools as well as the parent's.
func (r *ToolRegistry) Derive(opts ...DeriveOption) *ToolRegistry {
	var o deriveOptions
	for _, opt := range opts {
		opt(&o)
	}
	derived := newRegistry(registryOptions{
		sandboxFactory:  r.sandboxFactory,
		unsafeNoSandbox: r.unsafeNoSandbox,
	})
	derived.parent = r
	derived.environmentGate = r.environmentGate
	derived.sandboxParent = r
	derived.executionRoot = r.executionRoot
	derived.executionSourceRoot = r.executionSourceRoot
	derived.executionPolicy = r.executionPolicy
	derived.executionSandboxPresets = slices.Clone(r.executionSandboxPresets)
	derived.executionSkills = r.executionSkills
	derived.viewAllowed = o.filter()
	derived.denyParentOnly = o.denyParentOnly
	// Built-ins stay visible and allowed through the view whatever it lets
	// through of the parent's tools, and whatever policy it activates.
	r.mu.RLock()
	for name := range r.builtinTools {
		if o.denyParentOnly {
			if tool, ok := r.lookupLocked(name); ok && ParentOnly(tool) {
				continue
			}
		}
		derived.builtinTools[name] = true
		derived.alwaysAllowedTools[name] = true
	}
	r.mu.RUnlock()
	return derived
}

// viewVisibleLocked reports whether the derived registry's allow-list lets
// name through; its own always-allowed tools pass regardless. Caller must
// hold r.mu.
func (r *ToolRegistry) viewVisibleLocked(name string) bool {
	return r.viewAllowed == nil || r.alwaysAllowedTools[name] || r.viewAllowed(name)
}

// hiddenByView returns, in order, the names among names that this
// registry's allow-list hides. Every name passes a registry without one.
func (r *ToolRegistry) hiddenByView(names []string) []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	var hidden []string
	for _, name := range names {
		if !r.viewVisibleLocked(name) {
			hidden = append(hidden, name)
		}
	}
	return hidden
}

// lookupLocked finds a registered tool here or in the parent chain,
// regardless of policy. Caller must hold r.mu.
func (r *ToolRegistry) lookupLocked(name string) (Tool, bool) {
	if tool, ok := r.tools[name]; ok {
		return tool, true
	}
	if r.parent == nil {
		return nil, false
	}
	return r.parent.registeredTool(name)
}

// registeredName is the name a tool is registered under: its own, or its
// schema title when it has none.
func registeredName(tool Tool) string {
	name := tool.GetName()
	if name == "" {
		if s := tool.GetSchema(); s != nil {
			name = s.Title()
		}
	}
	return name
}

// Register adds a tool to the registry
func (r *ToolRegistry) Register(tool Tool) {
	// A caller may register a process tool built elsewhere, before this
	// derived registry has constructed a sandbox or queried its policy.
	if owner := r.sandboxPolicyOwner(); owner != r {
		owner.sandboxConfigMu.Lock()
		owner.trackSandboxDependentLocked(r)
		owner.sandboxConfigMu.Unlock()
	}
	r.mu.Lock()
	defer r.mu.Unlock()

	if name := registeredName(tool); name != "" {
		slog.Debug("tool_registered", "tool_name", name)
		r.putToolLocked(name, tool)
	}
}

// registerSkillRuntimeTools publishes the skill built-ins and their bash
// dependency as one registry state transition. If bash is already registered,
// it remains authoritative; otherwise candidate is installed. A nil candidate
// leaves the registry untouched so its caller can construct one outside r.mu.
func (r *ToolRegistry) registerSkillRuntimeTools(activate *SkillActivateTool, readFile *SkillReadFileTool, candidate Tool) bool {
	r.mu.Lock()
	defer r.mu.Unlock()

	if _, exists := r.lookupLocked("bash"); !exists {
		if candidate == nil {
			return false
		}
		r.putToolLocked("bash", candidate)
		slog.Debug("tool_registered", "tool_name", "bash")
	}
	r.putToolLocked(activate.GetName(), activate)
	r.putToolLocked(readFile.GetName(), readFile)
	r.alwaysAllowedTools[activate.GetName()] = true
	r.alwaysAllowedTools[readFile.GetName()] = true
	slog.Debug("tool_registered", "tool_name", activate.GetName())
	slog.Debug("tool_registered", "tool_name", readFile.GetName())
	return true
}

func (r *ToolRegistry) registeredTool(name string) (Tool, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.lookupLocked(name)
}

// hasVisibleTool reports whether a tool is registered and allowed — i.e. the
// model can see and call it. Bash consults this from GetSchema to steer file
// work toward dedicated tools, so it must never be called with r.mu held.
func (r *ToolRegistry) hasVisibleTool(name string) bool {
	_, _, allowed := r.GetIfAllowed(name)
	return allowed
}

// MarkAlwaysAllowed exempts a tool from active skill allowlist filtering.
func (r *ToolRegistry) MarkAlwaysAllowed(name string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.alwaysAllowedTools[name] = true
}

// MarkBuiltin keeps a registered tool visible through every view derived
// from this registry and every execution context bound from it, whatever
// their allow-lists select, and exempts it from skill allowlist filtering.
// Native setup marks view_image; an independently supplied toolset marks
// its own equivalents.
func (r *ToolRegistry) MarkBuiltin(name string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.builtinTools[name] = true
	r.alwaysAllowedTools[name] = true
}

func (r *ToolRegistry) isBuiltin(name string) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.builtinTools[name]
}

// RegisterNative registers a native tool factory
func (r *ToolRegistry) RegisterNative(name string, factory func() Tool) {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.nativeTools[name] = func(*ToolRegistry) (Tool, error) {
		tool := factory()
		if tool == nil {
			return nil, fmt.Errorf("native tool factory %s returned no tool", name)
		}
		return tool, nil
	}
	slog.Debug("native_factory_registered", "factory_name", name)
}

// ValidateToolSelection reports the first pattern of a tool selection that
// names nothing: no tool this registry serves and none of builtins, the
// names a caller registers privately after binding. A nil or empty
// selection is valid; an empty one disables tools rather than requiring
// any. Callers run it once every tool the selection may name is registered.
func (r *ToolRegistry) ValidateToolSelection(allow []string, builtins []string) error {
	if len(allow) == 0 {
		return nil
	}
	served := r.All()
	for _, pattern := range allow {
		found := slices.ContainsFunc(builtins, func(name string) bool {
			return MatchesToolPattern(pattern, name)
		})
		for _, tool := range served {
			if found {
				break
			}
			found = MatchesToolPattern(pattern, tool.GetName())
		}
		if !found {
			return fmt.Errorf("required tool %q cannot honor execution context", pattern)
		}
	}
	return nil
}

// Get retrieves a tool by name
func (r *ToolRegistry) Get(name string) (Tool, bool) {
	tool, _, allowed := r.GetIfAllowed(name)
	if !allowed {
		return nil, false
	}
	return tool, true
}

// GetIfAllowed retrieves a tool by name, returning existence and allowance
// in a single lock acquisition. A derived registry's own tools come first;
// a parent's tool must pass the parent's policy, then this registry's
// allow-list and policy.
func (r *ToolRegistry) GetIfAllowed(name string) (tool Tool, exists bool, allowed bool) {
	tool, _, _, exists, allowed = r.resolveTool(name)
	return tool, exists, allowed
}

// resolveTool is GetIfAllowed that also names the registry holding the tool
// and the version of that registration, for a caller that later checks the
// same tool is still the one served.
func (r *ToolRegistry) resolveTool(name string) (tool Tool, owner *ToolRegistry, version uint64, exists, allowed bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	tool, exists = r.tools[name]
	owner, version = r, r.toolVersions[name]
	if !exists {
		if r.parent == nil {
			return nil, nil, 0, false, false
		}
		// A parent's tool must pass the parent's policy first.
		if tool, owner, version, exists, allowed = r.parent.resolveTool(name); !allowed {
			return nil, nil, 0, exists, false
		}
		if r.denyParentOnly && ParentOnly(tool) {
			return nil, nil, 0, true, false
		}
	}
	if !r.viewVisibleLocked(name) || !r.isToolAllowedLocked(name) {
		return nil, nil, 0, true, false
	}
	return tool, owner, version, true, true
}

// putToolLocked and dropToolLocked are the only writers of r.tools: the
// version they record is what an in-flight load or binding rechecks.
func (r *ToolRegistry) putToolLocked(name string, tool Tool) {
	r.tools[name] = tool
	r.noteToolChangeLocked(name)
}

func (r *ToolRegistry) dropToolLocked(name string) {
	delete(r.tools, name)
	r.noteToolRemovalLocked(name)
}

func (r *ToolRegistry) noteToolChangeLocked(name string) {
	if r.toolVersions == nil {
		r.toolVersions = make(map[string]uint64)
	}
	r.nextToolVersion++
	r.toolVersions[name] = r.nextToolVersion
}

// noteToolRemovalLocked retains absence identity only while an in-flight load
// might otherwise mistake it for the absence it originally observed.
func (r *ToolRegistry) noteToolRemovalLocked(name string) {
	if len(r.mcpLoads) == 0 {
		delete(r.toolVersions, name)
		return
	}
	r.noteToolChangeLocked(name)
}

// setToolLocked installs tool and transfers any orphaned previous client to
// the caller to close outside r.mu. A client is owned only through these maps.
func (r *ToolRegistry) setToolLocked(name string, tool Tool, client *MCPClient) *MCPClient {
	r.putToolLocked(name, tool)
	return r.replaceClientLocked(r.toolClients, name, client)
}

// replaceClientLocked points name at client in clients, the installed or the
// pending map, and returns the previous client once nothing refers to it.
func (r *ToolRegistry) replaceClientLocked(clients map[string]*MCPClient, name string, client *MCPClient) *MCPClient {
	old := clients[name]
	if client != nil {
		clients[name] = client
	} else {
		delete(clients, name)
	}
	if old != nil && old != client {
		return r.orphanedClientLocked(old)
	}
	return nil
}

// installStagedLocked publishes prepared records: each tool under its name
// with its client, and each server's tool list. Caller must hold r.mu.
func (r *ToolRegistry) installStagedLocked(records []stagedToolRecord) []*MCPClient {
	var retired []*MCPClient
	for _, record := range records {
		retired = append(retired, r.setToolLocked(record.name, record.tool, record.client))
		if record.serverSpec != "" {
			r.serverTools[record.serverSpec] = appendUniqueStrings(r.serverTools[record.serverSpec], []string{record.name})
		}
		slog.Debug("tool_registered", "tool_name", record.name)
	}
	return retired
}

// installStaged publishes prepared records and closes the clients they replace.
func (r *ToolRegistry) installStaged(records []stagedToolRecord) {
	r.mu.Lock()
	r.unlockAndRetire(r.installStagedLocked(records))
}

// orphanedClientLocked transfers an unreferenced client's ownership to the
// caller, which must close it after unlocking. Retired clients are never reused.
func (r *ToolRegistry) orphanedClientLocked(client *MCPClient) *MCPClient {
	for _, c := range r.toolClients {
		if c == client {
			return nil
		}
	}
	for _, c := range r.pendingToolClients {
		if c == client {
			return nil
		}
	}
	return client
}

// retireClientsLocked records detached ownership before unlocking, so a later
// Close can join it. The returned cleanup must run outside BOTH registry locks.
func (r *ToolRegistry) retireClientsLocked(clients []*MCPClient) func() {
	if !slices.ContainsFunc(clients, func(c *MCPClient) bool { return c != nil }) {
		return func() {}
	}
	if r.retirements == nil {
		r.retirements = make(map[chan struct{}]struct{})
	}
	done := make(chan struct{})
	r.retirements[done] = struct{}{}
	return func() {
		closeMCPClients(clients)
		r.mu.Lock()
		delete(r.retirements, done)
		close(done)
		r.mu.Unlock()
	}
}

// unlockAndRetire releases r.mu, then closes the retired clients outside it.
func (r *ToolRegistry) unlockAndRetire(retired []*MCPClient) {
	cleanup := r.retireClientsLocked(retired)
	r.mu.Unlock()
	cleanup()
}

func closeMCPClients(clients []*MCPClient) {
	for _, client := range clients {
		if client != nil {
			_ = client.Close()
		}
	}
}

// dropServerToolsLocked removes a server's previous registration so a fresh
// load of the same spec replaces it rather than leaving stale tools behind,
// closing the previous client once nothing refers to it.
func (r *ToolRegistry) dropServerToolsLocked(serverSpec string) []*MCPClient {
	names := r.serverTools[serverSpec]
	if len(names) == 0 {
		return nil
	}
	delete(r.serverTools, serverSpec)
	var clients []*MCPClient
	for _, name := range names {
		if c := r.toolClients[name]; c != nil {
			clients = append(clients, c)
		}
		r.dropToolLocked(name)
		delete(r.toolClients, name)
		slog.Debug("mcp_tool_removed", "tool_name", name)
	}
	var retired []*MCPClient
	for _, c := range clients {
		retired = append(retired, r.orphanedClientLocked(c))
	}
	return retired
}

// Remove removes a tool by namespaced name from the registry
func (r *ToolRegistry) Remove(namespacedName string) {
	var retired []*MCPClient
	r.mu.Lock()
	defer func() { r.unlockAndRetire(retired) }()

	tool, exists := r.tools[namespacedName]
	r.dropToolLocked(namespacedName)
	if !exists {
		return
	}

	// Get MCP client if this is an MCP tool
	client := r.toolClients[namespacedName]
	delete(r.toolClients, namespacedName)
	slog.Debug("tool_removed", "tool_name", namespacedName)

	// Clean up MCP-specific tracking
	if client != nil {
		source := tool.GetSource()

		// Update serverTools list
		if tools := r.serverTools[source]; len(tools) > 0 {
			var remaining []string
			for _, name := range tools {
				if name != namespacedName {
					remaining = append(remaining, name)
				}
			}
			if len(remaining) > 0 {
				r.serverTools[source] = remaining
			} else {
				delete(r.serverTools, source)
			}
		}

		// Close client if no other tools use it
		retired = append(retired, r.orphanedClientLocked(client))
	}
}

// Count reports how many tools the registry holds; a nil registry holds none.
func (r *ToolRegistry) Count() int {
	if r == nil {
		return 0
	}
	return len(r.All())
}

// All returns every tool the registry lets the model see, sorted by name.
func (r *ToolRegistry) All() []Tool {
	r.mu.RLock()
	defer r.mu.RUnlock()

	names := r.allowedToolNamesLocked()
	tools := make([]Tool, 0, len(names))
	for _, name := range names {
		if tool, ok := r.lookupLocked(name); ok {
			tools = append(tools, tool)
		}
	}
	return tools
}

// GetSchemas returns all tool schemas. Schemas are built after the registry
// lock is released: a tool's GetSchema may consult the registry (bash
// cross-references the loaded file tools).
func (r *ToolRegistry) GetSchemas() []*schema.ToolSchema {
	tools := r.All()
	schemas := make([]*schema.ToolSchema, 0, len(tools))
	for _, tool := range tools {
		schemas = append(schemas, tool.GetSchema())
	}
	return schemas
}

func (r *ToolRegistry) allowedToolNamesLocked() []string {
	names := make([]string, 0, len(r.tools))
	for name := range r.tools {
		if r.viewVisibleLocked(name) && r.isToolAllowedLocked(name) {
			names = append(names, name)
		}
	}
	if r.parent != nil {
		for _, name := range r.parent.allowedToolNames() {
			if _, shadowed := r.tools[name]; shadowed {
				continue
			}
			if r.denyParentOnly {
				if tool, ok := r.parent.registeredTool(name); ok && ParentOnly(tool) {
					continue
				}
			}
			if r.viewVisibleLocked(name) && r.isToolAllowedLocked(name) {
				names = append(names, name)
			}
		}
	}
	sort.Strings(names)
	return names
}

func (r *ToolRegistry) allowedToolNames() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.allowedToolNamesLocked()
}

func (r *ToolRegistry) isToolAllowedLocked(name string) bool {
	if r.alwaysAllowedTools[name] || !r.policyActive || r.autoAllowedTools[name] {
		return true
	}
	return matchesAnyToolPattern(r.allowedPatterns, name)
}

// MatchesToolPattern reports whether a tool allow-list entry, a filepath.Match
// glob or an exact name, matches name.
func MatchesToolPattern(pattern, name string) bool {
	if pattern == "" {
		return false
	}
	matched, err := filepath.Match(pattern, name)
	if err == nil {
		return matched
	}
	return pattern == name
}

func appendUniqueStrings(dst []string, src []string) []string {
	seen := make(map[string]bool, len(dst))
	for _, item := range dst {
		seen[item] = true
	}
	for _, item := range src {
		if item == "" || seen[item] {
			continue
		}
		seen[item] = true
		dst = append(dst, item)
	}
	return dst
}

// stageSkillAllowance queues allowed-tool patterns and auto-approved skill-owned tools.
func (r *ToolRegistry) stageSkillAllowance(patterns, autoAllowed []string) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if len(patterns) > 0 {
		r.pendingPolicyActive = true
		r.pendingAllowedPatterns = appendUniqueStrings(r.pendingAllowedPatterns, patterns)
	}
	for _, name := range autoAllowed {
		if name != "" {
			r.pendingAutoAllowed[name] = true
		}
	}
}

// CommitPendingChanges applies staged skill activations between agent turns.
func (r *ToolRegistry) CommitPendingChanges() {
	r.mu.RLock()
	empty := len(r.pendingTools) == 0 &&
		len(r.pendingToolClients) == 0 &&
		len(r.pendingServerTools) == 0 &&
		!r.pendingPolicyActive &&
		len(r.pendingAllowedPatterns) == 0 &&
		len(r.pendingAutoAllowed) == 0
	r.mu.RUnlock()
	if empty {
		return
	}

	var retired []*MCPClient
	r.mu.Lock()
	defer func() { r.unlockAndRetire(retired) }()

	for name, tool := range r.pendingTools {
		retired = append(retired, r.setToolLocked(name, tool, r.pendingToolClients[name]))
	}
	for serverSpec, toolNames := range r.pendingServerTools {
		r.serverTools[serverSpec] = appendUniqueStrings(r.serverTools[serverSpec], toolNames)
	}
	if r.pendingPolicyActive {
		r.policyActive = true
	}
	r.allowedPatterns = appendUniqueStrings(r.allowedPatterns, r.pendingAllowedPatterns)
	for name := range r.pendingAutoAllowed {
		r.autoAllowedTools[name] = true
	}

	r.pendingTools = make(map[string]Tool)
	r.pendingToolClients = make(map[string]*MCPClient)
	r.pendingServerTools = make(map[string][]string)
	r.pendingPolicyActive = false
	r.pendingAllowedPatterns = nil
	r.pendingAutoAllowed = make(map[string]bool)
}

// LoadMCPServer connects to an MCP server and registers its tools with namespace
// For multi-server configs (mcpServers format), loads ALL servers
func (r *ToolRegistry) LoadMCPServer(serverSpec string) (LoadResult, error) {
	return r.LoadMCPServerContext(context.Background(), serverSpec)
}

// LoadMCPServerContext connects, initializes and discovers using ctx. Failed or
// cancelled construction releases partial clients; success transfers ownership
// to the registry, independently of ctx's subsequent cancellation.
func (r *ToolRegistry) LoadMCPServerContext(ctx context.Context, serverSpec string) (LoadResult, error) {
	return r.LoadMCPServerWithNamespacePrefixContext(ctx, serverSpec, "")
}

// LoadShellTool loads a single shell tool from a file path with the default namespace.
func (r *ToolRegistry) LoadShellTool(path string) (LoadResult, error) {
	return r.LoadShellToolWithNamespace(path, "")
}

// LoadShellToolWithNamespace loads a single shell tool from a file path with
// an explicit namespace; an empty namespace derives one from the path.
func (r *ToolRegistry) LoadShellToolWithNamespace(path, namespace string) (LoadResult, error) {
	record, result, err := r.prepareShellToolWithNamespace(path, namespace)
	if err != nil {
		return LoadResult{}, err
	}

	r.installStaged([]stagedToolRecord{record})
	return result, nil
}

// prepareShellToolWithNamespace discovers and sandboxes one shell tool without
// registering it. An empty namespace derives one from the path.
func (r *ToolRegistry) prepareShellToolWithNamespace(path, namespace string) (stagedToolRecord, LoadResult, error) {
	if err := r.requireProcessSandbox("shell tool"); err != nil {
		return stagedToolRecord{}, LoadResult{}, err
	}
	// Create a schema-loading sandbox (base config: no network, temp-only writes)
	// so that --schema execution cannot perform side effects.
	var schemaSB sandbox.Sandbox
	if r.sandboxFactory != nil {
		var err error
		schemaSB, err = r.newSchemaSandbox(path)
		if err != nil {
			return stagedToolRecord{}, LoadResult{}, fmt.Errorf("schema sandbox for shell tool %s: %w", path, err)
		}
	}
	shellTool, err := newShellTool(path, schemaSB)
	if err != nil {
		return stagedToolRecord{}, LoadResult{}, fmt.Errorf("failed to load shell tool %s: %w", path, err)
	}

	if shellTool.SandboxOptOut() && !r.unsafeNoSandbox {
		return stagedToolRecord{}, LoadResult{}, fmt.Errorf("shell tool %s requested sandbox:false; refusing without WithUnsafeNoSandbox", path)
	}
	if r.sandboxFactory != nil && !shellTool.SandboxOptOut() {
		// Fail closed: a tool that should be sandboxed but can't be must not
		// load, or it would silently run unsandboxed.
		sb, cfg, err := r.newSandboxFor(path, shellTool.SandboxConfig(), path)
		if err != nil {
			return stagedToolRecord{}, LoadResult{}, fmt.Errorf("sandbox for shell tool %s: %w", path, err)
		}
		shellTool = shellTool.withSandboxConfig(sb, cfg)
	}

	s := shellTool.GetSchema()
	if s == nil || s.Title() == "" {
		return stagedToolRecord{}, LoadResult{}, fmt.Errorf("shell tool %s has no name in schema", path)
	}
	if namespace == "" {
		namespace = shellToolNamespace(path)
	}

	namespacedName := namespacedToolName(namespace, s.Title())
	record := stagedToolRecord{
		name: namespacedName,
		tool: &NamespacedTool{
			Tool:           shellTool,
			namespacedName: namespacedName,
		},
	}

	return record, LoadResult{
		Type: "shell",
		Servers: []ServerResult{{
			Name:      namespace,
			ToolNames: []string{namespacedName},
		}},
	}, nil
}

func joinNamespacePrefix(prefix, name string) string {
	switch {
	case prefix == "":
		return name
	case name == "":
		return prefix
	default:
		return prefix + "-" + name
	}
}

func (r *ToolRegistry) stagePreparedTools(records []stagedToolRecord) {
	var retired []*MCPClient
	r.mu.Lock()
	defer func() { r.unlockAndRetire(retired) }()

	for _, record := range records {
		r.pendingTools[record.name] = record.tool
		retired = append(retired, r.replaceClientLocked(r.pendingToolClients, record.name, record.client))
		if record.serverSpec != "" {
			r.pendingServerTools[record.serverSpec] = appendUniqueStrings(r.pendingServerTools[record.serverSpec], []string{record.name})
		}
		slog.Debug("tool_staged", "tool_name", record.name)
	}
}

// stagePreparedToolsChecked stages skill MCP tools and allowance only after
// revalidating ctx, closeGeneration, sandboxPolicyRevision, and tool versions
// under the same lock ordering as commitMCPLoad. Discarded candidates and
// retired clients close outside both registry locks.
func (r *ToolRegistry) stagePreparedToolsChecked(ctx context.Context, state *mcpLoadState, records []stagedToolRecord, patterns, autoAllowed []string) error {
	var retired []*MCPClient
	owner := r.sandboxPolicyOwner()
	owner.sandboxConfigMu.Lock()
	r.mu.Lock()
	err := ctx.Err()
	if err == nil && (state.generation != r.closeGeneration || state.policy != owner.sandboxPolicyRevision) {
		err = errors.New("registry closed or sandbox policy changed during MCP construction")
	}
	if err == nil {
		for _, record := range records {
			if r.toolVersions[record.name] > state.version {
				err = fmt.Errorf("tool %s changed during MCP construction", record.name)
				break
			}
		}
	}
	if err == nil {
		for _, record := range records {
			r.pendingTools[record.name] = record.tool
			retired = append(retired, r.replaceClientLocked(r.pendingToolClients, record.name, record.client))
			if record.serverSpec != "" {
				r.pendingServerTools[record.serverSpec] = appendUniqueStrings(r.pendingServerTools[record.serverSpec], []string{record.name})
			}
			slog.Debug("tool_staged", "tool_name", record.name)
		}
		if len(patterns) > 0 {
			r.pendingPolicyActive = true
			r.pendingAllowedPatterns = appendUniqueStrings(r.pendingAllowedPatterns, patterns)
		}
		for _, name := range autoAllowed {
			if name != "" {
				r.pendingAutoAllowed[name] = true
			}
		}
	}
	cleanup := r.retireClientsLocked(retired)
	r.mu.Unlock()
	owner.sandboxConfigMu.Unlock()
	cleanup()
	if err != nil {
		closeStagedToolRecords(records)
		return err
	}
	return nil
}

// restrictiveSandboxConfig keeps a process tool's restrictions when rebinding
// it. Tool-local grants cannot enlarge the new execution context.
func restrictiveSandboxConfig(config sandbox.Config) sandbox.Config {
	return sandbox.Config{PrivateHome: config.PrivateHome, DenyPaths: config.DenyPaths, DenyWritePaths: config.DenyWritePaths, DenyWrite: config.DenyWrite, DenyHostTemp: config.DenyHostTemp, DenyDNS: config.DenyDNS}
}

// restrictiveSandboxDeclaration keeps only the restrictions of a server's own
// sandbox entry; an opt-out, an absent entry or one that does not parse
// binds with the context policy alone.
func restrictiveSandboxDeclaration(config *MCPConfig) sandbox.Declaration {
	overlay, err := config.SandboxConfig()
	if err != nil || overlay == nil {
		return sandbox.Declaration{}
	}
	return sandbox.DeclareConfig(restrictiveSandboxConfig(*overlay))
}

// loadMCPServerAs loads one server under an exact namespace into a registry
// that is not yet published.
func (r *ToolRegistry) loadMCPServerAs(ctx context.Context, serverSpec, namespace string) error {
	jsonFile, serverName := ParseServerSpec(serverSpec)
	config, serverName, err := loadMCPServerConfig(jsonFile, serverName)
	if err != nil {
		return err
	}
	records, _, err := r.prepareSingleMCPServerWithNamespace(ctx, jsonFile, serverName, namespace, &config)
	if err != nil {
		return err
	}
	r.installStaged(records)
	return nil
}

func (r *ToolRegistry) prepareSingleMCPServerWithNamespace(ctx context.Context, jsonFile, serverName, namespace string, config *MCPConfig) ([]stagedToolRecord, []string, error) {
	config, err := r.contextMCPConfig(serverName, config)
	if err != nil {
		return nil, nil, err
	}
	serverSpec := fmt.Sprintf("%s#%s", jsonFile, serverName)
	return r.prepareMCPServerTools(ctx, config, serverName, namespace, serverSpec, nil)
}

// contextMCPConfig binds a server config to the registry's execution context,
// when it has one: the server runs in the context's root and its paths under
// the source root follow it there.
func (r *ToolRegistry) contextMCPConfig(serverName string, config *MCPConfig) (*MCPConfig, error) {
	if r.executionRoot == "" {
		return config, nil
	}
	if config.URL != "" && !config.ContextIndependent {
		return nil, fmt.Errorf("remote MCP server %s must declare contextIndependent to be shared with a worktree", serverName)
	}
	copy := *config
	config = &copy
	config.WorkDir = r.executionRoot
	config.Command = rebindSourcePath(config.Command, r.executionSourceRoot, r.executionRoot)
	config.Args = append([]string(nil), config.Args...)
	for i, arg := range config.Args {
		config.Args[i] = rebindSourcePath(arg, r.executionSourceRoot, r.executionRoot)
	}
	// Context binding is an upper bound: a server's own sandbox entry may
	// only narrow it. Its grants (and any opt-out) are dropped; the deny
	// rules and DNS block the parent honored for it still apply.
	if len(r.executionSandboxPresets) != 0 {
		overlay, err := config.SandboxConfig()
		if err != nil {
			return nil, fmt.Errorf("invalid sandbox config for MCP server %s: %w", serverName, err)
		}
		config.Sandbox = sandbox.Declaration{}
		if overlay != nil {
			restrictions := restrictiveSandboxConfig(*overlay)
			// buildSandbox intersects this with inherited ambient authority.
			restrictions.AllowEnv = slices.Clone(overlay.AllowEnv)
			config.Sandbox = sandbox.DeclareConfig(restrictions)
		}
	} else {
		config.Sandbox = restrictiveSandboxDeclaration(config)
	}
	if r.sandboxFactory == nil && r.executionPolicy != nil && len(r.executionPolicy.Env) > 0 {
		// No sandbox will merge the policy env into the server; do it
		// here. Policy values win, as they do inside a sandbox.
		env := maps.Clone(config.Env)
		if env == nil {
			env = map[string]string{}
		}
		maps.Copy(env, r.executionPolicy.Env)
		config.Env = env
	}
	return config, nil
}

// prepareMCPServerTools connects and wraps a resolved server configuration.
// Callers own config rebinding, source spelling, and registration semantics.
// A nil allowlist includes every tool; a non-nil empty one includes none.
func (r *ToolRegistry) prepareMCPServerTools(ctx context.Context, config *MCPConfig, serverName, namespace, serverSpec string, allowed map[string]bool) ([]stagedToolRecord, []string, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	localProcess := config.Transport == "" || config.Transport == "stdio"
	if !localProcess && len(r.executionSandboxPresets) != 0 {
		// Remote transports run in the harness rather than its process
		// sandbox; do not let them bypass the child's network/DNS denial.
		cfg, _, err := r.SandboxReadPolicy()
		if err != nil {
			return nil, nil, err
		}
		if !cfg.AllowNetwork || cfg.DenyDNS {
			return nil, nil, fmt.Errorf("remote MCP server %s is blocked by the agent sandbox network policy", serverName)
		}
	}
	if localProcess {
		if err := r.requireProcessSandbox("stdio MCP server"); err != nil {
			return nil, nil, err
		}
		if config.SandboxOptOut() && !r.unsafeNoSandbox {
			return nil, nil, fmt.Errorf("MCP server %s requested sandbox:false; refusing without WithUnsafeNoSandbox", serverName)
		}
	}
	var sb sandbox.Sandbox
	var sbCfg *sandbox.Config
	if localProcess && r.sandboxFactory != nil && !config.SandboxOptOut() {
		overlayCfg, err := config.SandboxConfig()
		if err != nil {
			return nil, nil, fmt.Errorf("invalid sandbox config for MCP server %s: %w", serverName, err)
		}
		var effective sandbox.Config
		var executables []string
		if resolved, err := exec.LookPath(config.Command); err == nil && filepath.IsAbs(resolved) {
			executables = append(executables, resolved)
		}
		sb, effective, err = r.newServerSandbox(serverName, overlayCfg, executables...)
		if err != nil {
			return nil, nil, fmt.Errorf("sandbox for MCP server %s: %w", serverName, err)
		}
		sbCfg = &effective
	}

	client, err := newMCPClientFromConfig(ctx, config, sb, sbCfg)
	if err != nil {
		return nil, nil, err
	}

	client.serverSpec = serverSpec

	stop := context.AfterFunc(ctx, client.kill)
	serverTools, err := client.ListToolsContext(ctx)
	stop()
	if err = errors.Join(err, ctx.Err()); err != nil {
		client.discard()
		return nil, nil, err
	}

	var records []stagedToolRecord
	var toolNames []string
	for _, tool := range serverTools {
		s := tool.GetSchema()
		if s == nil || s.Title() == "" {
			continue
		}
		if allowed != nil && !allowed[s.Title()] {
			continue
		}

		namespacedName := namespacedToolName(namespace, s.Title())
		wrappedTool := &NamespacedTool{
			Tool:           tool,
			namespacedName: namespacedName,
		}
		records = append(records, stagedToolRecord{
			name:       namespacedName,
			tool:       wrappedTool,
			client:     client,
			serverSpec: serverSpec,
		})
		toolNames = append(toolNames, namespacedName)
	}

	if len(records) == 0 {
		client.discard()
	}

	return records, toolNames, nil
}

func (r *ToolRegistry) prepareMCPServerWithNamespacePrefix(ctx context.Context, serverSpec, namespacePrefix string) ([]stagedToolRecord, LoadResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, LoadResult{}, err
	}
	jsonFile, serverName := ParseServerSpec(serverSpec)

	configs, err := LoadMCPConfigFile(jsonFile)
	if err != nil {
		return nil, LoadResult{}, err
	}

	return r.prepareMCPServerConfigWithNamespacePrefix(ctx, jsonFile, serverName, configs, namespacePrefix)
}

func (r *ToolRegistry) prepareMCPServerConfigWithNamespacePrefix(ctx context.Context, jsonFile, serverName string, configs map[string]MCPConfig, namespacePrefix string) ([]stagedToolRecord, LoadResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, LoadResult{}, err
	}

	var records []stagedToolRecord
	result := LoadResult{Type: "mcp"}
	appendServer := func(name string, config MCPConfig) error {
		namespace := joinNamespacePrefix(namespacePrefix, name)
		serverRecords, toolNames, err := r.prepareSingleMCPServerWithNamespace(ctx, jsonFile, name, namespace, &config)
		if err != nil {
			return err
		}
		records = append(records, serverRecords...)
		result.Servers = append(result.Servers, ServerResult{Name: namespace, ToolNames: toolNames})
		return nil
	}

	if serverName != "" {
		config, _, err := selectMCPServer(configs, jsonFile, serverName)
		if err != nil {
			return nil, LoadResult{}, err
		}
		if err := appendServer(serverName, config); err != nil {
			closeStagedToolRecords(records)
			return nil, LoadResult{}, err
		}
		return records, result, nil
	}

	for name, config := range configs {
		if err := appendServer(name, config); err != nil {
			closeStagedToolRecords(records)
			return nil, LoadResult{}, fmt.Errorf("server %s: %w", name, err)
		}
	}

	return records, result, nil
}

// LoadMCPServerWithNamespacePrefix loads all servers from a config file with an explicit namespace prefix.
func (r *ToolRegistry) LoadMCPServerWithNamespacePrefix(serverSpec, namespacePrefix string) (LoadResult, error) {
	return r.LoadMCPServerWithNamespacePrefixContext(context.Background(), serverSpec, namespacePrefix)
}

// LoadMCPServerWithNamespacePrefixContext is the cancellable namespace loader.
func (r *ToolRegistry) LoadMCPServerWithNamespacePrefixContext(ctx context.Context, serverSpec, namespacePrefix string) (LoadResult, error) {
	state := r.snapshotMCPLoad()
	defer r.releaseMCPLoad(state)
	records, result, err := r.prepareMCPServerWithNamespacePrefix(ctx, serverSpec, namespacePrefix)
	if err != nil {
		return LoadResult{}, err
	}
	if err := r.commitMCPLoad(ctx, state, records, ""); err != nil {
		return LoadResult{}, err
	}
	return result, nil
}

// mcpLoadState is an optimistic reservation, not a lock held during I/O. Only
// names an installation replaces are checked, so independent loads can commit.
// Removed names survive only until every reservation predating their mutation
// has finished. New reservations need only a high-water mark, not tombstones.
type mcpLoadState struct {
	generation, policy uint64
	version            uint64
	servers            map[string][]string
}

func (r *ToolRegistry) snapshotMCPLoad() *mcpLoadState {
	owner := r.sandboxPolicyOwner()
	owner.sandboxConfigMu.Lock()
	defer owner.sandboxConfigMu.Unlock()
	r.mu.Lock()
	defer r.mu.Unlock()
	state := &mcpLoadState{generation: r.closeGeneration, policy: owner.sandboxPolicyRevision, version: r.nextToolVersion, servers: make(map[string][]string, len(r.serverTools))}
	for spec, names := range r.serverTools {
		state.servers[spec] = slices.Clone(names)
	}
	if r.mcpLoads == nil {
		r.mcpLoads = make(map[*mcpLoadState]struct{})
	}
	r.mcpLoads[state] = struct{}{}
	return state
}

func (r *ToolRegistry) releaseMCPLoad(state *mcpLoadState) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.mcpLoads, state)
	oldest := r.nextToolVersion
	for pending := range r.mcpLoads {
		if pending.generation == r.closeGeneration && pending.version < oldest {
			oldest = pending.version
		}
	}
	for name, version := range r.toolVersions {
		if _, exists := r.tools[name]; !exists && version <= oldest {
			delete(r.toolVersions, name)
		}
	}
}

// commitMCPLoad transfers ownership only after revalidation. Both discarded
// candidates and retired clients close outside the map and policy locks.
func (r *ToolRegistry) commitMCPLoad(ctx context.Context, state *mcpLoadState, records []stagedToolRecord, replaceSpec string) error {
	var retired []*MCPClient
	owner := r.sandboxPolicyOwner()
	owner.sandboxConfigMu.Lock()
	r.mu.Lock()
	err := ctx.Err()
	if err == nil && (state.generation != r.closeGeneration || state.policy != owner.sandboxPolicyRevision) {
		err = errors.New("registry closed or sandbox policy changed during MCP construction")
	}
	checkName := func(name string) {
		if err == nil && r.toolVersions[name] > state.version {
			err = fmt.Errorf("tool %s changed during MCP construction", name)
		}
	}
	for _, record := range records {
		checkName(record.name)
	}
	if replaceSpec != "" {
		if err == nil && !slices.Equal(state.servers[replaceSpec], r.serverTools[replaceSpec]) {
			err = errors.New("server selection changed during MCP construction")
		}
		for _, name := range state.servers[replaceSpec] {
			checkName(name)
		}
	}
	if err == nil {
		if replaceSpec != "" {
			retired = r.dropServerToolsLocked(replaceSpec)
		}
		retired = append(retired, r.installStagedLocked(records)...)
	}
	cleanup := r.retireClientsLocked(retired)
	r.mu.Unlock()
	owner.sandboxConfigMu.Unlock()
	// Nothing is retired on the error path today, but whatever
	// retireClientsLocked took must always be released: Close waits for it.
	cleanup()
	if err != nil {
		closeStagedToolRecords(records)
		return err
	}
	return nil
}

// LoadToolAuto attempts to load a tool, auto-detecting if it's native, shell tool, or MCP server
func (r *ToolRegistry) LoadToolAuto(pathOrServer string) (LoadResult, error) {
	if factory, isNative := r.nativeFactory(pathOrServer); isNative {
		tool, err := factory()
		if err != nil {
			return LoadResult{}, err
		}
		r.Register(tool)
		return LoadResult{
			Type: "native",
			Servers: []ServerResult{{
				Name:      "native",
				ToolNames: []string{pathOrServer},
			}},
		}, nil
	}

	// Check if file exists
	info, err := os.Stat(pathOrServer)
	if os.IsNotExist(err) {
		return LoadResult{}, fmt.Errorf("file not found: %s", pathOrServer)
	}
	if err != nil {
		return LoadResult{}, fmt.Errorf("cannot access %s: %v", pathOrServer, err)
	}

	// JSON files are MCP configs; anything else must be an executable shell tool.
	if strings.HasSuffix(strings.ToLower(pathOrServer), ".json") {
		return r.LoadMCPServer(pathOrServer)
	}
	if info.Mode()&0111 == 0 {
		return LoadResult{}, fmt.Errorf("%s is not executable (for shell tools, run: chmod +x %s)", pathOrServer, pathOrServer)
	}
	return r.LoadShellTool(pathOrServer)
}

// GetActiveToolLoaders returns loader information for all tools
// This returns one entry per tool to allow selective loading
func (r *ToolRegistry) GetActiveToolLoaders() []ToolLoaderInfo {
	r.mu.RLock()
	defer r.mu.RUnlock()

	var loaders []ToolLoaderInfo

	for name, tool := range r.tools {
		// Built-ins come with native setup, not with a session's selection.
		if r.builtinTools[name] {
			continue
		}
		loaders = append(loaders, ToolLoaderInfo{
			Name:   name,
			Type:   tool.GetType(),
			Source: tool.GetSource(),
		})
	}
	if r.parent != nil {
		for _, info := range r.parent.GetActiveToolLoaders() {
			if _, shadowed := r.tools[info.Name]; shadowed || !r.viewVisibleLocked(info.Name) {
				continue
			}
			if r.denyParentOnly {
				if tool, ok := r.parent.registeredTool(info.Name); ok && ParentOnly(tool) {
					continue
				}
			}
			loaders = append(loaders, info)
		}
	}

	return loaders
}

// RestartMCPServer starts the MCP server whose tools carry namespace again and
// swaps it in for the running one. A stdio server picks up the registry's
// current sandbox policy that way (a directory added with
// AppendBaseReadPaths, say), and a hung server gets a fresh process. The
// server's config is read again, and the registry keeps the tools it holds
// for the server: one the new process no longer offers is dropped, a new one
// is not added. The replacement starts before the running server stops, so
// when it cannot start, or offers none of the tools, the running server stays
// in place. Only a server this registry loaded itself restarts, and callers
// serialize a restart with calls to the server's tools.
func (r *ToolRegistry) RestartMCPServer(namespace string) (LoadResult, error) {
	return r.RestartMCPServerContext(context.Background(), namespace)
}

// RestartMCPServerContext is RestartMCPServer with cancellable construction.
// Calls to the old server still need caller serialization; shutdown after a
// successful swap is synchronous, outside registry locks.
func (r *ToolRegistry) RestartMCPServerContext(ctx context.Context, namespace string) (LoadResult, error) {
	state := r.snapshotMCPLoad()
	defer r.releaseMCPLoad(state)
	spec, names, err := r.loadedMCPServer(namespace)
	if err != nil {
		return LoadResult{}, err
	}
	records, toolNames, err := r.prepareMCPServerRestart(ctx, spec, namespace, names)
	if err != nil {
		return LoadResult{}, fmt.Errorf("start MCP server %s again, keeping the running one: %w", namespace, err)
	}
	if err := r.commitMCPLoad(ctx, state, records, spec); err != nil {
		return LoadResult{}, err
	}
	return LoadResult{Type: "mcp", Servers: []ServerResult{{Name: namespace, ToolNames: toolNames}}}, nil
}

// loadedMCPServer returns the spec of the one loaded server whose tools carry
// namespace, and those tools' names without it.
func (r *ToolRegistry) loadedMCPServer(namespace string) (string, []string, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	var specs, names []string
	for spec, toolNames := range r.serverTools {
		for _, name := range toolNames {
			if prefix, bare, ok := splitNamespace(name); ok && prefix == namespace {
				if !slices.Contains(specs, spec) {
					specs = append(specs, spec)
				}
				names = append(names, bare)
			}
		}
	}
	switch len(specs) {
	case 0:
		return "", nil, fmt.Errorf("no MCP server %q is loaded", namespace)
	case 1:
		return specs[0], names, nil
	}
	sort.Strings(specs)
	return "", nil, fmt.Errorf("MCP server %q is loaded from several configs: %s", namespace, strings.Join(specs, ", "))
}

// prepareMCPServerRestart starts the server spec names again under its
// current config and the registry's policy, offering only the tools named.
func (r *ToolRegistry) prepareMCPServerRestart(ctx context.Context, spec, namespace string, names []string) ([]stagedToolRecord, []string, error) {
	config, serverName, err := loadMCPServerConfig(ParseServerSpec(spec))
	if err != nil {
		return nil, nil, err
	}
	bound, err := r.contextMCPConfig(serverName, &config)
	if err != nil {
		return nil, nil, err
	}
	allowed := make(map[string]bool, len(names))
	for _, name := range names {
		allowed[name] = true
	}
	records, toolNames, err := r.prepareMCPServerTools(ctx, bound, serverName, namespace, spec, allowed)
	if err != nil {
		return nil, nil, err
	}
	if len(records) == 0 {
		return nil, nil, errors.New("the new process offers none of its tools")
	}
	return records, toolNames, nil
}

// LoadMCPServerWithFilter connects to an MCP server and only registers specified tools
// serverSpec format: "path/to/config.json#servername"
func (r *ToolRegistry) LoadMCPServerWithFilter(serverSpec string, allowedTools []string) error {
	return r.LoadMCPServerWithFilterContext(context.Background(), serverSpec, allowedTools)
}

// LoadMCPServerWithFilterContext is the cancellable restoration loader. Like
// the convenience method, it uses the saved config without context rebinding.
func (r *ToolRegistry) LoadMCPServerWithFilterContext(ctx context.Context, serverSpec string, allowedTools []string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	state := r.snapshotMCPLoad()
	defer r.releaseMCPLoad(state)
	config, namespace, err := loadMCPServerConfig(ParseServerSpec(serverSpec))
	if err != nil {
		return err
	}
	// Create a set of allowed tools for quick lookup
	// Note: allowedTools contains namespaced names like "perp__perplexity_search_web"
	allowed := make(map[string]bool)
	for _, name := range allowedTools {
		// Strip namespace prefix if present (format: namespace__toolname)
		if _, bare, ok := splitNamespace(name); ok {
			name = bare
		}
		allowed[name] = true
	}

	records, toolNames, err := r.prepareMCPServerTools(ctx, &config, namespace, namespace, serverSpec, allowed)
	if err != nil {
		return err
	}

	// Register only allowed tools, replacing any earlier registration of the
	// same server so its client is not stranded.
	if err := r.commitMCPLoad(ctx, state, records, serverSpec); err != nil {
		return err
	}
	if len(toolNames) == 0 {
		slog.Debug("mcp_server_closed", "server_spec", serverSpec, "reason", "no_allowed_tools")
	}
	return nil
}

// discardConstruction releases a fresh, unpublished binding. It never touches
// borrowed source clients: only clients installed in this registry are owned.
func (r *ToolRegistry) discardConstruction() {
	r.mu.RLock()
	var clients []*MCPClient
	for _, client := range r.toolClients {
		clients = append(clients, client)
	}
	for _, client := range r.pendingToolClients {
		clients = append(clients, client)
	}
	r.mu.RUnlock()
	for _, client := range clients {
		client.kill()
	}
	_ = r.Close()
}

// Close detaches owned resources before shutting them down. External shutdown
// can block its caller, but never holds the tool-map or shared policy lock.
func (r *ToolRegistry) Close() error {
	owner := r.sandboxPolicyOwner()
	owner.sandboxConfigMu.Lock()
	r.mu.Lock()

	// Detach ownership atomically, then do all external cleanup after unlock.
	// A load begun before Close cannot publish into a reused registry.
	r.closeGeneration++
	previousClose := r.closeDone
	done := make(chan struct{})
	r.closeDone = done
	var retired []*MCPClient
	for _, clients := range []map[string]*MCPClient{r.toolClients, r.pendingToolClients} {
		for _, client := range clients {
			retired = append(retired, client)
		}
	}
	groups := r.processGroups.detach()
	pendingRetirements := make([]chan struct{}, 0, len(r.retirements))
	for done := range r.retirements {
		pendingRetirements = append(pendingRetirements, done)
	}

	// Clear maps
	r.toolVersions = nil
	r.tools = make(map[string]Tool)
	r.toolClients = make(map[string]*MCPClient)
	r.serverTools = make(map[string][]string)
	r.pendingTools = make(map[string]Tool)
	r.pendingToolClients = make(map[string]*MCPClient)
	r.pendingServerTools = make(map[string][]string)
	r.alwaysAllowedTools = make(map[string]bool)
	r.builtinTools = make(map[string]bool)
	r.autoAllowedTools = make(map[string]bool)
	r.pendingAutoAllowed = make(map[string]bool)
	r.policyActive = false
	r.pendingPolicyActive = false
	r.allowedPatterns = nil
	r.pendingAllowedPatterns = nil
	// A closed derived registry serves nothing more; the parent is untouched.
	r.parent = nil
	r.viewAllowed = nil
	r.denyParentOnly = false
	delete(owner.sandboxDependents, r)
	r.mu.Unlock()
	owner.sandboxConfigMu.Unlock()

	defer close(done)
	KillProcessGroups(groups)
	closeMCPClients(retired)
	for _, done := range pendingRetirements {
		<-done
	}
	if previousClose != nil {
		<-previousClose
	}
	return nil
}

// shellToolNamespace derives a shell tool's default namespace from its path:
// the file name without its extension.
func shellToolNamespace(path string) string {
	base := filepath.Base(path)
	return strings.TrimSuffix(base, filepath.Ext(base))
}
