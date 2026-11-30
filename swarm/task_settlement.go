package swarm

import (
	"context"
	"errors"
	"fmt"
	"sort"

	"github.com/alexschlessinger/pollytool/messages"
	"github.com/alexschlessinger/pollytool/workflow"
	"github.com/alexschlessinger/pollytool/worktree"
)

// taskSnapshots uses the immutable links written at assignment and submission.
// A member's current workspace may be absent or belong to a later execution.
func taskSnapshots(s *State, task *Task) (base, submitted *worktree.Snapshot) {
	if task == nil || task.Snapshot == "" {
		return nil, nil
	}
	owner := s.Members[task.Owner]
	if owner == nil || owner.ID != task.Owner || owner.ReadOnly {
		return nil, nil
	}
	submitted = s.Snapshots[task.Snapshot]
	if !validTaskSnapshot(submitted, task.Snapshot) {
		return nil, nil
	}
	base = s.Snapshots[task.StartingSnapshot]
	if !validTaskSnapshot(base, task.StartingSnapshot) {
		return nil, nil
	}
	return base, submitted
}

func validTaskSnapshot(snapshot *worktree.Snapshot, id string) bool {
	return snapshot != nil && id != "" && snapshot.ID == id && snapshot.Tree != "" && snapshot.Commit != "" && snapshot.Source != ""
}

func unchangedTask(s *State, task *Task) bool {
	base, submitted := taskSnapshots(s, task)
	return base != nil && submitted != nil && base.Tree == submitted.Tree
}

// Explicit integration remains available for accepted unchanged inputs, even
// after review or recovery has completed them without a filesystem apply.
func integrationTask(s *State, task *Task) bool {
	return task != nil && (task.Status == "awaiting_review" || task.Status == "done" && acceptedTaskRevision(task) && unchangedTask(s, task))
}

// acceptTask records the parent's acceptance of the current submitted
// revision inside the caller's transaction. Snapshot-less research and an
// unchanged candidate finish immediately; a changed candidate stays awaiting
// its integration receipt. Accepting always reactivates retained work first.
func acceptTask(s *State, t *Task) error {
	if err := reactivateTask(s, t); err != nil {
		return err
	}
	t = ownTask(s, t.ID)
	t.AcceptedRevision = t.Revision
	if t.Requirement == RequirementReviewed || t.Snapshot == "" || unchangedTask(s, t) {
		t.Status = "done"
	}
	return nil
}

// countNoun formats "1 research result" or "40 research results".
func countNoun(n int, noun string) string {
	if n == 1 {
		return "1 " + noun
	}
	return fmt.Sprintf("%d %ss", n, noun)
}

// settlementState repairs saved, explicitly accepted no-op submissions through
// the same lease-fenced transaction and task lock as review and integration.
func (r *Runtime) settlementState(ctx context.Context) (*State, error) {
	r.parentTools.Lock()
	defer r.parentTools.Unlock()
	s, err := r.read(ctx)
	if err != nil {
		return nil, err
	}
	s, err = r.repairDeliveryNotices(ctx, s)
	if err != nil {
		return nil, err
	}
	// An uncertain filesystem outcome must be reconciled before task recovery.
	for _, receipt := range s.Applies {
		if receipt.Status == "applying" || receipt.Status == "recovery_required" {
			return s, nil
		}
	}
	for _, task := range s.Tasks {
		if acceptedUnchangedTask(s, task) {
			if err = r.edit(ctx, func(current *State) error {
				for id, task := range current.Tasks {
					if acceptedUnchangedTask(current, task) {
						ownTask(current, id).Status = "done"
					}
				}
				return nil
			}); err != nil {
				return s, err
			}
			// As in repairDeliveryNotices: read what the edit left.
			return r.read(ctx)
		}
	}
	return s, nil
}

// acceptedUnchangedTask is an accepted submission whose tree equals its
// starting snapshot: settlement completes it without an apply, unless an
// uncertain integration must be reconciled first.
func acceptedUnchangedTask(s *State, task *Task) bool {
	return task.Status == "awaiting_review" && !TaskDeferred(s, task) && acceptedTaskRevision(task) && unchangedTask(s, task)
}

// unsettledTasks lists, by ID, the current run's open tasks plus retained
// tasks whose deferral no longer holds.
func unsettledTasks(s *State, run string) []*Task {
	var tasks []*Task
	for _, task := range s.Tasks {
		if (task.Run == run || task.Deferral != nil) && task.Status != "done" && task.Status != "canceled" && !TaskDeferred(s, task) {
			tasks = append(tasks, task)
		}
	}
	sort.Slice(tasks, func(i, j int) bool { return tasks[i].ID < tasks[j].ID })
	return tasks
}

// unsettledTasksError names the first task's blocker and, when several tasks
// are open, how many. The single-task text is unchanged, and the typed
// blocker (its code, or the iteration limit) survives the count prefix.
func unsettledTasksError(s *State, tasks []*Task) error {
	first := taskSettlementError(s, tasks[0])
	if len(tasks) == 1 {
		return first
	}
	count := fmt.Sprintf("%d tasks unsettled; first: ", len(tasks))
	var blocker *workflow.Error
	if errors.As(first, &blocker) {
		return fail(blocker.Code, count+blocker.Message)
	}
	return fmt.Errorf("%s%w", count, first)
}

func taskSettlementError(s *State, task *Task) error {
	prefix := fmt.Sprintf("task %s revision %d: ", task.ID, task.Revision)
	if e := s.Executions[task.Execution]; e != nil && e.Status == "paused" && e.StopReason == messages.StopReasonMaxIterations {
		return fmt.Errorf("%s%w", prefix, iterationLimitError(e))
	}
	why, action := taskDisposition(s, task)
	operation := action
	if why != "" {
		operation = why + "; " + action
	}
	return fail("blocked", prefix+operation)
}

// taskDisposition names why an open task blocks settlement and the one
// operation that resolves it. The settlement sentence is why, "; ", action.
func taskDisposition(s *State, task *Task) (why, action string) {
	if deliveringTask(s, task) {
		return "result awaiting delivery", "the runtime re-posts its notice at settlement"
	}
	switch task.Status {
	case "awaiting_review":
		if editingTask(s, task) {
			if candidate := currentCandidate(s, task); candidate != nil {
				if candidate.Status == "conflicted" {
					return "integration " + candidate.ID + " halted · conflicted", integrationHalt(candidate).Message
				}
				return "candidate " + candidate.ID + " ready", integrateCandidateAction(candidate.ID)
			}
			if acceptedTaskRevision(task) {
				if base, _ := taskSnapshots(s, task); base == nil {
					return "accepted, but captured commit provenance is unavailable", "cancel the task with swarm_control and start a new assignment"
				}
				return "accepted", integrateTasksAction([]TaskReference{{Task: task.ID, Revision: task.Revision}})
			}
			return "candidate ready", integrateTasksAction([]TaskReference{{Task: task.ID, Revision: task.Revision}}) + " or request changes with swarm_review"
		}
		return "awaiting parent review", "accept this revision or request changes"
	case "pending":
		return "pending", "resolve its dependencies, then assign and run the task or cancel it"
	case "blocked":
		return "blocked", "resolve its blocker and use followup_task with the owner target, or cancel it with swarm_control"
	case "changes_requested":
		return "changes requested", "use followup_task with the owner target and revision instructions, reassign through workflow_run, or cancel the task"
	}
	if e := s.Executions[task.Execution]; e != nil {
		return fmt.Sprintf("execution %s is %s", e.ID, e.Status), fmt.Sprintf("inspect its saved result and use followup_task with target %q, or cancel the task with swarm_control", e.Member)
	}
	return "", "inspect the task and use followup_task with its owner target, or cancel it with swarm_control"
}
