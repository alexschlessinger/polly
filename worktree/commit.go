package worktree

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/alexschlessinger/pollytool/internal/ids"
	"github.com/alexschlessinger/pollytool/tools/sandbox"
)

// RetainCommit admits an existing commit as captured contents, preserving its
// identity and ancestry. Unlike Capture, it never reads dirty file contents or
// filters private paths out of the tree: a prohibited tree must be rejected.
func (m *Manager) RetainCommit(ctx context.Context, source, commit string) (Snapshot, error) {
	if m.goGit != nil {
		return Snapshot{}, errors.New("private Go Git workspaces cannot import repository commits")
	}
	defer lockWorktree(ctx, m.mu.RLocker(), "manager")()
	source, unlock, err := m.reserveSourcePath(ctx, source)
	if err != nil {
		return Snapshot{}, err
	}
	defer unlock()
	if !validObjectID(commit) {
		return Snapshot{}, errors.New("commit must be a full Git commit object ID")
	}
	commit = strings.ToLower(commit)
	if err := m.captureSource(ctx, source); err != nil {
		return Snapshot{}, err
	}
	kind, err := m.git(ctx, source, nil, nil, "cat-file", "-t", commit)
	if err != nil {
		return Snapshot{}, err
	}
	if strings.TrimSpace(string(kind)) != "commit" {
		return Snapshot{}, errors.New("commit must name a Git commit object")
	}
	tree, err := m.git(ctx, source, nil, nil, "rev-parse", "--verify", commit+"^{tree}")
	if err != nil {
		return Snapshot{}, err
	}
	s := Snapshot{ID: ids.New(), Commit: commit, Tree: strings.TrimSpace(string(tree)), Source: source}
	readCfg, active, err := m.Registry.BaseSandboxPolicy()
	if err != nil {
		return Snapshot{}, err
	}
	// One compiled policy serves every entry of the commit.
	var policy sandbox.ReadPolicy
	if active {
		// The checkout is judged by the policy's masks and private paths, not
		// by whether the parent policy happens to grant its location.
		if readCfg, err = sandbox.ExposeReadOnlyPaths(readCfg, source); err != nil {
			return Snapshot{}, err
		}
		if policy, err = sandbox.CompileReadPolicy(readCfg); err != nil {
			return Snapshot{}, err
		}
	}
	entries, err := m.lsTree(ctx, source, s.Tree, false)
	if err != nil {
		return Snapshot{}, err
	}
	var names []byte
	for _, entry := range entries {
		if entry.kind != "blob" {
			return Snapshot{}, errors.New("submodules and non-blob commit entries are unsupported")
		}
		if m.privateSourcePath(entry.name) {
			return Snapshot{}, fmt.Errorf("commit includes private runtime path: %s", entry.name)
		}
		path := filepath.Join(source, entry.name)
		if !sandbox.PathWithin(path, source) {
			return Snapshot{}, errors.New("commit path escaped checkout")
		}
		if active {
			if err := policy.Allowed(path); err != nil {
				return Snapshot{}, fmt.Errorf("commit includes a denied file: %w", err)
			}
		}
		// Historical symlinks need their recorded target checked, even when
		// the current checkout has deleted or replaced the link.
		if entry.mode == "120000" && active {
			target, err := m.git(ctx, source, nil, nil, "cat-file", "blob", entry.object)
			if err != nil {
				return Snapshot{}, err
			}
			path := string(target)
			if !filepath.IsAbs(path) {
				path = filepath.Join(source, filepath.Dir(entry.name), path)
			}
			if err := policy.Allowed(path); err != nil {
				return Snapshot{}, fmt.Errorf("commit includes a denied symlink: %w", err)
			}
		}
		names = append(append(names, entry.name...), 0)
	}
	// A private temporary index selects attributes from this commit, not
	// the current files. This neither modifies the real index nor runs filters.
	index := filepath.Join(m.Directory, "commit-index-"+ids.New())
	defer os.Remove(index)
	env := []string{"GIT_INDEX_FILE=" + index}
	if _, err := m.git(ctx, source, env, nil, "read-tree", s.Tree); err != nil {
		return Snapshot{}, err
	}
	if err := m.checkFilters(ctx, source, env, names, true); err != nil {
		return Snapshot{}, err
	}
	return m.retainSnapshot(ctx, s)
}
