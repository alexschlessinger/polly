package tools

import (
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"sort"

	"github.com/alexschlessinger/pollytool/schema"
)

// DeriveOption narrows a derived registry.
type DeriveOption func(*deriveOptions)

type deriveOptions struct {
	allow           []string
	allowExact      map[string]bool
	allowExactSet   bool
	deny            []string
	denyAll         bool
	denyParentOnly  bool
	excludeBuiltins bool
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

// AllowExact limits the tools a derived registry sees to the exact tool names
// listed, without glob matching. Passing no names hides every inherited tool
// (the same as AllowNone). Repeated options accumulate.
func AllowExact(names ...string) DeriveOption {
	return func(o *deriveOptions) {
		o.allowExactSet = true
		if o.allowExact == nil {
			o.allowExact = make(map[string]bool, len(names))
		}
		for _, name := range names {
			if name != "" {
				o.allowExact[name] = true
			}
		}
	}
}

// AllowNone hides every inherited parent tool from a derived registry while
// preserving the parent's sandbox policy and allowing tools registered directly
// on the derived registry as always-allowed built-ins.
func AllowNone() DeriveOption {
	return func(o *deriveOptions) {
		o.denyAll = true
	}
}

// ExcludeBuiltins prevents a derived registry from inheriting the parent's
// builtinTools markers into its always-allowed set, so an allow-list or
// AllowNone bounds parent built-ins (such as view_image) as well.
func ExcludeBuiltins() DeriveOption {
	return func(o *deriveOptions) {
		o.excludeBuiltins = true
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
	if o.denyAll {
		return func(string) bool { return false }
	}
	if !o.allowExactSet && len(o.allow) == 0 && len(o.deny) == 0 {
		return nil
	}
	return func(name string) bool {
		if o.allowExactSet && !o.allowExact[name] {
			return false
		}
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
	// through of the parent's tools, and whatever policy it activates, unless
	// the caller asked to exclude them.
	if !o.excludeBuiltins {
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
	}
	return derived
}

// OwnTools returns the tools registered directly on this registry, sorted by
// name, without tools inherited from a parent registry.
func (r *ToolRegistry) OwnTools() []Tool {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	names := make([]string, 0, len(r.tools))
	for name := range r.tools {
		names = append(names, name)
	}
	sort.Strings(names)
	out := make([]Tool, 0, len(names))
	for _, name := range names {
		out = append(out, r.tools[name])
	}
	return out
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

func (r *ToolRegistry) adaptInheritedTool(tool Tool) Tool {
	bt, ok := tool.(*BashTool)
	if !ok || bt.siblingLoaded == nil {
		return tool
	}
	if cached := r.inheritedBash.Load(); cached != nil && cached.source == bt {
		return cached.adapted
	}
	adapted := bt.withSiblingLoaded(r.hasVisibleTool)
	for {
		cached := r.inheritedBash.Load()
		if cached != nil && cached.source == bt {
			return cached.adapted
		}
		if r.inheritedBash.CompareAndSwap(cached, &adaptedBash{source: bt, adapted: adapted}) {
			return adapted
		}
	}
}

// GetIfAllowed retrieves a tool by name, returning existence and allowance
// in a single lock acquisition. A derived registry's own tools come first;
// a parent's tool must pass the parent's policy, then this registry's
// allow-list and policy.
func (r *ToolRegistry) GetIfAllowed(name string) (tool Tool, exists bool, allowed bool) {
	var owner *ToolRegistry
	tool, owner, _, exists, allowed = r.resolveTool(name)
	if allowed && owner != r {
		tool = r.adaptInheritedTool(tool)
	}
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

type resolvedToolEntry struct {
	tool      Tool
	inherited bool
}

// Count reports how many tools the registry holds; a nil registry holds none.
func (r *ToolRegistry) Count() int {
	if r == nil {
		return 0
	}
	return len(r.collectAllowedTools())
}

// All returns every tool the registry lets the model see, sorted by name.
func (r *ToolRegistry) All() []Tool {
	allowed := r.collectAllowedTools()
	names := slices.Sorted(maps.Keys(allowed))
	tools := make([]Tool, 0, len(names))
	for _, name := range names {
		entry := allowed[name]
		if entry.inherited {
			tools = append(tools, r.adaptInheritedTool(entry.tool))
		} else {
			tools = append(tools, entry.tool)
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

func (r *ToolRegistry) collectAllowedTools() map[string]resolvedToolEntry {
	r.mu.RLock()
	defer r.mu.RUnlock()

	out := make(map[string]resolvedToolEntry, len(r.tools))
	for name, tool := range r.tools {
		if r.viewVisibleLocked(name) && r.isToolAllowedLocked(name) {
			out[name] = resolvedToolEntry{tool: tool}
		}
	}
	if r.parent != nil {
		for name, entry := range r.parent.collectAllowedTools() {
			if _, shadowed := r.tools[name]; shadowed {
				continue
			}
			if r.denyParentOnly && ParentOnly(entry.tool) {
				continue
			}
			if r.viewVisibleLocked(name) && r.isToolAllowedLocked(name) {
				out[name] = resolvedToolEntry{tool: entry.tool, inherited: true}
			}
		}
	}
	return out
}

func (r *ToolRegistry) isToolAllowedLocked(name string) bool {
	if r.alwaysAllowedTools[name] || len(r.allowedPatterns) == 0 || r.autoAllowedTools[name] {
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

type activeToolLoader struct {
	info       ToolLoaderInfo
	parentOnly bool
}

// GetActiveToolLoaders returns loader information for all tools
// This returns one entry per tool to allow selective loading
func (r *ToolRegistry) GetActiveToolLoaders() []ToolLoaderInfo {
	entries := r.activeToolLoaders()
	if len(entries) == 0 {
		return nil
	}
	loaders := make([]ToolLoaderInfo, len(entries))
	for i, entry := range entries {
		loaders[i] = entry.info
	}
	return loaders
}

func (r *ToolRegistry) activeToolLoaders() []activeToolLoader {
	r.mu.RLock()
	defer r.mu.RUnlock()

	var loaders []activeToolLoader
	for name, tool := range r.tools {
		// Built-ins come with native setup, not with a session's selection.
		if r.builtinTools[name] {
			continue
		}
		loaders = append(loaders, activeToolLoader{
			info: ToolLoaderInfo{
				Name:   name,
				Type:   tool.GetType(),
				Source: tool.GetSource(),
			},
			parentOnly: ParentOnly(tool),
		})
	}
	if r.parent != nil {
		for _, entry := range r.parent.activeToolLoaders() {
			if _, shadowed := r.tools[entry.info.Name]; shadowed || !r.viewVisibleLocked(entry.info.Name) {
				continue
			}
			if r.denyParentOnly && entry.parentOnly {
				continue
			}
			loaders = append(loaders, entry)
		}
	}
	return loaders
}
