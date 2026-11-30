package swarm

import (
	"context"
	"errors"
	"fmt"
	"sync"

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
		if a.Status != "applying" && a.Status != "recovery_required" {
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

func (r *Runtime) tryLockContext(id string) (func(), bool) {
	r.mu.Lock()
	if r.contextLocks == nil {
		r.contextLocks = map[string]*contextLock{}
	}
	entry := r.contextLocks[id]
	if entry == nil {
		entry = &contextLock{}
		r.contextLocks[id] = entry
	}
	if !entry.mu.TryLock() {
		r.mu.Unlock()
		return nil, false
	}
	entry.users++
	r.mu.Unlock()
	return func() {
		entry.mu.Unlock()
		r.releaseContextLock(id, entry)
	}, true
}

func (r *Runtime) releaseContextLock(id string, entry *contextLock) {
	r.mu.Lock()
	entry.users--
	if entry.users == 0 && r.contextLocks[id] == entry {
		delete(r.contextLocks, id)
	}
	r.mu.Unlock()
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
	r.launchMu.Lock()
	if r.closing {
		r.launchMu.Unlock()
		return nil, context.Canceled
	}
	r.wg.Add(1)
	r.launchMu.Unlock()
	defer r.wg.Done()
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
	removed, err := r.finishRelease(ctx, marked, trees)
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
