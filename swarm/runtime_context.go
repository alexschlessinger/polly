package swarm

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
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

func (r *Runtime) makeContext(ctx context.Context, actor string, req AgentRequest) (*ExecutionContext, error) {
	return r.makeContextFromSource(ctx, actor, req, false)
}

// savedLive preserves a live task's source kind even if the parent directory
// has become a Git repository since its original execution.
func (r *Runtime) makeContextFromSource(ctx context.Context, actor string, req AgentRequest, savedLive bool) (*ExecutionContext, error) {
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
	if savedLive {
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
	} else {
		var snapshot worktree.Snapshot
		if req.Snapshot != "" {
			known := s.Snapshots[req.Snapshot]
			if known == nil {
				return nil, unavailableWorkspace()
			}
			snapshot = *known
		} else {
			snapshot, err = m.Capture(ctx, source)
			if err != nil {
				return nil, err
			}
		}
		checkout, err := m.Create(ctx, snapshot)
		if err != nil {
			return nil, err
		}
		c.Root = checkout.Path
		c.Checkout = &checkout
	}
	if c.Checkout != nil {
		c.Scratch = c.Checkout.ScratchDir()
	} else if c.Scratch, err = r.liveScratch(c.Root, c.ID); err != nil {
		return nil, err
	}
	err = r.edit(ctx, func(s *State) error {
		if req.Snapshot != "" && (c.Checkout == nil || !sameCapturedCommit(s.Snapshots[req.Snapshot], &c.Checkout.Base)) {
			return unavailableWorkspace()
		}
		put(s, "context", &s.Contexts, c.ID, c)
		if c.Checkout != nil {
			snapshot := c.Checkout.Base
			put(s, "snapshot", &s.Snapshots, snapshot.ID, &snapshot)
		}
		return nil
	})
	if err != nil {
		cleanupCtx, cancel := context.WithTimeout(r.config.Parent.Context(), 2*time.Minute)
		defer cancel()
		if c.Checkout != nil {
			err = errors.Join(err, m.Cleanup(cleanupCtx, *c.Checkout, c.Checkout.Base.Tree))
		} else if c.Scratch != "" {
			err = errors.Join(err, scratch.Release(c.Scratch))
		}
		// A storage error can be an ambiguous commit reply. If the record
		// exists, retain a release obligation for recovery of its receipt.
		r.rollbackWorkspace(c)
		return nil, err
	}
	return c, err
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

// liveScratchSlots names the reserved live scratch slots, in order. They are
// the logical names scratch.DirFor maps into the scratch root; fixed names
// make allocation deterministic and reclaimable, and policy hides the whole
// scratch root rather than denying these names one by one.
func (r *Runtime) liveScratchSlots(dir string) []string {
	slots := make([]string, r.liveScratchCount())
	for n := range slots {
		slots[n] = liveScratchSlot(dir, n)
	}
	return slots
}

func (r *Runtime) liveScratchCount() int {
	if r.config.MaxWorktrees > 0 {
		return r.config.MaxWorktrees
	}
	return 512
}

func liveScratchSlot(dir string, n int) string {
	return filepath.Join(dir, fmt.Sprintf("live-%04d", n))
}

// liveScratch claims the private scratch directory of a context observing a
// live tree: a free reserved slot in the runtime scratch root, which
// is outside both the observed root and the private home, so the member's own
// sandbox can grant it while siblings deny it. When the scratch root would
// fall inside the observed tree (polly run from the directory that holds it),
// a scratch there would be inside the read-only island, so the context gets
// none and keeps denying every write.
func (r *Runtime) liveScratch(root, id string) (string, error) {
	dir, err := r.runtimeDirectory()
	if err != nil {
		return "", err
	}
	if sandbox.PathWithin(scratch.Root(), root) {
		return "", nil
	}
	// Start after the last slot claimed: the ones before it are usually
	// still taken, and trying each costs a system call. The search wraps, so
	// a released slot is found again.
	count := r.liveScratchCount()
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

// pruneLiveScratch removes scratch directories of live-tree contexts no
// record references, such as those a crashed run left behind. Checkout
// scratches follow their slots instead.
func (r *Runtime) pruneLiveScratch(live map[string]bool) {
	dir, err := r.runtimeDirectory()
	if err != nil {
		return
	}
	scratch.Sweep()
	for _, slot := range r.liveScratchSlots(dir) {
		if entry := scratch.DirFor(slot); !live[entry] {
			scratch.Release(entry)
		}
	}
	// A hold no refresh record names is a refresh that never launched.
	if holds, _ := filepath.Glob(filepath.Join(scratch.Root(), heldScratchName(r.ID, "*"))); len(holds) > 0 {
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
