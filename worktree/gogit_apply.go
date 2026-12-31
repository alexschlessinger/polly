package worktree

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"

	"github.com/go-git/go-git/v5/storage/filesystem"

	"github.com/alexschlessinger/pollytool/internal/ids"
)

// Git stores files, not directories. A name in both sets changes between
// a file and the parent of one or more files.
type goGitLayout struct {
	files, dirs map[string]bool
}

func goGitApplyLayout(changes []PathChange) goGitLayout {
	l := goGitLayout{files: map[string]bool{}, dirs: map[string]bool{}}
	for _, change := range changes {
		l.files[change.Path] = true
		addGoGitParents(l.dirs, change.Path)
	}
	return l
}

func addGoGitParents(dirs map[string]bool, name string) {
	for dir := path.Dir(name); dir != "." && !dirs[dir]; dir = path.Dir(dir) {
		dirs[dir] = true
	}
}

// Even a paths-only apply must not replace an unplanned entry, including
// an empty directory or private file omitted from the captured tree.
func (l goGitLayout) checkDirectory(ctx context.Context, root, name string) error {
	return fs.WalkDir(os.DirFS(root), name, func(child string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if (entry.IsDir() && l.dirs[child]) || (entry.Type().IsRegular() && l.files[child]) {
			return ctx.Err()
		}
		return fmt.Errorf("%w: %s contains an unplanned entry", ErrParentChanged, name)
	})
}

// Reconstruct the delta from pinned trees on both sides of the durable
// write boundary. Neither persisted path strings nor an earlier preflight
// authorize a write. The host holds the parent execution gate throughout.
func (m *Manager) applyGoGit(ctx context.Context, p ApplyPlan, check bool) (Snapshot, error) {
	if p.Drift != "paths" && p.Drift != "tree" {
		return Snapshot{}, errors.New("invalid integration drift policy")
	}
	db := m.goGit.storage()
	before, err := m.goGitStates(ctx, db, p.Parent)
	if err != nil {
		return Snapshot{}, err
	}
	after, err := m.goGitStates(ctx, db, p.Merged)
	if err != nil {
		return Snapshot{}, err
	}
	changes := pathChanges(before, after)
	hash, err := goGitPatchHash(changes)
	if err != nil {
		return Snapshot{}, err
	}
	if hash != p.PatchHash || !slices.Equal(changes, p.Paths) {
		return Snapshot{}, errors.New("integration patch identity changed")
	}
	current, projected, err := m.checkDrift(ctx, p)
	if err != nil {
		return Snapshot{}, err
	}
	// Path-scoped drift may retain unrelated edits absent from the merge.
	for _, change := range changes {
		if change.After.Exists {
			projected[change.Path] = change.After
		} else {
			delete(projected, change.Path)
		}
	}
	if err := m.checkGoGitLimits(ctx, db, projected); err != nil {
		return Snapshot{}, err
	}
	// Verify every changed blob before touching a single destination.
	keepDirs := map[string]bool{}
	for _, change := range changes {
		if err := ctx.Err(); err != nil {
			return Snapshot{}, err
		}
		if change.After.Exists {
			addGoGitParents(keepDirs, change.Path)
			if _, err := readBlob(db, change.After); err != nil {
				return Snapshot{}, err
			}
		}
	}
	if check {
		return current, nil
	}
	root, err := os.OpenRoot(m.Root)
	if err != nil {
		return Snapshot{}, err
	}
	defer root.Close()
	// Delete first to make room for file/directory swaps. Keep directories
	// needed by new siblings so a rename preserves the parent's permissions.
	for _, change := range changes {
		if change.After.Exists {
			continue
		}
		if err := ctx.Err(); err != nil {
			return Snapshot{}, err
		}
		if err := root.Remove(filepath.FromSlash(change.Path)); err != nil {
			return Snapshot{}, fmt.Errorf("remove %s: %w", change.Path, err)
		}
		for dir := path.Dir(change.Path); dir != "." && !keepDirs[dir]; dir = path.Dir(dir) {
			if err := root.Remove(filepath.FromSlash(dir)); err != nil {
				break // A remaining entry keeps this directory and its parents.
			}
		}
	}
	for _, change := range changes {
		if !change.After.Exists {
			continue
		}
		if err := ctx.Err(); err != nil {
			return Snapshot{}, err
		}
		if err := installGoGitChange(root, db, change); err != nil {
			return Snapshot{}, fmt.Errorf("apply %s: %w", change.Path, err)
		}
	}
	return current, nil
}

func installGoGitChange(root *os.Root, db *filesystem.Storage, change PathChange) error {
	name := filepath.FromSlash(change.Path)
	data, err := readBlob(db, change.After)
	if err != nil {
		return err
	}
	if !change.Before.Exists {
		return writeGoGitFile(root, name, data, change.After)
	}
	tmp := filepath.Join(filepath.Dir(name), ".polly-"+ids.New())
	if err := writeGoGitFile(root, tmp, data, change.After); err != nil {
		return err
	}
	if err := root.Rename(tmp, name); err != nil {
		_ = root.Remove(tmp)
		return err
	}
	return nil
}
