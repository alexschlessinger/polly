// Package swarm provides durable coordination for one parent and its direct
// children. Workflow scripts and model tools share this runtime's scheduler.
package swarm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/alexschlessinger/pollytool/internal/ids"
	"github.com/alexschlessinger/pollytool/sessions"
	swarmstate "github.com/alexschlessinger/pollytool/swarm/internal/state"
	"github.com/alexschlessinger/pollytool/tools"
	"github.com/alexschlessinger/pollytool/tools/sandbox"
	"github.com/alexschlessinger/pollytool/workflow"
	"github.com/alexschlessinger/pollytool/worktree"
)

const DefaultMaxConcurrent = 32
const DefaultMaxExecutions = 256

var ErrYielded = errors.New("agent yielded to await a swarm event")
var ErrBudget = errors.New("swarm execution budget exhausted; explicit resume is required")

type (
	Run                  = swarmstate.Run
	Usage                = swarmstate.Usage
	Member               = swarmstate.Member
	PublicationMark      = swarmstate.PublicationMark
	Task                 = swarmstate.Task
	Mail                 = swarmstate.Mail
	Publication          = swarmstate.Publication
	Execution            = swarmstate.Execution
	StructuredCompletion = swarmstate.StructuredCompletion
	ExecutionContext     = swarmstate.ExecutionContext
	ParentTurn           = swarmstate.ParentTurn
	ParentRecord         = swarmstate.ParentRecord
	State                = swarmstate.State
	StateCache           = swarmstate.Cache
)

func mailFor(s *State, to string) []*Mail     { return swarmstate.MailFor(s, to) }
func mailAbout(s *State, task string) []*Mail { return swarmstate.MailAbout(s, task) }
func otherRoots(s *State, c *ExecutionContext) []string {
	return swarmstate.OtherRoots(s, c)
}

func decodeState(raw *sessions.CoordinationState) (*State, error) {
	return swarmstate.Decode(raw)
}

func decodeStateFrom(raw *sessions.CoordinationState, was map[string]map[string]json.RawMessage, previous *State) (*State, error) {
	return swarmstate.DecodeFrom(raw, was, previous)
}

func encodeState(raw *sessions.CoordinationState, s *State) error {
	return swarmstate.Encode(raw, s)
}

func sameRecords(a, b map[string]map[string]json.RawMessage) bool {
	return swarmstate.SameRecords(a, b)
}

func fail(code, message string) error { return &workflow.Error{Code: code, Message: message} }

// read returns the family's state for a caller that only looks at it. The
// result is shared with every other reader: change records inside an edit.
func (r *Runtime) read(ctx context.Context) (*State, error) { return r.State(ctx) }

// readScratch returns a decode of the caller's own, for a check that works by
// applying a change it then throws away.
func (r *Runtime) readScratch(ctx context.Context) (*State, error) {
	raw, err := r.parent.ReadCoordination(ctx)
	if err != nil {
		return nil, err
	}
	return decodeState(raw)
}
func (r *Runtime) update(ctx context.Context, fn func(*State) error) error {
	if err := r.prepare(ctx); err != nil {
		return err
	}
	err := rewrite(ctx, r.parent, func(_ *sessions.CoordinationState, s *State) error { return fn(s) })
	if err == nil {
		r.pokeAll()
		r.changed()
	}
	return err
}

// rewrite runs fn on a decode of the whole family inside one transaction of
// session's and writes back whatever differs.
func rewrite(ctx context.Context, session sessions.CoordinationSession, fn func(raw *sessions.CoordinationState, s *State) error) error {
	return session.UpdateCoordination(ctx, func(raw *sessions.CoordinationState) error {
		s, err := decodeState(raw)
		if err != nil {
			return err
		}
		if err = fn(raw, s); err != nil {
			return err
		}
		return encodeState(raw, s)
	})
}
func (r *Runtime) currentRun(s *State) *Run {
	for _, run := range s.Runs {
		if run.Status == "running" || run.Status == "paused" {
			return run
		}
	}
	run := &Run{ID: ids.New(), Status: "running", Limit: r.config.MaxExecutions}
	put(s, "run", &s.Runs, run.ID, run)
	return run
}

func (r *Runtime) pauseBudget(ctx context.Context, id string) error {
	return r.edit(ctx, func(s *State) error {
		if run := s.Runs[id]; run != nil && run.Status == "running" {
			ownRun(s, id).Status = "paused"
		}
		return nil
	})
}
func member(s *State, parent, actor string) error {
	if actor == parent {
		return nil
	}
	if s.Members[actor] == nil {
		return fail("unknown_member", "caller is not a member of this swarm")
	}
	return nil
}

// compactRoster is the roster a member's first prompt carries: counts, then
// the members working right now. Finished members are counted, not listed;
// swarm_read shows agent history and status on demand.
func compactRoster(s *State) string {
	// Every member is counted from its own record and execution; only the
	// listed ones, the first by id, get the full presentation.
	const listed = 32
	working, idle, paused := 0, 0, 0
	var first []string
	for id, m := range s.Members {
		switch lifecycle, _ := memberLifecycle(m, s.Executions[m.Execution]); lifecycle {
		case LifecycleActive, LifecycleWaiting:
			working++
			if at, _ := slices.BinarySearch(first, id); at < listed {
				if first = slices.Insert(first, at, id); len(first) > listed {
					first = first[:listed]
				}
			}
		case LifecyclePaused:
			paused++
		default:
			idle++
		}
	}
	var lines []string
	for _, id := range first {
		m := s.Members[id]
		lines = append(lines, fmt.Sprintf("%s · %s · %s · task %s", agentName(m), m.Label, MemberState(s, m).Display, m.Task))
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Roster at assignment start (use list_agents to refresh): %d members: %d working, %d idle, %d paused", working+idle+paused, working, idle, paused)
	b.WriteString(".\n")
	if working == 0 {
		b.WriteString("Working now: none.\n")
		return b.String()
	}
	b.WriteString("Working now:\n")
	for _, line := range lines {
		b.WriteString(line + "\n")
	}
	if working > len(lines) {
		fmt.Fprintf(&b, "%d additional working members available through list_agents.\n", working-len(lines))
	}
	return b.String()
}

// State is the family's state for a caller that keeps it, such as a display.
// Successive calls share one state until a record changes, and a changed
// family shares every record that did not, so treat the result as read-only.
func (r *Runtime) State(ctx context.Context) (*State, error) {
	r.editing.RLock()
	s, err := r.current(ctx)
	if err == nil {
		s = swarmstate.CacheLend(&r.view, s)
	}
	r.editing.RUnlock()
	if err != nil {
		return nil, err
	}
	return r.withLiveCounts(s), nil
}

func cloneUsage(u Usage) Usage {
	out := Usage{Samples: u.Samples}
	if u.InputTokens != nil {
		n := *u.InputTokens
		out.InputTokens = &n
	}
	if u.OutputTokens != nil {
		n := *u.OutputTokens
		out.OutputTokens = &n
	}
	if u.CachedInputTokens != nil {
		n := *u.CachedInputTokens
		out.CachedInputTokens = &n
	}
	return out
}

func (r *Runtime) setLiveCounts(i *invocation, execution string, generation, iterations int, usage Usage) {
	if i == nil {
		return
	}
	i.counts.mu.Lock()
	i.counts.execution = execution
	i.counts.generation = generation
	i.counts.iterations = iterations
	i.counts.usage = cloneUsage(usage)
	if i.counts.active.CompareAndSwap(false, true) {
		r.liveCountActive.Add(1)
	}
	i.counts.mu.Unlock()
}

func (r *Runtime) clearLiveCounts(i *invocation) {
	if i == nil || !i.counts.active.Load() {
		return
	}
	i.counts.mu.Lock()
	i.counts.execution = ""
	i.counts.generation = 0
	i.counts.iterations = 0
	i.counts.usage = Usage{}
	if i.counts.active.CompareAndSwap(true, false) {
		r.liveCountActive.Add(-1)
	}
	i.counts.mu.Unlock()
}

// withLiveCounts overlays volatile per-iteration counts recorded on the
// transcript-only checkpoint fast path onto s without mutating StateCache.
func (r *Runtime) withLiveCounts(s *State) *State {
	if r.liveCountActive.Load() == 0 {
		return s
	}
	type overlay struct {
		execution  string
		iterations int
		usage      Usage
	}
	var overlays []overlay
	r.mu.Lock()
	for _, i := range r.active {
		if !i.counts.active.Load() {
			continue
		}
		i.counts.mu.Lock()
		execID := i.counts.execution
		gen := i.counts.generation
		iters := i.counts.iterations
		usage := i.counts.usage
		i.counts.mu.Unlock()
		if execID == "" {
			continue
		}
		e := s.Executions[execID]
		if e == nil || e.Generation != gen || e.Status != "running" {
			continue
		}
		if iters > e.Iterations || usage.Samples > e.Usage.Samples {
			overlays = append(overlays, overlay{execution: execID, iterations: iters, usage: cloneUsage(usage)})
		}
	}
	r.mu.Unlock()
	if len(overlays) == 0 {
		return s
	}
	out := *s
	executions := maps.Clone(s.Executions)
	for _, ov := range overlays {
		copied := *executions[ov.execution]
		copied.Iterations = ov.iterations
		copied.Usage = ov.usage
		copied.Intent, copied.IntentAt = nil, 0
		executions[ov.execution] = &copied
	}
	out.Executions = executions
	return &out
}

// look runs fn on the family's state while no edit can change it. It costs
// later edits nothing, where State makes the next one copy the maps it
// writes. fn must not keep s or a map of it, and must not read or edit the
// family again; the records it finds are its to keep, read-only.
func (r *Runtime) look(ctx context.Context, fn func(s *State)) error {
	r.editing.RLock()
	defer r.editing.RUnlock()
	s, err := r.current(ctx)
	if err != nil {
		return err
	}
	fn(s)
	return nil
}

// current returns the family's own state, which an edit changes in place: the
// caller holds r.editing, and lends the state before letting go of it.
func (r *Runtime) current(ctx context.Context) (*State, error) {
	parent := r.parent
	if revisions, ok := parent.(sessions.CoordinationRevisionSession); ok {
		revision, err := revisions.CoordinationRevision(ctx)
		if err != nil {
			return nil, err
		}
		if s := swarmstate.CacheAt(&r.view, revision); s != nil {
			return s, nil
		}
	}
	raw, err := parent.ReadCoordination(ctx)
	if err != nil {
		return nil, err
	}
	return swarmstate.CacheDecode(&r.view, raw)
}

// lookThrough is look for a caller holding any session of the family: the
// session's lease is checked, and the family's state answers when the store
// can say so without handing over the records. raw carries the session's
// identity and no Records then.
func (r *Runtime) lookThrough(ctx context.Context, session sessions.CoordinationSession, fn func(s *State, raw *sessions.CoordinationState)) error {
	revisions, ok := session.(sessions.CoordinationRevisionSession)
	if _, shared := r.parent.(sessions.CoordinationRevisionSession); ok && shared {
		if _, err := revisions.CoordinationRevision(ctx); err != nil {
			return err
		}
		raw := &sessions.CoordinationState{ActorID: session.ViewID(), ParentID: r.ID}
		return r.look(ctx, func(s *State) { fn(s, raw) })
	}
	raw, err := session.ReadCoordination(ctx)
	if err != nil {
		return err
	}
	s, err := decodeState(raw)
	if err != nil {
		return err
	}
	fn(s, raw)
	return nil
}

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
			for _, dep := range other.Dependencies {
				if dep == taskID && other.Status != "done" && other.Status != "canceled" {
					other = ownTask(s, key)
					other.Status = "blocked"
					other.Feedback = "dependency canceled: " + taskID
					other.Revision++
				}
			}
		}
		return nil
	})
}
func (r *Runtime) Send(ctx context.Context, actor, to, kind, replyTo, text string) (*Mail, error) {
	var mail *Mail
	err := r.edit(ctx, func(s *State) error {
		if err := member(s, r.ID, actor); err != nil {
			return err
		}
		if err := member(s, r.ID, to); err != nil {
			return err
		}
		if strings.TrimSpace(text) == "" {
			return errors.New("message text is required")
		}
		if kind != "info" && kind != "request" && kind != "reply" {
			return errors.New("message kind must be info, request or reply")
		}
		if kind == "reply" {
			prior := s.Messages[replyTo]
			if prior == nil || prior.Kind != "request" || prior.From != to || prior.To != actor || prior.ReplyID != "" {
				return errors.New("reply does not match an addressed request")
			}
		}
		mail = &Mail{ID: ids.New(), From: actor, To: to, Kind: kind, ReplyTo: replyTo, Text: text, Posted: time.Now().UTC()}
		if kind == "reply" {
			ownMail(s, replyTo).ReplyID = mail.ID
		}
		put(s, "mail", &s.Messages, mail.ID, mail)
		return nil
	})
	return mail, err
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
		for _, dep := range deps {
			if s.Tasks[dep] == nil || s.Tasks[dep].Run != t.Run {
				return errors.New("dependency must belong to the same run")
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
func inbox(s *State, to string, pending bool) []*Mail {
	out := []*Mail{}
	for _, m := range mailFor(s, to) {
		if !pending || !m.Delivered {
			if f := s.Followups[m.ID]; pending && f != nil && f.Refresh && f.Phase != "launched" {
				continue // preparation is not an assignment or an input intent
			}
			out = append(out, m)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Posted.Equal(out[j].Posted) {
			return out[i].ID < out[j].ID
		}
		return out[i].Posted.Before(out[j].Posted)
	})
	return out
}
func (r *Runtime) Publish(ctx context.Context, actor string, p Publication) (*Publication, error) {
	var result *Publication
	if err := r.prepare(ctx); err != nil {
		return nil, err
	}
	err := r.editOn(ctx, r.parent, func(raw *sessions.CoordinationState, s *State) error {
		if err := member(s, r.ID, actor); err != nil {
			return err
		}
		switch p.Kind {
		case "", PublicationKindFinding, PublicationKindHost:
		default:
			return fail("invalid_args", "kind must be finding or host")
		}
		if p.Supersedes != "" {
			old := s.Publications[p.Supersedes]
			if old == nil || old.Author != actor {
				return errors.New("only the author may supersede a publication")
			}
			// A correction keeps its predecessor's readers unless it says otherwise.
			if p.Kind == "" {
				p.Kind = old.Kind
			}
			if p.Scope == "" {
				p.Scope = old.Scope
			}
			if p.Key == "" {
				p.Key = old.Key
			}
			if p.Snapshot == "" && publicationScope(old) == PublicationScopeSnapshot {
				p.Snapshot = old.Snapshot
			}
		}
		if p.Kind == PublicationKindFinding {
			p.Kind = ""
		}
		if p.Snapshot != "" && s.Snapshots[p.Snapshot] == nil {
			return unavailableWorkspace()
		}
		p.ID = ids.New()
		p.Author = actor
		p.Run = r.currentRun(s).ID
		// A resumed member may still belong to an earlier run.
		if m := s.Members[actor]; m != nil && memberRun(s, m) != "" {
			p.Run = memberRun(s, m)
		}
		if err := preparePublicationScope(s, actor, &p); err != nil {
			return err
		}
		p.Posted = time.Now().UTC()
		p.DuplicateOf = ""
		p.AdmittedTo = nil
		if p.Key != "" && p.Supersedes == "" {
			for _, old := range currentPublications(s) {
				if samePublicationFact(s, old, &p) {
					p.DuplicateOf = old.ID
					break
				}
			}
		}
		put(s, "publication", &s.Publications, p.ID, &p)
		result = &p
		raw.PinOwner = actor
		for _, ref := range p.Artifacts {
			raw.Pins = append(raw.Pins, ref.ID)
		}
		return nil
	})
	if err == nil {
		r.changed()
	}
	return result, err
}

// contextScope is the workspace and authority a context's tools are opened
// for. It hides the source checkout, the runtime directory and every other
// context's root as private roots; the tool implementation re-grants only
// the member's own root and scratch inside them, so siblings are invisible
// structurally rather than by name. The common Git object store and the
// user's Git configuration stay readable; filesystem isolation is not
// source-code secrecy.
func (r *Runtime) contextScope(ctx context.Context, s *State, c *ExecutionContext) (tools.ToolScope, error) {
	return r.scopeOf(ctx, c, otherRoots(s, c))
}

// scopeOf is contextScope for a caller that already holds the other
// contexts' roots.
func (r *Runtime) scopeOf(ctx context.Context, c *ExecutionContext, others []string) (tools.ToolScope, error) {
	if c == nil || c.Release != "" {
		return tools.ToolScope{}, fail("context_denied", "execution context is releasing")
	}
	var manager *worktree.Manager
	if c.Checkout != nil {
		var err error
		if manager, err = r.manager(ctx); err != nil {
			return tools.ToolScope{}, err
		}
	}
	dir, err := r.runtimeDirectory()
	if err != nil {
		return tools.ToolScope{}, err
	}
	denied := append([]string(nil), r.config.PrivatePaths...)
	// The runtime directory holds every slot and manifest. It is a no-op under
	// the private home directory and hides them all when the runtime directory
	// lives elsewhere; the member's own root is granted back inside it.
	denied = append(denied, dir)
	denied = append(denied, others...)
	if c.Checkout != nil {
		denied = append(denied, r.config.Root)
	}
	sort.Strings(denied)
	writes := []string{}
	if c.Checkout != nil {
		writes = append(writes, manager.GitDir, c.Root+"/.git")
	}
	scope := tools.ToolScope{
		Root:  c.Root,
		Grant: tools.ExecutionGrant{ReadOnly: c.ReadOnly, DeniedReads: denied, DeniedWrites: writes, Scratch: c.Scratch, SourceRoot: r.config.Root, SandboxPresets: sandboxPresets(c.SandboxPresets)},
	}
	if c.Checkout != nil {
		base, _, err := r.config.Registry.BaseSandboxPolicy()
		if err != nil {
			return tools.ToolScope{}, err
		}
		grants, err := checkoutReadGrants(base, r.config.PrivatePaths, manager.GitDir, manager.UserConfigPaths())
		if err != nil {
			return tools.ToolScope{}, err
		}
		scope.ReadPaths = grants
	}
	return scope, nil
}

// checkoutReadGrants lists what a checkout member reads beyond the policy's
// inheritance: the repository's shared Git directory, inside the denied
// source root by design, and the user's Git configuration. They are added
// after ExecutionPolicy filtered the inherited grants, so they are checked
// here against the operator's explicit denials (the base policy's denied
// paths and the swarm's private paths), which win over any grant: a masked
// configuration file is dropped and a masked Git directory refuses the
// member, since a checkout cannot work without it.
func checkoutReadGrants(base sandbox.Config, privatePaths []string, gitDir string, configPaths []string) ([]string, error) {
	masks := sandbox.Config{DenyPaths: append(append([]string(nil), base.DenyPaths...), privatePaths...)}
	if err := sandbox.ReadMasked(masks, gitDir); err != nil {
		return nil, fmt.Errorf("checkout member cannot read the repository's Git directory: %w", err)
	}
	grants := []string{gitDir}
	for _, path := range configPaths {
		if sandbox.ReadMasked(masks, path) == nil {
			grants = append(grants, path)
		}
	}
	return grants, nil
}
