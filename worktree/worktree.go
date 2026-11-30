// Package worktree captures dirty Git checkouts and prepares isolated changes.
// Members edit files; only this runtime performs repository Git writes.
package worktree

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/alexschlessinger/pollytool/internal/ids"
	"github.com/alexschlessinger/pollytool/internal/scratch"
	"github.com/alexschlessinger/pollytool/tools"
	"github.com/alexschlessinger/pollytool/tools/sandbox"
)

type Snapshot struct {
	ID     string `json:"id"`
	Commit string `json:"commit"`
	Tree   string `json:"tree"`
	Source string `json:"source"`
}
type Checkout struct {
	ID      string   `json:"id"`
	Path    string   `json:"path"`
	Base    Snapshot `json:"base"`
	Scratch string   `json:"scratch,omitempty"` // retained across scratch-root changes
}

// ScratchDir is the checkout's private scratch directory: a directory named
// for the slot inside the runtime scratch root, which the sandbox keeps
// private so only the owner's policy grants it. It sits outside the private
// home so that every ancestor of it stays openable, which a tool that walks a
// path one component at a time requires. Previews get one too; it is removed
// with the slot.
func (c Checkout) ScratchDir() string {
	if c.Scratch != "" {
		return c.Scratch
	}
	return scratch.DirFor(filepath.Dir(c.Path))
}

// SlotPaths names the checkout slots a manager over directory allocates, in
// order. The fixed names make claims and stale reclaim deterministic; they
// are not a policy input. A non-positive max selects the default of 512.
func SlotPaths(directory string, max int) []string {
	if max <= 0 {
		max = 512
	}
	slots := make([]string, max)
	for n := range slots {
		slots[n] = filepath.Join(directory, fmt.Sprintf("slot-%04d", n))
	}
	return slots
}

type Preview struct {
	ID        string   `json:"id"`
	Parent    Snapshot `json:"parent"`
	Candidate Snapshot `json:"candidate"`
	Merged    Snapshot `json:"merged"`
	Checkout  Checkout `json:"checkout"`
	Conflicts string   `json:"conflicts,omitempty"`
}
type Config struct {
	Root, Directory                          string
	Registry                                 *tools.ToolRegistry
	MaxUntrackedFileBytes, MaxUntrackedBytes int64
	// PrivatePaths are runtime-owned files/directories excluded before Git
	// reads snapshot content. Paths inside Root are excluded in every copy.
	// Relative paths are resolved against Root.
	PrivatePaths []string
	// MaxWorktrees bounds the checkout slots the manager allocates and
	// reclaims. Member policies hide the whole runtime directory, so the
	// count does not affect isolation.
	MaxWorktrees int
}
type Manager struct {
	Config
	gitRunner
	GitDir string
	Slots  []string
	// mu fences whole-runtime ref retirement against every in-flight operation.
	// Ordinary operations share it; none upgrades it while holding a reservation.
	mu sync.RWMutex
	// Lock order: mu, source reservation, admin. Slot hints never hold a lock
	// while waiting for a source. Git worktree add/remove/prune share admin;
	// independent indexes and object writes do not. Ref pinning has a separate
	// narrow lock: even unique refs can share storage (for example reftable).
	admin  sync.Mutex
	refsMu sync.Mutex
	// applyMu is a leaf: rewrites of one apply manifest share a temporary name.
	applyMu   sync.Mutex
	sourcesMu sync.Mutex
	sources   map[string]*sourceReservation
	nextSlot  atomic.Uint32 // where create starts probing, modulo len(Slots)
	// userConfigPaths are the user's Git configuration sources and the pinned
	// ignore and attribute files, granted read-only to every sandbox that runs
	// Git for this repository inside the private home directory.
	userConfigPaths []string
	privatePaths    []string // frozen repository-relative exclusions
}

type sourceReservation struct {
	ready chan struct{}
	users int
}

// reserveSource coordinates operations on the manager's fixed root/slot paths.
// Callers accepting arbitrary aliases use reserveSourcePath and execute against
// its returned identity, never re-resolving an alias after a reservation wait.
func (m *Manager) reserveSource(ctx context.Context, path string) (func(), error) {
	_, unlock, err := m.reserveSourcePath(ctx, path)
	return unlock, err
}

// sourceKey is the canonical identity a path is reserved under.
func sourceKey(path string) (string, error) {
	key, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	if real, err := filepath.EvalSymlinks(key); err == nil {
		key = real
	} else if real, err := filepath.EvalSymlinks(filepath.Dir(key)); err == nil {
		key = filepath.Join(real, filepath.Base(key)) // an interrupted release may have no tree
	}
	return key, nil
}

// reserveSourcePath returns the canonical identity that it reserves. Entries
// live only while held or awaited, not for every historical snapshot/source.
// Canonical paths also make a source's symlink aliases share its reservation.
func (m *Manager) reserveSourcePath(ctx context.Context, path string) (string, func(), error) {
	key, err := sourceKey(path)
	if err != nil {
		return "", nil, err
	}
	m.sourcesMu.Lock()
	if m.sources == nil {
		m.sources = make(map[string]*sourceReservation)
	}
	r := m.sources[key]
	if r == nil {
		r = &sourceReservation{ready: make(chan struct{}, 1)}
		r.ready <- struct{}{}
		m.sources[key] = r
	}
	r.users++
	m.sourcesMu.Unlock()
	drop := func() {
		m.sourcesMu.Lock()
		r.users--
		if r.users == 0 {
			delete(m.sources, key)
		}
		m.sourcesMu.Unlock()
	}
	timings := timingsFrom(ctx)
	var start time.Time
	if timings != nil {
		start = time.Now()
	}
	select {
	case <-ctx.Done():
		drop()
		return "", nil, ctx.Err()
	case <-r.ready:
	}
	if timings != nil {
		timings.sourceWait.Add(int64(time.Since(start)))
	}
	unlock := func() { r.ready <- struct{}{}; drop() }
	if err := ctx.Err(); err != nil {
		unlock()
		return "", nil, err
	}
	return key, unlock, nil
}

// worktreeTimings is an opt-in, bounded observation used by controlled fixtures.
// No paths or payloads are retained and an ordinary context does not read clocks.
type worktreeTimings struct {
	managerWait, sourceWait, adminWait, refWait atomic.Int64
	gitTime, gitCalls, slotProbes               atomic.Int64
}
type worktreeTimingsKey struct{}

// timingsFrom returns the record a controlled fixture attached to ctx, or nil.
func timingsFrom(ctx context.Context) *worktreeTimings {
	timings, _ := ctx.Value(worktreeTimingsKey{}).(*worktreeTimings)
	return timings
}

func lockWorktree(ctx context.Context, lock sync.Locker, phase string) func() {
	timings := timingsFrom(ctx)
	if timings == nil {
		lock.Lock()
		return lock.Unlock
	}
	start := time.Now()
	lock.Lock()
	elapsed := int64(time.Since(start))
	switch phase {
	case "manager":
		timings.managerWait.Add(elapsed)
	case "refs":
		timings.refWait.Add(elapsed)
	case "admin":
		timings.adminWait.Add(elapsed)
	}
	return lock.Unlock
}

// gitRunner runs the trusted Git executable under the runtime's sandbox
// posture. The worktree manager and the change tracker share it.
type gitRunner struct {
	Git     string
	sandbox sandbox.Sandbox
	// userConfig pins the user's global ignore and attribute files for the
	// isolated commands, which otherwise see no global configuration.
	userConfig []string
}

// staleClaim is how long a slot claim without a checkout manifest is trusted
// to be a create still in progress in another runtime before New reclaims it.
const staleClaim = time.Hour

// ErrNotRepository permits a host to offer live, read-only research outside Git.
// Broken repositories and sandbox failures never return this sentinel.
var ErrNotRepository = errors.New("isolated editing requires a Git checkout")

func New(ctx context.Context, c Config) (*Manager, error) {
	if c.Registry == nil {
		return nil, errors.New("worktree registry is required")
	}
	root, err := filepath.Abs(c.Root)
	if err != nil {
		return nil, err
	}
	root, err = filepath.EvalSymlinks(root)
	if err != nil {
		return nil, err
	}
	c.Root = root
	// Distinguish a live research directory outside Git from a broken or
	// inaccessible repository. Only the former permits read-only fallback.
	for path := root; ; path = filepath.Dir(path) {
		_, err := os.Lstat(filepath.Join(path, ".git"))
		if err == nil {
			if path != root {
				return nil, fmt.Errorf("source must be a checkout root; Git root is %s", path)
			}
			break
		}
		if !os.IsNotExist(err) {
			return nil, err
		}
		if filepath.Dir(path) == path {
			return nil, ErrNotRepository
		}
	}
	directory, err := filepath.Abs(c.Directory)
	if err != nil {
		return nil, err
	}
	if sandbox.PathWithin(directory, root) {
		return nil, errors.New("runtime worktree directory must be outside source checkout")
	}
	if err := os.MkdirAll(directory, 0700); err != nil {
		return nil, err
	}
	c.Directory, err = filepath.EvalSymlinks(directory)
	if err != nil {
		return nil, err
	}
	if c.MaxUntrackedFileBytes <= 0 {
		c.MaxUntrackedFileBytes = defaultMaxUntrackedFileBytes
	}
	if c.MaxUntrackedBytes <= 0 {
		c.MaxUntrackedBytes = defaultMaxUntrackedBytes
	}
	git, err := sandbox.TrustedGitExecutable([]string{c.Directory})
	if err != nil {
		return nil, err
	}
	privatePaths, err := snapshotPrivatePaths(root, c.PrivatePaths)
	if err != nil {
		return nil, err
	}
	m := &Manager{Config: c, gitRunner: gitRunner{Git: git}, privatePaths: privatePaths}
	// Resolve Git metadata read-only before granting runtime administrative
	// writes. Member sandboxes are constructed separately and deny these paths.
	cfg, _, err := c.Registry.BaseSandboxPolicy()
	if err != nil {
		return nil, err
	}
	m.userConfigPaths = sandbox.GitUserConfigPaths()
	cfg.ReadPaths = append(cfg.ReadPaths, m.userConfigPaths...)
	cfg.WritablePaths = []string{c.Directory}
	cfg, err = sandbox.RuntimeGitReadConfig(cfg, c.Root)
	if err != nil {
		return nil, err
	}
	if err := m.useSandbox(c.Registry, cfg); err != nil {
		return nil, err
	}
	if !c.Registry.HasSandbox() && !c.Registry.UnsafeNoSandbox() {
		return nil, errors.New("editing requires a process sandbox or explicit unsafe acknowledgement")
	}
	version, err := m.git(ctx, c.Root, nil, nil, "--version")
	if err != nil {
		return nil, err
	}
	if err := validateGitVersion(string(version)); err != nil {
		return nil, err
	}
	pinned := m.pinUserConfig(ctx, c.Root)
	m.userConfigPaths = append(m.userConfigPaths, pinned...)
	cfg.ReadPaths = append(cfg.ReadPaths, pinned...)
	m.GitDir, err = m.commonDir(ctx, c.Root)
	if err != nil {
		return nil, err
	}
	cfg, err = sandbox.RuntimeGitConfig(cfg, m.GitDir, c.Directory)
	if err != nil {
		return nil, fmt.Errorf("prepare runtime Git administration: %w", err)
	}
	if err := m.useSandbox(c.Registry, cfg); err != nil {
		return nil, err
	}
	// Scratch lives outside the runtime directory, so a runtime area removed
	// wholesale leaves its scratches with nothing else to find them by.
	scratch.Sweep()
	m.Slots = SlotPaths(c.Directory, m.MaxWorktrees)
	for _, slot := range m.Slots {
		if _, err := os.Lstat(slot); err != nil {
			continue // Never claimed; nothing to reclaim.
		}
		m.reclaimStale(ctx, slot)
		if _, err := os.Stat(filepath.Join(slot, "owner")); errors.Is(err, os.ErrNotExist) {
			scratch.ReleaseSlot(slot, "")
			scratch.RemoveAll(filepath.Join(slot, "scratch")) // before the scratch root, it lived beside the tree
		}
	}
	return m, nil
}

// Untracked size limits shared by the manager and the change tracker.
const (
	defaultMaxUntrackedFileBytes = 32 << 20
	defaultMaxUntrackedBytes     = 256 << 20
)

// pinUserConfig reads the user's global ignore and attribute files as the
// user's own git resolves them and pins them for the isolated commands,
// which otherwise see no global configuration. It returns the resolved files
// so the caller can grant them to the sandbox.
func (r *gitRunner) pinUserConfig(ctx context.Context, cwd string) []string {
	var reads []string
	for _, key := range []string{"core.excludesFile", "core.attributesFile"} {
		value, _ := r.gitUser(ctx, cwd, "config", "--get", "--type=path", key)
		if path := strings.TrimSpace(string(value)); path != "" {
			r.userConfig = append(r.userConfig, "-c", key+"="+path)
			if real, err := filepath.EvalSymlinks(path); err == nil {
				reads = append(reads, real)
			}
		}
	}
	return reads
}

// commonDir resolves the repository's common Git directory for the checkout
// at top and refuses metadata reached through symlinks, which the sandbox
// grants cannot follow reliably.
func (r *gitRunner) commonDir(ctx context.Context, top string) (string, error) {
	out, err := r.git(ctx, top, nil, nil, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return "", err
	}
	common := strings.TrimSpace(string(out))
	for _, path := range []string{filepath.Join(top, ".git"), common} {
		real, err := filepath.EvalSymlinks(path)
		if err != nil {
			return "", err
		}
		if real != path {
			return "", fmt.Errorf("%w: %s", errSymlinkedMetadata, path)
		}
	}
	return common, nil
}

var errSymlinkedMetadata = errors.New("symlinked Git metadata is unsupported")

// unsupportedSetting names the first enabled repository setting that lets
// edits hide from status and ls-files, or "" when none is set.
func (r *gitRunner) unsupportedSetting(ctx context.Context, cwd string) string {
	for _, key := range []string{"core.sparseCheckout", "core.splitIndex"} {
		out, _ := r.git(ctx, cwd, nil, nil, "config", "--bool", key)
		if strings.TrimSpace(string(out)) == "true" {
			return key
		}
	}
	return ""
}

// UserConfigPaths lists the user's Git configuration sources and the pinned
// ignore and attribute files that exist inside the home directory. Sandboxes
// that run Git against this repository grant them read-only.
func (m *Manager) UserConfigPaths() []string {
	return append([]string(nil), m.userConfigPaths...)
}

// useSandbox runs the runner's Git commands under cfg when the registry
// sandboxes processes; an unsandboxed registry runs them directly.
func (r *gitRunner) useSandbox(registry *tools.ToolRegistry, cfg sandbox.Config) error {
	if !registry.HasSandbox() {
		return nil
	}
	s, err := registry.NewSandboxDirect(cfg)
	if err != nil {
		return err
	}
	r.sandbox = s
	return nil
}

// ValidObjectID reports whether id is a full hexadecimal Git object name.
func ValidObjectID(id string) bool { return validObjectID(id) }

func validObjectID(id string) bool {
	_, err := hex.DecodeString(id)
	return err == nil && (len(id) == 40 || len(id) == 64)
}

// reclaimStale frees a slot whose claim never produced a checkout manifest:
// a create that failed or a runtime that died mid-checkout. Another live
// runtime could still be inside its create, so only old claims are reclaimed.
func (m *Manager) reclaimStale(ctx context.Context, slot string) {
	ownerPath := filepath.Join(slot, "owner")
	owner, err := os.ReadFile(ownerPath)
	if err != nil || strings.ContainsAny(string(owner), `/\`) {
		return
	}
	if _, err := os.Stat(filepath.Join(m.Directory, string(owner)+".json")); err == nil {
		return
	}
	info, err := os.Stat(ownerPath)
	if err != nil || time.Since(info.ModTime()) < staleClaim {
		return
	}
	m.releaseSlot(ctx, filepath.Join(slot, "tree"))
}

// releaseSlot returns a claimed slot after a failed or abandoned create. The
// caller guarantees no checkout manifest names the claim.
func (m *Manager) releaseSlot(ctx context.Context, tree string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	defer cancel()
	if _, err := os.Lstat(tree); err == nil {
		// worktree remove refuses trees it never finished registering.
		if _, err := m.git(ctx, m.Root, nil, nil, "worktree", "remove", "--force", tree); err != nil {
			os.RemoveAll(tree)
			m.git(ctx, m.Root, nil, nil, "worktree", "prune")
		}
	}
	if err := scratch.ReleaseSlot(filepath.Dir(tree), ""); err != nil {
		return // Keep the claim until its scratch can be safely reclaimed.
	}
	if err := scratch.RemoveAll(filepath.Join(filepath.Dir(tree), "scratch")); err != nil {
		return // A scratch from before the scratch root, kept beside the tree.
	}
	if os.Remove(filepath.Join(filepath.Dir(tree), "owner")) == nil {
		m.offerSlot(tree)
	}
}

func (m *Manager) offerSlot(tree string) {
	if n := slices.Index(m.Slots, filepath.Dir(tree)); n >= 0 {
		m.nextSlot.Store(uint32(n))
	}
}

func validateGitVersion(version string) error {
	parts := strings.Split(strings.TrimPrefix(strings.TrimSpace(version), "git version "), ".")
	if len(parts) < 2 {
		return errors.New("cannot determine Git version")
	}
	major, majorErr := strconv.Atoi(parts[0])
	minor, minorErr := strconv.Atoi(parts[1])
	if majorErr != nil || minorErr != nil {
		return errors.New("cannot determine Git version")
	}
	if major < 2 || major == 2 && minor < 40 {
		return errors.New("integration requires Git 2.40 or newer")
	}
	return nil
}

// git runs a repository command with the user's global and system
// configuration hidden, so hooks, aliases, and helpers never fire. The ignore
// and attribute files the user configured globally still apply via userConfig.
func (m *gitRunner) git(ctx context.Context, cwd string, env []string, input []byte, args ...string) ([]byte, error) {
	return m.run(ctx, cwd, env, input, true, args...)
}

// gitUser reads configuration and attributes exactly as the user's own git
// resolves them. Only queries belong here; it never writes.
func (m *gitRunner) gitUser(ctx context.Context, cwd string, args ...string) ([]byte, error) {
	return m.run(ctx, cwd, nil, nil, false, args...)
}

// gitDrainTimeout bounds how long a Git child's output pipes may stay open
// after it exits. A descendant that outlives git while holding stdout or
// stderr would otherwise block the caller forever, and every caller holds
// the manager's lock while it waits; the command fails with
// exec.ErrWaitDelay instead.
var gitDrainTimeout = 5 * time.Second

func (m *gitRunner) run(ctx context.Context, cwd string, env []string, input []byte, isolate bool, args ...string) ([]byte, error) {
	var out bytes.Buffer
	err := m.runTo(ctx, cwd, env, input, isolate, &out, args...)
	return out.Bytes(), err
}

func (m *gitRunner) runTo(ctx context.Context, cwd string, env []string, input []byte, isolate bool, out io.Writer, args ...string) error {
	if timings := timingsFrom(ctx); timings != nil {
		start := time.Now()
		defer func() {
			timings.gitCalls.Add(1)
			timings.gitTime.Add(int64(time.Since(start)))
		}()
	}
	base := []string{"-c", "core.hooksPath=/dev/null", "-c", "core.fsmonitor=false", "-c", "core.untrackedCache=false"}
	if isolate {
		base = append(base, m.userConfig...)
	}
	cmd := exec.CommandContext(ctx, m.Git, append(base, args...)...)
	cmd.Dir = cwd
	for _, entry := range os.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		userConfigKey := key == "GIT_CONFIG_GLOBAL" || key == "GIT_CONFIG_NOSYSTEM"
		if !strings.HasPrefix(key, "GIT_") || !isolate && userConfigKey {
			cmd.Env = append(cmd.Env, entry)
		}
	}
	cmd.Env = append(cmd.Env, "GIT_OPTIONAL_LOCKS=0", "GIT_NO_REPLACE_OBJECTS=1", "GIT_AUTHOR_NAME=Polly runtime", "GIT_AUTHOR_EMAIL=polly@localhost", "GIT_COMMITTER_NAME=Polly runtime", "GIT_COMMITTER_EMAIL=polly@localhost")
	if isolate {
		cmd.Env = append(cmd.Env, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null")
	}
	cmd.Env = append(cmd.Env, env...)
	cmd.Stdin = bytes.NewReader(input)
	cleanup, err := sandbox.WrapCmdManaged(m.sandbox, cmd)
	if err != nil {
		return err
	}
	defer cleanup()
	cmd.WaitDelay = gitDrainTimeout
	var stderr bytes.Buffer
	cmd.Stdout = out
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("git %s: %w: %s", args[0], err, strings.TrimSpace(stderr.String()))
	}
	return nil
}

func (m *Manager) Capture(ctx context.Context, source string) (Snapshot, error) {
	defer lockWorktree(ctx, m.mu.RLocker(), "manager")()
	source, unlock, err := m.reserveSourcePath(ctx, source)
	if err != nil {
		return Snapshot{}, err
	}
	defer unlock()
	snapshot, err := m.capture(ctx, source, Snapshot{})
	if err != nil {
		return Snapshot{}, fmt.Errorf("capture snapshot from %q: %w", source, err)
	}
	return snapshot, nil
}

// Unchanged reports whether a runtime checkout still holds exactly its base
// tree, using a few cheap Git queries instead of a full capture: HEAD must
// point at the base tree, the settings and index flags that let edits hide
// from status must be absent, and status must be empty apart from private
// paths. False never means changed; callers fall back to a capture, which
// decides.
func (m *Manager) Unchanged(ctx context.Context, c Checkout) (bool, error) {
	defer lockWorktree(ctx, m.mu.RLocker(), "manager")()
	unlock, err := m.reserveSource(ctx, c.Path)
	if err != nil {
		return false, err
	}
	defer unlock()
	if err := m.owned(c); err != nil {
		return false, err
	}
	return m.unchanged(ctx, c)
}

// owned checks the runtime's claim on a checkout slot.
func (m *Manager) owned(c Checkout) error {
	owner, readErr := os.ReadFile(filepath.Join(filepath.Dir(c.Path), "owner"))
	if c.ID == "" || !sandbox.PathWithin(c.Path, m.Directory) || readErr != nil || string(owner) != c.ID {
		return errors.New("not a runtime-owned worktree")
	}
	return nil
}

func (m *Manager) unchanged(ctx context.Context, c Checkout) (bool, error) {
	source, err := filepath.EvalSymlinks(c.Path)
	if err != nil {
		return false, err
	}
	head, err := m.git(ctx, source, nil, nil, "rev-parse", "HEAD^{tree}")
	if err != nil {
		return false, err
	}
	if strings.TrimSpace(string(head)) != c.Base.Tree || m.unsupportedSetting(ctx, source) != "" {
		return false, nil
	}
	// capture clears assume-unchanged and skip-worktree bits before adding;
	// status honors them, so any entry that is not plainly cached needs the
	// full capture.
	flags, err := m.git(ctx, source, nil, nil, "ls-files", "-v", "-z")
	if err != nil {
		return false, err
	}
	var names []byte
	for _, entry := range bytes.Split(flags, []byte{0}) {
		if len(entry) == 0 {
			continue
		}
		if entry[0] != 'H' || len(entry) < 3 {
			return false, nil
		}
		if name := entry[2:]; !m.privateSourcePath(string(name)) {
			names = append(append(names, name...), 0)
		}
	}
	untracked, err := m.git(ctx, source, nil, nil, "ls-files", "--others", "--exclude-standard", "-z")
	if err != nil {
		return false, err
	}
	for _, name := range bytes.Split(untracked, []byte{0}) {
		if len(name) > 0 && !m.privateSourcePath(string(name)) {
			names = append(append(names, name...), 0)
		}
	}
	// status re-hashes modified files through their clean filter, which
	// would run with the runtime's grants; capture refuses filtered paths
	// before touching content, and so does this shortcut.
	if err := m.checkFilters(ctx, source, nil, names, false); err != nil {
		return false, err
	}
	status, err := m.git(ctx, source, nil, nil, "status", "--porcelain=v1", "-z", "--untracked-files=all", "--no-renames")
	if err != nil {
		return false, err
	}
	for _, entry := range bytes.Split(status, []byte{0}) {
		if len(entry) == 0 {
			continue
		}
		if len(entry) < 4 || !m.privateSourcePath(string(entry[3:])) {
			return false, nil
		}
	}
	return true, nil
}

func seedIndex(source, destination string) error {
	file, err := os.Open(source)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return err
	}
	seed, err := io.ReadAll(file)
	if err != nil {
		return err
	}
	if err := os.WriteFile(destination, seed, 0600); err != nil {
		return err
	}
	// Git uses the index timestamp to rehash racily clean entries. A fresh
	// timestamp on these copied stat records can silently hide same-size edits.
	return os.Chtimes(destination, info.ModTime(), info.ModTime())
}

// captureSource validates the reserved checkout used for content policy and
// provenance. Callers supply its canonical identity, not an unreserved alias.
func (m *Manager) captureSource(ctx context.Context, source string) error {
	real, err := filepath.EvalSymlinks(source)
	if err != nil {
		return err
	}
	if real != source {
		return errors.New("snapshot source changed after reservation")
	}
	out, err := m.git(ctx, source, nil, nil, "rev-parse", "--path-format=absolute", "--git-common-dir", "--show-toplevel")
	if err != nil {
		return err
	}
	common, top, _ := strings.Cut(strings.TrimSpace(string(out)), "\n")
	if common != m.GitDir {
		return errors.New("v1 sources must belong to the parent's Git repository")
	}
	if top != source {
		return errors.New("snapshot source must be a checkout root")
	}
	if key := m.unsupportedSetting(ctx, source); key != "" {
		return fmt.Errorf("unsupported repository setting %s", key)
	}
	return nil
}

// capture snapshots source; reuse is returned instead of a new snapshot when
// its tree matches, so an unchanged source costs no ref or manifest.
func (m *Manager) capture(ctx context.Context, source string, reuse Snapshot) (Snapshot, error) {
	if err := m.captureSource(ctx, source); err != nil {
		return Snapshot{}, err
	}
	readCfg, readActive, err := m.Registry.BaseSandboxPolicy()
	if err != nil {
		return Snapshot{}, err
	}
	// One compiled policy serves every path of this capture.
	var readPolicy sandbox.ReadPolicy
	if readActive {
		// The checkout is judged by the policy's masks and private paths, not
		// by whether the parent policy happens to grant its location.
		if readCfg, err = sandbox.ExposeReadOnlyPaths(readCfg, source); err != nil {
			return Snapshot{}, err
		}
		if readPolicy, err = sandbox.CompileReadPolicy(readCfg); err != nil {
			return Snapshot{}, err
		}
	}
	stages, err := m.git(ctx, source, nil, nil, "ls-files", "--stage", "-z")
	if err != nil {
		return Snapshot{}, err
	}
	tracked := make(map[string]bool)
	var names []byte
	for _, entry := range bytes.Split(stages, []byte{0}) {
		if len(entry) == 0 {
			continue
		}
		meta, name, _ := strings.Cut(string(entry), "\t")
		fields := strings.Fields(meta)
		if len(fields) != 3 || fields[2] != "0" || fields[0] == "160000" {
			return Snapshot{}, errors.New("conflicted indexes and submodules are unsupported")
		}
		if m.privateSourcePath(name) {
			continue
		}
		if _, err := m.checkSourcePath(source, name, readPolicy, readActive); err != nil {
			return Snapshot{}, err
		}
		tracked[name] = true
		names = append(append(names, name...), 0)
	}
	untracked, err := m.git(ctx, source, nil, nil, "ls-files", "--others", "--exclude-standard", "-z")
	if err != nil {
		return Snapshot{}, err
	}
	var total int64
	for _, name := range bytes.Split(untracked, []byte{0}) {
		if len(name) == 0 {
			continue
		}
		if m.privateSourcePath(string(name)) {
			continue
		}
		info, err := m.checkSourcePath(source, string(name), readPolicy, readActive)
		if err != nil {
			return Snapshot{}, err
		}
		if info == nil {
			return Snapshot{}, errors.New("source changed during snapshot; retry")
		}
		names = append(append(names, name...), 0)
		total += info.Size()
		if info.Size() > m.MaxUntrackedFileBytes || total > m.MaxUntrackedBytes {
			return Snapshot{}, fmt.Errorf("snapshot untracked size limit exceeded at %s", name)
		}
	}
	if err := m.checkFilters(ctx, source, nil, names, false); err != nil {
		return Snapshot{}, err
	}
	indexPath, err := m.git(ctx, source, nil, nil, "rev-parse", "--path-format=absolute", "--git-path", "index")
	if err != nil {
		return Snapshot{}, err
	}
	index := filepath.Join(m.Directory, "index-"+ids.New())
	defer os.Remove(index)
	if err := seedIndex(strings.TrimSpace(string(indexPath)), index); err != nil {
		return Snapshot{}, err
	}
	env := []string{"GIT_INDEX_FILE=" + index}
	if err := m.cleanIndex(ctx, source, env, m.privatePaths); err != nil {
		return Snapshot{}, err
	}
	tree, err := m.addAndWriteTree(ctx, source, env, m.privatePaths)
	if err != nil {
		return Snapshot{}, err
	}
	// A second add refuses a changing source instead of publishing a known
	// inconsistent set. External writers cannot be locked by Polly. The
	// index is already clean: the first add set no flags and excluded
	// private paths.
	check, err := m.addAndWriteTree(ctx, source, env, m.privatePaths)
	if err != nil {
		return Snapshot{}, err
	}
	if tree != check {
		return Snapshot{}, errors.New("source changed during snapshot; retry")
	}
	// The checks above read the live index and worktree; the tree was built
	// afterwards. Only what the tree itself contains gets published.
	if err := m.validateTree(ctx, source, tree, tracked); err != nil {
		return Snapshot{}, err
	}
	if reuse.Tree == tree {
		return reuse, nil
	}
	return m.snapshotTree(ctx, tree, source)
}

// cleanIndex drops private entries from the index env selects and clears
// the assume-unchanged and skip-worktree flags a copied index may carry, so
// a later add sees every file.
func (m *gitRunner) cleanIndex(ctx context.Context, source string, env []string, private []string) error {
	paths, err := m.git(ctx, source, env, nil, "ls-files", "-z")
	if err != nil {
		return err
	}
	// A copied index can already contain private entries. Remove them only
	// from this temporary index before any add can read their file contents.
	var kept, dropped []byte
	for _, name := range bytes.Split(paths, []byte{0}) {
		if len(name) == 0 {
			continue
		}
		if privatePath(private, string(name)) {
			dropped = append(append(dropped, name...), 0)
		} else {
			kept = append(append(kept, name...), 0)
		}
	}
	if len(dropped) > 0 {
		if _, err = m.git(ctx, source, env, dropped, "update-index", "--force-remove", "-z", "--stdin"); err != nil {
			return err
		}
	}
	if len(kept) > 0 {
		if _, err = m.git(ctx, source, env, kept, "update-index", "--no-assume-unchanged", "--no-skip-worktree", "-z", "--stdin"); err != nil {
			return err
		}
	}
	return nil
}

// addAndWriteTree stages the working tree into the index env selects,
// excluding private paths, and returns the tree id.
func (m *gitRunner) addAndWriteTree(ctx context.Context, source string, env []string, private []string) (string, error) {
	add := []string{"add", "-A", "--", "."}
	for _, path := range private {
		// Negative pathspecs also cover files appearing after enumeration.
		add = append(add, ":(top,exclude,literal)"+path)
	}
	if _, err := m.git(ctx, source, env, nil, add...); err != nil {
		return "", err
	}
	tree, err := m.git(ctx, source, env, nil, "write-tree")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(tree)), nil
}

// checkFilters refuses a capture whose paths carry a content filter: `add`
// would store cleaned blobs, and members' checkouts would need the filter's
// smudge (for LFS, a network fetch) to read them. Attributes are resolved as
// the user's git resolves them, including a global core.attributesFile;
// cached reads them from the index env selects instead of the working files.
func (m *Manager) checkFilters(ctx context.Context, source string, env []string, names []byte, cached bool) error {
	if len(names) == 0 {
		return nil
	}
	args := []string{"check-attr", "-z", "--stdin", "filter"}
	if cached {
		args = append(args, "--cached")
	}
	out, err := m.run(ctx, source, env, names, false, args...)
	if err != nil {
		return err
	}
	fields := bytes.Split(out, []byte{0})
	for i := 2; i < len(fields); i += 3 {
		if string(fields[i]) != "unspecified" {
			return fmt.Errorf("repositories with content filters or LFS are unsupported: %s", fields[i-2])
		}
	}
	return nil
}

// validateTree applies the capture rules to the tree actually written: no
// gitlinks, and the untracked size caps for every blob the live index did not
// already track when validation ran.
func (m *Manager) validateTree(ctx context.Context, source, tree string, tracked map[string]bool) error {
	entries, err := m.lsTree(ctx, source, tree, true)
	if err != nil {
		return err
	}
	var total int64
	for _, entry := range entries {
		if m.privateSourcePath(entry.name) {
			return fmt.Errorf("snapshot includes a private path: %s", entry.name)
		}
		if entry.kind != "blob" {
			return errors.New("conflicted indexes and submodules are unsupported")
		}
		if tracked[entry.name] {
			continue
		}
		total += entry.size
		if entry.size > m.MaxUntrackedFileBytes || total > m.MaxUntrackedBytes {
			return fmt.Errorf("snapshot untracked size limit exceeded at %s", entry.name)
		}
	}
	return nil
}

// lsTreeEntry is one row of a recursive ls-tree listing; size is set only
// when the listing was asked for sizes.
type lsTreeEntry struct {
	mode, kind, object, name string
	size                     int64
}

// lsTree lists every entry of tree recursively, with blob sizes when sizes
// is set.
func (r *gitRunner) lsTree(ctx context.Context, cwd, tree string, sizes bool) ([]lsTreeEntry, error) {
	args := []string{"ls-tree", "-r", "-z", "--full-tree"}
	if sizes {
		args = append(args, "-l")
	}
	out, err := r.git(ctx, cwd, nil, nil, append(args, tree)...)
	if err != nil {
		return nil, err
	}
	var entries []lsTreeEntry
	for _, row := range bytes.Split(out, []byte{0}) {
		if len(row) == 0 {
			continue
		}
		meta, name, ok := strings.Cut(string(row), "\t")
		fields := strings.Fields(meta)
		if !ok || len(fields) != 3+boolInt(sizes) {
			return nil, errors.New("unreadable Git tree")
		}
		entry := lsTreeEntry{mode: fields[0], kind: fields[1], object: fields[2], name: name}
		if sizes && entry.kind == "blob" {
			if entry.size, err = strconv.ParseInt(fields[3], 10, 64); err != nil {
				return nil, errors.New("unreadable Git tree")
			}
		}
		entries = append(entries, entry)
	}
	return entries, nil
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func (m *Manager) snapshotTree(ctx context.Context, tree, source string) (Snapshot, error) {
	s := Snapshot{ID: ids.New(), Tree: tree, Source: source}
	commit, err := m.git(ctx, m.Root, nil, []byte("polly immutable snapshot\n"), "commit-tree", tree)
	if err != nil {
		return Snapshot{}, err
	}
	s.Commit = strings.TrimSpace(string(commit))
	return m.retainSnapshot(ctx, s)
}

func (m *Manager) retainSnapshot(ctx context.Context, s Snapshot) (Snapshot, error) {
	defer lockWorktree(ctx, &m.refsMu, "refs")()
	if _, err := m.git(ctx, m.Root, nil, nil, "update-ref", "refs/polly/snapshots/"+s.ID, s.Commit); err != nil {
		return Snapshot{}, err
	}
	if err := m.manifest("snapshot-"+s.ID, s); err != nil {
		return Snapshot{}, err
	}
	return s, nil
}

// CleanupSnapshotRefs removes only references recorded in this runtime's
// manifests. Call after every retained checkout and publication is retired.
// If the batch transaction fails (for example, because a single ref was
// externally pruned), it falls back to per-ref cleanup so unaffected refs and
// manifests are still retired while mismatched refs stay guarded.
func (m *Manager) CleanupSnapshotRefs(ctx context.Context) error {
	defer lockWorktree(ctx, &m.mu, "manager")()
	files, err := filepath.Glob(filepath.Join(m.Directory, "snapshot-*.json"))
	if err != nil {
		return err
	}
	if len(files) == 0 {
		return nil
	}
	type entry struct {
		file     string
		ref      string
		snapshot Snapshot
	}
	entries := make([]entry, 0, len(files))
	// One transaction deletes every recorded ref, each guarded by the
	// commit its manifest names, instead of one git process per snapshot.
	var deletes []byte
	for _, file := range files {
		data, err := os.ReadFile(file)
		if err != nil {
			return err
		}
		var snapshot Snapshot
		if err := json.Unmarshal(data, &snapshot); err != nil {
			return err
		}
		if snapshot.ID == "" || filepath.Base(file) != "snapshot-"+snapshot.ID+".json" {
			return errors.New("invalid snapshot manifest")
		}
		ref := "refs/polly/snapshots/" + snapshot.ID
		entries = append(entries, entry{file: file, ref: ref, snapshot: snapshot})
		deletes = append(deletes, "delete "+ref+"\x00"+snapshot.Commit+"\x00"...)
	}
	if _, err := m.git(ctx, m.Root, nil, deletes, "update-ref", "--no-deref", "-z", "--stdin"); err == nil {
		for _, item := range entries {
			if err := os.Remove(item.file); err != nil {
				return err
			}
		}
		return nil
	} else if ctx.Err() != nil {
		return err
	}
	// Batch failed (for instance, one ref was already pruned externally). Query
	// existing refs via for-each-ref so exit 0 with an absent entry proves the
	// ref is gone, whereas any Git, exec, or sandbox failure aborts cleanly
	// without deleting manifests.
	const maxForEachRefBatch = 256
	live := make(map[string]string, len(entries))
	for start := 0; start < len(entries); start += maxForEachRefBatch {
		end := min(start+maxForEachRefBatch, len(entries))
		args := make([]string, 0, 3+end-start)
		args = append(args, "for-each-ref", "--format=%(refname) %(objectname)", "--")
		for _, item := range entries[start:end] {
			args = append(args, item.ref)
		}
		out, refErr := m.git(ctx, m.Root, nil, nil, args...)
		if refErr != nil {
			return refErr
		}
		for _, line := range strings.Split(string(out), "\n") {
			line = strings.TrimSpace(line)
			if line == "" {
				continue
			}
			ref, oid, ok := strings.Cut(line, " ")
			if !ok || ref == "" || oid == "" {
				return fmt.Errorf("unexpected git for-each-ref output: %q", line)
			}
			live[ref] = oid
		}
	}
	var errs []error
	for _, item := range entries {
		if ctx.Err() != nil {
			errs = append(errs, ctx.Err())
			break
		}
		current, exists := live[item.ref]
		if !exists {
			// Ref is already absent; retire the stale manifest.
			if rmErr := removeIfPresent(item.file); rmErr != nil {
				errs = append(errs, rmErr)
			}
			continue
		}
		if current != item.snapshot.Commit {
			errs = append(errs, fmt.Errorf("snapshot ref %s points to %s, expected %s", item.ref, current, item.snapshot.Commit))
			continue
		}
		if _, delErr := m.git(ctx, m.Root, nil, nil, "update-ref", "--no-deref", "-d", item.ref, item.snapshot.Commit); delErr != nil {
			errs = append(errs, delErr)
			continue
		}
		if rmErr := removeIfPresent(item.file); rmErr != nil {
			errs = append(errs, rmErr)
		}
	}
	return errors.Join(errs...)
}

// checkSourcePath admits one path of a capture and returns its file
// information, or nil for a tracked deletion.
func (m *Manager) checkSourcePath(source, name string, policy sandbox.ReadPolicy, active bool) (os.FileInfo, error) {
	path := filepath.Join(source, name)
	if !sandbox.PathWithin(path, source) {
		return nil, errors.New("snapshot path escaped checkout")
	}
	if active {
		if err := policy.Allowed(path); err != nil {
			return nil, fmt.Errorf("snapshot includes a denied file: %w", err)
		}
	}
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() && info.Mode()&os.ModeSymlink == 0 {
		return nil, fmt.Errorf("unsupported snapshot file: %s", name)
	}
	return info, nil
}
func (m *Manager) Create(ctx context.Context, s Snapshot) (Checkout, error) {
	defer lockWorktree(ctx, m.mu.RLocker(), "manager")()
	return m.create(ctx, s, true)
}

// CreateReadOnly prepares a detached worktree checkout for read-only sharing
// without claiming a slot-owned scratch directory. Callers sharing the
// read-only tree allocate a private per-context scratch of their own.
func (m *Manager) CreateReadOnly(ctx context.Context, s Snapshot) (Checkout, error) {
	defer lockWorktree(ctx, m.mu.RLocker(), "manager")()
	return m.create(ctx, s, false)
}

func (m *Manager) create(ctx context.Context, s Snapshot, withScratch bool) (Checkout, error) {
	c := Checkout{ID: ids.New(), Base: s}
	// Start after the last successful claim (or at a recently freed slot),
	// but visit each slot at most once. The hint never proves ownership.
	start := int(m.nextSlot.Add(1) - 1)
	timings := timingsFrom(ctx)
	for probe := range len(m.Slots) {
		n := (start + probe) % len(m.Slots)
		slot := m.Slots[n]
		if timings != nil {
			timings.slotProbes.Add(1)
		}
		ownerPath := filepath.Join(slot, "owner")
		// Avoid waiting for an occupied checkout's long capture or cleanup.
		// This is only a hint: the exclusive create below remains mandatory.
		if _, err := os.Lstat(ownerPath); err == nil {
			continue
		}
		unlock, err := m.reserveSource(ctx, filepath.Join(slot, "tree"))
		if err != nil {
			return Checkout{}, err
		}
		// O_EXCL, not the allocator hint, arbitrates other managers/processes.
		owner, err := os.OpenFile(ownerPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if errors.Is(err, os.ErrNotExist) {
			if err = os.MkdirAll(slot, 0700); err == nil {
				owner, err = os.OpenFile(ownerPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
			}
		}
		if errors.Is(err, os.ErrExist) {
			unlock()
			continue
		}
		if err != nil {
			unlock()
			return Checkout{}, err
		}
		_, err = owner.WriteString(c.ID)
		closeErr := owner.Close()
		if err != nil || closeErr != nil {
			// An incompletely written owner cannot prove a safe release. Keep
			// it for the existing stale-claim recovery rather than guessing.
			unlock()
			return Checkout{}, errors.Join(err, closeErr)
		}
		defer unlock() // excludes old release records until the manifest exists
		m.nextSlot.Store(uint32(n + 1))
		c.Path = filepath.Join(slot, "tree")
		break
	}
	if c.Path == "" {
		return Checkout{}, errors.New("worktree capacity exhausted; explicitly clean integrated worktrees")
	}
	// Shared Git worktree administration remains serialized, including failed
	// registration cleanup/prune. No source/global lock is taken under admin.
	defer lockWorktree(ctx, &m.admin, "admin")()
	if withScratch {
		// A reused slot never hands a new occupant an old scratch.
		dir, err := scratch.Claim(filepath.Dir(c.Path))
		if err != nil {
			m.releaseSlot(ctx, c.Path)
			return Checkout{}, err
		}
		c.Scratch = dir
	} else if err := scratch.ReleaseSlot(filepath.Dir(c.Path), ""); err != nil {
		// Reclaim any leftover slot scratch from a prior exclusive occupant.
		m.releaseSlot(ctx, c.Path)
		return Checkout{}, err
	}
	if _, err := m.git(ctx, m.Root, nil, nil, "worktree", "add", "--detach", c.Path, s.Commit); err != nil {
		m.releaseSlot(ctx, c.Path)
		return Checkout{}, err
	}
	if err := m.manifest(c.ID, c); err != nil {
		m.releaseSlot(ctx, c.Path)
		return Checkout{}, err
	}
	return c, nil
}
func (m *Manager) manifest(name string, v any) error {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	temp := filepath.Join(m.Directory, name+".json.tmp")
	if err = os.WriteFile(temp, data, 0600); err != nil {
		return err
	}
	return os.Rename(temp, filepath.Join(m.Directory, name+".json"))
}

func (m *Manager) Preview(ctx context.Context, base, candidate Snapshot) (Preview, error) {
	defer lockWorktree(ctx, m.mu.RLocker(), "manager")()
	unlock, err := m.reserveSource(ctx, m.Root)
	if err != nil {
		return Preview{}, err
	}
	parent, err := m.capture(ctx, m.Root, Snapshot{})
	if err != nil {
		unlock()
		return Preview{}, err
	}
	p := Preview{ID: ids.New(), Parent: parent, Candidate: candidate}
	// Keep the captured parent's attributes stable until merge-tree finishes.
	// Release before retaining the immutable result or waiting on slot/admin
	// work, so independent checkout administration still overlaps parent work.
	merged, mergeErr := m.git(ctx, m.Root, nil, nil, "merge-tree", "--write-tree", "--merge-base="+base.Commit, parent.Commit, candidate.Commit)
	unlock()
	tree, _, _ := strings.Cut(string(merged), "\n")
	tree = strings.TrimSpace(tree)
	if !validObjectID(tree) {
		return Preview{}, mergeErr
	}
	if mergeErr != nil {
		p.Conflicts = string(merged)
	}
	p.Merged, err = m.snapshotTree(ctx, tree, m.Root)
	if err != nil {
		return Preview{}, err
	}
	p.Checkout, err = m.create(ctx, p.Merged, true)
	if err != nil {
		return Preview{}, err
	}
	if err = m.manifest(p.ID, p); err != nil {
		return Preview{}, err
	}
	return p, nil
}

// Apply is the low-level single-preview convenience API. Coordinating hosts
// use the phased API to persist intent and detach their write context.
func (m *Manager) Apply(ctx context.Context, p Preview) error {
	if p.Conflicts != "" {
		return errors.New("resolve conflicts in an isolated checkout and publish a new candidate")
	}
	plan, err := m.BuildApplyPlan(ctx, p.ID, p.Parent, p.Merged, "tree")
	if err != nil {
		return err
	}
	if _, err = m.PreflightApply(ctx, plan); err != nil {
		return err
	}
	if err = m.RecordApply(p.ID, map[string]any{"plan": plan, "status": "applying"}); err != nil {
		return err
	}
	if err = m.WriteApply(ctx, plan); err != nil {
		return err
	}
	return m.RecordApply(p.ID, map[string]any{"plan": plan, "status": "applied"})
}

// Cleanup removes a runtime checkout only when its current tree still matches
// the parent's accepted cleanup evidence. An empty expectedTree means its base.
// A copy still at its base is recognized by the cheap unchanged check; every
// other case is captured in full before anything is removed.
func (m *Manager) Cleanup(ctx context.Context, c Checkout, expectedTree string) error {
	return m.cleanup(ctx, c, expectedTree, false, false)
}

// FinishCleanup resumes a host's durably recorded release. It tolerates files
// already removed by an interrupted cleanup without touching a new slot owner.
func (m *Manager) FinishCleanup(ctx context.Context, c Checkout, expectedTree string) error {
	return m.cleanup(ctx, c, expectedTree, true, false)
}

// FinishDiscard is FinishCleanup without the proof, for a checkout its host
// declared disposable when it was created: whatever the copy holds was never
// work, so nothing is captured or compared before it is removed. Ownership
// checks still apply; a host must never pass a checkout that held an agent.
func (m *Manager) FinishDiscard(ctx context.Context, c Checkout) error {
	return m.cleanup(ctx, c, "", true, true)
}

func (m *Manager) cleanup(ctx context.Context, c Checkout, expectedTree string, finishing, discard bool) error {
	defer lockWorktree(ctx, m.mu.RLocker(), "manager")()
	unlock, err := m.reserveSource(ctx, c.Path)
	if err != nil {
		return err
	}
	defer unlock()
	// Keep the final current-tree and ownership proof inside the administration
	// boundary: an earlier eligibility check is not authority to remove files
	// after waiting for another add/remove. This deliberately serializes cleanup
	// proofs, but not independent captures or parent merges.
	defer lockWorktree(ctx, &m.admin, "admin")()
	if c.ID == "" || filepath.Base(c.ID) != c.ID || !sandbox.PathWithin(c.Path, m.Directory) {
		return errors.New("not a runtime-owned worktree")
	}
	owner, ownerErr := os.ReadFile(filepath.Join(filepath.Dir(c.Path), "owner"))
	_, pathErr := os.Lstat(c.Path)
	// A persisted releasing record can outlive file removal. A reused slot
	// belongs to its new owner; only the old checkout's manifest may be removed.
	if finishing && ownerErr == nil && string(owner) != c.ID {
		return removeIfPresent(filepath.Join(m.Directory, c.ID+".json"))
	}
	if finishing && errors.Is(ownerErr, os.ErrNotExist) && errors.Is(pathErr, os.ErrNotExist) {
		if err := m.releaseCheckoutScratch(c); err != nil {
			return err
		}
		return removeIfPresent(filepath.Join(m.Directory, c.ID+".json"))
	}
	if err := m.owned(c); err != nil {
		return err
	}
	if finishing && errors.Is(pathErr, os.ErrNotExist) {
		if err := m.releaseCheckoutScratch(c); err != nil {
			return err
		}
		if err := removeIfPresent(filepath.Join(filepath.Dir(c.Path), "owner")); err != nil {
			return err
		}
		return removeIfPresent(filepath.Join(m.Directory, c.ID+".json"))
	}
	if expectedTree == "" {
		expectedTree = c.Base.Tree
	}
	verified := discard
	if !verified && expectedTree == c.Base.Tree {
		var err error
		if verified, err = m.unchanged(ctx, c); err != nil {
			return err
		}
	}
	if !verified {
		current, err := m.capture(ctx, c.Path, Snapshot{})
		if err != nil {
			return err
		}
		if current.Tree != expectedTree {
			return errors.New("cleanup refuses unintegrated changes")
		}
	}
	if err := m.owned(c); err != nil {
		return err
	}
	if _, err := m.git(ctx, m.Root, nil, nil, "worktree", "remove", "--force", c.Path); err != nil {
		return err
	}
	if err := m.releaseCheckoutScratch(c); err != nil {
		return err
	}
	if err := os.Remove(filepath.Join(filepath.Dir(c.Path), "owner")); err != nil {
		return err
	}
	m.offerSlot(c.Path)
	return os.Remove(filepath.Join(m.Directory, c.ID+".json"))
}

// releaseCheckoutScratch runs only after cleanup's slot-owner fence. Legacy
// scratch had no adjacent ownership record: only the exact managed slot's
// scratch child is eligible, including a release whose tree and claim are gone.
func (m *Manager) releaseCheckoutScratch(c Checkout) error {
	slot := filepath.Dir(c.Path)
	legacy := filepath.Join(slot, "scratch")
	if c.Scratch != legacy {
		return scratch.ReleaseSlot(slot, c.Scratch)
	}
	n, err := strconv.Atoi(strings.TrimPrefix(filepath.Base(slot), "slot-"))
	if err != nil || n < 0 || c.Path != filepath.Join(m.Directory, fmt.Sprintf("slot-%04d", n), "tree") {
		return errors.New("not a runtime-owned legacy scratch")
	}
	info, err := os.Lstat(slot)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err == nil && !info.IsDir() {
		return errors.New("legacy scratch slot is not a directory")
	}
	if err := scratch.ReleaseSlot(slot, ""); err != nil {
		return err
	}
	return scratch.RemoveAll(legacy)
}

func removeIfPresent(path string) error {
	err := os.Remove(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// CheckoutPresent distinguishes a release interrupted after removal from a
// still-present checkout. It never gives an old record authority over a reused slot.
func (m *Manager) CheckoutPresent(ctx context.Context, c Checkout) (bool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	defer lockWorktree(ctx, m.mu.RLocker(), "manager")()
	unlock, err := m.reserveSource(ctx, c.Path)
	if err != nil {
		return false, err
	}
	defer unlock()
	if c.ID == "" || !sandbox.PathWithin(c.Path, m.Directory) {
		return false, errors.New("not a runtime-owned worktree")
	}
	owner, err := os.ReadFile(filepath.Join(filepath.Dir(c.Path), "owner"))
	if err == nil && string(owner) != c.ID {
		return false, nil
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	_, pathErr := os.Lstat(c.Path)
	if errors.Is(pathErr, os.ErrNotExist) {
		return false, nil
	}
	if pathErr != nil {
		return false, pathErr
	}
	if err != nil {
		return false, errors.New("checkout has no ownership claim")
	}
	return true, nil
}

// ValidateSnapshot checks the saved commit before a restoration allocates a slot.
// The tree must still be the one recorded with that immutable commit.
func (m *Manager) ValidateSnapshot(ctx context.Context, s Snapshot) error {
	defer lockWorktree(ctx, m.mu.RLocker(), "manager")()
	kind, err := m.git(ctx, m.Root, nil, nil, "cat-file", "-t", s.Commit)
	if err != nil {
		return err
	}
	if strings.TrimSpace(string(kind)) != "commit" {
		return errors.New("snapshot must name a Git commit object")
	}
	tree, err := m.git(ctx, m.Root, nil, nil, "rev-parse", "--verify", s.Commit+"^{tree}")
	if err != nil {
		return err
	}
	if strings.TrimSpace(string(tree)) != s.Tree {
		return errors.New("snapshot tree no longer matches its commit")
	}
	return nil
}
