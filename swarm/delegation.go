package swarm

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/alexschlessinger/pollytool/internal/ids"
	"github.com/alexschlessinger/pollytool/internal/scratch"
	swarmstate "github.com/alexschlessinger/pollytool/swarm/internal/state"
	"github.com/alexschlessinger/pollytool/workflow"
)

var taskNamePattern = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)

func agentName(m *Member) string {
	if m.AgentName != "" {
		return m.AgentName
	}
	return "/root/agent_" + m.ID
}

func validateAgentName(s *State, name string) error {
	if !taskNamePattern.MatchString(name) {
		return errors.New("task_name must be 1-64 lowercase letters, digits or underscores, starting with a letter")
	}
	for _, m := range s.Members {
		if agentName(m) == "/root/"+name {
			return errors.New("task_name already exists; use followup_task to continue that worker")
		}
	}
	return nil
}

// resolveTarget accepts stable session IDs and canonical or sibling names.
// There are no nested workers in Polly; all names belong to this root family.
func (r *Runtime) resolveTarget(s *State, actor, target string) (string, error) {
	if err := member(s, r.ID, actor); err != nil {
		return "", err
	}
	if target == r.ID || target == "/root" || actor != r.ID && target == ".." {
		return r.ID, nil
	}
	if m := s.Members[target]; m != nil {
		return m.ID, nil
	}
	name := target
	if !strings.HasPrefix(name, "/") {
		name = "/root/" + name
	}
	for _, m := range s.Members {
		if agentName(m) == name {
			return m.ID, nil
		}
	}
	return "", errors.New("unknown agent target; use list_agents for names and IDs")
}

func (r *Runtime) resolveChildTarget(s *State, target string) (string, error) {
	id, err := r.resolveTarget(s, r.ID, target)
	if err != nil {
		return "", err
	}
	if id == r.ID {
		return "", errors.New("followup_task requires a child target")
	}
	return id, nil
}

func pendingFollowup(s *State, memberID string) bool {
	for _, mail := range mailFor(s, memberID) {
		if mail.Start && !mail.Delivered {
			return true
		}
	}
	return false
}

// FollowupTask steers an active execution or explicitly starts an idle member.
// The start intent and the message share a durable receipt, but reading it
// cannot consume either. Only an input checkpoint marks the receipt delivered.
func (r *Runtime) FollowupTask(ctx context.Context, target, message, callID string) (*Mail, error) {
	return r.followupTask(ctx, target, message, callID, false)
}

func (r *Runtime) followupTask(ctx context.Context, target, message, callID string, refresh bool) (*Mail, error) {
	if strings.TrimSpace(message) == "" {
		return nil, errors.New("message is required")
	}
	if refresh {
		return r.refreshFollowup(ctx, target, message, callID)
	}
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
	if mail, err := followupReplay(s, r.ID, id, message, callID, false); mail != nil || err != nil {
		return mail, err
	}
	if err := refreshReservation(s, id, ""); err != nil {
		return nil, err
	}
	m := s.Members[id]
	if err := userStopRefusal(m); err != nil {
		return nil, err
	}
	if err := unresolvedTaskApply(s, m.Task); err != nil {
		return nil, err
	}
	if r.workflowReserved(m.Controller) {
		return nil, fail("session_busy", "member is reserved by an active workflow; continue it through that workflow or wait for it to settle")
	}
	mail := &Mail{ID: ids.New(), From: r.ID, To: id, Kind: "info", Text: message, Start: true, CallID: callID, Posted: time.Now().UTC()}
	r.mu.Lock()
	if i := r.active[id]; i != nil && i.interrupted.Load() {
		mail.ResumeExecution = i.id
	}
	r.mu.Unlock()
	err = r.edit(ctx, func(s *State) error {
		m := s.Members[id]
		if m == nil {
			return errors.New("unknown member")
		}
		f := &FollowupCall{Member: id, Phase: "pending", PreviousTask: m.Task, Operation: "resume", BaseOrigin: followupOrigin(m, s.Tasks[m.Task])}
		if task := s.Tasks[m.Task]; task != nil {
			f.PreviousRevision = task.Revision
		}
		r.mu.Lock()
		active := r.active[id]
		r.mu.Unlock()
		// The terminal checkpoint can win just before the invocation leaves
		// the active map. It can no longer consume steering input. Do not
		// issue a receipt claiming that completed execution will do this work.
		if active != nil {
			if e := s.Executions[active.id]; e != nil && (e.Status == "completed" || e.Status == "failed" || e.Status == "paused" && !active.interrupted.Load()) {
				return fail("session_busy", "worker is finishing its execution; retry followup_task once it is idle")
			}
		}
		if active != nil && !active.interrupted.Load() {
			f.Phase, f.Operation, f.Task, f.Execution = "launched", "steer", m.Task, active.id
			f.BaseOrigin = "existing_workspace"
			if e := s.Executions[active.id]; e != nil {
				f.Base, f.Source = e.Base, e.SourceRoot
			}
		} else if e := s.Executions[m.Execution]; e != nil {
			f.Task, f.Execution, f.Base, f.Source = m.Task, e.ID, e.Base, e.SourceRoot
		}
		if f.Source != "" {
			f.BaseOrigin = "live_source"
		}
		put(s, "followup", &s.Followups, mail.ID, f)
		put(s, "mail", &s.Messages, mail.ID, mail)
		return nil
	})
	if err == nil {
		r.mu.Lock()
		i := r.active[id]
		r.mu.Unlock()
		if i == nil {
			err = r.startFollowupLocked(ctx, id)
		}
	}
	if err != nil {
		// Keep the information, but a refused launch must not spring to life
		// after an unrelated later event. Another explicit call can retry.
		return nil, errors.Join(err, r.failFollowup(ctx, mail.ID, err))
	}
	return mail, nil
}

func (r *Runtime) startFollowupLocked(ctx context.Context, memberID string) error {
	s, err := r.read(ctx)
	if err != nil {
		return err
	}
	m := s.Members[memberID]
	if m == nil || !pendingFollowup(s, memberID) {
		return nil
	}
	if err := userStopRefusal(m); err != nil {
		return err
	}
	if err := refreshReservation(s, memberID, ""); err != nil {
		return err
	}
	if r.workflowReserved(m.Controller) {
		return fail("session_busy", "member is reserved by an active workflow")
	}
	req := AgentRequest{Session: memberID, Task: "Continue your assignment with the follow-up from your parent below. Retain relevant prior findings and report the resulting work."}
	if e := s.Executions[m.Execution]; e != nil {
		if e.Status == "paused" {
			return r.continueExecution(ctx, memberID, e.ID, 0, 0, false)
		}
		// Managed follow-ups retain the worker's typed completion contract.
		// Direct Agent callers still choose the schema for each execution.
		req.Schema = e.Request.Schema
	}
	_, err = r.startLocked(ctx, "", req, launchIntent{resume: true})
	return err
}

// InterruptAgent cancels this turn without stopping the member or canceling
// its task. The interrupt flag orders concurrent follow-ups and fences late
// finals. Never join a worker while holding a lock its host callbacks may use.
func (r *Runtime) InterruptAgent(ctx context.Context, target string) (any, error) {
	r.launchMu.Lock()
	locked := true
	defer func() {
		if locked {
			r.launchMu.Unlock()
		}
	}()
	s, err := r.read(ctx)
	if err != nil {
		return nil, err
	}
	id, err := r.resolveTarget(s, r.ID, target)
	if err != nil {
		return nil, err
	}
	if id == r.ID {
		return nil, errors.New("interrupt_agent requires a child target")
	}
	m := s.Members[id]
	if r.workflowReserved(m.Controller) {
		return nil, fail("session_busy", "member is reserved by an active workflow; cancel the workflow before interrupting its workers")
	}
	previous := delegationStatus(s, m)
	r.mu.Lock()
	i := r.active[id]
	if i != nil {
		i.interrupted.Store(true)
		i.cancel()
	}
	r.mu.Unlock()
	r.launchMu.Unlock()
	locked = false
	if i != nil {
		select {
		case <-i.done:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return map[string]any{"previous_status": previous}, nil
}

// recordFollowupFailure makes a queued launch refusal visible and prevents an
// unrelated future event from retrying it. Information stays in the mailbox.
func (r *Runtime) recordFollowupFailure(memberID string, cause error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.ctx), 5*time.Second)
	defer cancel()
	_ = r.edit(ctx, func(s *State) error {
		found := false
		for _, mail := range mailFor(s, memberID) {
			if mail.Start && !mail.Delivered {
				mail = ownMail(s, mail.ID)
				mail.Start, mail.StartError = false, cause.Error()
				if f := s.Followups[mail.ID]; f != nil && (f.Phase != "launched" || f.Operation == "steer") {
					ownFollowup(s, mail.ID).Phase = "failed"
				}
				found = true
			}
		}
		if found {
			notice := &Mail{ID: ids.New(), From: r.ID, To: r.ID, Kind: "info", Text: "Follow-up for " + memberID + " could not start: " + cause.Error() + ". Resolve the cause before retrying with followup_task.", Posted: time.Now().UTC()}
			put(s, "mail", &s.Messages, notice.ID, notice)
		}
		return nil
	})
}

func delegationStatus(s *State, m *Member) any {
	if e := s.Executions[m.Execution]; e != nil {
		switch e.Status {
		case "queued":
			return "pending_init"
		case "running", "waiting":
			return "running"
		case "paused":
			return "interrupted"
		case "failed":
			return map[string]any{"errored": clipInspection(e.Error, 512)}
		case "completed":
			return map[string]any{"completed": nil}
		}
	}
	return "pending_init"
}

// FollowupCall is launch provenance, not completion evidence. It is stored in
// its own record keyed by message ID; Mail.Task/Execution remain delivery-only.
type FollowupCall = swarmstate.FollowupCall

// FollowupView deliberately excludes both the brief and internal capture IDs.
type FollowupView struct {
	Member     string `json:"member"`
	Message    string `json:"message"`
	Operation  string `json:"operation,omitempty"`
	Task       string `json:"task,omitempty"`
	Execution  string `json:"execution,omitempty"`
	BaseCommit string `json:"baseCommit,omitempty"`
	BaseOrigin string `json:"baseOrigin,omitempty"`
	Source     string `json:"source,omitempty"`
	Note       string `json:"note"`
}

func (r *Runtime) followupResult(ctx context.Context, mail *Mail) (*FollowupView, error) {
	readCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	s, err := r.read(readCtx)
	if err != nil {
		return nil, err
	}
	return followupView(s, mail), nil
}

func followupView(s *State, mail *Mail) *FollowupView {
	v := &FollowupView{Member: mail.To, Message: mail.ID, Note: "Historical launch provenance is unavailable; inspect list_agents({details:true})."}
	if f := s.Followups[mail.ID]; f != nil {
		v.Operation, v.Task, v.Execution = f.Operation, f.Task, f.Execution
		v.BaseCommit, v.BaseOrigin, v.Source = snapshotCommit(s, f.Base), f.BaseOrigin, f.Source
		switch f.BaseOrigin {
		case "parent":
			v.Note = "Uses this call's parent capture; later parent edits are excluded."
		case "previous_result":
			v.Note = "Uses the worker's previous result. refresh:true selects current parent files after work settles."
		case "original_baseline":
			v.Note = "Uses the original baseline. refresh:true selects current parent files after work settles."
		case "live_source":
			v.Note = "Observes the saved live source; no immutable baseline."
		default:
			v.Note = "Continues the workspace, including worker edits beyond its baseline. Parent changes are not copied."
		}
	}
	return v
}

func followupReplay(s *State, parent, member, message, callID string, refresh bool) (*Mail, error) {
	if callID == "" {
		return nil, nil
	}
	for _, mail := range s.Messages {
		if mail.From != parent || mail.CallID != callID {
			continue
		}
		f := s.Followups[mail.ID]
		if mail.To != member || mail.Text != message || refresh != (f != nil && f.Refresh) {
			return nil, errors.New("follow-up call ID already used with different arguments")
		}
		if mail.StartError != "" {
			if f != nil && f.ErrorCode != "" {
				return nil, fail(f.ErrorCode, mail.StartError)
			}
			return nil, errors.New(mail.StartError)
		}
		return mail, nil
	}
	return nil, nil
}

func refreshReservation(s *State, member, except string) error {
	for id, f := range s.Followups {
		if id != except && f.Member == member && f.Refresh && f.Phase == "preparing" {
			return fail("session_busy", "member has a refresh in preparation; retry after it finishes")
		}
	}
	return nil
}

func followupOrigin(m *Member, task *Task) string {
	if task != nil && task.Status == "done" {
		if !m.ReadOnly && task.Snapshot != "" {
			return "previous_result"
		}
		return "original_baseline"
	}
	return "existing_workspace"
}

// Bind pending ordinary follow-ups in the same transaction as assignment or
// resume, and hand them back in posting order so the launch can put their
// text into the brief. A receipt already bound to an execution never follows
// later work.
func bindFollowups(s *State, m *Member, t *Task, e *Execution) []*Mail {
	var bound []*Mail
	for id, f := range s.Followups {
		mail := s.Messages[id]
		if f.Refresh || f.Member != m.ID || (f.Phase != "pending" && !(f.Phase == "launched" && f.Operation == "steer")) || mail == nil || !mail.Start || mail.Delivered {
			continue
		}
		f, mail = ownFollowup(s, id), ownMail(s, id)
		f.Task, f.Execution, f.Base, f.Source = t.ID, e.ID, e.Base, e.SourceRoot
		f.Phase = "launched"
		if t.ID != f.PreviousTask {
			f.Operation = "new_task"
		} else {
			f.Operation = "resume"
			f.BaseOrigin = "existing_workspace"
		}
		if f.Source != "" {
			f.BaseOrigin = "live_source"
		}
		bound = append(bound, mail)
	}
	slices.SortFunc(bound, func(a, b *Mail) int {
		return comparePosted(a.Posted, b.Posted, a.ID, b.ID)
	})
	return bound
}

func refreshBrief(s *State, f *FollowupCall) string {
	var text string
	if f.Source != "" {
		text = "Your new assignment continues observing the same live source " + f.Source + ". Earlier conversation may describe older file contents."
	} else {
		baseline := "the parent capture selected for this refresh"
		if commit := snapshotCommit(s, f.Base); commit != "" {
			baseline = "parent commit " + commit + ", captured for this refresh"
		}
		text = fmt.Sprintf("Your new assignment starts from %s. This baseline supersedes earlier file descriptions in the conversation; inspect the files in your assigned worktree.", baseline)
	}
	switch f.ScratchCarry {
	case "carried":
		text += " Your previous scratch directory was carried over into this workspace's scratch, so the private helpers and caches you kept there are still available."
	case "lost":
		text += " Your previous scratch directory could not be carried over and was deleted; this workspace's scratch starts empty, so recreate any private helpers you need."
	}
	return text + "\n\n"
}

func (r *Runtime) failFollowup(ctx context.Context, id string, cause error) error {
	finishCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	held := ""
	err := r.edit(finishCtx, func(s *State) error {
		mail, f := ownMail(s, id), ownFollowup(s, id)
		if mail == nil || f != nil && f.Phase == "launched" && f.Operation != "steer" {
			return nil
		}
		mail.Start = false
		if f != nil && f.Refresh && (errors.Is(cause, context.Canceled) || errors.Is(cause, context.DeadlineExceeded)) {
			// An interrupted refresh keeps its parked scratch for the retry.
			f.Phase = "interrupted"
			return nil
		}
		mail.StartError = cause.Error()
		if f != nil {
			f.Phase = "failed"
			var detail *workflow.Error
			if errors.As(cause, &detail) {
				f.ErrorCode = detail.Code
			}
			held, f.HeldScratch = f.HeldScratch, ""
		}
		return nil
	})
	if held != "" {
		// A failed refresh has no workspace to adopt the parked scratch.
		if e := scratch.Release(held); e != nil {
			slog.Warn("refresh_held_scratch_retained", "path", held, "error", e)
		}
	}
	return err
}
