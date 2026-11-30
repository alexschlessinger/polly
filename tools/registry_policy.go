package tools

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"slices"
	"sort"
	"strings"

	"github.com/alexschlessinger/pollytool/tools/sandbox"
)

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
	return r.sandboxPolicyOwner().sandboxPolicyRevision.Load()
}

// sandboxPolicyCacheRevision returns the revision key for caches on r: bound
// registries have an immutable executionPolicy (fixed revision 0), while
// unbound and derived registries follow their policy owner's revision.
func (r *ToolRegistry) sandboxPolicyCacheRevision() uint64 {
	if r.executionPolicy != nil {
		return 0
	}
	return r.sandboxPolicyOwner().sandboxPolicyRevision.Load()
}

// sandboxReadPolicyWithRevision returns the effective read policy, whether
// sandboxing is active, and the policy revision snapshot under which cfg was
// read.
func (r *ToolRegistry) sandboxReadPolicyWithRevision() (cfg sandbox.Config, rev uint64, active bool, err error) {
	if r.executionPolicy != nil {
		return *r.executionPolicy, 0, true, nil
	}
	if r.sandboxFactory == nil {
		return sandbox.Config{}, 0, false, nil
	}
	owner := r.sandboxPolicyOwner()
	owner.sandboxConfigMu.Lock()
	owner.trackSandboxDependentLocked(r)
	base, err := owner.preparedBaseLocked()
	if err != nil {
		owner.sandboxConfigMu.Unlock()
		return sandbox.Config{}, 0, true, fmt.Errorf("prepare base sandbox config: %w", err)
	}
	policy := sandboxPolicy{base: base, layers: owner.sandboxLayers}
	rev = owner.sandboxPolicyRevision.Load()
	owner.sandboxConfigMu.Unlock()
	cfg, err = policy.processConfig()
	return cfg, rev, true, err
}

type cachedReadPolicy struct {
	revision uint64
	homeDir  string
	tempDir  string
	policy   *sandbox.ReadPolicy
}

// compiledReadPolicy returns the registry's compiled sandbox read policy,
// cached per policy revision and host home/temp environment, or nil when
// sandboxing is inactive. ReadPolicy.Allowed still re-verifies frozen
// authority paths on every query so a replaced or rerouted grant fails closed,
// and a cached policy is handed out with its masks resolved again, so a
// credential path created or replaced since compilation stays masked.
func (r *ToolRegistry) compiledReadPolicy() (*sandbox.ReadPolicy, error) {
	if r == nil || (r.executionPolicy == nil && r.sandboxFactory == nil) {
		return nil, nil
	}
	rev := r.sandboxPolicyCacheRevision()
	home, homeErr := os.UserHomeDir()
	temp := os.TempDir()
	if homeErr == nil {
		if cached := r.readPolicyCache.Load(); cached != nil &&
			cached.revision == rev && cached.homeDir == home && cached.tempDir == temp {
			fresh := cached.policy.RefreshMasks()
			return &fresh, nil
		}
	}
	cfg, snapRev, active, err := r.sandboxReadPolicyWithRevision()
	if err != nil {
		return nil, fmt.Errorf("resolve sandbox policy: %w", err)
	}
	if !active {
		return nil, nil
	}
	home, homeErr = os.UserHomeDir()
	temp = os.TempDir()
	compiled, err := sandbox.CompileReadPolicy(cfg)
	if err != nil {
		return nil, err
	}
	policy := &compiled
	if homeErr == nil {
		entry := &cachedReadPolicy{
			revision: snapRev,
			homeDir:  home,
			tempDir:  temp,
			policy:   policy,
		}
		r.sandboxCacheMu.Lock()
		if r.sandboxPolicyCacheRevision() == snapRev {
			if cur := r.readPolicyCache.Load(); cur == nil || snapRev >= cur.revision {
				r.readPolicyCache.Store(entry)
			}
		}
		r.sandboxCacheMu.Unlock()
	}
	return policy, nil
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
	r.sandboxPolicyRevision.Add(1)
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
