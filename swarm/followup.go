package swarm

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/alexschlessinger/pollytool/internal/ids"
	"github.com/alexschlessinger/pollytool/internal/scratch"
	"github.com/alexschlessinger/pollytool/workflow"
	"github.com/alexschlessinger/pollytool/worktree"
)

type FollowupRequest struct {
	Task       string `json:"task"`
	Question   string `json:"question"`
	Snapshot   string `json:"snapshot,omitempty"`
	Label      string `json:"label,omitempty"`
	Background bool   `json:"background,omitempty"`
	CallID     string `json:"callID,omitempty"`
}

func findFollowupTask(s *State, taskID, callID string) *Task {
	if callID == "" {
		return nil
	}
	for _, t := range s.Tasks {
		if t.Follows == taskID && t.FollowupCallID == callID {
			return t
		}
	}
	return nil
}

// Followup creates a new obligation without changing the original result.
// The caller launches it on its durable owner through Spawn or Agent.
func (r *Runtime) Followup(ctx context.Context, controller string, req FollowupRequest) (*Task, error) {
	if strings.TrimSpace(req.Question) == "" {
		return nil, fail("invalid_args", "follow-up question is required")
	}
	s, err := r.read(ctx)
	if err != nil {
		return nil, err
	}
	if existing := findFollowupTask(s, req.Task, req.CallID); existing != nil {
		return existing, nil
	}
	original := s.Tasks[req.Task]
	if original == nil || original.Status != "done" {
		status := "missing"
		if original != nil {
			status = original.Status
		}
		return nil, fail("invalid_args", fmt.Sprintf("follow-up requires a done task; %s is %s", req.Task, status))
	}
	owner := s.Members[original.Owner]
	if owner == nil {
		return nil, fail("unknown_member", "original task owner is unavailable")
	}
	if owner.Controller != "" && owner.Controller != controller && r.workflowReserved(owner.Controller) {
		return nil, fail("session_busy", "member is reserved by another workflow")
	}
	if err := validateRequirement(original, owner.ReadOnly); err != nil {
		return nil, err
	}
	snapshot, source := followupSource(original, owner.ReadOnly, req.Snapshot)
	if err := r.validateWorkspaceSource(ctx, s, snapshot, source); err != nil {
		return nil, err
	}
	r.launchMu.Lock()
	defer r.launchMu.Unlock()
	if r.closing {
		return nil, context.Canceled
	}
	s, err = r.read(ctx)
	if err != nil {
		return nil, err
	}
	if existing := findFollowupTask(s, req.Task, req.CallID); existing != nil {
		return existing, nil
	}
	owner = s.Members[original.Owner]
	if err := refreshReservation(s, original.Owner, ""); err != nil {
		return nil, err
	}
	if err := launchRefusal(s, owner, false, false); err != nil {
		return nil, err
	}
	if owner.Controller != "" && owner.Controller != controller && r.workflowReserved(owner.Controller) {
		return nil, fail("session_busy", "member is reserved by another workflow")
	}
	if c := s.Contexts[owner.Context]; c != nil && c.Release != WorkspaceReleasing {
		if c.Release == WorkspaceRetained {
			return nil, fail("workspace_retained", c.Reason)
		}
		unlock, ok := r.tryLockContext(c.ID)
		if !ok {
			return nil, fail("context_busy", "workspace is being used or released; retry")
		}
		defer unlock()
		checkClean := !owner.ReadOnly && c.Checkout != nil
		if err := r.verifyWorkspaceBaseline(ctx, s, c, snapshot, source, checkClean, "workspace has additional edits; release it and retry"); err != nil {
			return nil, err
		}
	}
	r.parentTools.Lock()
	defer r.parentTools.Unlock()
	var task *Task
	err = r.edit(ctx, func(current *State) error {
		prior := current.Tasks[original.ID]
		if prior == nil || prior.Status != "done" || prior.Revision != original.Revision || prior.Owner != owner.ID {
			return fail("stale_task", "original task changed during follow-up creation")
		}
		if snapshot != "" && current.Snapshots[snapshot] == nil {
			return unavailableWorkspace()
		}
		requirement := requirementOf(current, prior)
		task = &Task{ID: ids.New(), Run: r.currentRun(current).ID, Follows: prior.ID, FollowupCallID: req.CallID, Owner: owner.ID, Requirement: requirement, Criteria: criteriaFor(requirement), Description: req.Question, StartingSnapshot: snapshot, SourceRoot: source, Status: "pending", Revision: 1}
		put(current, "task", &current.Tasks, task.ID, task)
		return nil
	})
	return task, err
}

func followupSource(original *Task, readOnly bool, explicit string) (snapshot, source string) {
	if explicit != "" {
		return explicit, ""
	}
	if !readOnly && original.Snapshot != "" {
		return original.Snapshot, ""
	}
	return original.StartingSnapshot, original.SourceRoot
}

func unavailableWorkspace() error {
	return fail("workspace_unavailable", "the task's captured commit is unavailable; explicitly choose a retained commit for a new follow-up or start new work")
}

func (r *Runtime) validateWorkspaceSource(ctx context.Context, s *State, snapshot, source string) error {
	if snapshot != "" {
		saved := s.Snapshots[snapshot]
		if !validTaskSnapshot(saved, snapshot) {
			return unavailableWorkspace()
		}
		manager, err := r.manager(ctx)
		if err != nil {
			return err
		}
		if err := manager.ValidateSnapshot(ctx, *saved); err != nil {
			return unavailableWorkspace()
		}
		return nil
	}
	if source == "" {
		return fail("workspace_unavailable", "task has no saved source; start new work")
	}
	stat, err := os.Stat(source)
	if err != nil || !stat.IsDir() {
		return fail("workspace_unavailable", "the saved live root is unavailable: "+source)
	}
	return nil
}

// continuationSource also covers a newly assigned task without preset provenance.
// The last execution's resolved input is authoritative, never Request.Source.
func continuationSource(s *State, m *Member, task *Task) (snapshot, source string) {
	if task != nil {
		if task.Status == "done" || deliveringTask(s, task) {
			return followupSource(task, m.ReadOnly, "")
		}
		if task.StartingSnapshot != "" || task.SourceRoot != "" {
			return task.StartingSnapshot, task.SourceRoot
		}
	}
	if e := s.Executions[m.Execution]; e != nil {
		return e.Base, e.SourceRoot
	}
	return "", ""
}

func workspaceMismatch(s *State, c *ExecutionContext, snapshot, source string) error {
	actual, root := workspaceSource(c)
	actual = snapshotCommit(s, actual)
	if actual == "" {
		actual = root
		if actual == "" {
			actual = "an unavailable captured commit"
		}
	}
	required := snapshotCommit(s, snapshot)
	if required == "" {
		required = source
		if required == "" {
			required = "an unavailable captured commit"
		}
	}
	return fail("workspace_mismatch", fmt.Sprintf("member's workspace uses %s; this follow-up requires %s; release the workspace and retry", actual, required))
}

// refreshEligible is also run in the launch transaction. ownExecution is only
// the invocation being committed, never authority to ignore another worker.
func (r *Runtime) refreshEligible(s *State, m *Member, f *FollowupCall, mailID, ownExecution string) error {
	if m == nil {
		return fail("unknown_member", "refresh requires an existing worker")
	}
	if err := userStopRefusal(m); err != nil {
		return err
	}
	if err := refreshReservation(s, m.ID, mailID); err != nil {
		return err
	}
	if r.workflowReserved(m.Controller) {
		return fail("session_busy", "worker is reserved by an active workflow; wait for it to settle or cancel it")
	}
	r.mu.Lock()
	active := r.active[m.ID]
	busy := active != nil && active.id != ownExecution
	r.mu.Unlock()
	if busy {
		return fail("session_busy", "refresh requires an idle worker; wait for its execution to finish")
	}
	if ok, why := memberReleaseEligible(s, m, nil); !ok {
		return fail("refresh_refused", "refresh requires a completed, settled assignment: "+why+"; resume, accept, integrate or reconcile the existing work first")
	}
	if pendingFollowup(s, m.ID) {
		return fail("session_busy", "worker has a pending follow-up; let that work settle before refreshing")
	}
	t := s.Tasks[m.Task]
	if t == nil || t.Owner != m.ID || t.Status != "done" {
		return fail("refresh_refused", "refresh requires the worker's previous assignment to be done; it does not accept prior work")
	}
	if f != nil && (f.PreviousTask != t.ID || f.PreviousRevision != t.Revision) {
		return fail("stale_task", "assignment changed after the refresh selected its baseline; start a new follow-up")
	}
	for _, run := range s.Runs {
		if run.Status == "paused" || run.Status == "running" && run.Starts >= run.Limit {
			return ErrBudget
		}
	}
	return validateRequirement(t, m.ReadOnly)
}

// refreshFollowup pins intent before release. Preparation is never Start mail:
// only the assignment/execution transaction can make it runnable. Maintenance
// precedes launchMu, as it does for release and forget.
func (r *Runtime) refreshFollowup(ctx context.Context, target, message, callID string) (*Mail, error) {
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
	r.launchMu.Lock()
	defer r.launchMu.Unlock()
	if r.closing || r.ctx.Err() != nil {
		return nil, context.Canceled
	}
	if err := r.prepare(ctx); err != nil {
		return nil, err
	}
	s, err := r.read(ctx)
	if err != nil {
		return nil, err
	}
	id, err := r.resolveChildTarget(s, target)
	if err != nil {
		return nil, err
	}
	mail, err := followupReplay(s, r.ID, id, message, callID, true)
	if err != nil {
		return nil, err
	}
	var f *FollowupCall
	if mail != nil {
		// The retry edits its call before storing it; the read's is shared.
		call := *s.Followups[mail.ID]
		f = &call
		if f.Phase == "launched" {
			return mail, nil
		}
	}
	m := s.Members[id]
	mailID := ""
	if mail != nil {
		mailID = mail.ID
	}
	if err := r.refreshEligible(s, m, f, mailID, ""); err != nil {
		if mail != nil {
			err = errors.Join(err, r.failFollowup(ctx, mail.ID, err))
		}
		return nil, err
	}
	var captured *worktree.Snapshot
	if f == nil {
		t := s.Tasks[m.Task]
		base, source := continuationSource(s, m, t)
		f = &FollowupCall{Member: id, Refresh: true, Phase: "preparing", PreviousTask: t.ID, PreviousRevision: t.Revision, Operation: "new_task", Task: ids.New(), BaseOrigin: "parent"}
		if base != "" {
			manager, err := r.manager(ctx)
			if err != nil {
				return nil, err
			}
			capture, err := manager.Capture(ctx, r.config.Root)
			if err != nil {
				return nil, err
			}
			captured, f.Base = &capture, capture.ID
		} else {
			if !m.ReadOnly {
				return nil, unavailableWorkspace()
			}
			if err := r.validateWorkspaceSource(ctx, s, "", source); err != nil {
				return nil, err
			}
			f.Source, f.BaseOrigin = source, "live_source"
		}
		mail = &Mail{ID: ids.New(), From: r.ID, To: id, Kind: "info", Text: message, CallID: callID, Posted: time.Now().UTC()}
	}
	// Reserve even on retry, with the original selection. No task exists yet.
	err = r.edit(ctx, func(s *State) error {
		if err := r.refreshEligible(s, s.Members[id], f, mail.ID, ""); err != nil {
			return err
		}
		if captured != nil {
			put(s, "snapshot", &s.Snapshots, captured.ID, captured)
		} else if f.Base != "" && !validTaskSnapshot(s.Snapshots[f.Base], f.Base) {
			return unavailableWorkspace()
		}
		f.Phase = "preparing"
		put(s, "followup", &s.Followups, mail.ID, f)
		put(s, "mail", &s.Messages, mail.ID, mail)
		return nil
	})
	if err == nil {
		err = r.prepareRefreshWorkspace(ctx, mail.ID)
	}
	if err == nil {
		_, err = r.startLocked(ctx, "", AgentRequest{Session: id, Task: "Complete the new assignment from your parent below. Inspect your current workspace before relying on earlier file descriptions."}, launchIntent{resume: true, followup: mail.ID})
	}
	if err != nil {
		return nil, errors.Join(err, r.failFollowup(ctx, mail.ID, err))
	}
	return mail, nil
}

// Caller holds maintenance and launchMu. Reuse release's filesystem proofs,
// context lock and durable removal path, without a family-wide cleanup pass.
func (r *Runtime) prepareRefreshWorkspace(ctx context.Context, mailID string) error {
	s, err := r.read(ctx)
	if err != nil {
		return err
	}
	f := s.Followups[mailID]
	if f == nil || !f.Refresh || f.Phase != "preparing" {
		return fail("stale_task", "refresh preparation is no longer available; retry explicitly")
	}
	m := s.Members[f.Member]
	if err := r.refreshEligible(s, m, f, mailID, ""); err != nil {
		return err
	}
	if err := r.validateWorkspaceSource(ctx, s, f.Base, f.Source); err != nil {
		return err
	}
	c := s.Contexts[m.Context]
	if c == nil {
		return nil
	}
	if c.Owner != m.ID {
		return fail("workspace_changed", "worker does not own its recorded workspace")
	}
	if c.Release == WorkspaceRetained {
		return &workflow.Error{Code: "workspace_retained", Message: fmt.Sprintf("refresh preserves the retained workspace at %s: %s; preserve its edits, then use client /swarm cleanup %s once safe before a new refresh", c.Root, c.Reason, c.ID), Result: map[string]any{"context": c.ID, "root": c.Root, "reason": c.Reason}}
	}
	unlock, ok := r.tryLockContext(c.ID)
	if !ok {
		return fail("context_busy", "worker's workspace is in use; retry after the operation finishes")
	}
	defer unlock()
	defer r.notifyRelease(c.ID)
	tree, err := r.contextCleanupTree(ctx, s, c)
	if err != nil {
		return err
	}
	// The worker keeps its scratch across the refresh: it is parked under
	// the scratch root before the workspace goes, and the launch adopts it
	// into the new workspace. A hold outlives a crash: the record names it,
	// the retry adopts it, and a stale one is swept at the next start.
	held, carry := r.parkScratch(mailID, c)
	r.parentTools.Lock()
	err = r.edit(ctx, func(s *State) error {
		if err := r.refreshEligible(s, s.Members[f.Member], f, mailID, ""); err != nil {
			return err
		}
		stored := ownContext(s, c.ID)
		if stored == nil || stored.Owner != f.Member || s.Members[f.Member].Context != c.ID || stored.Release == WorkspaceRetained {
			return fail("workspace_changed", "worker's workspace changed during refresh; retry")
		}
		stored.Release = WorkspaceReleasing
		if held != "" {
			ownFollowup(s, mailID).HeldScratch = held
		}
		if carry != "" {
			ownFollowup(s, mailID).ScratchCarry = carry
		}
		return nil
	})
	r.parentTools.Unlock()
	if err != nil {
		if held != "" {
			// The workspace stays; so does its scratch.
			if e := scratch.Adopt(held, c.Scratch); e != nil {
				slog.Warn("refresh_scratch_lost", "member", f.Member, "error", e)
			}
		}
		return err
	}
	_, err = r.finishRelease([]*ExecutionContext{c}, map[string]string{c.ID: tree})
	return err
}

// heldScratchName is the hold a refresh parks a worker's scratch under.
func heldScratchName(swarmID, mailID string) string { return "held-" + swarmID + "-" + mailID }

// parkScratch moves a workspace's scratch aside for the refresh's launch to
// adopt. It reports the hold and the outcome for the brief: "carried" once
// parked, "lost" when the move failed and the scratch goes with the
// workspace, and nothing when there was no scratch to keep.
func (r *Runtime) parkScratch(mailID string, c *ExecutionContext) (held, carry string) {
	if c.Scratch == "" {
		return "", ""
	}
	if _, err := os.Stat(c.Scratch); err != nil {
		return "", ""
	}
	dir, err := r.runtimeDirectory()
	if err != nil {
		slog.Warn("refresh_scratch_lost", "member", c.Owner, "error", err)
		return "", "lost"
	}
	// The record names a path under the runtime directory, which exists for
	// as long as the swarm does: a sweep reclaims the hold only after that.
	held, err = scratch.Park(c.Scratch, heldScratchName(r.ID, mailID), filepath.Join(dir, heldScratchName(r.ID, mailID)))
	if err != nil {
		slog.Warn("refresh_scratch_lost", "member", c.Owner, "error", err)
		return "", "lost"
	}
	return held, "carried"
}

// The pending task is constructed for workspace selection, then inserted only
// inside the transaction committing the execution and launch receipt.
func (r *Runtime) refreshLaunchTask(s *State, m *Member, mailID, ownExecution string) (*Task, error) {
	f, mail := s.Followups[mailID], s.Messages[mailID]
	if f == nil || mail == nil || !f.Refresh || f.Phase != "preparing" || f.Member != m.ID {
		return nil, fail("stale_task", "refresh preparation is no longer available; retry explicitly")
	}
	if err := r.refreshEligible(s, m, f, mailID, ownExecution); err != nil {
		return nil, err
	}
	if f.Base != "" && !validTaskSnapshot(s.Snapshots[f.Base], f.Base) {
		return nil, unavailableWorkspace()
	}
	prior := s.Tasks[f.PreviousTask]
	return &Task{ID: f.Task, Follows: prior.ID, Owner: m.ID, Requirement: requirementOf(s, prior), Criteria: criteriaFor(requirementOf(s, prior)), Description: mail.Text, StartingSnapshot: f.Base, SourceRoot: f.Source, Status: "pending"}, nil
}
