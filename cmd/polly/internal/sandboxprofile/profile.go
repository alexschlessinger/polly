package sandboxprofile

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/alexschlessinger/pollytool/internal/envstorage"
	"github.com/alexschlessinger/pollytool/internal/safefile"
	"github.com/alexschlessinger/pollytool/tools/sandbox"
)

// A workspace sandbox profile holds the user's standing sandbox exceptions
// for one workspace: a repository with every worktree and subdirectory of
// it, or a directory outside Git. It lives outside the repository, at
// ~/.pollytool/workspaces/<key>/sandbox.json, where no sandboxed command can
// reach it, and only /sandbox and the user's own editor write it. At every
// start polly reads it, judges each item again, and applies the items that
// pass as the workspace-profile sandbox layer.
const (
	LayerName     = "workspace-profile"
	Version       = 2
	MaxSize       = 256 << 10
	ConfigDirName = ".pollytool"
)

// The item kinds a profile holds, all generic: polly knows the mechanisms,
// never an ecosystem.
const (
	KindRead    = "read"
	KindWrite   = "write"
	KindEnv     = "env"
	KindPassEnv = "passenv"
)

// The placeholders an env item's value starts with: the working directory
// polly runs in, and the workspace's own cache/state/config directories.
const (
	WorkspaceVar = "@workspace"
	CacheVar     = "@cache"
	StateVar     = "@state"
	ConfigVar    = "@config"
)

// Profile is the profile file's content.
type Profile struct {
	Version int `json:"version"`
	// Workspace names the directory the key hashes, the repository's common
	// Git directory or the working directory outside Git, for the reader.
	Workspace             string          `json:"workspace"`
	Items                 []Item          `json:"items"`
	Storage               envstorage.Spec `json:"storage,omitempty"`
	ConfigurationCheckout string          `json:"configuration_checkout,omitempty"`
}

// Item is one exception. Read and write items name a Path, an env item a
// Name and a Value starting with @workspace or @cache, and a passenv item
// the Name of a variable the sandbox otherwise strips.
type Item struct {
	Kind      string `json:"kind"`
	Path      string `json:"path,omitempty"`
	Name      string `json:"name,omitempty"`
	Value     string `json:"value,omitempty"`
	Automatic bool   `json:"automatic,omitempty"`
	Managed   bool   `json:"managed,omitempty"`
	// Members lets a passenv item reach swarm members too; every other kind
	// reaches them always.
	Members bool `json:"members,omitempty"`
	// Credential records that the item was allowed as a credential: a read
	// at or inside a masked credential path, or a passenv item. An item that
	// exposes a credential without it does not apply, so a directory a
	// sandboxed command later swaps for a link to a credential never
	// becomes one.
	Credential bool `json:"credential,omitempty"`
	// Origin is the workspace's origin remote when a credential item was
	// allowed, empty when it had none; the item applies only while the
	// origin is the same, so a different repository cloned to the same path
	// does not inherit a credential.
	Origin string `json:"origin,omitempty"`
}

// String spells the item the way /sandbox allow takes it.
func (item Item) String() string {
	switch item.Kind {
	case KindRead, KindWrite:
		return item.Kind + " " + item.Path
	case KindEnv:
		return item.Kind + " " + item.Name + "=" + item.Value
	case KindPassEnv:
		if item.Members {
			return item.Kind + " " + item.Name + " --members"
		}
		return item.Kind + " " + item.Name
	}
	return item.Kind
}

// IsManaged reports whether the item is managed by automatic environment storage.
func (item Item) IsManaged() bool {
	return item.Automatic || item.Managed || strings.HasPrefix(item.Value, StateVar+"/") || strings.HasPrefix(item.Value, ConfigVar+"/")
}

// SameItem reports whether two items grant the same thing, so allowing one
// again replaces the other: the same path for read and write, the same
// variable for env and passenv.
func SameItem(a, b Item) bool {
	if a.Kind != b.Kind {
		return false
	}
	switch a.Kind {
	case KindRead, KindWrite:
		return filepath.Clean(ExpandHome(a.Path)) == filepath.Clean(ExpandHome(b.Path))
	}
	return a.Name == b.Name
}

// Workspace identifies the workspace a profile belongs to and where its files live.
type Workspace struct {
	// Dir is the canonical working directory, what @workspace names.
	Dir string
	// CommonDir is the repository's canonical common Git directory, empty
	// outside Git; GitEntry is the .git entry of the checkout holding Dir.
	CommonDir, GitEntry string
	// Origin is the URL of the repository's origin remote, empty when none.
	Origin string
	Key    string
	// Profile is the profile file, Cache the workspace's cache directory,
	// what @cache names.
	Profile, Cache    string
	ManagedCache      string
	CheckoutKey, Data string
	Storage           envstorage.Spec
}

// Name is what a profile's workspace field records: the repository's common
// Git directory, or the working directory outside Git.
func (ws Workspace) Name() string {
	if ws.CommonDir != "" {
		return ws.CommonDir
	}
	return ws.Dir
}

// StorageRoots returns the managed storage roots for this workspace checkout.
func (ws Workspace) StorageRoots() envstorage.Roots {
	cache := ws.ManagedCacheRoot()
	return envstorage.Roots{
		Cache:       filepath.Join(cache, "managed", "checkouts", ws.CheckoutKey),
		SharedCache: filepath.Join(cache, "managed", "shared"),
		State:       filepath.Join(ws.Data, ws.CheckoutKey, "state"),
		Config:      filepath.Join(ws.Data, ws.CheckoutKey, "config"),
		Control:     filepath.Join(filepath.Dir(ws.Profile), "storage"),
	}
}

// ManagedCacheRoot returns the workspace's managed cache directory root.
func (ws Workspace) ManagedCacheRoot() string {
	if ws.ManagedCache != "" {
		return ws.ManagedCache
	}
	return ws.Cache
}

// ResolveWorkspace identifies the workspace dir belongs to. The key hashes
// the repository's common Git directory, found without running Git, so every
// worktree and subdirectory of a repository shares one profile; a directory
// outside Git is its own workspace.
func ResolveWorkspace(dir string) (Workspace, error) {
	dir, err := filepath.Abs(dir)
	if err != nil {
		return Workspace{}, err
	}
	if dir, err = filepath.EvalSymlinks(dir); err != nil {
		return Workspace{}, err
	}
	common, err := sandbox.GitCommonDir(dir)
	if err != nil {
		return Workspace{}, fmt.Errorf("find the workspace's Git directory: %w", err)
	}
	identity := "dir:" + dir
	ws := Workspace{Dir: dir, CommonDir: common}
	if common != "" {
		identity = "gitdir:" + common
		ws.GitEntry = gitEntryAbove(dir)
		ws.Origin = gitOriginURL(common)
	}
	sum := sha256.Sum256([]byte(identity))
	ws.Key = hex.EncodeToString(sum[:16])
	home, err := os.UserHomeDir()
	if err != nil {
		return Workspace{}, fmt.Errorf("resolve home directory: %w", err)
	}
	ws.Profile = filepath.Join(home, ConfigDirName, "workspaces", ws.Key, "sandbox.json")
	cache, err := PollyCacheDir()
	if err != nil {
		return Workspace{}, err
	}
	ws.Cache = CanonicalPath(filepath.Join(cache, "ws", ws.Key))
	managedCache, err := envstorage.CacheRoot()
	if err != nil {
		return Workspace{}, err
	}
	// Legacy redirects keep their existing canonical spelling. Managed
	// storage never follows a replacement below the platform cache base.
	ws.ManagedCache = filepath.Join(managedCache, ws.Key)
	checkout := dir
	if ws.GitEntry != "" {
		checkout = filepath.Dir(ws.GitEntry)
	}
	ws.CheckoutKey = envstorage.CheckoutKey(checkout)
	data, err := envstorage.DataRoot()
	if err != nil {
		return Workspace{}, err
	}
	ws.Data = filepath.Join(data, ws.Key)
	return ws, nil
}

// gitEntryAbove returns the .git entry of the checkout holding dir, or ""
// when there is none.
func gitEntryAbove(dir string) string {
	for path := dir; ; path = filepath.Dir(path) {
		entry := filepath.Join(path, ".git")
		if _, err := os.Lstat(entry); err == nil {
			return entry
		}
		if filepath.Dir(path) == path {
			return ""
		}
	}
}

// gitOriginURL returns the url of the origin remote in a repository's config
// file, read without running Git, or "" when there is none. Includes are not
// followed: the value only tells one repository from another.
func gitOriginURL(commonDir string) string {
	f, err := os.Open(filepath.Join(commonDir, "config"))
	if err != nil {
		return ""
	}
	defer f.Close()
	origin := false
	scanner := bufio.NewScanner(io.LimitReader(f, 1<<20))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if strings.HasPrefix(line, "[") {
			header, _, _ := strings.Cut(strings.TrimPrefix(line, "["), "]")
			name, sub, _ := strings.Cut(strings.TrimSpace(header), " ")
			origin = strings.EqualFold(name, "remote") && strings.TrimSpace(sub) == `"origin"`
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if origin && ok && strings.EqualFold(strings.TrimSpace(key), "url") {
			return strings.Trim(strings.TrimSpace(value), `"`)
		}
	}
	return ""
}

// PollyCacheDir is polly's directory in the user cache: $XDG_CACHE_HOME, or
// the platform's cache directory, then pollytool.
func PollyCacheDir() (string, error) {
	base := strings.TrimSpace(os.Getenv("XDG_CACHE_HOME"))
	if base == "" {
		var err error
		if base, err = os.UserCacheDir(); err != nil {
			return "", err
		}
	}
	return filepath.Join(base, "pollytool"), nil
}

// CanonicalPath resolves the symlinks in the existing part of path, so a path
// compares to the canonical routes the sandbox freezes.
func CanonicalPath(path string) string {
	path = filepath.Clean(path)
	if real, err := filepath.EvalSymlinks(path); err == nil {
		return filepath.Clean(real)
	}
	if real, err := sandbox.ResolveExistingPathPrefix(path); err == nil {
		return filepath.Clean(real)
	}
	return path
}

// ExpandHome expands a leading ~ to the home directory.
func ExpandHome(path string) string {
	if path != "~" && !strings.HasPrefix(path, "~/") {
		return path
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return path
	}
	return filepath.Join(home, strings.TrimPrefix(path, "~"))
}

// HomeRelativePath spells a path under the home directory with a leading ~.
func HomeRelativePath(path string) string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return path
	}
	homes := []string{filepath.Clean(home)}
	if real, err := filepath.EvalSymlinks(home); err == nil && filepath.Clean(real) != homes[0] {
		homes = append(homes, filepath.Clean(real))
	}
	for _, home := range homes {
		if rel, err := filepath.Rel(home, path); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			if rel == "." {
				return "~"
			}
			return filepath.Join("~", rel)
		}
	}
	return path
}

// Read reads a profile file. A missing file is an empty profile. The file
// must be a regular file, never a symlink, owned by the user and writable by
// no one else, and at most MaxSize; its directory must be the user's own too.
// Unknown fields and other versions are refused, so a profile a later polly
// wrote never half-applies.
func Read(path string) (Profile, error) {
	empty := Profile{Version: Version}
	dirInfo, err := os.Lstat(filepath.Dir(path))
	if errors.Is(err, fs.ErrNotExist) {
		return empty, nil
	}
	if err != nil {
		return Profile{}, err
	}
	if !dirInfo.IsDir() {
		return Profile{}, fmt.Errorf("%s is not a directory", filepath.Dir(path))
	}
	if err := ownedByUserAlone(dirInfo); err != nil {
		return Profile{}, fmt.Errorf("%s %w", filepath.Dir(path), err)
	}
	f, err := safefile.OpenRegular(path, os.O_RDONLY, 0)
	if errors.Is(err, fs.ErrNotExist) {
		return empty, nil
	}
	if err != nil {
		return Profile{}, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return Profile{}, err
	}
	if err := ownedByUserAlone(info); err != nil {
		return Profile{}, fmt.Errorf("%s %w", path, err)
	}
	if info.Size() > MaxSize {
		return Profile{}, fmt.Errorf("%s is larger than %d KiB", path, MaxSize>>10)
	}
	data, err := io.ReadAll(io.LimitReader(f, MaxSize+1))
	if err != nil {
		return Profile{}, err
	}
	if len(data) > MaxSize {
		return Profile{}, fmt.Errorf("%s is larger than %d KiB", path, MaxSize>>10)
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var profile Profile
	if err := dec.Decode(&profile); err != nil {
		return Profile{}, fmt.Errorf("parse %s: %w", path, err)
	}
	if dec.More() {
		return Profile{}, fmt.Errorf("parse %s: data after the profile", path)
	}
	if profile.Version != 1 && profile.Version != Version {
		return Profile{}, fmt.Errorf("%s has version %d; this polly reads version %d", path, profile.Version, Version)
	}
	if profile.Version == 1 && (len(profile.Storage.Allocations) != 0 || len(profile.Storage.Links) != 0 || profile.ConfigurationCheckout != "") {
		return Profile{}, errors.New("version 1 profiles cannot contain managed storage")
	}
	for _, item := range profile.Items {
		if profile.Version == 1 && (item.Automatic || item.Managed) {
			return Profile{}, errors.New("version 1 profiles cannot contain managed bindings")
		}
		if (item.Automatic || item.Managed) && item.Kind != KindEnv {
			return Profile{}, errors.New("only environment bindings can be managed")
		}
	}
	if err := profile.Storage.Validate(); err != nil {
		return Profile{}, err
	}
	if profile.ConfigurationCheckout != "" {
		if raw, err := hex.DecodeString(profile.ConfigurationCheckout); err != nil || len(raw) != 16 {
			return Profile{}, errors.New("invalid configuration checkout identity")
		}
	}
	return profile, nil
}

// Write replaces the profile file atomically, creating its directory 0700 and
// the file 0600. A profile with no items and no storage allocations removes
// the file.
func Write(path string, profile Profile) error {
	if len(profile.Items) == 0 && len(profile.Storage.Allocations) == 0 {
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		_ = os.Remove(filepath.Dir(path))
		return nil
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("%s is not a directory", dir)
	}
	if err := ownedByUserAlone(info); err != nil {
		return fmt.Errorf("%s %w", dir, err)
	}
	profile.Version = Version
	data, err := json.MarshalIndent(profile, "", "  ")
	if err != nil {
		return err
	}
	if len(data)+1 > MaxSize {
		return errors.New("sandbox profile exceeds 256 KiB")
	}
	tmp, err := os.CreateTemp(dir, ".sandbox-*.json")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(append(data, '\n')); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// ErrUsage reports that the arguments passed to ParseItem do not match a
// recognized profile item kind or arity.
var ErrUsage = errors.New("invalid sandbox profile item")

// ParseItem reads one item as /sandbox allow or sandbox_propose spells it. A
// path is taken from the working directory with ~ expanded and must exist; the
// home directory is spelled ~ in the profile. An env value that names a path
// inside the workspace or its cache directory is stored as @workspace or @cache.
func ParseItem(ws Workspace, args []string) (Item, error) {
	if len(args) < 2 {
		return Item{}, ErrUsage
	}
	kind, rest := args[0], strings.Join(args[1:], " ")
	switch kind {
	case KindRead, KindWrite:
		path := ExpandHome(rest)
		if !filepath.IsAbs(path) {
			path = filepath.Join(ws.Dir, path)
		}
		path = filepath.Clean(path)
		if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
			return Item{}, fmt.Errorf("%s does not exist", HomeRelativePath(path))
		} else if err != nil {
			return Item{}, err
		}
		return Item{Kind: kind, Path: HomeRelativePath(path)}, nil
	case KindEnv:
		name, value, ok := strings.Cut(rest, "=")
		if !ok || name == "" || value == "" {
			return Item{}, errors.New("usage: /sandbox allow env NAME=VALUE, with a VALUE under @workspace, @cache, @state or @config")
		}
		value = profileEnvValue(ws, value)
		_, _, managedErr := ws.Storage.Active().Lookup(value)
		return Item{Kind: kind, Name: name, Value: value, Managed: managedErr == nil}, nil
	case KindPassEnv:
		names := slices.DeleteFunc(slices.Clone(args[1:]), func(arg string) bool { return arg == "--members" })
		if len(names) != 1 {
			return Item{}, errors.New("usage: /sandbox allow passenv NAME [--members]")
		}
		return Item{Kind: kind, Name: names[0], Members: len(names) < len(args)-1}, nil
	}
	return Item{}, ErrUsage
}

// profileEnvValue spells an env value the way the profile stores it: a path
// inside the workspace's cache directory or the workspace from @cache or
// @workspace, anything else as given for the judge to refuse.
func profileEnvValue(ws Workspace, value string) string {
	if strings.HasPrefix(value, "@") {
		return value
	}
	path := ExpandHome(value)
	if !filepath.IsAbs(path) {
		path = filepath.Join(ws.Dir, path)
	}
	for _, root := range []struct{ name, path string }{{CacheVar, ws.Cache}, {WorkspaceVar, ws.Dir}} {
		for _, spelling := range PathSpellings(path) {
			if !sandbox.PathWithin(spelling, root.path) {
				continue
			}
			rel, _ := filepath.Rel(root.path, spelling)
			if rel == "." {
				return root.name
			}
			return root.name + "/" + filepath.ToSlash(rel)
		}
	}
	return value
}
