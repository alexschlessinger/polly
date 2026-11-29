package swarm

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/alexschlessinger/pollytool/internal/scratch"
	"github.com/alexschlessinger/pollytool/workflow"
)

// contextCleanupTree proves the copy is unchanged or exactly matches an
// integrated task. Callers enforce their own activity and ownership rules and
// hold the context lock while checking and releasing it.
func (r *Runtime) contextCleanupTree(ctx context.Context, s *State, c *ExecutionContext) (string, error) {
	if c.Checkout == nil {
		return "", nil
	}
	m, err := r.manager(ctx)
	if err != nil {
		return "", err
	}
	// Nothing a disposable copy holds is work, so there is nothing to prove;
	// removeContextFiles discards it.
	if c.Disposable {
		return "", nil
	}
	if c.Release == WorkspaceReleasing {
		present, err := m.CheckoutPresent(ctx, *c.Checkout)
		if err != nil {
			return "", err
		}
		if !present {
			return "", nil
		}
	}
	// A copy still at its base needs no snapshot; the cheap check declines
	// whenever an edit could hide from it, and the capture then decides.
	if unchanged, err := m.Unchanged(ctx, *c.Checkout); err != nil {
		return "", err
	} else if unchanged {
		return c.Checkout.Base.Tree, nil
	}
	current, err := m.Capture(ctx, c.Root)
	if err != nil {
		return "", err
	}
	if current.Tree == c.Checkout.Base.Tree {
		return current.Tree, nil
	}
	for _, task := range s.Tasks {
		snapshot := s.Snapshots[task.Snapshot]
		if !c.ReadOnly && task.Status == "done" && snapshot != nil && snapshot.Source == c.Root && snapshot.Tree == current.Tree {
			return current.Tree, nil
		}
	}
	return "", &workflow.Error{Code: "unintegrated_changes", Message: "context contains unintegrated tree " + current.Tree + "; retained at " + c.Root, Result: map[string]any{"context": c.ID, "root": c.Root}}
}

type cleanupProofKey struct {
	checkoutID string
	baseTree   string
	releasing  bool
}

type cleanupProofResult struct {
	tree string
	err  error
}

// contextCleanupTreeCached calls contextCleanupTree at most once per distinct
// shared read-only checkout within a single cleanup or release pass.
func (r *Runtime) contextCleanupTreeCached(ctx context.Context, s *State, c *ExecutionContext, memo map[cleanupProofKey]cleanupProofResult) (string, error) {
	if memo == nil || c == nil || !c.ReadOnly || c.Disposable || c.Checkout == nil || c.Checkout.ID == "" {
		return r.contextCleanupTree(ctx, s, c)
	}
	key := cleanupProofKey{checkoutID: c.Checkout.ID, baseTree: c.Checkout.Base.Tree, releasing: c.Release == WorkspaceReleasing}
	if cached, ok := memo[key]; ok {
		return cached.tree, cached.err
	}
	tree, err := r.contextCleanupTree(ctx, s, c)
	memo[key] = cleanupProofResult{tree: tree, err: err}
	return tree, err
}

// markReleasing records provenance and release for every context in one
// transaction, before any file changes, together with a discard the user
// asked for. Callers hold launchMu and parentTools and exclude active
// context operations.
func (r *Runtime) markReleasing(ctx context.Context, contexts []*ExecutionContext) error {
	return r.edit(ctx, func(s *State) error {
		for _, c := range contexts {
			stored := ownContext(s, c.ID)
			if stored == nil {
				return errors.New("unknown execution context")
			}
			stored.Release = WorkspaceReleasing
			if c.Disposable {
				stored.Disposable = true
			}
		}
		return nil
	})
}

// finishRelease closes the workflow tool bindings of contexts whose
// release is recorded, waits for that record to reach the disk, removes
// their files, and deletes their records in one transaction. A context whose removal fails stays Releasing for a later
// cleanup while the others still finish. Callers hold the context locks and
// must have constructed the worktree manager when any context has a checkout.
func (r *Runtime) finishRelease(ctx context.Context, contexts []*ExecutionContext, trees map[string]string) (removed []string, err error) {
	defer func() {
		for _, c := range contexts {
			r.notifyRelease(c.ID)
		}
	}()
	// A canceled caller cannot strand cleanup halfway through release.
	// Parent lease loss still cancels this bounded finishing phase.
	finishCtx, cancel := context.WithTimeout(r.config.Parent.Context(), 2*time.Minute+10*time.Second*time.Duration(len(contexts)))
	defer cancel()
	// Removed files cannot be put back, and a restart finishes a release only
	// from its record: without one it finds a live context whose files are
	// gone. So the record has to be on disk before the first file goes.
	if err := r.syncStore(finishCtx); err != nil {
		return nil, err
	}
	dir, dirErr := r.runtimeDirectory()
	var roSuffix string
	if dirErr == nil {
		roSuffix = runtimeScratchSuffix(dir)
	}
	var errs []error
	type checkoutGroup struct {
		checkoutID string
		contexts   []*ExecutionContext
	}
	sharedByID := map[string]*checkoutGroup{}
	var sharedOrder []string
	var direct []*ExecutionContext
	for _, c := range contexts {
		// Bound tools and MCP servers hold grants on the directory; they go
		// before the directory can be reused by the next checkout, and so
		// do the processes the member's commands left running in it.
		r.unbindContext(c.ID)
		r.reapContextProcesses(c)
		if c.Checkout != nil && dirErr == nil && r.isSharedCheckoutContext(roSuffix, c) {
			g := sharedByID[c.Checkout.ID]
			if g == nil {
				g = &checkoutGroup{checkoutID: c.Checkout.ID}
				sharedByID[c.Checkout.ID] = g
				sharedOrder = append(sharedOrder, c.Checkout.ID)
			}
			g.contexts = append(g.contexts, c)
		} else {
			direct = append(direct, c)
		}
	}
	for _, c := range direct {
		if e := r.removeContextFiles(finishCtx, c, trees[c.ID]); e != nil {
			errs = append(errs, fmt.Errorf("context %s: %w", c.ID, e))
			continue
		}
		removed = append(removed, c.ID)
	}
	sort.Strings(sharedOrder)
	var checkoutUnlocks []func()
	unlockCheckouts := func() {
		for i := len(checkoutUnlocks) - 1; i >= 0; i-- {
			checkoutUnlocks[i]()
		}
		checkoutUnlocks = nil
	}
	defer unlockCheckouts()
	for _, checkoutID := range sharedOrder {
		g := sharedByID[checkoutID]
		var ready []*ExecutionContext
		readySet := make(map[string]bool, len(g.contexts))
		for _, c := range g.contexts {
			if e := r.releaseReadOnlyScratch(dir, roSuffix, c); e != nil {
				errs = append(errs, fmt.Errorf("context %s: %w", c.ID, e))
				continue
			}
			ready = append(ready, c)
			readySet[c.ID] = true
		}
		if len(ready) == 0 {
			continue
		}
		// Hold the per-checkout lock until after the single batched r.edit
		// drops these context records from s.Contexts, so concurrent releases
		// sharing checkoutID strictly serialize their ref-count check and drop.
		checkoutUnlocks = append(checkoutUnlocks, r.lockCheckout(checkoutID))
		s, readErr := r.read(finishCtx)
		if readErr != nil {
			errs = append(errs, fmt.Errorf("checkout %s: %w", checkoutID, readErr))
			continue
		}
		otherRefs := 0
		for id, other := range s.Contexts {
			if other != nil && other.Checkout != nil && other.Checkout.ID == checkoutID && !readySet[id] {
				otherRefs++
			}
		}
		if otherRefs > 0 {
			for _, c := range ready {
				removed = append(removed, c.ID)
			}
			continue
		}
		m := r.worktrees
		if m == nil {
			var mErr error
			m, mErr = r.manager(finishCtx)
			if mErr != nil {
				for _, c := range ready {
					errs = append(errs, fmt.Errorf("context %s: %w", c.ID, mErr))
				}
				continue
			}
		}
		allDisposable := true
		tree := ""
		for _, c := range ready {
			if !c.Disposable {
				allDisposable = false
				if t := trees[c.ID]; t != "" && tree == "" {
					tree = t
				}
			}
		}
		checkout := *ready[0].Checkout
		checkout.Scratch = "" // per-context scratch was already released above
		var rmErr error
		if allDisposable {
			rmErr = m.FinishDiscard(finishCtx, checkout)
		} else {
			rmErr = m.FinishCleanup(finishCtx, checkout, tree)
		}
		if rmErr != nil {
			for _, c := range ready {
				errs = append(errs, fmt.Errorf("context %s: %w", c.ID, rmErr))
			}
			continue
		}
		for _, c := range ready {
			removed = append(removed, c.ID)
		}
	}
	var wake []string
	if len(removed) > 0 {
		if e := r.edit(finishCtx, func(s *State) error {
			// One pass over the members, however many contexts went.
			holders := make(map[string][]string, len(removed))
			for _, id := range removed {
				holders[id] = nil
			}
			for key, member := range s.Members {
				if _, gone := holders[member.Context]; gone {
					holders[member.Context] = append(holders[member.Context], key)
				}
			}
			for _, id := range removed {
				for _, key := range holders[id] {
					member := ownMember(s, key)
					if c := s.Contexts[id]; c != nil {
						member.SandboxPresets = sandboxPresets(member.SandboxPresets, c.SandboxPresets...)
					}
					member.Context = ""
					wake = append(wake, member.ID)
				}
				drop(s, "context", &s.Contexts, id)
			}
			return nil
		}); e != nil {
			return nil, errors.Join(append(errs, e)...)
		}
	}
	unlockCheckouts()
	for _, id := range wake {
		r.wake(id)
	}
	return removed, errors.Join(errs...)
}

func (r *Runtime) isSharedCheckoutContext(roSuffix string, c *ExecutionContext) bool {
	if c == nil || c.Checkout == nil || c.Checkout.ID == "" {
		return false
	}
	if c.Scratch == "" {
		return c.ReadOnly
	}
	return isReadOnlyContextScratchWithSuffix(roSuffix, c)
}

func (r *Runtime) releaseReadOnlyScratch(dir, roSuffix string, c *ExecutionContext) error {
	if c == nil || c.Scratch == "" {
		return nil
	}
	if !isReadOnlyContextScratchWithSuffix(roSuffix, c) {
		return fmt.Errorf("not a runtime-owned read-only scratch: %s", c.Scratch)
	}
	return scratch.ReleaseOwned(c.Scratch, readOnlyScratchSlot(dir, c.ID))
}

func (r *Runtime) removeContextFiles(ctx context.Context, c *ExecutionContext, tree string) error {
	if c.Checkout != nil {
		checkout := *c.Checkout
		// Older checkout manifests recomputed scratch from the active root;
		// the execution context retained the actual path across restarts.
		if c.Scratch != "" {
			checkout.Scratch = c.Scratch
		}
		if c.Disposable {
			return r.worktrees.FinishDiscard(ctx, checkout)
		}
		return r.worktrees.FinishCleanup(ctx, checkout, tree)
	}
	if c.Scratch == "" {
		return nil
	}
	dir, err := r.runtimeDirectory()
	if err != nil {
		return err
	}
	// The retained root need not be the active one, and its slot may exceed
	// today's allocation capacity. Derive a canonical logical slot, then
	// require both the exact scratch name and its protected owner record.
	name := filepath.Base(c.Scratch)
	index, _, _ := strings.Cut(strings.TrimPrefix(name, "live-"), "-")
	if n, err := strconv.Atoi(index); err == nil && n >= 0 {
		slot := filepath.Join(dir, fmt.Sprintf("live-%04d", n))
		if name == filepath.Base(scratch.DirFor(slot)) {
			return scratch.ReleaseOwned(c.Scratch, slot)
		}
	}
	// Before the separate root, live scratches were immediate children of
	// runtime/scratch. A saved path is not authority to delete other data.
	if filepath.IsAbs(c.Scratch) && filepath.Clean(c.Scratch) == c.Scratch && filepath.Dir(c.Scratch) == filepath.Join(dir, "scratch") && strings.HasPrefix(filepath.Base(c.Scratch), "live-") {
		return scratch.RemoveAll(c.Scratch)
	}
	return fmt.Errorf("not a runtime-owned live scratch: %s", c.Scratch)
}
