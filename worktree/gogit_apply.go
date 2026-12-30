package worktree

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"

	"github.com/go-git/go-git/v5/storage/filesystem"

	"github.com/alexschlessinger/pollytool/internal/ids"
)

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
	for _, change := range changes {
		if err := ctx.Err(); err != nil {
			return Snapshot{}, err
		}
		if change.After.Exists {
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
	for _, change := range changes {
		if err := ctx.Err(); err != nil {
			return Snapshot{}, err
		}
		err = installGoGitChange(root, db, change)
		if err != nil {
			return Snapshot{}, fmt.Errorf("apply %s: %w", change.Path, err)
		}
	}
	return current, nil
}

func installGoGitChange(root *os.Root, db *filesystem.Storage, change PathChange) error {
	name := filepath.FromSlash(change.Path)
	if !change.After.Exists {
		return root.Remove(name)
	}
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
