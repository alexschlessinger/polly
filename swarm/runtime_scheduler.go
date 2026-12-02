package swarm

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"

	"github.com/alexschlessinger/pollytool/sessions"
	swarmstate "github.com/alexschlessinger/pollytool/swarm/internal/state"
)

// changed tells the parent's waits that something moved. Parked members are
// told by poke, by the edit that changed a record they wait on.
func (r *Runtime) changed() {
	r.mu.Lock()
	close(r.notify)
	r.notify = make(chan struct{})
	r.mu.Unlock()
}

// pokeAll has every active member recheck its wake conditions.
func (r *Runtime) pokeAll() {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, i := range r.active {
		i.nudge()
	}
}

// nudge has i recheck its wake conditions, unless it is already due to.
func (i *invocation) nudge() {
	select {
	case i.poke <- struct{}{}:
	default:
	}
}

// waitTasks names the tasks waitState reads for a member.
func waitTasks(s *State, member string) []string {
	m := s.Members[member]
	if m == nil || m.Task == "" {
		return nil
	}
	ids := []string{m.Task}
	if t := s.Tasks[m.Task]; t != nil {
		ids = append(ids, t.Dependencies...)
	}
	return ids
}

// watchTasks records the tasks whose change must poke the parked member i,
// in place of the ones it watched before.
func (r *Runtime) watchTasks(i *invocation, ids []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if slices.Equal(i.watch, ids) {
		return
	}
	for _, id := range i.watch {
		delete(r.watchers[id], i)
		if len(r.watchers[id]) == 0 {
			delete(r.watchers, id)
		}
	}
	i.watch = ids
	for _, id := range ids {
		if r.watchers[id] == nil {
			if r.watchers == nil {
				r.watchers = map[string]map[*invocation]struct{}{}
			}
			r.watchers[id] = map[*invocation]struct{}{}
		}
		r.watchers[id][i] = struct{}{}
	}
}

// pokesFor returns the pokes an edit owes: to the members its records
// concern, who then recheck their wake conditions. A parked member wakes on
// its mail, on its own member record, on its task and that task's
// dependencies, and on publications, which any member may be waiting on; no
// other kind of record wakes one. The edit works the pokes out while it still
// holds the family's state and sends them once it has let go.
func (r *Runtime) pokesFor(prior map[string]map[string]any, after *State) func() {
	var members, tasks []string
	for kind, ids := range prior {
		switch kind {
		case "publication", "parent":
			return r.pokeAll
		case "task":
			tasks = slices.AppendSeq(tasks, maps.Keys(ids))
		case "member":
			members = slices.AppendSeq(members, maps.Keys(ids))
		case "mail", "followup":
			// A follow-up record shares its mail's ID and gates its delivery.
			for id := range ids {
				mail := after.Messages[id]
				if mail == nil {
					mail, _ = prior["mail"][id].(*Mail)
				}
				if mail == nil {
					return r.pokeAll
				}
				members = append(members, mail.To)
			}
		}
	}
	if len(members) == 0 && len(tasks) == 0 {
		return nil
	}
	return func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		for _, id := range members {
			if i := r.active[id]; i != nil {
				i.nudge()
			}
		}
		for _, id := range tasks {
			for i := range r.watchers[id] {
				i.nudge()
			}
		}
	}
}

func (r *Runtime) wake(memberID string) {
	// Active parked invocations observe addressed input. An idle member
	// starts only for a pending explicit follow-up, never ordinary mail.
	r.changed()
	r.mu.Lock()
	skip := r.closed || r.active[memberID] != nil || memberID == r.ID
	if !skip {
		r.wg.Add(1)
	}
	r.mu.Unlock()
	if skip {
		return
	}
	// A follow-up that lost the finalization race is serviced after the
	// completed invocation releases its slot. Recheck intent under launchMu.
	go func() {
		defer r.wg.Done()
		r.wakeIdleMember(memberID)
	}()
}

func (r *Runtime) wakeIdleMember(memberID string) {
	r.launchMu.Lock()
	defer r.launchMu.Unlock()
	if r.closing || r.ctx.Err() != nil {
		return
	}
	r.mu.Lock()
	active := r.active[memberID] != nil
	r.mu.Unlock()
	if active {
		return
	}
	eligible := false
	if err := r.look(r.ctx, func(s *State) { eligible = wakeEligible(s, s.Members[memberID]) }); err != nil || !eligible {
		return
	}
	if err := r.startFollowupLocked(r.ctx, memberID); err != nil {
		r.recordFollowupFailure(memberID, err)
	}
}

// Resume continues a paused execution using its remaining iteration allowance.
// grant adds logical execution starts, not model calls, and is host-only.
func (r *Runtime) Resume(ctx context.Context, memberID string, grant int) error {
	return r.resume(ctx, memberID, grant, 0)
}

// ResumeWithIterations grants additional model calls to a paused execution and
// continues its saved conversation, task and worktree without spending a start.
// Only a trusted host/user control may grant calls; model tools cannot do so.
func (r *Runtime) ResumeWithIterations(ctx context.Context, memberID string, additional int) error {
	if memberID == "" || additional <= 0 {
		return errors.New("iteration grant requires a member ID and a positive number of additional model calls")
	}
	return r.resume(ctx, memberID, 0, additional)
}

func (r *Runtime) resume(ctx context.Context, memberID string, grant, additional int) error {
	r.launchMu.Lock()
	defer r.launchMu.Unlock()
	if r.closing {
		return context.Canceled
	}
	if grant < 0 {
		return errors.New("execution grant cannot be negative")
	}
	if memberID == "" {
		// A bare grant funds the current run without launching anyone.
		return r.edit(ctx, func(s *State) error { return applyGrant(ownRun(s, r.currentRun(s).ID), grant) })
	}
	r.mu.Lock()
	busy := r.active[memberID] != nil
	r.mu.Unlock()
	if busy {
		return fail("session_busy", "member is already executing")
	}
	s, err := r.read(ctx)
	if err != nil {
		return err
	}
	m := s.Members[memberID]
	if m == nil {
		return errors.New("unknown member")
	}
	e, continues, err := resumeTarget(s, m, additional, r.workflowReserved(m.Controller))
	if err != nil {
		return err
	}
	if !continues {
		// A completed or failed execution needs a new logical turn, which must
		// fit the run budget. The launch transaction owns the grant, the stop
		// and the deferral, so a refusal reports synchronously and changes nothing.
		_, err = r.startLocked(ctx, "", AgentRequest{Session: memberID, Task: "Resume the assigned work after the user's explicit resume. Review pending requests and any blocker feedback."}, launchIntent{resume: true, userResume: true, grant: grant})
		return err
	}
	return r.continueExecution(ctx, memberID, e.ID, grant, additional, true)
}

// continueExecution resumes a paused execution in place with its remaining
// allowance. It spends no run start. Assignment checks and slot registration
// stay indivisible to task edits: parentTools is held until the goroutine owns
// the invocation.
func (r *Runtime) continueExecution(ctx context.Context, memberID, executionID string, grant, additional int, userResume bool) error {
	state, err := r.read(ctx)
	if err != nil {
		return err
	}
	member := state.Members[memberID]
	if member == nil {
		return errors.New("unknown member")
	}
	if !userResume {
		if err := userStopRefusal(member); err != nil {
			return err
		}
	}
	if err := refreshReservation(state, memberID, ""); err != nil {
		return err
	}
	if _, _, err := resumeTarget(state, member, additional, r.workflowReserved(member.Controller)); err != nil {
		return err
	}
	observed, fresh, unlock, err := r.ensureWorkspace(ctx, state, member, state.Tasks[member.Task])
	bound := false
	defer func() {
		if fresh != nil && !bound {
			r.rollbackWorkspace(fresh)
		}
	}()
	if unlock != nil {
		defer unlock()
	}
	if err != nil {
		return err
	}
	var resume *Execution
	r.parentTools.Lock()
	defer r.parentTools.Unlock()
	err = r.edit(ctx, func(s *State) error {
		m := ownMember(s, memberID)
		if m == nil {
			return errors.New("unknown member")
		}
		if !userResume {
			if err := userStopRefusal(m); err != nil {
				return err
			}
		}
		if m.Context != observed {
			return fail("workspace_changed", "member's workspace changed during resume; retry")
		}
		if fresh != nil {
			m.Context = fresh.ID
		}
		e, continues, err := resumeTarget(s, m, additional, r.workflowReserved(m.Controller))
		if err != nil {
			return err
		}
		if !continues || e.ID != executionID {
			return errors.New("execution changed; retry the resume")
		}
		e = ownExecution(s, e.ID)
		// Deferred work rejoins its original run before the budget is judged.
		if err := reactivateTask(s, s.Tasks[m.Task]); err != nil {
			return err
		}
		run := ownRun(s, r.currentRun(s).ID)
		if err := applyGrant(run, grant); err != nil {
			return err
		}
		if run.Status == "paused" || e.Run != run.ID {
			return ErrBudget
		}
		task := ownTask(s, m.Task)
		if task == nil || task.Owner != m.ID || task.Execution != e.ID || task.Run != run.ID || (task.Status != "blocked" && task.Status != "running" && task.Status != "changes_requested") || !depsDone(s, task) {
			return errors.New("task is not available for continuation; check its owner, acceptance and dependencies")
		}
		if err := unresolvedTaskApply(s, task.ID); err != nil {
			return err
		}
		if e.Request.MaxIterations <= 0 {
			e.Request.MaxIterations = r.currentDefaults().agent.MaxIterations
		}
		if additional > 0 {
			if additional > math.MaxInt-e.Request.MaxIterations {
				return errors.New("iteration grant exceeds the supported limit")
			}
			e.Request.MaxIterations += additional
		}
		if e.Iterations >= e.Request.MaxIterations && e.Completion == nil {
			return iterationLimitError(e)
		}
		if pendingFollowup(s, memberID) {
			if e.Iterations >= e.Request.MaxIterations {
				return iterationLimitError(e)
			}
			e.Completion = nil
		}
		if task.Feedback == e.Error {
			task.Feedback = ""
		}
		if fresh != nil {
			e.Workspace = fresh.ID
			e.Request.Task = workspaceBrief(fresh) + e.Request.Task
			e.InputSaved = false
		}
		e.Generation++
		swarmstate.NoteResume(e, userResume)
		e.Status = "queued"
		e.Error = ""
		e.StopReason = ""
		e.RetryPause = nil
		m.Controller = ""
		if m.Control == MemberControlStopped {
			m.Control = MemberControlEnabled
		}
		if task.Status == "blocked" {
			task.Status = "running"
			task.Revision++
		}
		resume = e
		bindFollowups(s, m, task, e)
		return nil
	})
	if err != nil {
		return err
	}
	bound = true
	launched := false
	defer func() {
		if !launched {
			_ = r.edit(context.WithoutCancel(ctx), func(s *State) error {
				ownExecution(s, resume.ID).Status = "paused"
				return nil
			})
		}
	}()
	// If a process died inside a batch, record what may have happened.
	// The agent receives interrupted receipts; the runtime never executes
	// the uncertain calls again on its own.
	if len(resume.Intent) > 0 {
		s, err := r.read(ctx)
		if err != nil {
			return err
		}
		m := s.Members[memberID]
		session, err := r.acquireMemberSession(ctx, m)
		if err != nil {
			return err
		}
		err = r.editOn(ctx, session, func(raw *sessions.CoordinationState, s *State) error {
			e := ownExecution(s, resume.ID)
			if e.Generation != resume.Generation {
				return errors.New("recovery generation changed")
			}
			// A transcript past the journal's mark already holds the batch.
			if e.IntentAt == 0 || e.IntentAt == raw.Sequence {
				appendInterruptedIntent(raw, e.Intent)
			}
			e.Intent, e.IntentAt = nil, 0
			return nil
		})
		closeErr := session.Close()
		if err != nil {
			return err
		}
		if closeErr != nil {
			return closeErr
		}
	}
	runCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	stop := context.AfterFunc(r.ctx, cancel)
	i := &invocation{generation: resume.Generation, id: resume.ID, member: memberID, done: make(chan struct{}), poke: make(chan struct{}, 1), cancel: func() { stop(); cancel() }}
	r.mu.Lock()
	r.active[memberID] = i
	r.mu.Unlock()
	r.wg.Add(1)
	launched = true
	go r.execute(runCtx, i)
	return nil
}

func waitState(s *State, member string) string {
	m := s.Members[member]
	if m == nil {
		return "missing"
	}
	t := s.Tasks[m.Task]
	if t == nil {
		return ""
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s:%d:%s", t.ID, t.Revision, t.Status)
	for _, id := range t.Dependencies {
		if dep := s.Tasks[id]; dep != nil {
			fmt.Fprintf(&b, "/%s:%d:%s", id, dep.Revision, dep.Status)
		}
	}
	return b.String()
}

// HasActive reports executing members and workflows, not background reclamation.
// Close still joins the release worker before returning.
func (r *Runtime) HasActive() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.active) > 0 || len(r.workflowCancels) > 0
}

// StopMember records an explicit user stop. Infrastructure cancellation and
// model interruptions must cancel their contexts or use InterruptAgent instead;
// those remain resumable by the parent without clearing a user control.
func (r *Runtime) StopMember(ctx context.Context, memberID string) error {
	// Save the user's stop before cancellation can trigger a parent follow-up
	// or a pending-mail wake. Only an explicit host Resume may clear it.
	r.launchMu.Lock()
	err := r.edit(ctx, func(s *State) error {
		m := ownMember(s, memberID)
		if m == nil {
			return errors.New("unknown member")
		}
		m.Control = MemberControlStopped
		if e := s.Executions[m.Execution]; e != nil && e.RetryPause != nil {
			e = ownExecution(s, m.Execution)
			e.RetryPause = nil
			e.Error = "stopped by user; explicit user resume required"
		}
		return nil
	})
	r.mu.Lock()
	i := r.active[memberID]
	r.mu.Unlock()
	if err == nil && i != nil {
		i.interrupted.Store(true)
		i.cancel()
	}
	r.launchMu.Unlock()
	if err != nil || i == nil {
		return err
	}
	// Never join while holding launchMu: a member tool may need it to finish.
	select {
	case <-i.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Settle waits for running invocations. Waiting with no deliverable work,
// failed members and unresolved task reviews produce a blocker, never a hang.
// The blockers come from the coordination facts in their settlement order;
// presentation never feeds them.
func (r *Runtime) Settle(ctx context.Context) error {
	for {
		r.mu.Lock()
		notify := r.notify
		active := len(r.active) + len(r.workflowCancels)
		r.mu.Unlock()
		s, err := r.settlementState(ctx)
		if err != nil {
			return err
		}
		f := deriveFacts(s, r.ID)
		// An active invocation whose execution record has not committed yet
		// (mid-launch) is still running; do not misread it as parked.
		if !f.running && active > 0 {
			r.mu.Lock()
			for _, inv := range r.active {
				if e := s.Executions[inv.id]; e == nil || e.Status == "queued" || e.Status == "running" {
					f.running = true
					break
				}
			}
			active = len(r.active) + len(r.workflowCancels)
			r.mu.Unlock()
		}
		blockers := settlementBlockers(f)
		// An uncertain integration or a member's request blocks before any
		// wait: neither resolves on its own.
		if len(blockers) > 0 && (blockers[0].kind == KindIntegration || blockers[0].kind == KindMail) {
			return blockerError(f, blockers)
		}
		if active == 0 || !f.running {
			if err := blockerError(f, blockers); err != nil {
				return err
			}
			if active > 0 {
				return fail("blocked", "members are waiting for a relevant event")
			}
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-notify:
		}
	}
}

func userStopRefusal(m *Member) error {
	if m != nil && m.Control == MemberControlStopped {
		return fail("stopped_by_user", "agent was stopped by the user; only an explicit user resume can restart it")
	}
	return nil
}

// Eligibility rules read state and controls and never write. Callers hold the
// launch lock and re-run them inside the transaction that acts on the answer.

// launchRefusal says why a member cannot start a new logical execution now.
// An explicit resume may restart a stopped member, a paused execution or a
// failed one; a workflow may retry a failed execution it launched itself; an
// ordinary launch may do none of these.
func launchRefusal(s *State, m *Member, resume, retry bool) error {
	if m == nil {
		return errors.New("unknown member session")
	}
	if m.Control == MemberControlStopped && !resume {
		return errors.New("member is stopped; explicit resume required")
	}
	if e := s.Executions[m.Execution]; e != nil {
		if err := retryPauseResumeError(e.RetryPause); err != nil {
			return err
		}
		switch e.Status {
		case "queued", "running", "waiting":
			return fail("session_busy", "member already has an active execution")
		case "paused":
			if !resume {
				return errors.New("member is paused; explicit resume or takeover required")
			}
		case "failed":
			if !resume && !retry {
				return errors.New("member's last execution failed; explicit resume or takeover required, or a continuation by the workflow that launched it")
			}
		}
	}
	return nil
}

// resumeTarget decides how an explicit resume proceeds: a paused execution
// continues in place with its remaining allowance; anything else needs a new
// logical execution, which spends a run start.
func resumeTarget(s *State, m *Member, additional int, workflowActive bool) (e *Execution, continues bool, err error) {
	if workflowActive {
		return nil, false, fail("session_busy", "member is reserved by an active workflow; wait for it to settle or cancel it before resuming")
	}
	e = s.Executions[m.Execution]
	continues = e != nil && e.Status == "paused"
	if continues {
		if err := retryPauseResumeError(e.RetryPause); err != nil {
			return nil, false, err
		}
	}
	if additional > 0 && !continues {
		return nil, false, errors.New("additional iterations require a paused execution")
	}
	return e, continues, nil
}

// applyGrant adds logical starts to a run and reopens a run that budget
// exhaustion paused. It is applied inside the transaction that spends it.
func applyGrant(run *Run, grant int) error {
	if grant <= 0 {
		return nil
	}
	if grant > math.MaxInt-run.Limit {
		return errors.New("execution grant exceeds the supported limit")
	}
	run.Limit += grant
	run.Status = "running"
	return nil
}

// wakeEligible starts only explicit follow-ups left pending by finalization.
func wakeEligible(s *State, m *Member) bool {
	if m == nil || m.Control != MemberControlEnabled || m.Controller != "" {
		return false
	}
	if e := s.Executions[m.Execution]; e != nil && e.Status != "completed" {
		for _, mail := range mailFor(s, m.ID) {
			if !mail.Start || mail.Delivered {
				continue
			}
			if e.Status == "paused" && e.RetryPause == nil && mail.ResumeExecution == e.ID {
				return true
			}
			if e.Status == "failed" {
				if f := s.Followups[mail.ID]; f != nil && f.Operation == "steer" && f.Execution == e.ID {
					return true
				}
			}
		}
		return false
	}
	return pendingFollowup(s, m.ID)
}
