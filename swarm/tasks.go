package swarm

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/alexschlessinger/pollytool/internal/ids"
	"github.com/alexschlessinger/pollytool/workflow"
)

func (r *Runtime) CreateTask(ctx context.Context, description, criteria string, deps []string, owner string, options ...CreateTaskOptions) (*Task, error) {
	r.parentTools.Lock()
	defer r.parentTools.Unlock()
	if description == "" {
		return nil, errors.New("task description is required")
	}
	var task *Task
	var option CreateTaskOptions
	if len(options) > 1 {
		return nil, errors.New("only one task creation option is allowed")
	}
	if len(options) == 1 {
		option = options[0]
	}
	err := r.edit(ctx, func(s *State) error {
		run := r.currentRun(s)
		for _, dep := range deps {
			if s.Tasks[dep] == nil || s.Tasks[dep].Run != run.ID {
				return fmt.Errorf("unknown dependency %s", dep)
			}
		}
		if owner != "" && s.Members[owner] == nil {
			return errors.New("unknown task owner")
		}
		requirement, err := creationRequirement(option, s.Members[owner])
		if err != nil {
			return err
		}
		if criteria == "" {
			criteria = criteriaFor(requirement)
		}
		task = &Task{ID: ids.New(), Run: run.ID, Requirement: requirement, Description: description, Criteria: criteria, Dependencies: deps, Owner: owner, Status: "pending", Revision: 1}
		put(s, "task", &s.Tasks, task.ID, task)
		return nil
	})
	return task, err
}
func depsDone(s *State, t *Task) bool {
	for _, id := range t.Dependencies {
		dep := s.Tasks[id]
		if dep == nil || dep.Status != "done" {
			return false
		}
	}
	return true
}
func (r *Runtime) Claim(ctx context.Context, actor, taskID string, revision int) error {
	r.parentTools.Lock()
	defer r.parentTools.Unlock()
	return r.edit(ctx, func(s *State) error {
		if err := member(s, r.ID, actor); err != nil {
			return err
		}
		t := ownTask(s, taskID)
		if t == nil || t.Run != r.currentRun(s).ID || t.Revision != revision || t.Owner != "" || t.Status != "pending" || !depsDone(s, t) {
			return fail("not_claimable", "task is no longer claimable")
		}
		m := ownMember(s, actor)
		if m == nil {
			return errors.New("only members can claim tasks")
		}
		if old := s.Tasks[m.Task]; old != nil && old.ID != t.ID && old.Status == "running" && !deliveringTask(s, old) {
			return errors.New("submit or block the current assignment before claiming another")
		}
		return assignTask(s, t, m, s.Contexts[m.Context], m.Execution)
	})
}
func (r *Runtime) Submit(ctx context.Context, actor, taskID string, revision int, result any, snapshot string) error {
	r.parentTools.Lock()
	defer r.parentTools.Unlock()
	return r.edit(ctx, func(s *State) error {
		t := ownTask(s, taskID)
		if t != nil && requirementOf(s, t) == RequirementDelivered {
			return fail("invalid_args", "task completes on delivery; end your turn with the result")
		}
		if t == nil || t.Owner != actor || t.Revision != revision || t.Status == "canceled" || t.Status == "done" {
			return fail("stale_task", "task owner or revision changed")
		}
		if snapshot != "" && s.Snapshots[snapshot] == nil {
			return unavailableWorkspace()
		}
		if owner := s.Members[actor]; owner != nil {
			c := s.Contexts[owner.Context]
			if !owner.ReadOnly && c != nil && c.Checkout != nil && snapshot == "" {
				return errors.New("editing results require an immutable candidate captured from the assigned editing workspace")
			}
			if snapshot != "" && (c == nil || s.Snapshots[snapshot].Source != c.Root) {
				return errors.New("submitted capture must come from its owner's execution context")
			}
		}
		t.Result = result
		t.AcceptedRevision = 0
		t.Snapshot = snapshot
		t.Status = "awaiting_review"
		t.Revision++
		return nil
	})
}
func (r *Runtime) Review(ctx context.Context, taskID string, revision int, accept bool, feedback string) error {
	defer r.scheduleRelease()
	r.parentTools.Lock()
	defer r.parentTools.Unlock()
	return r.edit(ctx, func(s *State) error {
		t := ownTask(s, taskID)
		if t != nil && requirementOf(s, t) == RequirementDelivered {
			return fail("invalid_args", "task "+taskID+" completes on delivery; ask a follow-up with followup_task")
		}
		if t == nil || revision <= 0 || t.Status != "awaiting_review" || t.Revision != revision {
			return fail("stale_task", "review must name the current submitted revision")
		}
		if accept && editingTask(s, t) {
			return fail("invalid_args", fmt.Sprintf("task %s is editing work; integrate it with %s or request changes with feedback", t.ID, integrateTasksAction([]TaskReference{{Task: t.ID, Revision: t.Revision}})))
		}
		if err := reactivateTask(s, t); err != nil {
			return err
		}
		if accept {
			if err := acceptTask(s, t); err != nil {
				return err
			}
		} else {
			if strings.TrimSpace(feedback) == "" {
				return errors.New("changes requested requires feedback")
			}
			t.AcceptedRevision = 0
			t.Status = "changes_requested"
			t.Feedback = feedback
			t.Revision++
			mail := &Mail{ID: ids.New(), From: r.ID, To: t.Owner, Kind: "info", Task: t.ID, Revision: t.Revision, Execution: t.Execution, Text: "Changes requested for task " + t.ID + ": " + feedback, Posted: time.Now().UTC()}
			put(s, "mail", &s.Messages, mail.ID, mail)
		}
		return nil
	})
}
func (r *Runtime) CancelTask(ctx context.Context, taskID string) error {
	defer r.scheduleRelease()
	r.parentTools.Lock()
	defer r.parentTools.Unlock()
	return r.edit(ctx, func(s *State) error {
		t := ownTask(s, taskID)
		if t == nil {
			return errors.New("unknown task")
		}
		if err := reactivateTask(s, t); err != nil {
			return err
		}
		t.Status = "canceled"
		t.AcceptedRevision = 0
		t.Revision++
		for key, other := range s.Tasks {
			if other.Status == "done" || other.Status == "canceled" {
				continue
			}
			if slices.Contains(other.Dependencies, taskID) {
				other = ownTask(s, key)
				other.Status = "blocked"
				other.Feedback = "dependency canceled: " + taskID
				other.Revision++
			}
		}
		return nil
	})
}

// UpdateTask changes assignment and dependencies under parent authority.
// A running owner must first be stopped; published candidates remain in history.
func (r *Runtime) UpdateTask(ctx context.Context, taskID string, revision int, owner string, deps []string) error {
	defer r.scheduleRelease()
	r.parentTools.Lock()
	defer r.parentTools.Unlock()
	return r.edit(ctx, func(s *State) error {
		t := ownTask(s, taskID)
		if deliveringTask(s, t) {
			return fail("blocked", "its result awaits delivery; cancel it or wait")
		}
		if t == nil || t.Revision != revision || t.Status == "done" || t.Status == "canceled" {
			return fail("stale_task", "task is not editable at this revision")
		}
		if err := reactivateTask(s, t); err != nil {
			return err
		}
		if owner != "" && s.Members[owner] == nil {
			return errors.New("unknown task owner")
		}
		if m := s.Members[owner]; m != nil {
			if err := validateRequirement(t, m.ReadOnly); err != nil {
				return err
			}
		}
		if t.Owner != "" {
			r.mu.Lock()
			busy := r.active[t.Owner] != nil
			r.mu.Unlock()
			if busy {
				return errors.New("stop the current owner before changing assignment")
			}
		}
		seen := map[string]bool{}
		var reaches func(string) bool
		reaches = func(id string) bool {
			if id == taskID {
				return true
			}
			if seen[id] {
				return false
			}
			seen[id] = true
			for _, next := range s.Tasks[id].Dependencies {
				if reaches(next) {
					return true
				}
			}
			return false
		}
		for _, dep := range deps {
			if s.Tasks[dep] == nil || s.Tasks[dep].Run != t.Run {
				return errors.New("dependency must belong to the same run")
			}
			if reaches(dep) {
				return errors.New("task dependency cycle")
			}
		}
		t.Owner, t.Dependencies, t.Status = owner, deps, "pending"
		t.Execution, t.Snapshot, t.StartingSnapshot, t.SourceRoot = "", "", "", ""
		t.Delivery = nil
		t.Result, t.AcceptedRevision = nil, 0
		t.Revision++
		return nil
	})
}

// BlockTask records an owner's blocker. A workflow cannot integrate or refresh
// its workers while awaiting them, so an explicit blocker interrupts that
// attempt and returns control to the parent. The parent explicitly unblocks it.
func (r *Runtime) BlockTask(ctx context.Context, actor, taskID string, revision int, reason string) error {
	r.parentTools.Lock()
	var controller, execution string
	var blocker *workflow.Error
	err := r.edit(ctx, func(s *State) error {
		t := ownTask(s, taskID)
		if deliveringTask(s, t) {
			return fail("blocked", "result awaits delivery; use a follow-up for new work")
		}
		if t == nil || t.Revision != revision || t.Owner != actor || t.Status == "done" || t.Status == "canceled" {
			return fail("stale_task", "task owner or revision changed")
		}
		if err := reactivateTask(s, t); err != nil {
			return err
		}
		if strings.TrimSpace(reason) == "" {
			return errors.New("blocker reason is required")
		}
		t.Status, t.Feedback = "blocked", reason
		t.AcceptedRevision = 0
		t.Revision++
		m, e := s.Members[actor], s.Executions[t.Execution]
		if m != nil && e != nil && m.Task == t.ID && m.Execution == e.ID && e.Member == actor && m.Controller == e.Workflow && (e.Status == "running" || e.Status == "waiting" || e.Status == "queued") {
			if w := s.Workflows[e.Workflow]; w != nil && w.Status == "running" {
				controller, execution = w.ID, e.ID
				blocker = &workflow.Error{
					Code: "workflow_blocked", Session: actor,
					Message: fmt.Sprintf("Worker %s blocked task %s: %s", agentName(m), t.ID, reason),
					Result:  map[string]any{"task": t.ID, "execution": e.ID, "revision": t.Revision, "reason": reason},
				}
			}
		}
		return nil
	})
	committed := err == nil
	if err != nil && blocker != nil {
		// An update error can lose a successful commit's reply. Resolve only
		// this blocker, under the same task-edit exclusion, without replaying
		// the write or letting caller cancellation hide the durable receipt.
		readCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		s, readErr := r.read(readCtx)
		cancel()
		if readErr == nil {
			t, m := s.Tasks[taskID], s.Members[actor]
			e, w := s.Executions[execution], s.Workflows[controller]
			committed = t != nil && t.Owner == actor && t.Execution == execution && t.Revision == revision+1 && t.Status == "blocked" && t.Feedback == reason && t.AcceptedRevision == 0 &&
				m != nil && m.Task == taskID && m.Execution == execution && m.Controller == controller &&
				e != nil && e.Member == actor && e.Workflow == controller && w != nil && w.Status == "running"
			if committed {
				r.changed()
			}
		}
		// Preserve the original write error even when its effect is confirmed.
	}
	r.parentTools.Unlock()
	if committed && blocker != nil {
		// Commit the blocker before signaling, and never join workers from
		// their own tool call. Cancellation's first cause wins across races.
		r.mu.Lock()
		cancel := r.workflowCancels[controller]
		r.mu.Unlock()
		if cancel != nil {
			cancel(blocker)
		}
	}
	return err
}

func workspaceSource(c *ExecutionContext) (snapshot, liveRoot string) {
	if c.Checkout != nil {
		return c.Checkout.Base.ID, ""
	}
	return "", c.Root
}

// assignTask binds provenance before work can start. A preset source is an
// obligation, not a hint that can be replaced by whichever workspace is live.
func assignTask(s *State, t *Task, m *Member, c *ExecutionContext, executionID string) error {
	for _, f := range s.Followups {
		if f.Refresh && f.Phase == "preparing" && f.Member == m.ID && f.Task != t.ID {
			return fail("session_busy", "member has a refresh in preparation")
		}
	}
	if err := unresolvedTaskApply(s, t.ID); err != nil {
		return err
	}
	if c == nil || c.Release != "" || c.Owner != m.ID || c.Root == "" {
		return errors.New("member's execution context is unavailable")
	}
	if err := validateRequirement(t, m.ReadOnly); err != nil {
		return err
	}
	base, source := workspaceSource(c)
	if t.StartingSnapshot != "" && !sameBaseline(s, t.StartingSnapshot, base) || t.SourceRoot != "" && t.SourceRoot != source {
		return fail("workspace_mismatch", "task's required source does not match the member's workspace; release it and retry")
	}
	if t.Execution != executionID {
		// Prior submissions remain in their execution and snapshot records.
		// A new revision must capture its own result before it is reviewable.
		t.Result, t.Snapshot = nil, ""
	}
	t.Owner, t.Status, t.Execution = m.ID, "running", executionID
	t.StartingSnapshot, t.SourceRoot = base, source
	t.Revision++
	t.AcceptedRevision, t.Delivery = 0, nil
	m.Task = t.ID
	return nil
}

func unresolvedTaskApply(s *State, taskID string) error {
	for _, apply := range s.Applies {
		if !uncertainApply(apply) {
			continue
		}
		for _, ref := range apply.Tasks {
			if ref.Task == taskID {
				return fail("blocked", "task has an unresolved integration; inspect and reconcile it through polly.integration.reconcile in workflow_run before continuing")
			}
		}
	}
	return nil
}
