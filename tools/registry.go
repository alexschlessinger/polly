package tools

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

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
	stagedLoads     map[*stagedLoadState]struct{} // live optimistic reservations
	retirements     map[chan struct{}]struct{}    // detached cleanup still owned by this registry

	// Native tool constructors, installed by WithNativeTools (see
	// installNativeTools) or RegisterNative. Each is invoked with the
	// registry loading the tool, so a derived registry reaches the
	// constructors through its parent without carrying a table of its own.
	nativeTools map[string]func(*ToolRegistry) (Tool, error) // toolName -> constructor
	// native marks a registry set up for native tools; only such a registry
	// binds execution contexts. nativeOptIn records WithNativeToolsOptIn so
	// BindExecutionContext preserves opt-in behavior without adding view_image.
	native      bool
	nativeOptIn bool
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
	allowedPatterns    []string
	autoAllowedTools   map[string]bool

	pendingAllowedPatterns []string
	pendingAutoAllowed     map[string]bool

	// Sandbox factory and base config
	sandboxFactory        func(sandbox.Config) (sandbox.Sandbox, error)
	sandboxConfigMu       sync.Mutex
	sandboxPolicyRevision atomic.Uint64
	baseSandboxCfg        sandbox.Config
	baseSandboxPrepared   bool
	baseSandboxPrepareErr error
	unsafeNoSandbox       bool
	// Cached compiled read policy and formatted sandbox context, keyed by the
	// effective policy revision and host environment. Reads are lock-free;
	// sandboxCacheMu is a leaf lock serializing cache writes and Close clears.
	sandboxCacheMu      sync.Mutex
	readPolicyCache     atomic.Pointer[cachedReadPolicy]
	sandboxContextCache atomic.Pointer[cachedSandboxContext]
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
	parent              *ToolRegistry
	viewAllowed         func(name string) bool
	boundPrivateAllowed func(name string) bool // source policy check for private mutations on a bound registry
	denyParentOnly      bool
	// inheritedBash caches the per-registry BashTool adapter for an inherited
	// parent bash tool, keyed by the parent's *BashTool pointer so repeated
	// lookups return a stable handle while parent replacements still
	// invalidate checkHandle.
	inheritedBash atomic.Pointer[adaptedBash]
}

type adaptedBash struct {
	source  *BashTool
	adapted *BashTool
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
	nativeOptIn           bool
}

// RegistryOption configures a ToolRegistry.
type RegistryOption func(*registryOptions)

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
		installNativeTools(registry, o.nativeOptIn)
	}
	return registry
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
	_, _, _, _, allowed := r.resolveTool(name)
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
	if len(r.stagedLoads) == 0 {
		delete(r.toolVersions, name)
		return
	}
	r.noteToolChangeLocked(name)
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

// stageSkillAllowance queues allowed-tool patterns and auto-approved skill-owned tools.
func (r *ToolRegistry) stageSkillAllowance(patterns, autoAllowed []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.stageSkillAllowanceLocked(patterns, autoAllowed)
}

func (r *ToolRegistry) stageSkillAllowanceLocked(patterns, autoAllowed []string) {
	if len(patterns) > 0 {
		r.pendingAllowedPatterns = appendUniqueStrings(r.pendingAllowedPatterns, patterns)
	}
	for _, name := range autoAllowed {
		if name != "" {
			r.pendingAutoAllowed[name] = true
		}
	}
}

func (r *ToolRegistry) parentRegistry() *ToolRegistry {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.parent
}

// inheritSkillAllowanceFrom copies parent's active and staged skill allowance
// directly onto r's active policy without flushing unrelated pending changes on r.
func (r *ToolRegistry) inheritSkillAllowanceFrom(parent *ToolRegistry) {
	parent.mu.RLock()
	patterns := appendUniqueStrings(append([]string(nil), parent.allowedPatterns...), parent.pendingAllowedPatterns)
	autoAllowed := make([]string, 0, len(parent.autoAllowedTools)+len(parent.pendingAutoAllowed))
	for name := range parent.autoAllowedTools {
		autoAllowed = append(autoAllowed, name)
	}
	for name := range parent.pendingAutoAllowed {
		autoAllowed = append(autoAllowed, name)
	}
	parent.mu.RUnlock()

	if len(patterns) == 0 && len(autoAllowed) == 0 {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(patterns) > 0 {
		r.allowedPatterns = appendUniqueStrings(r.allowedPatterns, patterns)
	}
	for _, name := range autoAllowed {
		if name != "" {
			r.autoAllowedTools[name] = true
		}
	}
}

// CommitPendingChanges applies staged skill activations between agent turns.
func (r *ToolRegistry) CommitPendingChanges() {
	r.mu.RLock()
	empty := len(r.pendingTools) == 0 &&
		len(r.pendingToolClients) == 0 &&
		len(r.pendingServerTools) == 0 &&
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
	r.allowedPatterns = appendUniqueStrings(r.allowedPatterns, r.pendingAllowedPatterns)
	for name := range r.pendingAutoAllowed {
		r.autoAllowedTools[name] = true
	}

	r.pendingTools = make(map[string]Tool)
	r.pendingToolClients = make(map[string]*MCPClient)
	r.pendingServerTools = make(map[string][]string)
	r.pendingAllowedPatterns = nil
	r.pendingAutoAllowed = make(map[string]bool)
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

// LoadToolAuto attempts to load a tool, auto-detecting if it's native, shell
// tool, or MCP server (including multi-server "path.json#servername" specs).
func (r *ToolRegistry) LoadToolAuto(pathOrServer string) (LoadResult, error) {
	return r.LoadToolAutoChecked(context.Background(), pathOrServer, nil)
}

func (r *ToolRegistry) loadChecked(
	ctx context.Context,
	kind string,
	check func(preview *ToolRegistry) error,
	prepare func() ([]stagedToolRecord, LoadResult, error),
) (LoadResult, error) {
	state := r.snapshotStagedLoad()
	defer r.releaseStagedLoad(state)
	records, result, err := prepare()
	if err != nil {
		return LoadResult{}, err
	}
	if err := ctx.Err(); err != nil {
		closeStagedToolRecords(records)
		return LoadResult{}, err
	}
	if err := r.checkStagedPreview(records, check); err != nil {
		closeStagedToolRecords(records)
		return LoadResult{}, err
	}
	if err := r.commitStagedLoad(ctx, state, records, "", kind); err != nil {
		return LoadResult{}, err
	}
	return result, nil
}

// LoadToolAutoChecked stages a native, shell, or MCP tool (including
// "path.json#servername" specs) without mutating the registry or retiring any
// existing MCP clients, invokes check on a derived preview registry carrying
// the staged tools under this registry's effective filters, and commits only
// if check returns nil and ctx has not been canceled. If check fails or ctx is
// canceled, any staged MCP clients are closed and the registry remains unchanged.
func (r *ToolRegistry) LoadToolAutoChecked(ctx context.Context, pathOrServer string, check func(preview *ToolRegistry) error) (LoadResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return LoadResult{}, err
	}
	if factory, isNative := r.nativeFactory(pathOrServer); isNative {
		return r.loadChecked(ctx, "tool", check, func() ([]stagedToolRecord, LoadResult, error) {
			tool, err := factory()
			if err != nil {
				return nil, LoadResult{}, err
			}
			return []stagedToolRecord{{name: registeredName(tool), tool: tool}}, LoadResult{
				Type: "native",
				Servers: []ServerResult{{
					Name:      "native",
					ToolNames: []string{pathOrServer},
				}},
			}, nil
		})
	}

	filePath, serverName := ParseServerSpec(pathOrServer)
	info, err := os.Stat(filePath)
	if os.IsNotExist(err) {
		return LoadResult{}, fmt.Errorf("file not found: %s", pathOrServer)
	}
	if err != nil {
		return LoadResult{}, fmt.Errorf("cannot access %s: %w", pathOrServer, err)
	}

	// JSON files (including path.json#server specs) are MCP configs; anything
	// else must be an executable shell tool.
	if serverName != "" || strings.HasSuffix(strings.ToLower(filePath), ".json") {
		return r.loadChecked(ctx, "MCP", check, func() ([]stagedToolRecord, LoadResult, error) {
			return r.prepareMCPServerWithNamespacePrefix(ctx, pathOrServer, "")
		})
	}
	if info.Mode()&0111 == 0 {
		return LoadResult{}, fmt.Errorf("%s is not executable (for shell tools, run: chmod +x %s)", pathOrServer, pathOrServer)
	}
	return r.loadChecked(ctx, "tool", check, func() ([]stagedToolRecord, LoadResult, error) {
		record, result, err := r.prepareShellToolWithNamespace(pathOrServer, "")
		if err != nil {
			return nil, LoadResult{}, err
		}
		return []stagedToolRecord{record}, result, nil
	})
}

func (r *ToolRegistry) checkStagedPreview(records []stagedToolRecord, check func(preview *ToolRegistry) error) error {
	if check == nil {
		return nil
	}
	preview := r.Derive()
	defer preview.Close()
	// Mirror the live registry's effective view filters and skill allowlist so
	// staged tools appear in preview only when they would be visible on r.
	// r.denyParentOnly is intentionally not copied: r.resolveTool already
	// enforces it on tools inherited from r.parent, while r's own tools and
	// newly staged tools are not subject to it.
	r.mu.RLock()
	preview.viewAllowed = r.viewAllowed
	preview.allowedPatterns = slices.Clone(r.allowedPatterns)
	preview.autoAllowedTools = maps.Clone(r.autoAllowedTools)
	preview.alwaysAllowedTools = maps.Clone(r.alwaysAllowedTools)
	preview.builtinTools = maps.Clone(r.builtinTools)
	r.mu.RUnlock()
	if preview.autoAllowedTools == nil {
		preview.autoAllowedTools = make(map[string]bool)
	}
	if preview.alwaysAllowedTools == nil {
		preview.alwaysAllowedTools = make(map[string]bool)
	}
	if preview.builtinTools == nil {
		preview.builtinTools = make(map[string]bool)
	}
	for _, record := range records {
		if record.tool != nil {
			preview.Register(preview.adaptInheritedTool(record.tool))
		}
	}
	return check(preview)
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
	r.allowedPatterns = nil
	r.pendingAllowedPatterns = nil
	// A closed derived registry serves nothing more; the parent is untouched.
	r.parent = nil
	r.viewAllowed = nil
	r.boundPrivateAllowed = nil
	r.denyParentOnly = false
	r.inheritedBash.Store(nil)
	delete(owner.sandboxDependents, r)
	r.sandboxCacheMu.Lock()
	r.readPolicyCache.Store(nil)
	r.sandboxContextCache.Store(nil)
	r.sandboxCacheMu.Unlock()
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
