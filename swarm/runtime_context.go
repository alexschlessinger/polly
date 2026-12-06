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

	"github.com/alexschlessinger/pollytool/internal/filelock"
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
	if len(pgids) == 0 && !r.hasContextProcesses.Load() {
		return
	}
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
	r.hasContextProcesses.Store(true)
}

// pruneProcessGroups forgets every adopted group already gone. A group ID
// can be reused once its last process exits, and a kill at release would be
// the first to find out, so every slice boundary checks instead; the window
// left is an idle swarm, in which no member command can be given the ID.
func (r *Runtime) pruneProcessGroups() {
	if !r.hasContextProcesses.Load() {
		return
	}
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
	if len(r.contextProcesses) == 0 {
		r.hasContextProcesses.Store(false)
	}
}

// reapContextProcesses kills what the workspace's commands left running and
// reports it, so a server a member forgot does not outlive its workspace.
func (r *Runtime) reapContextProcesses(c *ExecutionContext) {
	if !r.hasContextProcesses.Load() {
		return
	}
	r.mu.Lock()
	pgids := r.contextProcesses[c.ID]
	delete(r.contextProcesses, c.ID)
	if len(r.contextProcesses) == 0 {
		r.hasContextProcesses.Store(false)
	}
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

type preparedContext struct {
	c               *ExecutionContext
	manager         *worktree.Manager
	snapshot        worktree.Snapshot
	createdCheckout *worktree.Checkout
	reusedCheckout  bool
	sharedReadOnly  bool
	dir             string
	roKey           roCheckoutKey
	flight          *roCheckoutFlight
}

func (p *preparedContext) finishFlight(r *Runtime, err error) {
	if p != nil && p.flight != nil {
		r.leaveROCheckoutFlight(p.roKey, p.flight, err)
		p.flight = nil
	}
}

func (p *preparedContext) cleanupScratch() error {
	if p == nil || p.c == nil || p.c.Scratch == "" {
		return nil
	}
	err := scratch.Release(p.c.Scratch)
	p.c.Scratch = ""
	return err
}

func (p *preparedContext) cleanupUncommitted(r *Runtime) error {
	if p == nil || p.c == nil {
		return nil
	}
	if p.sharedReadOnly {
		err := p.cleanupScratch()
		if p.createdCheckout != nil && p.manager != nil {
			cleanupCtx, cancel := context.WithTimeout(r.config.Parent.Context(), 2*time.Minute)
			cleanupCheckout := *p.createdCheckout
			cleanupCheckout.Scratch = ""
			err = errors.Join(err, p.manager.Cleanup(cleanupCtx, cleanupCheckout, cleanupCheckout.Base.Tree))
			cancel()
			p.createdCheckout = nil
		}
		return err
	}
	if p.createdCheckout != nil && p.manager != nil {
		cleanupCtx, cancel := context.WithTimeout(r.config.Parent.Context(), 2*time.Minute)
		err := p.manager.Cleanup(cleanupCtx, *p.createdCheckout, p.createdCheckout.Base.Tree)
		cancel()
		p.createdCheckout = nil
		return err
	}
	return p.cleanupScratch()
}

func (p *preparedContext) rollbackAfterEditError(r *Runtime, err error) error {
	cleanupCtx, cancel := context.WithTimeout(r.config.Parent.Context(), 2*time.Minute)
	defer cancel()
	current, readErr := r.read(cleanupCtx)
	// Treat a failed confirmation read as potentially committed so an ambiguous
	// commit paired with a storage outage never eagerly removes a live checkout.
	committed := readErr != nil || current.Contexts[p.c.ID] != nil
	if !committed {
		err = errors.Join(err, p.cleanupUncommitted(r))
	}
	p.finishFlight(r, nil)
	// A storage error can be an ambiguous commit reply. If the record
	// exists, retain a release obligation for recovery of its receipt.
	r.rollbackWorkspace(p.c)
	return err
}

func (r *Runtime) makeContext(ctx context.Context, actor string, req AgentRequest) (*ExecutionContext, error) {
	return r.makeContextWith(ctx, actor, req, contextOptions{})
}

// savedLive preserves a live task's source kind even if the parent directory
// has become a Git repository since its original execution.
func (r *Runtime) makeContextFromSource(ctx context.Context, actor string, req AgentRequest, savedLive bool) (*ExecutionContext, error) {
	return r.makeContextWith(ctx, actor, req, contextOptions{savedLive: savedLive})
}

func (r *Runtime) makeContextWith(ctx context.Context, actor string, req AgentRequest, opts contextOptions) (*ExecutionContext, error) {
	prep, err := r.prepareContext(ctx, actor, req, opts)
	if err != nil {
		return nil, err
	}
	for {
		err = r.edit(ctx, func(s *State) error {
			if req.Snapshot != "" && (prep.c.Checkout == nil || !sameCapturedCommit(s.Snapshots[req.Snapshot], &prep.c.Checkout.Base)) {
				return unavailableWorkspace()
			}
			if prep.reusedCheckout && !hasActiveCheckoutHolder(s, prep.dir, prep.c.Checkout.ID, prep.c.Checkout.Path) {
				return errSharedCheckoutGone
			}
			put(s, "context", &s.Contexts, prep.c.ID, prep.c)
			if prep.c.Checkout != nil {
				snap := prep.c.Checkout.Base
				put(s, "snapshot", &s.Snapshots, snap.ID, &snap)
			}
			return nil
		})
		if errors.Is(err, errSharedCheckoutGone) {
			prep.finishFlight(r, nil)
			if err = prep.reprepareSharedCheckout(ctx, r); err != nil {
				return nil, err
			}
			continue
		}
		if err != nil {
			return nil, prep.rollbackAfterEditError(r, err)
		}
		prep.finishFlight(r, nil)
		return prep.c, nil
	}
}

func (r *Runtime) prepareContext(ctx context.Context, actor string, req AgentRequest, opts contextOptions) (*preparedContext, error) {
	// Preparation prunes unreferenced live scratches; it must run before this
	// context's scratch exists on disk and before its record is committed.
	if err := r.prepare(ctx); err != nil {
		return nil, err
	}
	source := req.Source
	if source == "" {
		source = r.config.Root
	}
	var snapshot worktree.Snapshot
	haveSnapshot := false
	if req.Context != "" || req.Snapshot != "" {
		var lookErr error
		if err := r.look(ctx, func(s *State) {
			if req.Context != "" {
				c := s.Contexts[req.Context]
				if c == nil || c.Release != "" || c.Owner != actor && actor != r.ID {
					lookErr = errors.New("unknown execution context")
					return
				}
				// Seeding would carry a disposable copy's contents into work.
				if c.Disposable {
					lookErr = fail("invalid_args", "a disposable context cannot seed an agent or another context")
					return
				}
				source = c.Root
			}
			if req.Snapshot != "" {
				known := s.Snapshots[req.Snapshot]
				if known == nil {
					lookErr = unavailableWorkspace()
					return
				}
				snapshot = *known
				haveSnapshot = true
			}
		}); err != nil {
			return nil, err
		}
		if lookErr != nil {
			return nil, lookErr
		}
	}
	c := &ExecutionContext{ID: ids.New(), Owner: actor, Root: source, ReadOnly: req.ReadOnly, Disposable: swarmstate.IsDisposable(req), SandboxPresets: sandboxPresets(swarmstate.SandboxPresets(req), req.Sandbox)}
	// Research outside Git uses a live read-only tree. Editing requires an
	// isolated checkout even when a caller supplies an existing worktree.
	var m *worktree.Manager
	var err error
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
		referenced, err := r.referencedScratches(ctx)
		if err != nil {
			return nil, err
		}
		if c.Scratch, err = r.liveScratch(c.Root, c.ID, referenced); err != nil {
			return nil, err
		}
		return &preparedContext{c: c}, nil
	}

	if !haveSnapshot {
		if opts.preCaptured != nil {
			snapshot = *opts.preCaptured
		} else {
			snapshot, err = r.captureSource(ctx, m, source)
			if err != nil {
				return nil, err
			}
		}
	}

	// Editing and disposable contexts always receive their own exclusive
	// worktree checkout and checkout-owned scratch directory. So does a read-only
	// context whose commands run without a process sandbox: nothing would keep
	// them from writing into a tree its siblings read.
	if !req.ReadOnly || c.Disposable || !r.rootWritesDenied(c) {
		checkout, err := m.Create(ctx, snapshot)
		if err != nil {
			return nil, err
		}
		c.Root = checkout.Path
		c.Checkout = &checkout
		c.Scratch = c.Checkout.ScratchDir()
		return &preparedContext{
			c:               c,
			manager:         m,
			snapshot:        snapshot,
			createdCheckout: &checkout,
		}, nil
	}

	dir, err := r.runtimeDirectory()
	if err != nil {
		return nil, err
	}
	prep := &preparedContext{
		c:              c,
		manager:        m,
		snapshot:       snapshot,
		sharedReadOnly: true,
		dir:            dir,
		roKey:          roCheckoutKey{Source: snapshot.Source, Commit: snapshot.Commit, Tree: snapshot.Tree},
	}
	if err := prep.reprepareSharedCheckout(ctx, r); err != nil {
		return nil, err
	}
	return prep, nil
}

// rootWritesDenied reports whether a process sandbox, the parent's or one the
// context's own presets ask for, keeps a read-only context's commands from
// writing its root.
func (r *Runtime) rootWritesDenied(c *ExecutionContext) bool {
	return len(c.SandboxPresets) != 0 || r.config.Registry != nil && r.config.Registry.HasSandbox()
}

// reprepareSharedCheckout binds p (a non-disposable read-only Git context) to
// a shared immutable snapshot checkout and ensures its private scratch exists.
// Concurrent creators for the same (source, commit, tree) coalesce onto one
// CreateReadOnly call. If p became the flight leader, p.flight remains open
// until the caller commits p.c into s.Contexts (or rolls back).
func (p *preparedContext) reprepareSharedCheckout(ctx context.Context, r *Runtime) error {
	p.createdCheckout = nil
	p.reusedCheckout = false
	for {
		var reused *worktree.Checkout
		if err := r.look(ctx, func(s *State) {
			reused = findReusableReadOnlyCheckout(s, p.dir, p.snapshot)
		}); err != nil {
			return errors.Join(err, p.cleanupScratch())
		}
		var flight *roCheckoutFlight
		if reused == nil {
			var leader bool
			flight, leader = r.enterROCheckoutFlight(p.roKey)
			if !leader {
				select {
				case <-flight.Done:
					if flight.Err != nil && ctx.Err() == nil && r.ctx.Err() == nil && !errors.Is(flight.Err, context.Canceled) && !errors.Is(flight.Err, context.DeadlineExceeded) {
						return errors.Join(flight.Err, p.cleanupScratch())
					}
				case <-ctx.Done():
					return errors.Join(ctx.Err(), p.cleanupScratch())
				case <-r.ctx.Done():
					return errors.Join(r.ctx.Err(), p.cleanupScratch())
				}
				continue
			}
		}

		var checkout worktree.Checkout
		var createdCheckout *worktree.Checkout
		if reused != nil {
			checkout = worktree.Checkout{ID: reused.ID, Path: reused.Path, Base: p.snapshot}
		} else {
			created, createErr := p.manager.CreateReadOnly(ctx, p.snapshot)
			if createErr != nil {
				if flight != nil {
					r.leaveROCheckoutFlight(p.roKey, flight, createErr)
				}
				return errors.Join(createErr, p.cleanupScratch())
			}
			checkout = created
			createdCheckout = &created
		}
		p.c.Root = checkout.Path
		if p.c.Scratch == "" {
			referenced, err := r.referencedScratches(ctx)
			if err == nil {
				p.c.Scratch, err = r.readOnlyCheckoutScratch(p.c.Root, p.c.ID, referenced)
			}
			if err != nil {
				if createdCheckout != nil {
					cleanupCtx, cancel := context.WithTimeout(r.config.Parent.Context(), 2*time.Minute)
					cleanupCheckout := *createdCheckout
					cleanupCheckout.Scratch = ""
					err = errors.Join(err, p.manager.Cleanup(cleanupCtx, cleanupCheckout, cleanupCheckout.Base.Tree))
					cancel()
				}
				if flight != nil {
					r.leaveROCheckoutFlight(p.roKey, flight, nil)
				}
				return err
			}
		}
		checkout.Scratch = p.c.Scratch
		p.c.Checkout = &checkout
		p.createdCheckout = createdCheckout
		p.reusedCheckout = createdCheckout == nil
		p.flight = flight
		return nil
	}
}

func (r *Runtime) enterROCheckoutFlight(key roCheckoutKey) (*roCheckoutFlight, bool) {
	return r.roCheckouts.Enter(key)
}

func (r *Runtime) leaveROCheckoutFlight(key roCheckoutKey, flight *roCheckoutFlight, err error) {
	r.roCheckouts.Leave(key, flight, err)
}

func runtimeScratchSuffix(dir string) string {
	return strings.TrimPrefix(filepath.Base(scratch.DirFor(filepath.Join(dir, "x"))), "x")
}

func findReusableReadOnlyCheckout(s *State, dir string, snapshot worktree.Snapshot) *worktree.Checkout {
	suffix := runtimeScratchSuffix(dir)
	var best *worktree.Checkout
	swarmstate.EachROCheckoutHolder(s, "", func(other *ExecutionContext) bool {
		if best != nil && other.Checkout.ID >= best.ID {
			return false
		}
		if other.Checkout.Base.Source != snapshot.Source || other.Checkout.Base.Commit != snapshot.Commit || other.Checkout.Base.Tree != snapshot.Tree {
			return false
		}
		if !isReusableReadOnlyContextWithSuffix(suffix, other) {
			return true
		}
		if !worktree.CheckoutOnDisk(*other.Checkout) {
			return false
		}
		best = other.Checkout
		return false
	})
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
	found := false
	swarmstate.EachROCheckoutHolder(s, checkoutID, func(other *ExecutionContext) bool {
		if other.Checkout.Path != checkoutPath {
			return true
		}
		if isReusableReadOnlyContextWithSuffix(suffix, other) {
			found = true
			return false
		}
		return true
	})
	return found
}

// runtimeDirectory resolves the runtime directory, creating it, so scratch
// paths match the resolved forms policies compare against.
func (r *Runtime) runtimeDirectory() (string, error) {
	if cached := r.runtimeDir.Load(); cached != nil {
		return *cached, nil
	}
	dir, err := filepath.Abs(r.config.Directory)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return "", err
	}
	resolved, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return "", err
	}
	r.runtimeDir.Store(&resolved)
	return resolved, nil
}

// scratchPrefixes are the lengths of context-ID prefix a context's live or
// read-only scratch is named for, shortest first. The scratch is its member's
// $TMPDIR, so the name stays short enough to leave sockaddr_un room for
// ordinary socket paths; a longer prefix steps in only while a shorter name is
// held or still referenced by a record.
var scratchPrefixes = []int{8, 16, 32}

func liveScratchOwner(dir, idPrefix string) string {
	return filepath.Join(dir, "live-"+idPrefix)
}

func readOnlyScratchOwner(dir, idPrefix string) string {
	return filepath.Join(dir, "ro-"+idPrefix)
}

// reserveContextScratch reserves the scratch of context id named kind plus
// the shortest ID prefix whose name no record in referenced still points at
// and no holder has. A record keeps its name out of reuse even after its
// scratch is gone, so re-running that record's release can never reach a
// later context's scratch.
func reserveContextScratch(dir, kind, id string, referenced map[string]bool) (string, error) {
	for _, n := range scratchPrefixes {
		owner := filepath.Join(dir, kind+id[:n])
		if referenced[filepath.Base(scratch.DirFor(owner))] {
			continue
		}
		claimed, err := scratch.Reserve(owner)
		if !errors.Is(err, fs.ErrExist) {
			return claimed, err
		}
	}
	return "", fmt.Errorf("%sscratch for context %s is already held", kind, id)
}

// referencedScratches names every scratch a context record points at.
func (r *Runtime) referencedScratches(ctx context.Context) (map[string]bool, error) {
	referenced := map[string]bool{}
	err := r.look(ctx, func(s *State) {
		for _, c := range s.Contexts {
			if c.Scratch != "" {
				referenced[filepath.Base(c.Scratch)] = true
			}
		}
	})
	return referenced, err
}

func isHexID(s string) bool { return len(s) == 32 && isHex(s) }

func isHex(s string) bool {
	for i := range len(s) {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

// isScratchIDPrefix reports whether a scratch name's tail is a context-ID
// prefix, rather than a legacy live-NNNN index.
func isScratchIDPrefix(s string) bool {
	return slices.Contains(scratchPrefixes, len(s)) && isHex(s)
}

func isCanonicalLiveScratch(logical string) bool {
	if !strings.HasPrefix(logical, "live-") {
		return false
	}
	rest := strings.TrimPrefix(logical, "live-")
	if isScratchIDPrefix(rest) {
		return true
	}
	n, err := strconv.Atoi(rest)
	return err == nil && n >= 0 && logical == fmt.Sprintf("live-%04d", n)
}

func isCanonicalROScratch(logical string) bool {
	if !strings.HasPrefix(logical, "ro-") {
		return false
	}
	return isScratchIDPrefix(strings.TrimPrefix(logical, "ro-"))
}

// readOnlyScratchLogical is the owner name of c's read-only scratch, cut
// from c's own ID, or "" when c.Scratch is not one.
func readOnlyScratchLogical(suffix string, c *ExecutionContext) string {
	if c == nil || c.Scratch == "" || !isHexID(c.ID) {
		return ""
	}
	logical, ok := strings.CutSuffix(filepath.Base(c.Scratch), suffix)
	if !ok || !isCanonicalROScratch(logical) || !strings.HasPrefix(c.ID, strings.TrimPrefix(logical, "ro-")) {
		return ""
	}
	return logical
}

func isReadOnlyContextScratchWithSuffix(suffix string, c *ExecutionContext) bool {
	return readOnlyScratchLogical(suffix, c) != ""
}

// readOnlyCheckoutScratch claims a unique private scratch directory for a
// read-only context sharing a Git snapshot checkout. No fixed cap applies.
func (r *Runtime) readOnlyCheckoutScratch(root, id string, referenced map[string]bool) (string, error) {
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
	return reserveContextScratch(dir, "ro-", id, referenced)
}

// countLiveScratches counts active live-tree scratch directories belonging to
// this runtime directory in every private scratch root, since a release
// searches them all: a scratch kept in a former root still holds capacity.
func countLiveScratches(dir string) (int, error) {
	suffix := runtimeScratchSuffix(dir)
	seen := map[string]bool{}
	count := 0
	for _, root := range scratch.PrivateRoots() {
		entries, err := os.ReadDir(root)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return 0, err
		}
		for _, entry := range entries {
			base := strings.TrimSuffix(entry.Name(), ".owner")
			if seen[base] || !strings.HasSuffix(base, suffix) {
				continue
			}
			logical := strings.TrimSuffix(base, suffix)
			if !isCanonicalLiveScratch(logical) {
				continue
			}
			path := filepath.Join(root, base)
			if info, err := os.Lstat(path); err != nil || !info.IsDir() {
				continue
			}
			expectedOwner := filepath.Join(dir, logical)
			if ownerBytes, err := os.ReadFile(path + ".owner"); err == nil && string(ownerBytes) != expectedOwner {
				continue
			}
			seen[base] = true
			count++
		}
	}
	return count, nil
}

// lockLiveScratches holds the runtime directory's live-scratch lock, which
// arbitrates the cap with every runtime sharing the directory. Where file
// locks are unsupported only liveScratchMu serializes claims.
func lockLiveScratches(dir string) (func(), error) {
	f, err := os.OpenFile(filepath.Join(dir, "live-scratch.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err := filelock.Lock(f); err != nil && !errors.Is(err, filelock.ErrUnsupported) {
		f.Close()
		return nil, err
	}
	return func() { f.Close() }, nil
}

// liveScratch claims the private scratch directory of a context observing a
// live tree: a unique per-context directory in the runtime scratch root, which
// is outside both the observed root and the private home, so the member's own
// sandbox can grant it while siblings deny it. When the scratch root would
// fall inside the observed tree (polly run from the directory that holds it),
// a scratch there would be inside the read-only island, so the context gets
// none and keeps denying every write. When MaxWorktrees > 0, that explicit cap
// bounds live scratches; when MaxWorktrees == 0, live scratches grow without
// an artificial cap.
func (r *Runtime) liveScratch(root, id string, referenced map[string]bool) (string, error) {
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
	if r.config.MaxWorktrees > 0 {
		r.liveScratchMu.Lock()
		defer r.liveScratchMu.Unlock()
		unlock, err := lockLiveScratches(dir)
		if err != nil {
			return "", err
		}
		defer unlock()
		count, err := countLiveScratches(dir)
		if err != nil {
			return "", err
		}
		if count >= r.config.MaxWorktrees {
			return "", errors.New("scratch capacity exhausted; clean up unused contexts")
		}
	}
	return reserveContextScratch(dir, "live-", id, referenced)
}

// pruneLiveScratch removes per-context scratch directories (live-tree and
// shared read-only checkout scratches) no record references, such as those a
// crashed run left behind. Exclusive checkout scratches follow their checkouts
// instead.
func (r *Runtime) pruneLiveScratch(live map[string]bool) {
	dir, err := r.runtimeDirectory()
	if err != nil {
		return
	}
	scratch.Sweep()
	root := scratch.Root()
	suffix := runtimeScratchSuffix(dir)
	if entries, err := os.ReadDir(root); err == nil {
		seen := map[string]bool{}
		for _, entry := range entries {
			base := strings.TrimSuffix(entry.Name(), ".owner")
			if seen[base] || !strings.HasSuffix(base, suffix) {
				continue
			}
			seen[base] = true
			logical := strings.TrimSuffix(base, suffix)
			if !isCanonicalLiveScratch(logical) && !isCanonicalROScratch(logical) {
				continue
			}
			path := filepath.Join(root, base)
			if live[path] {
				continue
			}
			expectedOwner := filepath.Join(dir, logical)
			ownerBytes, ownerErr := os.ReadFile(path + ".owner")
			if ownerErr == nil {
				if string(ownerBytes) != expectedOwner {
					continue
				}
				_ = scratch.ReleaseOwned(path, expectedOwner)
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
	return r.lockKeyed(&r.checkoutLocks, id)
}

func (r *Runtime) lockContext(id string) func() {
	return r.lockKeyed(&r.contextLocks, id)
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
