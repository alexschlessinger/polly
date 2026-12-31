package worktree

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/go-git/go-billy/v5/osfs"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/cache"
	"github.com/go-git/go-git/v5/plumbing/filemode"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/storage/filesystem"

	"github.com/alexschlessinger/pollytool/internal/ids"
	"github.com/alexschlessinger/pollytool/internal/scratch"
	"github.com/alexschlessinger/pollytool/tools/sandbox"
)

// NewGoGit opens a private object store for a host-managed draft. It needs
// neither a Git executable nor an administrative tool registry. Checkouts
// contain only regular files. No repository configuration, ignore files,
// hooks, filters, index, or references from the host project are consulted.
// Hosts must supply their own scoped tools and a dedicated runtime directory.
func NewGoGit(ctx context.Context, c Config) (*Manager, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if c.Root == "" || c.Directory == "" {
		return nil, errors.New("Go Git requires explicit source and runtime directories")
	}
	if c.Registry != nil {
		return nil, errors.New("Go Git does not use a native administrative registry")
	}
	root, err := filepath.Abs(c.Root)
	if err != nil {
		return nil, err
	}
	c.Root, err = filepath.EvalSymlinks(root)
	if err != nil {
		return nil, err
	}
	if err = sandbox.CheckWorkspaceRoot(c.Root); err != nil {
		return nil, err
	}
	m, err := newManager(c)
	if err != nil {
		return nil, err
	}
	if sandbox.PathWithin(c.Root, m.Directory) {
		return nil, errors.New("private Git runtime must not contain the source")
	}
	unlock, err := m.lockCreates(ctx)
	if err != nil {
		return nil, err
	}
	defer unlock()
	g := &goGitStore{dir: filepath.Join(m.Directory, goGitDirectory)}
	if err = g.open(m); err != nil {
		return nil, fmt.Errorf("open private Git storage: %w", err)
	}
	m.goGit = g
	scratch.Sweep()
	m.reclaimDirectory(ctx)
	return m, nil
}

const goGitDirectory = "go-git"

// The host owns this storage. Only the manager sees it. Handles are local
// to an operation so go-git's mutable pack indexes are never shared.
type goGitStore struct{ dir, id string }

// PrivateStoreID identifies a host-managed workspace's private Git store.
// Native checkouts route through their repository and return an empty ID.
func (m *Manager) PrivateStoreID() string {
	if m.goGit == nil {
		return ""
	}
	return m.goGit.id
}

func (g *goGitStore) storage() *filesystem.Storage {
	return filesystem.NewStorage(osfs.New(g.dir), cache.NewObjectLRU(0))
}

func (g *goGitStore) open(m *Manager) error {
	info, err := os.Lstat(g.dir)
	if errors.Is(err, os.ErrNotExist) {
		entries, err := os.ReadDir(m.Directory)
		if err != nil {
			return err
		}
		for _, e := range entries {
			name := e.Name()
			if isCheckoutToken(name) || isLegacySlotName(name) || strings.HasPrefix(name, "snapshot-") {
				return errors.New("runtime already contains native worktrees or snapshots")
			}
		}
		temp, err := os.MkdirTemp(m.Directory, ".go-git-")
		if err != nil {
			return err
		}
		defer os.RemoveAll(temp)
		if err = os.WriteFile(filepath.Join(temp, "source"), []byte(ids.New()+"\n"+m.Root), 0600); err != nil {
			return err
		}
		if err = os.Rename(temp, g.dir); err != nil {
			return err
		}
	} else if err != nil {
		return err
	} else if !info.IsDir() {
		return errors.New("invalid private Git directory")
	}
	source, err := os.ReadFile(filepath.Join(g.dir, "source"))
	if err != nil {
		return err
	}
	id, root, ok := strings.Cut(string(source), "\n")
	if !ok || !isCheckoutID(id) || root != m.Root {
		return errors.New("private Git storage belongs to another source")
	}
	g.id = id
	return g.storage().Init()
}

func storeObject(db *filesystem.Storage, obj plumbing.EncodedObject) (plumbing.Hash, error) {
	h := obj.Hash()
	if err := db.HasEncodedObject(h); err == nil {
		return h, nil
	} else if !errors.Is(err, plumbing.ErrObjectNotFound) {
		return plumbing.ZeroHash, err
	}
	return db.SetEncodedObject(obj)
}

func storeBlob(db *filesystem.Storage, data []byte) (string, error) {
	obj := new(plumbing.MemoryObject)
	obj.SetType(plumbing.BlobObject)
	if _, err := obj.Write(data); err != nil {
		return "", err
	}
	h, err := storeObject(db, obj)
	return h.String(), err
}

func readBlob(db *filesystem.Storage, state PathState) ([]byte, error) {
	h := plumbing.NewHash(state.Object)
	obj, err := db.EncodedObject(plumbing.BlobObject, h)
	if err != nil {
		return nil, err
	}
	if obj.Hash() != h {
		return nil, errors.New("private Git blob content changed")
	}
	r, err := obj.Reader()
	if err != nil {
		return nil, err
	}
	defer r.Close()
	return io.ReadAll(r)
}

// writeTree constructs trees bottom-up from slash-separated file names.
// file/directory collisions are handled by the merge before this point.
func writeTree(ctx context.Context, db *filesystem.Storage, files map[string]PathState) (plumbing.Hash, error) {
	dirs := map[string]*object.Tree{".": {}}
	var order []string
	for name, state := range files {
		dir := path.Dir(name)
		for p := dir; dirs[p] == nil; p = path.Dir(p) {
			if files[p].Exists {
				return plumbing.ZeroHash, fmt.Errorf("file and directory at %s", p)
			}
			dirs[p] = new(object.Tree)
			order = append(order, p)
		}
		mode := filemode.Regular
		if state.Mode == "100755" {
			mode = filemode.Executable
		}
		dirs[dir].Entries = append(dirs[dir].Entries, object.TreeEntry{Name: path.Base(name), Mode: mode, Hash: plumbing.NewHash(state.Object)})
	}
	sort.Sort(sort.Reverse(sort.StringSlice(order)))
	for _, name := range append(order, ".") {
		if err := ctx.Err(); err != nil {
			return plumbing.ZeroHash, err
		}
		tree := dirs[name]
		sort.Sort(object.TreeEntrySorter(tree.Entries))
		obj := new(plumbing.MemoryObject)
		if err := tree.Encode(obj); err != nil {
			return plumbing.ZeroHash, err
		}
		hash, err := storeObject(db, obj)
		if err != nil {
			return plumbing.ZeroHash, err
		}
		if name == "." {
			return hash, nil
		}
		parent := dirs[path.Dir(name)]
		parent.Entries = append(parent.Entries, object.TreeEntry{Name: path.Base(name), Mode: filemode.Dir, Hash: hash})
	}
	return plumbing.ZeroHash, errors.New("missing root tree")
}

func (m *Manager) goGitSnapshot(ctx context.Context, db *filesystem.Storage, source string, files map[string]PathState, reuse Snapshot) (Snapshot, error) {
	tree, err := writeTree(ctx, db, files)
	if err != nil {
		return Snapshot{}, err
	}
	if reuse.Tree == tree.String() {
		if err = m.validateGoGitSnapshot(db, reuse); err != nil {
			return Snapshot{}, err
		}
		return reuse, nil
	}
	s := Snapshot{ID: ids.New(), Tree: tree.String(), Source: source, StoreID: m.goGit.id}
	sig := object.Signature{Name: "Polly", Email: "polly@localhost", When: time.Now().UTC()}
	commit := object.Commit{TreeHash: tree, Author: sig, Committer: sig, Message: "polly immutable snapshot\n"}
	obj := new(plumbing.MemoryObject)
	if err := commit.Encode(obj); err != nil {
		return Snapshot{}, err
	}
	hash, err := storeObject(db, obj)
	if err != nil {
		return Snapshot{}, err
	}
	s.Commit = hash.String()
	if err = m.manifest("snapshot-"+s.ID, s); err != nil {
		return Snapshot{}, err
	}
	return s, nil
}

func (m *Manager) validateGoGitSnapshot(db *filesystem.Storage, s Snapshot) error {
	if s.StoreID != m.goGit.id || !isCheckoutID(s.ID) || !plumbing.IsHash(s.Commit) || !plumbing.IsHash(s.Tree) {
		return errors.New("invalid private Git snapshot")
	}
	data, err := os.ReadFile(filepath.Join(m.Directory, "snapshot-"+s.ID+".json"))
	if err != nil {
		return err
	}
	var saved Snapshot
	if err = json.Unmarshal(data, &saved); err != nil {
		return err
	}
	if saved != s {
		return errors.New("snapshot does not match its private manifest")
	}
	commit, err := object.GetCommit(db, plumbing.NewHash(s.Commit))
	if err != nil {
		return err
	}
	if commit.Hash.String() != s.Commit || commit.TreeHash.String() != s.Tree {
		return errors.New("snapshot tree no longer matches its commit")
	}
	return nil
}

// A missing subtree is an error, never a partial list of files.
func (m *Manager) goGitStates(ctx context.Context, db *filesystem.Storage, s Snapshot) (map[string]PathState, error) {
	if err := m.validateGoGitSnapshot(db, s); err != nil {
		return nil, err
	}
	files := map[string]PathState{}
	var walk func(string, plumbing.Hash) error
	walk = func(prefix string, hash plumbing.Hash) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		tree, err := object.GetTree(db, hash)
		if err != nil {
			return err
		}
		if tree.Hash != hash {
			return errors.New("private Git tree content changed")
		}
		for _, entry := range tree.Entries {
			name := prefix + entry.Name
			if strings.Contains(entry.Name, "/") || !validGoGitPath(name) || m.privateSourcePath(name) {
				return fmt.Errorf("invalid or private snapshot path %q", name)
			}
			switch entry.Mode {
			case filemode.Dir:
				if err := walk(name+"/", entry.Hash); err != nil {
					return err
				}
			case filemode.Regular, filemode.Executable:
				files[name] = PathState{Exists: true, Kind: "file", Mode: fmt.Sprintf("%o", entry.Mode), Object: entry.Hash.String()}
			default:
				return fmt.Errorf("unsupported snapshot mode for %s", name)
			}
		}
		return nil
	}
	if err := walk("", plumbing.NewHash(s.Tree)); err != nil {
		return nil, err
	}
	return files, nil
}

func validGoGitPath(name string) bool {
	if !fs.ValidPath(name) || name == "." || !utf8.ValidString(name) || strings.ContainsAny(name, "\\:\x00") || !filepath.IsLocal(filepath.FromSlash(name)) {
		return false
	}
	for part := range strings.SplitSeq(name, "/") {
		if strings.EqualFold(part, ".git") {
			return false
		}
	}
	return true
}
