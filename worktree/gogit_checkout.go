package worktree

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/cache"
	"github.com/go-git/go-git/v5/storage/filesystem"
)

// Go checkouts have no .git link proving common ownership. Only the
// configured source and checkouts with our live manifest can be captured.
func (m *Manager) goGitSource(source string) error {
	real, err := filepath.EvalSymlinks(source)
	if err != nil {
		return err
	}
	if real != source {
		return errors.New("snapshot source changed after reservation")
	}
	if source == m.Root {
		return nil
	}
	dir := filepath.Dir(source)
	token := filepath.Base(dir)
	if filepath.Dir(dir) == m.Directory && isCheckoutToken(token) && filepath.Base(source) == "tree" {
		entries, err := os.ReadDir(m.Directory)
		if err != nil {
			return err
		}
		for _, entry := range entries {
			id, ok := strings.CutSuffix(entry.Name(), ".json")
			if ok && isCheckoutID(id) && strings.HasPrefix(id, token) {
				return m.owned(Checkout{ID: id, Path: source})
			}
		}
	}
	return errors.New("source is not a private workspace owned by this manager")
}

// scanGoGit hashes the whole draft, including new files. A nil database is
// a verification pass and never changes the private object store.
func (m *Manager) scanGoGit(ctx context.Context, source string, db *filesystem.Storage) (map[string]PathState, error) {
	if err := m.goGitSource(source); err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(source)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	files := map[string]PathState{}
	remaining := m.MaxUntrackedBytes
	err = fs.WalkDir(root.FS(), ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err = ctx.Err(); err != nil {
			return err
		}
		if name == "." {
			return nil
		}
		if m.privateSourcePath(name) || (source == m.Root && strings.EqualFold(name, ".git")) {
			if entry.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if !validGoGitPath(name) {
			return fmt.Errorf("unsupported snapshot path %q", name)
		}
		if entry.IsDir() {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("Go Git requires regular files: %s", name)
		}
		limit := min(m.MaxUntrackedFileBytes, remaining)
		if info.Size() > limit {
			return fmt.Errorf("snapshot size limit exceeded at %s", name)
		}
		file, err := root.Open(filepath.FromSlash(name))
		if err != nil {
			return err
		}
		defer file.Close()
		opened, err := file.Stat()
		if err != nil {
			return err
		}
		if !os.SameFile(info, opened) {
			return fmt.Errorf("snapshot source changed: %s", name)
		}
		data, err := io.ReadAll(io.LimitReader(file, info.Size()+1))
		if err != nil {
			return err
		}
		if int64(len(data)) != info.Size() {
			return fmt.Errorf("snapshot source changed: %s", name)
		}
		remaining -= int64(len(data))
		mode := "100644"
		if info.Mode()&0111 != 0 {
			mode = "100755"
		}
		var hash string
		if db != nil {
			hash, err = storeBlob(db, data)
			if err != nil {
				return err
			}
		} else {
			hash = plumbing.ComputeHash(plumbing.BlobObject, data).String()
		}
		files[name] = PathState{Exists: true, Kind: "file", Mode: mode, Object: hash}
		return nil
	})
	return files, err
}

func (m *Manager) captureGoGit(ctx context.Context, source string, reuse Snapshot) (Snapshot, error) {
	db := m.goGit.storage()
	files, err := m.scanGoGit(ctx, source, db)
	if err != nil {
		return Snapshot{}, err
	}
	check, err := m.scanGoGit(ctx, source, nil)
	if err != nil {
		return Snapshot{}, err
	}
	if !maps.Equal(files, check) {
		return Snapshot{}, errors.New("source changed during capture")
	}
	return m.goGitSnapshot(ctx, db, source, files, reuse)
}

func (m *Manager) goGitUnchanged(ctx context.Context, c Checkout) (bool, error) {
	before, err := m.goGitStates(ctx, m.goGit.storage(), c.Base)
	if err != nil {
		return false, err
	}
	current, err := m.scanGoGit(ctx, c.Path, nil)
	return err == nil && maps.Equal(current, before), err
}

func (m *Manager) checkoutGoGit(ctx context.Context, c Checkout) error {
	db := m.goGit.storage()
	files, err := m.goGitStates(ctx, db, c.Base)
	if err != nil {
		return err
	}
	if err = os.Mkdir(c.Path, 0700); err != nil {
		return err
	}
	root, err := os.OpenRoot(c.Path)
	if err != nil {
		return err
	}
	defer root.Close()
	remaining := m.MaxUntrackedBytes
	for _, name := range slices.Sorted(maps.Keys(files)) {
		if err = ctx.Err(); err != nil {
			return err
		}
		state := files[name]
		data, err := readBlob(db, state)
		if err != nil {
			return fmt.Errorf("restore %s: %w", name, err)
		}
		if int64(len(data)) > min(remaining, m.MaxUntrackedFileBytes) {
			return fmt.Errorf("snapshot size limit exceeded at %s", name)
		}
		remaining -= int64(len(data))
		if err = writeGoGitFile(root, filepath.FromSlash(name), data, state); err != nil {
			return err
		}
	}
	return nil
}

func writeGoGitFile(root *os.Root, name string, data []byte, state PathState) error {
	if err := root.MkdirAll(filepath.Dir(name), 0700); err != nil {
		return err
	}
	perm := os.FileMode(0600)
	if state.Mode == "100755" {
		perm = 0700
	}
	f, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if err = errors.Join(err, f.Close()); err != nil {
		_ = root.Remove(name)
	}
	return err
}

func (m *Manager) cleanupGoGit(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	unlock, err := m.lockCreates(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	if count, err := m.countCheckouts(); err != nil {
		return err
	} else if count != 0 {
		return errors.New("release private checkouts before retiring their snapshots")
	}
	entries, err := os.ReadDir(m.Directory)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		id, ok := strings.CutPrefix(entry.Name(), "snapshot-")
		if !ok || !strings.HasSuffix(id, ".json") || !isCheckoutID(strings.TrimSuffix(id, ".json")) {
			continue
		}
		if err = removeIfPresent(filepath.Join(m.Directory, entry.Name())); err != nil {
			return err
		}
	}
	// All objects live under this runtime. The source repository is untouched.
	if err = os.RemoveAll(filepath.Join(m.goGit.dir, "objects")); err != nil {
		return err
	}
	return m.goGit.storage().Init()
}

// A combined candidate can exceed the budget even when each input fit.
func (m *Manager) checkGoGitLimits(ctx context.Context, db *filesystem.Storage, files map[string]PathState) error {
	// In go-git v5.19.5 EncodedObjectSize leaves the loose file open.
	// EncodedObject closes it. A one-byte threshold reads just the header
	// for larger blobs, keeping the size check independent of blob size.
	headers := filesystem.NewStorageWithOptions(db.Filesystem(), cache.NewObjectLRU(0), filesystem.Options{LargeObjectThreshold: 1})
	defer headers.Close()
	remaining := m.MaxUntrackedBytes
	for name, file := range files {
		if err := ctx.Err(); err != nil {
			return err
		}
		obj, err := headers.EncodedObject(plumbing.BlobObject, plumbing.NewHash(file.Object))
		if err != nil {
			return fmt.Errorf("read size of %s: %w", name, err)
		}
		size := obj.Size()
		if size < 0 || size > min(m.MaxUntrackedFileBytes, remaining) {
			return fmt.Errorf("snapshot size limit exceeded at %s", name)
		}
		remaining -= size
	}
	return nil
}
