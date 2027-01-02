package tools

import (
	"context"
	"strings"

	"github.com/alexschlessinger/pollytool/schema"
	"github.com/alexschlessinger/pollytool/tools/sandbox"
)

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
func (n *NamespacedTool) EndsBatch() bool      { return EndsBatch(n.Tool) }
func (n *NamespacedTool) Untimed() bool        { return Untimed(n.Tool) }
func (n *NamespacedTool) RecallStub() string {
	stub, _ := RecallStub(n.Tool)
	return stub
}

func (n *NamespacedTool) Coordinates() bool  { return Coordinates(n.Tool) }
func (n *NamespacedTool) ReadsOnly() bool    { return ReadsOnly(n.Tool) }
func (n *NamespacedTool) IsParentOnly() bool { return ParentOnly(n.Tool) }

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
