package swarm

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/alexschlessinger/pollytool/internal/ids"
	"github.com/alexschlessinger/pollytool/internal/scratch"
	swarmstate "github.com/alexschlessinger/pollytool/swarm/internal/state"
	"github.com/alexschlessinger/pollytool/tools"
	"github.com/alexschlessinger/pollytool/tools/sandbox"
	"github.com/alexschlessinger/pollytool/worktree"
)

// adoptScratch moves a refresh's parked scratch into the new workspace; a
// test replaces it to exercise the lost path.
var adoptScratch = scratch.Adopt

// adoptProcessGroups moves the process groups a slice's commands left
// running from the binding, which is about to close, to the workspace, which
// reaps them at release. Background jobs so serve a member's later turns.
func (r *Runtime) adoptProcessGroups(contextID string, registry *tools.ToolRegistry) {
	pgids := registry.DetachProcessGroups()
	r.mu.Lock()
	defer r.mu.Unlock()
	r.pruneProcessGroupsLocked()
	if len(pgids) == 0 {
		return
	}
	if r.contextProcesses == nil {
		r.contextProcesses = map[string][]int{}
	}
	known := r.contextProcesses[contextID]
	for _, pgid := range pgids {
		if !slices.Contains(known, pgid) {
			known = append(known, pgid)
		}
	}
	r.contextProcesses[contextID] = known
}

// pruneProcessGroups forgets every adopted group already gone. A group ID
// can be reused once its last process exits, and a kill at release would be
// the first to find out, so every slice boundary checks instead; the window
// left is an idle swarm, in which no member command can be given the ID.
func (r *Runtime) pruneProcessGroups() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.pruneProcessGroupsLocked()
}

func (r *Runtime) pruneProcessGroupsLocked() {
	for id, pgids := range r.contextProcesses {
		alive := slices.DeleteFunc(slices.Clone(pgids), func(pgid int) bool { return !sandbox.ProcessGroupAlive(pgid) })
		if len(alive) == 0 {
			delete(r.contextProcesses, id)
			continue
		}
		r.contextProcesses[id] = alive
	}
}

// reapContextProcesses kills what the workspace's commands left running and
// reports it, so a server a member forgot does not outlive its workspace.
func (r *Runtime) reapContextProcesses(c *ExecutionContext) {
	r.mu.Lock()
	pgids := r.contextProcesses[c.ID]
	delete(r.contextProcesses, c.ID)
	r.mu.Unlock()
	if killed := tools.KillProcessGroups(pgids); len(killed) > 0 {
		r.event("processes_killed", c.Owner, fmt.Sprintf("killed %d process group(s) left running by workspace %s: %v", len(killed), c.ID, killed))
	}
}

type contextOptions struct {
	savedLive   bool
	preCaptured *worktree.Snapshot
}

var errSharedCheckoutGone = errors.New("shared read-only checkout is releasing")

func (r *Runtime) makeContext(ctx context.Context, actor string, req AgentRequest) (*ExecutionContext, error) {
	return r.makeContextWith(ctx, actor, req, contextOptions{})
}

// savedLive preserves a live task's source kind even if the parent directory
// has become a Git repository since its original execution.
func (r *Runtime) makeContextFromSource(ctx context.Context, actor string, req AgentRequest, savedLive bool) (*ExecutionContext, error) {
	return r.makeContextWith(ctx, actor, req, contextOptions{savedLive: savedLive})
}

func (r *Runtime) makeContextWith(ctx context.Context, actor string, req AgentRequest, opts contextOptions) (*ExecutionContext, error) {
	// Preparation prunes unreferenced live scratches; it must run before this
	// context's scratch exists on disk and before its record is committed.
	if err := r.prepare(ctx); err != nil {
		return nil, err
	}
	s, err := r.read(ctx)
	if err != nil {
		return nil, err
	}
	source := req.Source
	if source == "" {
		source = r.config.Root
	}
	if req.Context != "" {
		c := s.Contexts[req.Context]
		if c == nil || c.Release != "" || c.Owner != actor && actor != r.ID {
			return nil, errors.New("unknown execution context")
		}
		// Seeding would carry a disposable copy's contents into work.
		if c.Disposable {
			return nil, fail("invalid_args", "a disposable context cannot seed an agent or another context")
		}
		source = c.Root
	}
	c := &ExecutionContext{ID: ids.New(), Owner: actor, Root: source, ReadOnly: req.ReadOnly, Disposable: swarmstate.IsDisposable(req), SandboxPresets: sandboxPresets(swarmstate.SandboxPresets(req), req.Sandbox)}
	// Research outside Git uses a live read-only tree. Editing requires an
	// isolated checkout even when a caller supplies an existing worktree.
	var m *worktree.Manager
	if opts.savedLive {
		err = worktree.ErrNotRepository
	} else {
		m, err = r.manager(ctx)
	}
	if err != nil {
		if !req.ReadOnly || req.Snapshot != "" || !errors.Is(err, worktree.ErrNotRepository) {
			return nil, err
		}
		c.Root, err = filepath.Abs(source)
		if err != nil {
			return nil, err
		}
		if c.Scratch, err = r.liveScratch(c.Root, c.ID); err != nil {
			return nil, err
		}
		err = r.edit(ctx, func(s *State) error {
			put(s, "context", &s.Contexts, c.ID, c)
			return nil
		})
		if err != nil {
			if c.Scratch != "" {
				err = errors.Join(err, scratch.Release(c.Scratch))
			}
			r.rollbackWorkspace(c)
			return nil, err
		}
		return c, nil
	}

	var snapshot worktree.Snapshot
	if req.Snapshot != "" {
		known := s.Snapshots[req.Snapshot]
		if known == nil {
			return nil, unavailableWorkspace()
		}
		snapshot = *known
	} else if opts.preCaptured != nil {
		snapshot = *opts.preCaptured
	} else {
		snapshot, err = r.captureSource(ctx, m, source)
		if err != nil {
			return nil, err
		}
	}

	// Editing and disposable contexts always receive their own exclusive
	// worktree checkout and slot-owned scratch directory.
	if !req.ReadOnly || c.Disposable {
		checkout, err := m.Create(ctx, snapshot)
		if err != nil {
			return nil, err
		}
		c.Root = checkout.Path
		c.Checkout = &checkout
		c.Scratch = c.Checkout.ScratchDir()
		err = r.edit(ctx, func(s *State) error {
			if req.Snapshot != "" && (c.Checkout == nil || !sameCapturedCommit(s.Snapshots[req.Snapshot], &c.Checkout.Base)) {
				return unavailableWorkspace()
			}
			put(s, "context", &s.Contexts, c.ID, c)
			snap := c.Checkout.Base
			put(s, "snapshot", &s.Snapshots, snap.ID, &snap)
			return nil
		})
		if err != nil {
			cleanupCtx, cancel := context.WithTimeout(r.config.Parent.Context(), 2*time.Minute)
			defer cancel()
			err = errors.Join(err, m.Cleanup(cleanupCtx, *c.Checkout, c.Checkout.Base.Tree))
			// A storage error can be an ambiguous commit reply. If the record
			// exists, retain a release obligation for recovery of its receipt.
			r.rollbackWorkspace(c)
			return nil, err
		}
		return c, nil
	}

	return r.makeSharedReadOnlyContext(ctx, s, m, c, req, snapshot)
}

// makeSharedReadOnlyContext binds a non-disposable read-only Git context to a
// shared immutable snapshot checkout while allocating its own private scratch
// directory. Concurrent creators for the same (source, commit, tree) coalesce
// onto one CreateReadOnly call.
func (r *Runtime) makeSharedReadOnlyContext(ctx context.Context, s *State, m *worktree.Manager, c *ExecutionContext, req AgentRequest, snapshot worktree.Snapshot) (*ExecutionContext, error) {
	dir, err := r.runtimeDirectory()
	if err != nil {
		return nil, err
	}
	var scratchCreated string
	cleanupScratch := func() error {
		if scratchCreated == "" {
			return nil
		}
		err := scratch.Release(scratchCreated)
		scratchCreated = ""
		return err
	}
	roKey := roCheckoutKey{source: snapshot.Source, commit: snapshot.Commit, tree: snapshot.Tree}
	for {
		reused := findReusableReadOnlyCheckout(s, dir, snapshot)
		var flight *roCheckoutFlight
		if reused == nil {
			var leader bool
			flight, leader = r.enterROCheckoutFlight(roKey)
			if !leader {
				select {
				case <-flight.done:
					if flight.err != nil && ctx.Err() == nil && r.ctx.Err() == nil && !errors.Is(flight.err, context.Canceled) && !errors.Is(flight.err, context.DeadlineExceeded) {
						return nil, errors.Join(flight.err, cleanupScratch())
					}
				case <-ctx.Done():
					return nil, errors.Join(ctx.Err(), cleanupScratch())
				case <-r.ctx.Done():
					return nil, errors.Join(r.ctx.Err(), cleanupScratch())
				}
				if s, err = r.read(ctx); err != nil {
					return nil, errors.Join(err, cleanupScratch())
				}
				continue
			}
		}

		finishFlight := func(flightErr error) {
			if flight != nil {
				r.leaveROCheckoutFlight(roKey, flight, flightErr)
				flight = nil
			}
		}

		var checkout worktree.Checkout
		var createdCheckout *worktree.Checkout
		if reused != nil {
			checkout = worktree.Checkout{ID: reused.ID, Path: reused.Path, Base: snapshot}
		} else {
			created, createErr := m.CreateReadOnly(ctx, snapshot)
			if createErr != nil {
				finishFlight(createErr)
				return nil, errors.Join(createErr, cleanupScratch())
			}
			checkout = created
			createdCheckout = &created
		}
		c.Root = checkout.Path
		if scratchCreated == "" {
			scratchCreated, err = r.readOnlyCheckoutScratch(c.Root, c.ID)
			if err != nil {
				if createdCheckout != nil {
					cleanupCtx, cancel := context.WithTimeout(r.config.Parent.Context(), 2*time.Minute)
					cleanupCheckout := *createdCheckout
					cleanupCheckout.Scratch = ""
					err = errors.Join(err, m.Cleanup(cleanupCtx, cleanupCheckout, cleanupCheckout.Base.Tree))
					cancel()
				}
				finishFlight(nil)
				return nil, err
			}
		}
		c.Scratch = scratchCreated
		checkout.Scratch = c.Scratch
		c.Checkout = &checkout

		err = r.edit(ctx, func(s *State) error {
			if req.Snapshot != "" && (c.Checkout == nil || !sameCapturedCommit(s.Snapshots[req.Snapshot], &c.Checkout.Base)) {
				return unavailableWorkspace()
			}
			if createdCheckout == nil && !hasActiveCheckoutHolder(s, dir, c.Checkout.ID, c.Checkout.Path) {
				return errSharedCheckoutGone
			}
			put(s, "context", &s.Contexts, c.ID, c)
			snap := c.Checkout.Base
			put(s, "snapshot", &s.Snapshots, snap.ID, &snap)
			return nil
		})
		if errors.Is(err, errSharedCheckoutGone) {
			finishFlight(nil)
			if s, err = r.read(ctx); err != nil {
				return nil, errors.Join(err, cleanupScratch())
			}
			continue
		}
		if err != nil {
			cleanupCtx, cancel := context.WithTimeout(r.config.Parent.Context(), 2*time.Minute)
			defer cancel()
			committed := false
			if current, readErr := r.read(cleanupCtx); readErr == nil && current.Contexts[c.ID] != nil {
				committed = true
			}
			if !committed {
				err = errors.Join(err, cleanupScratch())
				if createdCheckout != nil {
					cleanupCheckout := *createdCheckout
					cleanupCheckout.Scratch = ""
					err = errors.Join(err, m.Cleanup(cleanupCtx, cleanupCheckout, cleanupCheckout.Base.Tree))
				}
			}
			finishFlight(nil)
			// A storage error can be an ambiguous commit reply. If the record
			// exists, retain a release obligation for recovery of its receipt.
			r.rollbackWorkspace(c)
			return nil, err
		}
		finishFlight(nil)
		return c, nil
	}
}

func (r *Runtime) enterROCheckoutFlight(key roCheckoutKey) (*roCheckoutFlight, bool) {
	r.roCheckoutMu.Lock()
	defer r.roCheckoutMu.Unlock()
	if r.roCheckoutFlights == nil {
		r.roCheckoutFlights = map[roCheckoutKey]*roCheckoutFlight{}
	}
	if existing, ok := r.roCheckoutFlights[key]; ok {
		return existing, false
	}
	flight := &roCheckoutFlight{done: make(chan struct{})}
	r.roCheckoutFlights[key] = flight
	return flight, true
}

func (r *Runtime) leaveROCheckoutFlight(key roCheckoutKey, flight *roCheckoutFlight, err error) {
	flight.err = err
	r.roCheckoutMu.Lock()
	if r.roCheckoutFlights[key] == flight {
		delete(r.roCheckoutFlights, key)
	}
	r.roCheckoutMu.Unlock()
	close(flight.done)
}

func runtimeScratchSuffix(dir string) string {
	return strings.TrimPrefix(filepath.Base(scratch.DirFor(filepath.Join(dir, "x"))), "x")
}

func findReusableReadOnlyCheckout(s *State, dir string, snapshot worktree.Snapshot) *worktree.Checkout {
	suffix := runtimeScratchSuffix(dir)
	var best *worktree.Checkout
	checked := map[string]bool{}
	for _, other := range s.Contexts {
		if other == nil || other.Checkout == nil {
			continue
		}
		if best != nil && other.Checkout.ID >= best.ID {
			continue
		}
		if !isReusableReadOnlyContextWithSuffix(suffix, other) {
			continue
		}
		if other.Checkout.Base.Source != snapshot.Source || other.Checkout.Base.Commit != snapshot.Commit || other.Checkout.Base.Tree != snapshot.Tree {
			continue
		}
		if checked[other.Checkout.ID] {
			continue
		}
		checked[other.Checkout.ID] = true
		if !checkoutOwnedOnDisk(*other.Checkout) {
			continue
		}
		best = other.Checkout
	}
	return best
}

func isReusableReadOnlyContextWithSuffix(suffix string, c *ExecutionContext) bool {
	if c == nil || !c.ReadOnly || c.Disposable || c.Release != "" || c.Checkout == nil || c.Checkout.ID == "" || c.Checkout.Path == "" {
		return false
	}
	return c.Scratch == "" || isReadOnlyContextScratchWithSuffix(suffix, c)
}

func hasActiveCheckoutHolder(s *State, dir, checkoutID, checkoutPath string) bool {
	suffix := runtimeScratchSuffix(dir)
	for _, other := range s.Contexts {
		if other == nil || other.Checkout == nil || other.Checkout.ID != checkoutID || other.Checkout.Path != checkoutPath {
			continue
		}
		if isReusableReadOnlyContextWithSuffix(suffix, other) {
			return true
		}
	}
	return false
}

func checkoutOwnedOnDisk(c worktree.Checkout) bool {
	if c.ID == "" || c.Path == "" {
		return false
	}
	owner, err := os.ReadFile(filepath.Join(filepath.Dir(c.Path), "owner"))
	if err != nil || string(owner) != c.ID {
		return false
	}
	_, err = os.Lstat(c.Path)
	return err == nil
}

// runtimeDirectory resolves the runtime directory, creating it, so scratch
// paths match the resolved forms policies compare against.
func (r *Runtime) runtimeDirectory() (string, error) {
	dir, err := filepath.Abs(r.config.Directory)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(dir)
}

func liveScratchSlot(dir string, n int) string {
	return filepath.Join(dir, fmt.Sprintf("live-%04d", n))
}

func readOnlyScratchSlot(dir, contextID string) string {
	return filepath.Join(dir, "ro-"+contextID)
}

func isHexID(s string) bool {
	if len(s) != 32 {
		return false
	}
	for i := range len(s) {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

func isCanonicalLiveSlot(logical string) bool {
	if !strings.HasPrefix(logical, "live-") {
		return false
	}
	rest := strings.TrimPrefix(logical, "live-")
	n, err := strconv.Atoi(rest)
	return err == nil && n >= 0 && logical == fmt.Sprintf("live-%04d", n)
}

func isCanonicalROSlot(logical string) bool {
	if !strings.HasPrefix(logical, "ro-") {
		return false
	}
	return isHexID(strings.TrimPrefix(logical, "ro-"))
}

func isReadOnlyContextScratchWithSuffix(suffix string, c *ExecutionContext) bool {
	if c == nil || c.Scratch == "" || !isHexID(c.ID) {
		return false
	}
	return filepath.Base(c.Scratch) == "ro-"+c.ID+suffix
}

func isReadOnlyContextScratch(dir string, c *ExecutionContext) bool {
	return isReadOnlyContextScratchWithSuffix(runtimeScratchSuffix(dir), c)
}

// readOnlyCheckoutScratch claims a unique private scratch directory for a
// read-only context sharing a Git snapshot checkout. No fixed slot cap applies.
func (r *Runtime) readOnlyCheckoutScratch(root, id string) (string, error) {
	dir, err := r.runtimeDirectory()
	if err != nil {
		return "", err
	}
	if sandbox.PathWithin(scratch.Root(), root) {
		return "", nil
	}
	if !isHexID(id) {
		return "", fmt.Errorf("invalid execution context id for scratch: %q", id)
	}
	return scratch.Reserve(readOnlyScratchSlot(dir, id))
}

// liveScratch claims the private scratch directory of a context observing a
// live tree: a free reserved slot in the runtime scratch root, which
// is outside both the observed root and the private home, so the member's own
// sandbox can grant it while siblings deny it. When the scratch root would
// fall inside the observed tree (polly run from the directory that holds it),
// a scratch there would be inside the read-only island, so the context gets
// none and keeps denying every write. When MaxWorktrees > 0, that explicit cap
// bounds live slots; when MaxWorktrees == 0, live slots grow dynamically
// without an artificial 512-slot ceiling.
func (r *Runtime) liveScratch(root, id string) (string, error) {
	dir, err := r.runtimeDirectory()
	if err != nil {
		return "", err
	}
	if sandbox.PathWithin(scratch.Root(), root) {
		return "", nil
	}
	if r.config.MaxWorktrees > 0 {
		// Start after the last slot claimed: the ones before it are usually
		// still taken, and trying each costs a system call. The search wraps, so
		// a released slot is found again.
		count := r.config.MaxWorktrees
		start := int(r.scratchNext.Load()) % count
		for n := range count {
			at := (start + n) % count
			claimed, err := scratch.Reserve(liveScratchSlot(dir, at))
			if err == nil {
				r.scratchNext.Store(int64(at + 1))
				return claimed, nil
			}
			if !errors.Is(err, fs.ErrExist) {
				return "", err
			}
		}
		return "", errors.New("scratch capacity exhausted; clean up unused contexts")
	}
	for {
		at := int(r.scratchNext.Add(1) - 1)
		claimed, err := scratch.Reserve(liveScratchSlot(dir, at))
		if err == nil {
			return claimed, nil
		}
		if !errors.Is(err, fs.ErrExist) {
			return "", err
		}
	}
}

// pruneLiveScratch removes per-context scratch directories (live-tree and
// shared read-only checkout scratches) no record references, such as those a
// crashed run left behind. Exclusive checkout slot scratches follow their
// slots instead.
func (r *Runtime) pruneLiveScratch(live map[string]bool) {
	dir, err := r.runtimeDirectory()
	if err != nil {
		return
	}
	scratch.Sweep()
	root := scratch.Root()
	suffix := strings.TrimPrefix(filepath.Base(scratch.DirFor(filepath.Join(dir, "x"))), "x")
	if entries, err := os.ReadDir(root); err == nil {
		seen := map[string]bool{}
		for _, entry := range entries {
			base := strings.TrimSuffix(entry.Name(), ".owner")
			if seen[base] || !strings.HasSuffix(base, suffix) {
				continue
			}
			seen[base] = true
			logical := strings.TrimSuffix(base, suffix)
			if !isCanonicalLiveSlot(logical) && !isCanonicalROSlot(logical) {
				continue
			}
			path := filepath.Join(root, base)
			if live[path] {
				continue
			}
			expectedSlot := filepath.Join(dir, logical)
			ownerBytes, ownerErr := os.ReadFile(path + ".owner")
			if ownerErr == nil {
				if string(ownerBytes) != expectedSlot {
					continue
				}
				_ = scratch.ReleaseOwned(path, expectedSlot)
			} else if errors.Is(ownerErr, os.ErrNotExist) {
				_ = scratch.Release(path)
			}
		}
	}
	// A hold no refresh record names is a refresh that never launched.
	if holds, _ := filepath.Glob(filepath.Join(root, heldScratchName(r.ID, "*"))); len(holds) > 0 {
		for _, entry := range holds {
			if !live[entry] && !strings.HasSuffix(entry, ".owner") {
				scratch.Release(entry)
			}
		}
	}
	// Earlier releases kept live scratches under the runtime directory
	// itself; a record can still name one, so only the unreferenced rest goes.
	if entries, _ := filepath.Glob(filepath.Join(dir, "scratch", "live-*")); len(entries) > 0 {
		for _, entry := range entries {
			if !live[entry] {
				scratch.RemoveAll(entry)
			}
		}
	}
}

func (r *Runtime) lockCheckout(id string) func() {
	r.mu.Lock()
	if r.checkoutLocks == nil {
		r.checkoutLocks = map[string]*contextLock{}
	}
	entry := r.checkoutLocks[id]
	if entry == nil {
		entry = &contextLock{}
		r.checkoutLocks[id] = entry
	}
	entry.users++
	r.mu.Unlock()
	entry.mu.Lock()
	return func() {
		entry.mu.Unlock()
		r.releaseCheckoutLock(id, entry)
	}
}

func (r *Runtime) releaseCheckoutLock(id string, entry *contextLock) {
	r.mu.Lock()
	entry.users--
	if entry.users == 0 && r.checkoutLocks[id] == entry {
		delete(r.checkoutLocks, id)
	}
	r.mu.Unlock()
}

func (r *Runtime) lockContext(id string) func() {
	r.mu.Lock()
	if r.contextLocks == nil {
		r.contextLocks = map[string]*contextLock{}
	}
	entry := r.contextLocks[id]
	if entry == nil {
		entry = &contextLock{}
		r.contextLocks[id] = entry
	}
	entry.users++
	r.mu.Unlock()
	entry.mu.Lock()
	return func() {
		entry.mu.Unlock()
		r.releaseContextLock(id, entry)
	}
}

// unbindContext closes every running workflow's tool binding for a context.
// Release calls it before the context's directory is removed, so no bound
// native tool or local MCP server outlives the directory it was granted.
func (r *Runtime) unbindContext(id string) {
	r.mu.Lock()
	hosts := make([]*workflowHost, 0, len(r.workflowHosts))
	for _, host := range r.workflowHosts {
		hosts = append(hosts, host)
	}
	r.mu.Unlock()
	for _, host := range hosts {
		host.unbind(id)
	}
}
