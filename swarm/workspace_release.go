package swarm

import (
	"context"
	"errors"
	"fmt"
	"sync"

	swarmstate "github.com/alexschlessinger/pollytool/swarm/internal/state"
	"github.com/alexschlessinger/pollytool/workflow"
)

// releaseEligible only judges saved obligations and runtime reservations.
// Filesystem evidence is checked separately while holding the context lock.
func releaseEligible(s *State, c *ExecutionContext, active map[string]*invocation, reserved func(string) bool) (bool, string) {
	return releaseEligibleHeld(s, c, active, reserved, memberHolds(s))
}

// releaseEligibleHeld is releaseEligible for a caller judging many contexts
// of one state, which reads the members' obligations once.
func releaseEligibleHeld(s *State, c *ExecutionContext, active map[string]*invocation, reserved func(string) bool, holds map[string]string) (bool, string) {
	if c == nil || c.Release != "" {
		return false, "workspace is already releasing or retained"
	}
	m := s.Members[c.Owner]
	if m == nil || m.Context != c.ID || c.Owner != m.ID {
		return false, "workspace is not the member's current workspace"
	}
	if ok, why := memberFree(s, m, active, holds); !ok {
		return false, why
	}
	if m.Controller != "" && reserved(m.Controller) {
		return false, "member is reserved by a running workflow"
	}
	return true, ""
}

func memberReleaseEligible(s *State, m *Member, active map[string]*invocation) (bool, string) {
	return memberFree(s, m, active, memberHolds(s))
}

// memberHolds gives, for each member with an open task or an unresolved
// integration, that reason to keep its workspace.
func memberHolds(s *State) map[string]string {
	holds := map[string]string{}
	for _, t := range s.Tasks {
		if t.Status != "done" && t.Status != "canceled" {
			holds[t.Owner] = "member has an open task"
		}
	}
	for _, a := range s.Applies {
		if !uncertainApply(a) {
			continue
		}
		for _, ref := range a.Tasks {
			if t := s.Tasks[ref.Task]; t != nil && holds[t.Owner] == "" {
				holds[t.Owner] = "member has an unresolved integration"
			}
		}
	}
	return holds
}

func memberFree(s *State, m *Member, active map[string]*invocation, holds map[string]string) (bool, string) {
	if active[m.ID] != nil {
		return false, "member is executing"
	}
	if e := s.Executions[m.Execution]; e != nil {
		switch e.Status {
		case "queued", "running", "waiting", "paused":
			return false, "member has an active or paused execution"
		}
	}
	if why := holds[m.ID]; why != "" {
		return false, why
	}
	return true, ""
}

func explicitReleaseEligible(s *State, c *ExecutionContext, controller string, active map[string]*invocation) (bool, string) {
	if c == nil || controller == "" {
		return false, "unknown workspace"
	}
	if c.Owner == controller {
		return true, ""
	}
	m := s.Members[c.Owner]
	if m == nil || m.Context != c.ID || m.Controller != controller {
		return false, "workspace belongs to another controller"
	}
	return memberReleaseEligible(s, m, active)
}

// releaseEligibleNow judges c against the live invocations and workflows.
func (r *Runtime) releaseEligibleNow(s *State, c *ExecutionContext) (bool, string) {
	return r.releaseEligibleHeldNow(s, c, memberHolds(s))
}

func (r *Runtime) releaseEligibleHeldNow(s *State, c *ExecutionContext, holds map[string]string) (bool, string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return releaseEligibleHeld(s, c, r.active, func(id string) bool { return r.workflowCancels[id] != nil }, holds)
}

// explicitReleaseEligibleNow is releaseEligibleNow for a workflow's own release.
func (r *Runtime) explicitReleaseEligibleNow(s *State, c *ExecutionContext, controller string) (bool, string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return explicitReleaseEligible(s, c, controller, r.active)
}

type contextLock struct {
	mu    sync.Mutex
	users int
}

func (r *Runtime) tryLockKeyed(table *map[string]*contextLock, id string) (func(), bool) {
	r.mu.Lock()
	if *table == nil {
		*table = map[string]*contextLock{}
	}
	entry := (*table)[id]
	if entry == nil {
		entry = &contextLock{}
		(*table)[id] = entry
	}
	if !entry.mu.TryLock() {
		r.mu.Unlock()
		return nil, false
	}
	entry.users++
	r.mu.Unlock()
	return func() {
		entry.mu.Unlock()
		r.releaseKeyedLock(table, id, entry)
	}, true
}

func (r *Runtime) lockKeyed(table *map[string]*contextLock, id string) func() {
	r.mu.Lock()
	if *table == nil {
		*table = map[string]*contextLock{}
	}
	entry := (*table)[id]
	if entry == nil {
		entry = &contextLock{}
		(*table)[id] = entry
	}
	entry.users++
	r.mu.Unlock()
	entry.mu.Lock()
	return func() {
		entry.mu.Unlock()
		r.releaseKeyedLock(table, id, entry)
	}
}

func (r *Runtime) releaseKeyedLock(table *map[string]*contextLock, id string, entry *contextLock) {
	r.mu.Lock()
	entry.users--
	if entry.users == 0 && (*table)[id] == entry {
		delete(*table, id)
	}
	r.mu.Unlock()
}

func (r *Runtime) tryLockContext(id string) (func(), bool) {
	return r.tryLockKeyed(&r.contextLocks, id)
}

func (r *Runtime) releaseSignal(id string) <-chan struct{} {
	r.releaseMu.Lock()
	defer r.releaseMu.Unlock()
	if r.releaseSignals == nil {
		r.releaseSignals = map[string]chan struct{}{}
	}
	ch := r.releaseSignals[id]
	if ch == nil {
		ch = make(chan struct{})
		r.releaseSignals[id] = ch
	}
	return ch
}
func (r *Runtime) notifyRelease(id string) {
	r.releaseMu.Lock()
	defer r.releaseMu.Unlock()
	if ch := r.releaseSignals[id]; ch != nil {
		close(ch)
		delete(r.releaseSignals, id)
	}
}

// scheduleRelease coalesces requests; it never waits for global scheduler locks.
func (r *Runtime) scheduleRelease() {
	r.releaseMu.Lock()
	defer r.releaseMu.Unlock()
	if r.releaseStopped {
		return
	}
	r.releasePending = true
	if r.releaseRunning {
		return
	}
	r.releaseRunning = true
	r.wg.Add(1)
	go func() {
		defer r.wg.Done()
		for {
			r.releaseMu.Lock()
			if r.releaseStopped || !r.releasePending {
				r.releaseRunning = false
				r.releaseMu.Unlock()
				r.changed()
				return
			}
			r.releasePending = false
			r.releaseMu.Unlock()
			if _, err := r.releaseWorkspaces(r.ctx); err != nil && r.ctx.Err() == nil {
				r.event("release_incomplete", "", err.Error())
			}
		}
	}()
}

// Maintenance serializes automatic release, targeted release, cleanup and forget.
// Acquire it before context or scheduler locks so queued cleanup never prevents
// the worker from obtaining launchMu/parentTools to finish its current pass.
func (r *Runtime) lockMaintenance(ctx context.Context) (func(), error) {
	r.releaseMu.Lock()
	if r.maintenance == nil {
		r.maintenance = make(chan struct{}, 1)
	}
	ch := r.maintenance
	r.releaseMu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := r.ctx.Err(); err != nil {
		return nil, err
	}
	select {
	case ch <- struct{}{}:
		return func() { <-ch }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-r.ctx.Done():
		return nil, r.ctx.Err()
	}
}

func releasedWorkspace(s *State, id string) bool {
	for _, e := range s.Executions {
		if e.Workspace == id {
			return true
		}
	}
	return false
}

// releaseWorkspace reports the selected workspace's actual outcome. It does not
// schedule a family-wide pass or turn an eligibility refusal into success.
func (r *Runtime) releaseWorkspace(ctx context.Context, id string) (any, error) {
	// Like the automatic worker, explicit release must finish its durable
	// removal receipt before Close allows the parent lease to be closed.
	done, err := r.trackOperation()
	if err != nil {
		return nil, err
	}
	defer done()
	unlock, err := r.lockMaintenance(ctx)
	if err != nil {
		return nil, err
	}
	defer unlock()
	s, err := r.read(ctx)
	if err != nil {
		return nil, err
	}
	if id == "" || s.Contexts[id] == nil && !releasedWorkspace(s, id) {
		return nil, fmt.Errorf("unknown context %q; use items[].context from list_agents({details:true})", id)
	}
	if s.Contexts[id] != nil {
		if _, err := r.releaseWorkspacesLocked(ctx, id); err != nil {
			return nil, err
		}
		s, err = r.read(ctx)
		if err != nil {
			return nil, err
		}
	}
	c := s.Contexts[id]
	if c == nil {
		return map[string]any{"context": id, "status": "released"}, nil
	}
	if c.Release == WorkspaceRetained {
		return map[string]any{"context": id, "status": "retained", "reason": c.Reason}, nil
	}
	ok, why := r.releaseEligibleNow(s, c)
	status := "ineligible"
	if ok || c.Release == WorkspaceReleasing {
		status, why = "busy", "workspace is in use by another operation; retry when it finishes"
	}
	return map[string]any{"context": id, "status": status, "reason": why}, nil
}

func (r *Runtime) releaseWorkspaces(ctx context.Context) (int, error) {
	unlock, err := r.lockMaintenance(ctx)
	if err != nil {
		return 0, err
	}
	defer unlock()
	return r.releaseWorkspacesLocked(ctx, "")
}

func (r *Runtime) releaseWorkspacesLocked(ctx context.Context, only string) (int, error) {
	s, err := r.read(ctx)
	if err != nil {
		return 0, err
	}
	var held []func()
	var heldIDs []string
	var verified []*ExecutionContext
	trees := map[string]string{}
	var errs []error
	defer func() {
		for _, unlock := range held {
			unlock()
		}
		for _, id := range heldIDs {
			r.notifyRelease(id)
		}
	}()
	holds := memberHolds(s)
	proofMemo := map[cleanupProofKey]cleanupProofResult{}
	for _, id := range sortedInspectionIDs(s.Contexts) {
		if only != "" && id != only {
			continue
		}
		c := s.Contexts[id]
		if ok, _ := r.releaseEligibleHeldNow(s, c, holds); !ok && c.Release != WorkspaceReleasing {
			continue
		}
		unlock, ok := r.tryLockContext(id)
		if !ok {
			continue
		}
		held = append(held, unlock)
		heldIDs = append(heldIDs, id)
		tree, err := r.contextCleanupTreeCached(ctx, s, c, proofMemo)
		if err != nil {
			errs = append(errs, r.releaseFailure(ctx, c, err))
			r.notifyRelease(id)
			continue
		}
		verified = append(verified, c)
		trees[id] = tree
	}
	if len(verified) == 0 {
		return 0, errors.Join(errs...)
	}
	r.launchMu.Lock()
	r.parentTools.Lock()
	if r.closing {
		r.parentTools.Unlock()
		r.launchMu.Unlock()
		return 0, context.Canceled
	}
	var marked []*ExecutionContext
	err = r.edit(ctx, func(s *State) error {
		holds := memberHolds(s)
		for _, proof := range verified {
			c := s.Contexts[proof.ID]
			if c == nil {
				continue
			}
			if ok, _ := r.releaseEligibleHeldNow(s, c, holds); ok || c.Release == WorkspaceReleasing {
				c = ownContext(s, proof.ID)
				c.Release = WorkspaceReleasing
				c.Reason = ""
				marked = append(marked, c)
			}
		}
		return nil
	})
	r.parentTools.Unlock()
	r.launchMu.Unlock()
	if err != nil {
		for _, c := range verified {
			errs = append(errs, r.releaseFailure(ctx, c, err))
		}
		return 0, errors.Join(errs...)
	}
	removed, err := r.finishRelease(marked, trees)
	if err != nil {
		remaining, readErr := r.read(ctx)
		errs = append(errs, err, readErr)
		if readErr == nil {
			for _, c := range marked {
				if remaining.Contexts[c.ID] != nil {
					errs = append(errs, r.releaseFailure(ctx, c, err))
				}
			}
		}
	}
	r.releaseMu.Lock()
	for _, id := range removed {
		delete(r.releaseFailures, id)
	}
	r.releaseMu.Unlock()
	return len(removed), errors.Join(errs...)
}

func (r *Runtime) releaseFailure(ctx context.Context, c *ExecutionContext, err error) error {
	if ctx.Err() != nil {
		return err
	}
	var refusal *workflow.Error
	retain := errors.As(err, &refusal) && refusal.Code == "unintegrated_changes"
	r.releaseMu.Lock()
	if r.releaseFailures == nil {
		r.releaseFailures = map[string]int{}
	}
	r.releaseFailures[c.ID]++
	retain = retain || r.releaseFailures[c.ID] >= 3
	if !retain && !r.releaseStopped {
		r.releasePending = true
	}
	r.releaseMu.Unlock()
	if retain {
		saveErr := r.edit(ctx, func(s *State) error {
			if saved := ownContext(s, c.ID); saved != nil {
				saved.Release = WorkspaceRetained
				saved.Reason = fmt.Sprintf("%v; inspect the workspace or /swarm cleanup %s", err, c.ID)
			}
			return nil
		})
		return errors.Join(err, saveErr)
	}
	return err
}

// ensureWorkspace resolves provenance before looking at the current workspace.
// The caller holds launchMu; context access is tried, never awaited under it.
func (r *Runtime) ensureWorkspace(ctx context.Context, s *State, m *Member, task *Task) (observed string, fresh *ExecutionContext, unlock func(), err error) {
	observed = m.Context
	if task != nil {
		if err = validateRequirement(task, m.ReadOnly); err != nil {
			return
		}
	}
	snapshot, source := continuationSource(s, m, task)
	if err = r.validateWorkspaceSource(ctx, s, snapshot, source); err != nil {
		return
	}
	c := s.Contexts[observed]
	if c != nil && c.Release == WorkspaceRetained {
		err = fail("workspace_retained", "member's workspace was retained: "+c.Reason)
		return
	}
	if c == nil || c.Release == WorkspaceReleasing {
		presets := m.SandboxPresets
		if c != nil {
			presets = sandboxPresets(presets, c.SandboxPresets...)
		}
		presets = sandboxPresets(presets, r.config.AgentSandbox)
		restoreReq := AgentRequest{ReadOnly: m.ReadOnly, Snapshot: snapshot, Source: source}
		swarmstate.SetSandboxPresets(&restoreReq, presets)
		fresh, err = r.makeContextFromSource(ctx, m.ID, restoreReq, snapshot == "")
		if err != nil {
			return
		}
		c = fresh
	}
	var ok bool
	unlock, ok = r.tryLockContext(c.ID)
	if !ok {
		err = fail("context_busy", "workspace is being used or released; retry")
		return
	}
	linked := task != nil && (task.Follows != "" && task.Status == "pending" || task.Status == "done" || deliveringTask(s, task))
	checkClean := linked && !m.ReadOnly && fresh == nil && c.Checkout != nil
	dirtyMsg := fmt.Sprintf("member's workspace contains edits beyond commit %s; release the workspace and retry", snapshotCommit(s, snapshot))
	err = r.verifyWorkspaceBaseline(ctx, s, c, snapshot, source, checkClean, dirtyMsg)
	return
}

func (r *Runtime) verifyWorkspaceBaseline(ctx context.Context, s *State, c *ExecutionContext, snapshot, source string, checkClean bool, dirtyMsg string) error {
	actual, root := workspaceSource(c)
	if !sameBaseline(s, actual, snapshot) || root != source {
		return workspaceMismatch(s, c, snapshot, source)
	}
	if !checkClean {
		return nil
	}
	manager, err := r.manager(ctx)
	if err != nil {
		return err
	}
	current, err := manager.Capture(ctx, c.Root)
	if err != nil {
		return err
	}
	if current.Tree != s.Snapshots[snapshot].Tree {
		return fail("workspace_mismatch", dirtyMsg)
	}
	return nil
}

// rollbackWorkspace leaves a durable cleanup obligation. The coalesced worker
// obtains global locks only after the launch wrapper has returned and unlocked.
func (r *Runtime) rollbackWorkspace(c *ExecutionContext) {
	r.rollbackWorkspaceWithScratch(c, "")
}

// A refresh may have adopted its parked scratch before its launch failed.
// Restore the hold only after proving the new workspace was not assigned:
// an error confirming a committed launch must leave that workspace intact.
func (r *Runtime) rollbackWorkspaceWithScratch(c *ExecutionContext, followup string) {
	if c == nil {
		return
	}
	err := r.edit(context.WithoutCancel(r.ctx), func(s *State) error {
		current := ownContext(s, c.ID)
		if current == nil {
			return nil
		}
		if m := s.Members[current.Owner]; m != nil && m.Context == current.ID && m.Execution != "" {
			return nil
		}
		if f := ownFollowup(s, followup); f != nil && f.HeldScratch != "" {
			held, _ := r.parkScratch(followup, current)
			if held == "" {
				// A failed restoration must not delete the only remaining copy.
				current.Release = WorkspaceRetained
				current.Reason = "refresh scratch could not be parked again after launch failed"
				return nil
			}
			f.HeldScratch = held
		}
		current.Release = WorkspaceReleasing
		return nil
	})
	if err != nil {
		r.event("release_incomplete", c.Owner, err.Error())
		return
	}
	r.scheduleRelease()
}

func workspaceBrief(c *ExecutionContext) string {
	snapshot, source := workspaceSource(c)
	from := "observing the same live root " + source
	if snapshot != "" {
		from = "from commit " + c.Checkout.Base.Commit
	}
	return "Your workspace was recreated at " + c.Root + " " + from + "; scratch is " + c.Scratch + ". Use these current paths.\n\n"
}
