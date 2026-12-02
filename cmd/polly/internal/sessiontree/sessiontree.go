package sessiontree

import (
	"context"
	"errors"
	"fmt"
	"sort"

	"github.com/alexschlessinger/pollytool/sessions"
)

// Node places one session in the parent tree: Index is its position in the
// slice given to Build, Depth is 0 for a session with no listed parent and
// grows under the session that spawned it, and Children counts the agents
// listed beneath it.
type Node struct {
	Index    int
	Depth    int
	Children int
}

// Build orders sessions as a tree: the sessions with no listed parent by last
// use, newest first, each followed by the agents it spawned, ordered the same
// way. An agent whose parent is gone stands on its own.
func Build(infos []*sessions.Metadata) []Node {
	order := make([]int, len(infos))
	for i := range order {
		order[i] = i
	}
	sort.SliceStable(order, func(a, b int) bool {
		x, y := infos[order[a]], infos[order[b]]
		if x.LastUsed.Equal(y.LastUsed) {
			return x.Name < y.Name
		}
		return x.LastUsed.After(y.LastUsed)
	})
	byName := make(map[string]int, len(infos))
	for i, info := range infos {
		byName[info.Name] = i
	}
	children := make(map[int][]int)
	roots := make([]int, 0, len(infos))
	for _, i := range order {
		info := infos[i]
		if parent, ok := byName[info.Parent]; ok && info.Parent != "" && parent != i {
			children[parent] = append(children[parent], i)
			continue
		}
		roots = append(roots, i)
	}
	nodes := make([]Node, 0, len(infos))
	placed := make(map[int]bool, len(infos))
	var walk func(i, depth int)
	walk = func(i, depth int) {
		if placed[i] {
			return
		}
		placed[i] = true
		nodes = append(nodes, Node{Index: i, Depth: depth, Children: len(children[i])})
		for _, child := range children[i] {
			walk(child, depth+1)
		}
	}
	for _, i := range roots {
		walk(i, 0)
	}
	// Sessions naming each other as parents have no root; list them flat.
	for _, i := range order {
		walk(i, 0)
	}
	return nodes
}

// Name is what a session is listed as: an agent goes by the label of its brief
// under its parent, everything else by its name.
func Name(info *sessions.Metadata, depth int) string {
	name := sessions.DisplayLabel(info)
	if depth > 0 {
		return "↳ " + name
	}
	return name
}

// OrderGroups puts the subtrees rooted at open workspaces first, in workspace
// order, ahead of the saved sessions in their tree order. Within an open
// subtree the agents sort by priority (lower first) when they are all direct
// children, so the one waiting on an approval leads.
func OrderGroups(nodes []Node, workspaceIndex func(Node) (int, bool), priority func(Node) int) []Node {
	type group struct {
		nodes []Node
		order int
		open  bool
	}
	var groups []group
	for _, node := range nodes {
		if node.Depth == 0 || len(groups) == 0 {
			g := group{}
			g.order, g.open = workspaceIndex(node)
			groups = append(groups, g)
		}
		groups[len(groups)-1].nodes = append(groups[len(groups)-1].nodes, node)
	}
	sort.SliceStable(groups, func(i, j int) bool {
		a, b := groups[i], groups[j]
		if a.open != b.open {
			return a.open
		}
		return a.open && a.order < b.order
	})
	out := make([]Node, 0, len(nodes))
	for _, g := range groups {
		children := g.nodes[1:]
		flat := true
		for _, child := range children {
			flat = flat && child.Depth == 1
		}
		if g.open && flat {
			sort.SliceStable(children, func(i, j int) bool { return priority(children[i]) < priority(children[j]) })
		}
		out = append(out, g.nodes...)
	}
	return out
}

// WorkspaceEntry is the resolved root workspace and initially selected session
// (possibly a descendant) for a session lookup. Orphan is true when an ancestor
// along the parent chain was missing.
type WorkspaceEntry struct {
	Root, Selected *sessions.SessionView
	Orphan         bool
}

// ResolveWorkspace follows stored parent identities, never a last-known display
// name. Missing ancestors leave the highest surviving conversation as a
// standalone root.
func ResolveWorkspace(ctx context.Context, store sessions.ViewStore, name string) (*WorkspaceEntry, error) {
	return ResolveWorkspaceTarget(ctx, store, sessions.ViewTarget{Name: name})
}

// ResolveWorkspaceTarget resolves a session view target to its surviving root
// workspace entry.
func ResolveWorkspaceTarget(ctx context.Context, store sessions.ViewStore, target sessions.ViewTarget) (*WorkspaceEntry, error) {
	selected, err := store.ReadView(ctx, target, "")
	if err != nil {
		return nil, err
	}
	e := &WorkspaceEntry{Root: selected, Selected: selected}
	seen := map[string]bool{selected.ID: true}
	for e.Root.Metadata.Parent != "" {
		if e.Root.ParentID == "" {
			e.Orphan = true
			break
		}
		parent, err := store.ReadView(ctx, sessions.ViewTarget{ID: e.Root.ParentID}, "")
		if errors.Is(err, sessions.ErrSessionNotFound) {
			e.Orphan = true
			break
		}
		if err != nil {
			return nil, err
		}
		if seen[parent.ID] {
			return nil, fmt.Errorf("session ancestry contains a cycle")
		}
		seen[parent.ID] = true
		e.Root = parent
	}
	return e, nil
}
