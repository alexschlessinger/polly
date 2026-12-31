package worktree

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/alexschlessinger/pollytool/tools/sandbox"
)

var ErrParentChanged = errors.New("parent changed since preparation; prepare again")

// PathState describes Git content and filesystem type, including absence.
type PathState struct {
	Exists bool   `json:"exists"`
	Kind   string `json:"kind,omitempty"`
	Mode   string `json:"mode,omitempty"`
	Object string `json:"object,omitempty"`
}

type PathChange struct {
	Path   string    `json:"path"`
	Before PathState `json:"before"`
	After  PathState `json:"after"`
}

// ApplyPlan is immutable evidence for one delta. Patch bytes are reconstructed
// from pinned snapshots and checked against PatchHash before execution.
type ApplyPlan struct {
	ID        string       `json:"id"`
	Parent    Snapshot     `json:"parent"`
	Merged    Snapshot     `json:"merged"`
	Drift     string       `json:"drift"`
	PatchHash string       `json:"patchHash"`
	Paths     []PathChange `json:"paths"`
}

func (m *Manager) treeStates(ctx context.Context, snapshot Snapshot) (map[string]PathState, error) {
	if m.goGit != nil {
		return m.goGitStates(ctx, m.goGit.storage(), snapshot)
	}
	entries, err := m.lsTree(ctx, m.Root, snapshot.Tree, false)
	if err != nil {
		return nil, err
	}
	states := map[string]PathState{}
	for _, entry := range entries {
		kind := "file"
		if entry.mode == "120000" {
			kind = "symlink"
		} else if entry.mode != "100644" && entry.mode != "100755" {
			return nil, fmt.Errorf("unsupported integration entry %s", entry.name)
		}
		states[entry.name] = PathState{Exists: true, Kind: kind, Mode: entry.mode, Object: entry.object}
	}
	return states, nil
}

func (m *Manager) BuildApplyPlan(ctx context.Context, id string, parent, merged Snapshot, drift string) (ApplyPlan, error) {
	defer lockWorktree(ctx, m.mu.RLocker(), "manager")()
	if drift != "tree" && drift != "paths" {
		return ApplyPlan{}, errors.New("drift must be paths or tree")
	}
	before, err := m.treeStates(ctx, parent)
	if err != nil {
		return ApplyPlan{}, err
	}
	after, err := m.treeStates(ctx, merged)
	if err != nil {
		return ApplyPlan{}, err
	}
	p := ApplyPlan{ID: id, Parent: parent, Merged: merged, Drift: drift, Paths: pathChanges(before, after)}
	if m.goGit != nil {
		p.PatchHash, err = goGitPatchHash(p.Paths)
		return p, err
	}
	// diff reads live parent attributes even for two immutable commits.
	// The tree enumeration above is independent; reserve only patch creation.
	unlock, err := m.reserveSource(ctx, m.Root)
	if err != nil {
		return ApplyPlan{}, err
	}
	patch, err := m.patch(ctx, p)
	unlock()
	if err != nil {
		return ApplyPlan{}, err
	}
	p.PatchHash = fmt.Sprintf("%x", sha256.Sum256(patch))
	return p, nil
}

func pathChanges(before, after map[string]PathState) []PathChange {
	paths := map[string]bool{}
	for path, state := range before {
		if state != after[path] {
			paths[path] = true
		}
	}
	for path, state := range after {
		if state != before[path] {
			paths[path] = true
		}
	}
	changes := []PathChange{}
	for _, path := range slices.Sorted(maps.Keys(paths)) {
		changes = append(changes, PathChange{Path: path, Before: before[path], After: after[path]})
	}
	return changes
}

func goGitPatchHash(changes []PathChange) (string, error) {
	data, err := json.Marshal(changes)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", sha256.Sum256(data)), nil
}

// patch requires the parent source reservation; PreflightApply and WriteApply
// already hold it for their other source-dependent work. Do not reserve again.
func (m *Manager) patch(ctx context.Context, p ApplyPlan) ([]byte, error) {
	// Patch paths are a machine contract with apply's -p1, independent of
	// repository-local diff.noprefix or diff.mnemonicPrefix preferences.
	patch, err := m.git(ctx, m.Root, nil, nil, "diff", "--no-ext-diff", "--no-textconv", "--binary", "--full-index", "--src-prefix=a/", "--dst-prefix=b/", p.Parent.Commit, p.Merged.Commit, "--")
	if err == nil && p.PatchHash != "" && fmt.Sprintf("%x", sha256.Sum256(patch)) != p.PatchHash {
		return nil, errors.New("integration patch identity changed")
	}
	return patch, err
}

// reachable checks directory types without following symlinks. In a
// file/directory swap the file hides the other side's descendants. Its own
// change verifies its identity, and the hidden descendants are absent.
func (m *Manager) reachable(name string, plannedFiles map[string]bool) (bool, error) {
	full := filepath.Join(m.Root, filepath.FromSlash(name))
	if name == "" || filepath.IsAbs(name) || !sandbox.PathWithin(full, m.Root) || full == m.Root {
		return false, errors.New("invalid integration path")
	}
	var dir string
	for part := range strings.SplitSeq(filepath.ToSlash(filepath.Dir(name)), "/") {
		if part == "." {
			continue
		}
		if part == ".." {
			return false, errors.New("invalid integration path")
		}
		dir = filepath.Join(dir, part)
		info, err := os.Lstat(filepath.Join(m.Root, dir))
		if errors.Is(err, os.ErrNotExist) {
			return true, nil
		}
		if err != nil {
			return false, err
		}
		if info.Mode().IsRegular() && plannedFiles[filepath.ToSlash(dir)] {
			return false, nil
		}
		if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return false, fmt.Errorf("%w: ancestor of %s is no longer a directory", ErrParentChanged, name)
		}
	}
	return true, nil
}

func (m *Manager) currentStates(ctx context.Context, p ApplyPlan) (Snapshot, map[string]PathState, error) {
	var layout goGitLayout
	if m.goGit != nil {
		layout = goGitApplyLayout(p.Paths)
	}
	visible := make([]PathChange, 0, len(p.Paths))
	for _, change := range p.Paths {
		ok, err := m.reachable(change.Path, layout.files)
		if err != nil {
			return Snapshot{}, nil, err
		}
		if ok {
			visible = append(visible, change)
		}
	}
	current, err := m.capture(ctx, m.Root, Snapshot{})
	if err != nil {
		return Snapshot{}, nil, err
	}
	states, err := m.treeStates(ctx, current)
	if err != nil {
		return Snapshot{}, nil, err
	}
	for _, change := range visible {
		full := filepath.Join(m.Root, filepath.FromSlash(change.Path))
		info, statErr := os.Lstat(full)
		if errors.Is(statErr, os.ErrNotExist) {
			delete(states, change.Path)
		} else if statErr != nil {
			return Snapshot{}, nil, statErr
		} else if info.IsDir() && layout.dirs[change.Path] {
			if err := layout.checkDirectory(ctx, m.Root, change.Path); err != nil {
				return Snapshot{}, nil, err
			}
		} else if info.IsDir() {
			states[change.Path] = PathState{Exists: true, Kind: "directory"}
		} else if !states[change.Path].Exists {
			if m.goGit != nil {
				return Snapshot{}, nil, fmt.Errorf("%w: %s", ErrParentChanged, change.Path)
			}
			// An ignored file is absent from a captured Git tree, but it is
			// still an existing destination. Never equate it with absence.
			state := PathState{Exists: true, Kind: "file", Mode: "100644"}
			var hash []byte
			if info.Mode()&os.ModeSymlink != 0 {
				state.Kind, state.Mode = "symlink", "120000"
				target, err := os.Readlink(full)
				if err != nil {
					return Snapshot{}, nil, err
				}
				hash, err = m.git(ctx, m.Root, nil, []byte(target), "hash-object", "--stdin")
				if err != nil {
					return Snapshot{}, nil, err
				}
			} else if info.Mode().IsRegular() {
				if info.Mode()&0111 != 0 {
					state.Mode = "100755"
				}
				hash, err = m.git(ctx, m.Root, nil, nil, "hash-object", "--no-filters", "--", change.Path)
				if err != nil {
					return Snapshot{}, nil, err
				}
			} else {
				state.Kind = "unsupported"
			}
			state.Object = strings.TrimSpace(string(hash))
			states[change.Path] = state
		}
	}
	return current, states, nil
}

// PreflightApply performs every cancellable check before the write boundary.
// The caller holds the parent execution gate until the durable outcome exists.
func (m *Manager) PreflightApply(ctx context.Context, p ApplyPlan) (Snapshot, error) {
	defer lockWorktree(ctx, m.mu.RLocker(), "manager")()
	unlock, err := m.reserveSource(ctx, m.Root)
	if err != nil {
		return Snapshot{}, err
	}
	defer unlock()
	if m.goGit != nil {
		return m.applyGoGit(ctx, p, true)
	}
	return m.preflightNative(ctx, p)
}

func (m *Manager) checkDrift(ctx context.Context, p ApplyPlan) (Snapshot, map[string]PathState, error) {
	current, states, err := m.currentStates(ctx, p)
	if err != nil {
		return Snapshot{}, nil, err
	}
	if p.Drift == "tree" && current.Tree != p.Parent.Tree {
		return Snapshot{}, nil, ErrParentChanged
	}
	for _, change := range p.Paths {
		if states[change.Path] != change.Before {
			return Snapshot{}, nil, fmt.Errorf("%w: %s", ErrParentChanged, change.Path)
		}
	}
	return current, states, nil
}

func (m *Manager) preflightNative(ctx context.Context, p ApplyPlan) (Snapshot, error) {
	current, _, err := m.checkDrift(ctx, p)
	if err != nil {
		return Snapshot{}, err
	}
	patch, err := m.patch(ctx, p)
	if err == nil {
		err = m.applyPatch(ctx, patch, true)
	}
	return current, err
}

// WriteApply writes only files. Context detachment and outcome persistence
// belong to the coordinating runtime; this method still honors lease fencing.
func (m *Manager) WriteApply(ctx context.Context, p ApplyPlan) error {
	defer lockWorktree(ctx, m.mu.RLocker(), "manager")()
	unlock, err := m.reserveSource(ctx, m.Root)
	if err != nil {
		return err
	}
	defer unlock()
	if m.goGit != nil {
		_, err := m.applyGoGit(ctx, p, false)
		return err
	}
	patch, err := m.patch(ctx, p)
	if err != nil {
		return err
	}
	return m.applyPatch(ctx, patch, false)
}

func (m *Manager) applyPatch(ctx context.Context, patch []byte, check bool) error {
	cfg, _, err := m.Registry.BaseSandboxPolicy()
	if err != nil {
		return err
	}
	if cfg.DenyWrite {
		return errors.New("parent policy forbids integration writes")
	}
	if len(patch) == 0 {
		return ctx.Err()
	}
	cfg.WritablePaths = []string{m.Root, m.Directory}
	cfg.ReadPaths = append(cfg.ReadPaths, m.UserConfigPaths()...)
	// A linked parent checkout routes through Git metadata outside its tree.
	if cfg, err = sandbox.RuntimeGitReadConfig(cfg, m.Root); err != nil {
		return err
	}
	cfg = cfg.Merge(sandbox.Config{DenyWritePaths: []string{m.GitDir, filepath.Join(m.Root, ".git")}})
	// The write posture belongs to this one command, not to the manager.
	writer := m.gitRunner
	if err := writer.useSandbox(m.Registry, cfg); err != nil {
		return err
	}
	args := []string{"apply", "--binary", "-p1"}
	if check {
		args = append(args, "--check")
	}
	_, err = writer.git(ctx, m.Root, nil, patch, append(args, "-")...)
	return err
}

// ReconcileApply observes files, never replays a write. Untouched paths do not
// obscure whether this particular delta happened.
func (m *Manager) ReconcileApply(ctx context.Context, p ApplyPlan) (string, error) {
	defer lockWorktree(ctx, m.mu.RLocker(), "manager")()
	unlock, err := m.reserveSource(ctx, m.Root)
	if err != nil {
		return "recovery_required", err
	}
	defer unlock()
	_, states, err := m.currentStates(ctx, p)
	if err != nil {
		return "recovery_required", err
	}
	before, after := true, true
	for _, change := range p.Paths {
		before = before && states[change.Path] == change.Before
		after = after && states[change.Path] == change.After
	}
	if after { // Includes an empty delta: there are no filesystem effects left.
		return "applied", nil
	}
	if before {
		return "not_applied", nil
	}
	return "recovery_required", nil
}

func (m *Manager) RecordApply(id string, value any) error {
	m.mu.RLock()
	defer m.mu.RUnlock()
	// The fixed apply manifest name may be rewritten by the phased API.
	m.applyMu.Lock()
	defer m.applyMu.Unlock()
	return m.manifest("apply-"+id, value)
}
