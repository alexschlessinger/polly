package tools

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"sync"
)

// LoadRegistry builds a registry holding the tools a session persisted:
// shell tools by path, MCP servers filtered to the named tools, and native
// tools by name. Independent shell tools and MCP servers are prepared
// concurrently. A failure closes the servers already connected, since the
// caller gets no registry to close.
func LoadRegistry(loaderInfos []ToolLoaderInfo, opts ...RegistryOption) (_ *ToolRegistry, err error) {
	registry := NewToolRegistry(nil, opts...)
	defer func() {
		if err != nil {
			err = errors.Join(err, registry.Close())
		}
	}()

	if len(loaderInfos) == 0 {
		return registry, nil
	}

	// Group tools by source for efficient loading
	shellTools := make(map[string]bool)
	mcpServers := make(map[string][]string) // server -> list of tool names
	nativeTools := make(map[string]bool)

	for _, info := range loaderInfos {
		switch info.Type {
		case "shell":
			shellTools[info.Source] = true
		case "mcp":
			mcpServers[info.Source] = append(mcpServers[info.Source], info.Name)
		case "native":
			nativeTools[info.Name] = true
		}
	}

	shellPaths := slices.Sorted(maps.Keys(shellTools))
	mcpSpecs := slices.Sorted(maps.Keys(mcpServers))
	totalExternal := len(shellPaths) + len(mcpSpecs)

	if totalExternal > 0 {
		type preparedExternal struct {
			records   []stagedToolRecord
			emptySpec string
		}
		prepared := make([]preparedExternal, totalExternal)
		runCtx, cancel := context.WithCancel(context.Background())
		defer cancel()

		var (
			firstErrOnce sync.Once
			firstErr     error
		)
		recordErr := func(e error) {
			firstErrOnce.Do(func() {
				firstErr = e
				cancel()
			})
		}
		runSlot := func(idx int) {
			if idx < len(shellPaths) {
				path := shellPaths[idx]
				record, _, e := registry.prepareShellToolWithNamespace(path, "")
				if e != nil {
					recordErr(fmt.Errorf("failed to load shell tool %s: %w", path, e))
					return
				}
				prepared[idx].records = []stagedToolRecord{record}
				return
			}
			spec := mcpSpecs[idx-len(shellPaths)]
			records, toolNames, e := registry.prepareMCPServerWithFilter(runCtx, spec, mcpServers[spec])
			if e != nil {
				recordErr(fmt.Errorf("failed to load MCP server %s: %w", spec, e))
				return
			}
			prepared[idx].records = records
			if len(toolNames) == 0 {
				prepared[idx].emptySpec = spec
			}
		}

		if totalExternal == 1 {
			runSlot(0)
		} else {
			var wg sync.WaitGroup
			for i := range totalExternal {
				wg.Add(1)
				go func() {
					defer wg.Done()
					runSlot(i)
				}()
			}
			wg.Wait()
		}

		if firstErr != nil {
			for _, item := range prepared {
				closeStagedToolRecords(item.records)
			}
			return nil, firstErr
		}
		var allRecords []stagedToolRecord
		for _, item := range prepared {
			allRecords = append(allRecords, item.records...)
			if item.emptySpec != "" {
				slog.Debug("mcp_server_closed", "server_spec", item.emptySpec, "reason", "no_allowed_tools")
			}
		}
		if len(allRecords) > 0 {
			registry.installStaged(allRecords)
		}
	}

	// Load native tools
	for _, name := range slices.Sorted(maps.Keys(nativeTools)) {
		if _, err := registry.LoadToolAuto(name); err != nil {
			// A saved session may name a tool Polly no longer ships
			// (search_files, zvec_grep_search). Keep its selection
			// persisted; omit the tool now.
			if !registry.HasNativeTool(name) {
				continue
			}
			return nil, fmt.Errorf("failed to load native tool %s: %w", name, err)
		}
	}

	return registry, nil
}
