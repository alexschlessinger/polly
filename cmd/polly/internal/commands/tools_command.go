package commands

import (
	"fmt"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/engine"
	"slices"
	"sort"
	"strings"

	"github.com/alexschlessinger/pollytool/tools"
)

func replToolsCommand(ctx *ReplCommandContext, args []string) ReplCommandResult {
	if len(args) == 1 {
		res := replListTools(ctx, "")
		if res.Err == nil {
			if skills := skillsSection(ctx); len(skills) > 0 {
				res.Err = ctx.replyLines(skills)
			}
		}
		return res
	}
	switch args[1] {
	case "list":
		namespace := ""
		if len(args) > 2 {
			namespace = args[2]
		}
		return replListTools(ctx, namespace)
	case "show":
		if len(args) < 3 {
			return ReplCommandResult{Err: ctx.replyLine("usage: /tools show <name>")}
		}
		return replShowTool(ctx, args[2])
	case "restart":
		if len(args) != 3 {
			return ReplCommandResult{Err: ctx.replyLine("usage: /tools restart <server>")}
		}
		return replRestartMCPServer(ctx, args[2])
	default:
		return ReplCommandResult{Err: ctx.replyLine("usage: /tools [list [namespace]|show <name>|restart <server>]")}
	}
}

// toolsCommandBusySafe lets /tools inspect mid-turn while a restart queues
// behind the turn, so no call is running on the server it replaces.
func toolsCommandBusySafe(args []string) bool {
	return len(args) < 2 || args[1] != "restart"
}

func CompleteToolsCommand(ctx *ReplCommandContext, fields []string, prefix string) []string {
	switch completionArgPos(fields, prefix) {
	case 1:
		return matchingWords([]string{"list", "show", "restart"}, prefix)
	case 2:
		switch fields[1] {
		case "show":
			return matchingWords(loadedToolNames(ctx), prefix)
		case "list":
			return matchingWords(loadedToolNamespaces(ctx), prefix)
		case "restart":
			return matchingWords(loadedMCPServers(ctx), prefix)
		}
	}
	return nil
}

// replRestartMCPServer starts an MCP server again under the session's current
// sandbox policy, which is how a directory added with /add-dir reaches a
// server that was already running. The running server stays in place when
// the new one cannot start.
func replRestartMCPServer(ctx *ReplCommandContext, server string) ReplCommandResult {
	if ctx == nil || ctx.State == nil || ctx.State.ToolRegistry == nil {
		return ReplCommandResult{Err: ctx.replyLine("no tools loaded")}
	}
	registry := ctx.State.ToolRegistry
	before := mcpServerToolNames(registry, server)
	result, err := registry.RestartMCPServer(server)
	if err != nil {
		return ReplCommandResult{Err: ctx.replyLine(fmt.Sprintf("restart failed: %v", err))}
	}
	var after []string
	for _, loaded := range result.Servers {
		after = append(after, loaded.ToolNames...)
	}
	reply := fmt.Sprintf("restarted MCP server %s (%d tools)", server, len(after))
	var dropped []string
	for _, name := range before {
		if !slices.Contains(after, name) {
			dropped = append(dropped, name)
		}
	}
	if len(dropped) > 0 {
		reply += "; it no longer offers " + strings.Join(dropped, ", ")
	}
	return ReplCommandResult{Err: ctx.replyLine(reply)}
}

// mcpServerToolNames lists the loaded tools of the MCP server named server.
func mcpServerToolNames(registry *tools.ToolRegistry, server string) []string {
	var names []string
	for _, info := range registry.GetActiveToolLoaders() {
		if info.Type == "mcp" && strings.HasPrefix(info.Name, server+"__") {
			names = append(names, info.Name)
		}
	}
	sort.Strings(names)
	return names
}

// loadedMCPServers lists the names of the loaded MCP servers, the namespaces
// of their tools.
func loadedMCPServers(ctx *ReplCommandContext) []string {
	reg := ctx.tools()
	if reg == nil {
		return nil
	}
	var servers []string
	for _, info := range reg.GetActiveToolLoaders() {
		if server, _, ok := strings.Cut(info.Name, "__"); ok && info.Type == "mcp" && !slices.Contains(servers, server) {
			servers = append(servers, server)
		}
	}
	sort.Strings(servers)
	return servers
}

// tools is the conversation's loaded registry, or nil outside one.
func (ctx *ReplCommandContext) tools() *tools.ToolRegistry {
	if ctx == nil || ctx.State == nil {
		return nil
	}
	return ctx.State.EffectiveTools()
}

func loadedToolNames(ctx *ReplCommandContext) []string {
	reg := ctx.tools()
	if reg == nil {
		return nil
	}
	var names []string
	for _, t := range reg.All() {
		names = append(names, t.GetName())
	}
	return names
}

func loadedToolNamespaces(ctx *ReplCommandContext) []string {
	seen := make(map[string]bool)
	var namespaces []string
	for _, name := range loadedToolNames(ctx) {
		if ns, _, ok := strings.Cut(name, "__"); ok && !seen[ns] {
			seen[ns] = true
			namespaces = append(namespaces, ns)
		}
	}
	return namespaces
}

func replListTools(ctx *ReplCommandContext, namespace string) ReplCommandResult {
	var all []tools.Tool
	if reg := ctx.tools(); reg != nil {
		all = reg.All()
	}
	if len(all) == 0 {
		return ReplCommandResult{Err: ctx.replyLine("no tools loaded")}
	}
	var names []string
	for _, t := range all {
		name := t.GetName()
		if namespace != "" && !strings.HasPrefix(name, namespace+"__") {
			continue
		}
		if badge := engine.SandboxListBadge(tools.SandboxDetails(t)); badge != "" {
			name += " " + badge
		}
		names = append(names, name)
	}
	sort.Strings(names)
	if len(names) == 0 {
		return ReplCommandResult{Err: ctx.replyLine("no tools in namespace: " + namespace)}
	}
	lines := []string{fmt.Sprintf("tools (%d):", len(names))}
	for _, name := range names {
		lines = append(lines, "  "+name)
	}
	return ReplCommandResult{Err: ctx.replyLines(lines)}
}

func replShowTool(ctx *ReplCommandContext, name string) ReplCommandResult {
	reg := ctx.tools()
	if reg == nil {
		return ReplCommandResult{Err: ctx.replyLine("tool not found: " + name)}
	}
	tool, ok := reg.Get(name)
	if !ok {
		return ReplCommandResult{Err: ctx.replyLine("tool not found: " + name)}
	}
	schema := tool.GetSchema()
	lines := []string{
		"name: " + tool.GetName(),
		"type: " + tool.GetType(),
		"source: " + tool.GetSource(),
	}
	if info := tools.SandboxDetails(tool); info.Capable {
		lines = append(lines, fmt.Sprintf("sandboxed: %t", info.Active))
		if detail := engine.SandboxShowDetail(info); detail != "" {
			lines = append(lines, "sandbox: "+detail)
		}
	}
	if desc := schema.Description(); desc != "" {
		lines = append(lines, "description: "+desc)
	}
	required := schema.Required()
	if len(required) == 0 {
		lines = append(lines, "required: []")
	} else {
		lines = append(lines, "required: "+strings.Join(required, ", "))
	}
	return ReplCommandResult{Err: ctx.replyLines(lines)}
}

// skillsSection lists the loaded skills under /tools; nothing when none.
func skillsSection(ctx *ReplCommandContext) []string {
	var list []string
	if ctx != nil && ctx.State != nil && ctx.State.SkillCatalog != nil {
		for _, s := range ctx.State.SkillCatalog.List() {
			line := "  " + s.Name
			if s.Description != "" {
				line += " — " + s.Description
			}
			list = append(list, line)
		}
	}
	if len(list) == 0 {
		return nil
	}
	return append([]string{fmt.Sprintf("skills (%d):", len(list))}, list...)
}
