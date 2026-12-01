package tools

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"

	"github.com/alexschlessinger/pollytool/tools/sandbox"
)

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

// setClientBindingLocked updates clients[name] to client and returns any
// distinct previous client without scanning for orphans yet.
func setClientBindingLocked(clients map[string]*MCPClient, name string, client *MCPClient) *MCPClient {
	old := clients[name]
	if client != nil {
		clients[name] = client
	} else {
		delete(clients, name)
	}
	if old != nil && old != client {
		return old
	}
	return nil
}

// collectOrphanedClientsLocked deduplicates candidate clients and returns those
// no longer referenced by toolClients or pendingToolClients.
func (r *ToolRegistry) collectOrphanedClientsLocked(candidates []*MCPClient) []*MCPClient {
	if len(candidates) == 0 {
		return nil
	}
	var retired []*MCPClient
	for i, c := range candidates {
		if c == nil || slices.Contains(candidates[:i], c) {
			continue
		}
		if orphaned := r.orphanedClientLocked(c); orphaned != nil {
			retired = append(retired, orphaned)
		}
	}
	return retired
}

// appendServerToolsLocked batches record tool names per serverSpec so
// appendUniqueStrings runs once per server rather than once per tool.
func appendServerToolsLocked(serverTools map[string][]string, records []stagedToolRecord) {
	if len(records) == 0 {
		return
	}
	var singleSpec string
	var singleNames []string
	var bySpec map[string][]string
	for _, record := range records {
		if record.serverSpec == "" {
			continue
		}
		if bySpec != nil {
			bySpec[record.serverSpec] = append(bySpec[record.serverSpec], record.name)
			continue
		}
		if singleSpec == "" || singleSpec == record.serverSpec {
			singleSpec = record.serverSpec
			singleNames = append(singleNames, record.name)
			continue
		}
		bySpec = map[string][]string{
			singleSpec:        singleNames,
			record.serverSpec: {record.name},
		}
	}
	if bySpec != nil {
		for spec, names := range bySpec {
			serverTools[spec] = appendUniqueStrings(serverTools[spec], names)
		}
		return
	}
	if singleSpec != "" {
		serverTools[singleSpec] = appendUniqueStrings(serverTools[singleSpec], singleNames)
	}
}

// installStagedLocked publishes prepared records: each tool under its name
// with its client, and each server's tool list. Caller must hold r.mu.
func (r *ToolRegistry) installStagedLocked(records []stagedToolRecord) []*MCPClient {
	var replaced []*MCPClient
	for _, record := range records {
		r.putToolLocked(record.name, record.tool)
		if old := setClientBindingLocked(r.toolClients, record.name, record.client); old != nil {
			replaced = append(replaced, old)
		}
		slog.Debug("tool_registered", "tool_name", record.name)
	}
	appendServerToolsLocked(r.serverTools, records)
	return r.collectOrphanedClientsLocked(replaced)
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
	return r.collectOrphanedClientsLocked(clients)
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

func (r *ToolRegistry) stagePreparedToolsLocked(records []stagedToolRecord) []*MCPClient {
	var replaced []*MCPClient
	for _, record := range records {
		r.pendingTools[record.name] = record.tool
		if old := setClientBindingLocked(r.pendingToolClients, record.name, record.client); old != nil {
			replaced = append(replaced, old)
		}
		slog.Debug("tool_staged", "tool_name", record.name)
	}
	appendServerToolsLocked(r.pendingServerTools, records)
	return r.collectOrphanedClientsLocked(replaced)
}

func (r *ToolRegistry) stagePreparedTools(records []stagedToolRecord) {
	r.mu.Lock()
	r.unlockAndRetire(r.stagePreparedToolsLocked(records))
}

// stagePreparedToolsChecked stages skill MCP tools and allowance only after
// revalidating ctx, closeGeneration, sandboxPolicyRevision, and tool versions
// under the same lock ordering as commitMCPLoad. Discarded candidates and
// retired clients close outside both registry locks.
func (r *ToolRegistry) stagePreparedToolsChecked(ctx context.Context, state *stagedLoadState, records []stagedToolRecord, patterns, autoAllowed []string) error {
	return r.applyCheckedLoad(ctx, state, records, "", "MCP", func() []*MCPClient {
		retired := r.stagePreparedToolsLocked(records)
		r.stageSkillAllowanceLocked(patterns, autoAllowed)
		return retired
	})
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

	result := LoadResult{Type: "mcp"}
	if serverName != "" {
		config, _, err := selectMCPServer(configs, jsonFile, serverName)
		if err != nil {
			return nil, LoadResult{}, err
		}
		namespace := joinNamespacePrefix(namespacePrefix, serverName)
		records, toolNames, err := r.prepareSingleMCPServerWithNamespace(ctx, jsonFile, serverName, namespace, &config)
		if err != nil {
			return nil, LoadResult{}, err
		}
		result.Servers = []ServerResult{{Name: namespace, ToolNames: toolNames}}
		return records, result, nil
	}

	names := mcpServerNames(configs)
	if len(names) == 1 {
		name := names[0]
		config := configs[name]
		namespace := joinNamespacePrefix(namespacePrefix, name)
		records, toolNames, err := r.prepareSingleMCPServerWithNamespace(ctx, jsonFile, name, namespace, &config)
		if err != nil {
			return nil, LoadResult{}, fmt.Errorf("server %s: %w", name, err)
		}
		result.Servers = []ServerResult{{Name: namespace, ToolNames: toolNames}}
		return records, result, nil
	}

	type preparedServer struct {
		records []stagedToolRecord
		server  ServerResult
	}
	prepared := make([]preparedServer, len(names))
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	var (
		wg           sync.WaitGroup
		firstErrOnce sync.Once
		firstErr     error
	)
	for i, name := range names {
		config := configs[name]
		namespace := joinNamespacePrefix(namespacePrefix, name)
		wg.Add(1)
		go func() {
			defer wg.Done()
			serverRecords, toolNames, err := r.prepareSingleMCPServerWithNamespace(runCtx, jsonFile, name, namespace, &config)
			if err != nil {
				firstErrOnce.Do(func() {
					firstErr = fmt.Errorf("server %s: %w", name, err)
					cancel()
				})
				return
			}
			prepared[i] = preparedServer{
				records: serverRecords,
				server:  ServerResult{Name: namespace, ToolNames: toolNames},
			}
		}()
	}
	wg.Wait()
	if firstErr != nil {
		for _, item := range prepared {
			closeStagedToolRecords(item.records)
		}
		return nil, LoadResult{}, firstErr
	}

	var records []stagedToolRecord
	result.Servers = make([]ServerResult, 0, len(prepared))
	for _, item := range prepared {
		records = append(records, item.records...)
		result.Servers = append(result.Servers, item.server)
	}
	return records, result, nil
}

// LoadMCPServerWithNamespacePrefix loads all servers from a config file with an explicit namespace prefix.
func (r *ToolRegistry) LoadMCPServerWithNamespacePrefix(serverSpec, namespacePrefix string) (LoadResult, error) {
	return r.LoadMCPServerWithNamespacePrefixContext(context.Background(), serverSpec, namespacePrefix)
}

// LoadMCPServerWithNamespacePrefixContext is the cancellable namespace loader.
func (r *ToolRegistry) LoadMCPServerWithNamespacePrefixContext(ctx context.Context, serverSpec, namespacePrefix string) (LoadResult, error) {
	state := r.snapshotStagedLoad()
	defer r.releaseStagedLoad(state)
	records, result, err := r.prepareMCPServerWithNamespacePrefix(ctx, serverSpec, namespacePrefix)
	if err != nil {
		return LoadResult{}, err
	}
	if err := r.commitMCPLoad(ctx, state, records, ""); err != nil {
		return LoadResult{}, err
	}
	return result, nil
}

// stagedLoadState is an optimistic reservation, not a lock held during I/O. Only
// names an installation replaces are checked, so independent loads can commit.
// Removed names survive only until every reservation predating their mutation
// has finished. New reservations need only a high-water mark, not tombstones.
type stagedLoadState struct {
	generation, policy uint64
	version            uint64
	servers            map[string][]string
}

func (r *ToolRegistry) snapshotStagedLoad() *stagedLoadState {
	owner := r.sandboxPolicyOwner()
	owner.sandboxConfigMu.Lock()
	defer owner.sandboxConfigMu.Unlock()
	r.mu.Lock()
	defer r.mu.Unlock()
	state := &stagedLoadState{generation: r.closeGeneration, policy: owner.sandboxPolicyRevision.Load(), version: r.nextToolVersion, servers: make(map[string][]string, len(r.serverTools))}
	for spec, names := range r.serverTools {
		state.servers[spec] = slices.Clone(names)
	}
	if r.stagedLoads == nil {
		r.stagedLoads = make(map[*stagedLoadState]struct{})
	}
	r.stagedLoads[state] = struct{}{}
	return state
}

func (r *ToolRegistry) releaseStagedLoad(state *stagedLoadState) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.stagedLoads, state)
	oldest := r.nextToolVersion
	for pending := range r.stagedLoads {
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
func (r *ToolRegistry) commitMCPLoad(ctx context.Context, state *stagedLoadState, records []stagedToolRecord, replaceSpec string) error {
	return r.commitStagedLoad(ctx, state, records, replaceSpec, "MCP")
}

// commitStagedLoad transfers ownership of staged records (native, shell, or
// MCP) only after revalidating ctx, closeGeneration, sandboxPolicyRevision,
// and tool versions under both locks. Discarded candidates and retired clients
// close outside both locks.
func (r *ToolRegistry) commitStagedLoad(ctx context.Context, state *stagedLoadState, records []stagedToolRecord, replaceSpec, kind string) error {
	return r.applyCheckedLoad(ctx, state, records, replaceSpec, kind, func() []*MCPClient {
		var retired []*MCPClient
		if replaceSpec != "" {
			retired = r.dropServerToolsLocked(replaceSpec)
		}
		return append(retired, r.installStagedLocked(records)...)
	})
}

func (r *ToolRegistry) applyCheckedLoad(
	ctx context.Context,
	state *stagedLoadState,
	records []stagedToolRecord,
	replaceSpec, kind string,
	applyLocked func() []*MCPClient,
) error {
	var retired []*MCPClient
	owner := r.sandboxPolicyOwner()
	owner.sandboxConfigMu.Lock()
	r.mu.Lock()
	err := ctx.Err()
	if err == nil && (state.generation != r.closeGeneration || state.policy != owner.sandboxPolicyRevision.Load()) {
		err = fmt.Errorf("registry closed or sandbox policy changed during %s construction", kind)
	}
	checkName := func(name string) {
		if err == nil && r.toolVersions[name] > state.version {
			err = fmt.Errorf("tool %s changed during %s construction", name, kind)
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
		retired = applyLocked()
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
	state := r.snapshotStagedLoad()
	defer r.releaseStagedLoad(state)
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

func (r *ToolRegistry) prepareMCPServerWithFilter(ctx context.Context, serverSpec string, allowedTools []string) ([]stagedToolRecord, []string, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	config, namespace, err := loadMCPServerConfig(ParseServerSpec(serverSpec))
	if err != nil {
		return nil, nil, err
	}
	// Create a set of allowed tools for quick lookup
	// Note: allowedTools contains namespaced names like "perp__perplexity_search_web"
	allowed := make(map[string]bool, len(allowedTools))
	for _, name := range allowedTools {
		// Strip namespace prefix if present (format: namespace__toolname)
		if _, bare, ok := splitNamespace(name); ok {
			name = bare
		}
		allowed[name] = true
	}
	return r.prepareMCPServerTools(ctx, &config, namespace, namespace, serverSpec, allowed)
}

// LoadMCPServerWithFilterContext is the cancellable restoration loader. Like
// the convenience method, it uses the saved config without context rebinding.
func (r *ToolRegistry) LoadMCPServerWithFilterContext(ctx context.Context, serverSpec string, allowedTools []string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	state := r.snapshotStagedLoad()
	defer r.releaseStagedLoad(state)
	records, toolNames, err := r.prepareMCPServerWithFilter(ctx, serverSpec, allowedTools)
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
