package swarm

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"runtime/debug"

	"github.com/alexschlessinger/pollytool/sessions"
	swarmstate "github.com/alexschlessinger/pollytool/swarm/internal/state"
	"github.com/alexschlessinger/pollytool/workflow"
)

func put[T any](s *State, kind string, table *map[string]*T, id string, value *T) {
	swarmstate.Put(s, kind, table, id, value)
}

func drop[T any](s *State, kind string, table *map[string]*T, id string) {
	swarmstate.Drop(s, kind, table, id)
}

func ownExecution(s *State, id string) *Execution      { return swarmstate.OwnExecution(s, id) }
func ownMember(s *State, id string) *Member            { return swarmstate.OwnMember(s, id) }
func ownTask(s *State, id string) *Task                { return swarmstate.OwnTask(s, id) }
func ownMail(s *State, id string) *Mail                { return swarmstate.OwnMail(s, id) }
func ownRun(s *State, id string) *Run                  { return swarmstate.OwnRun(s, id) }
func ownContext(s *State, id string) *ExecutionContext { return swarmstate.OwnContext(s, id) }
func ownIntegration(s *State, id string) *IntegrationCandidate {
	return swarmstate.OwnIntegration(s, id)
}
func ownFollowup(s *State, id string) *FollowupCall    { return swarmstate.OwnFollowup(s, id) }
func ownParent(s *State, id string) *ParentRecord      { return swarmstate.OwnParent(s, id) }
func ownPublication(s *State, id string) *Publication  { return swarmstate.OwnPublication(s, id) }
func ownWorkflow(s *State, id string) *workflow.Report { return swarmstate.OwnWorkflow(s, id) }
func noteWorkflowSteps(s *State, id string, indices []int) {
	swarmstate.NoteWorkflowSteps(s, id, indices)
}
func workflowStepKey(id string, index int) string { return swarmstate.WorkflowStepKey(id, index) }
func editSite() string                            { return swarmstate.EditSite() }

// edit is update for a callback that takes every record it changes through
// its own* helper, and so pays for those records, not for the family. Adding
// and deleting records needs nothing more. Against a store that cannot write
// a set of changes, or behind a wrapper that hides that, it is update. The
// state fn is handed becomes the family's own, which later edits write: fn
// must not keep it or a map of it, and a caller that wants the result reads.
func (r *Runtime) edit(ctx context.Context, fn func(*State) error) error {
	if err := r.prepare(ctx); err != nil {
		return err
	}
	err := r.editOn(ctx, r.parent, func(_ *sessions.CoordinationState, s *State) error { return fn(s) })
	if err == nil {
		r.changed()
	}
	return err
}

// editLive is edit for a change to one execution's record that says what its
// member is doing at the moment, such as waiting for a slot. Such a change
// is for whoever watches this runtime. It is volatile: the store keeps it in
// memory and writes it with the record's next change, so the stored record
// says what the member was doing when it last saved something. The record
// gets status unless it has it already or allowed, when given, says no. That
// a member is running is said by its slice's first request, which is an edit
// already: see bindCheckpoint.
func (r *Runtime) editLive(ctx context.Context, execution, status string, allowed func(*Execution) bool) error {
	if err := r.prepare(ctx); err != nil {
		return err
	}
	updated := false
	err := r.editOn(ctx, r.parent, func(raw *sessions.CoordinationState, s *State) error {
		e := s.Executions[execution]
		if e == nil || e.Status == status || allowed != nil && !allowed(e) {
			return nil
		}
		ownExecution(s, execution).Status = status
		volatile(raw, "execution", execution)
		updated = true
		return nil
	})
	if err == nil && updated {
		r.changed()
	}
	return err
}

// volatile marks the change an edit makes to record id of kind as one the
// store need not write: see sessions.CoordinationState.Volatile. The edit
// must change nothing in the record that has to outlive the process.
func volatile(raw *sessions.CoordinationState, kind, id string) {
	if raw.Volatile == nil {
		raw.Volatile = map[string]map[string]bool{}
	}
	if raw.Volatile[kind] == nil {
		raw.Volatile[kind] = map[string]bool{}
	}
	raw.Volatile[kind][id] = true
}

// editOn is edit through any session of the family, for a callback that also
// sets what the transaction appends, pins or fences on raw. raw carries no
// Records. The callback runs at most once.
//
// An edit that returns nil is in the database. The store may answer it from
// memory and write it a moment later, together with the edits made
// meanwhile; the caller is held until then, so what it does next never rests
// on a change that a crash of the process could take back. Readers and the
// members the edit pokes do not wait: the family in memory has the change as
// soon as the store accepts it.
func (r *Runtime) editOn(ctx context.Context, session sessions.CoordinationSession, fn func(raw *sessions.CoordinationState, s *State) error) error {
	written, err := r.editAhead(ctx, session, fn)
	if err != nil || written == nil {
		return err
	}
	// The wait is not the caller's to cancel: the edit has happened, and an
	// error here would tell the caller it had not.
	if err := written(context.WithoutCancel(ctx)); err != nil {
		// The store cannot write the edit. The family in memory has it all
		// the same, so whoever waits on a change still hears of this one.
		r.changed()
		return err
	}
	return nil
}

// editAhead is editOn without the wait: it returns once the store has
// accepted the edit, with the wait for its write, nil for an edit already
// written. The store writes edits in the order it accepted them, so a caller
// may go on without waiting when nothing it does rests on this edit before a
// later edit of its own is written.
func (r *Runtime) editAhead(ctx context.Context, session sessions.CoordinationSession, fn func(raw *sessions.CoordinationState, s *State) error) (written func(context.Context) error, err error) {
	poke, written, err := r.editFamily(ctx, session, fn)
	// The pokes an edit owes are sent after it lets go of the family's state.
	if poke != nil {
		poke()
	}
	return written, err
}

// editBatch is how many edits run under one hold of the family's state. It
// bounds how long a reader waits for the state, and how long the caller that
// runs the edits waits for its own to return.
const editBatch = 32

// editCall is one edit and what it came to.
type editCall struct {
	ctx     context.Context
	session sessions.CoordinationSession
	delta   sessions.CoordinationDeltaSession
	fn      func(raw *sessions.CoordinationState, s *State) error
	// site names the edit's caller for a test's diagnostics. It is empty
	// in a running process.
	site string

	poke    func()
	written func(context.Context) error
	err     error
	// panicked is what the edit panicked with when another caller ran it.
	panicked any
}

type editQueue = swarmstate.EditQueue[*editCall]

// editFamily is an edit from when it asks for the family's state until it has
// let go of it. It returns the pokes the edit owes and, when the store
// answered before writing the edit, the wait for that write: editAhead sends
// the pokes, and editOn waits. Edits run one at a time, in the order they
// asked.
func (r *Runtime) editFamily(ctx context.Context, session sessions.CoordinationSession, fn func(raw *sessions.CoordinationState, s *State) error) (poke func(), written func(context.Context) error, err error) {
	delta, ok := session.(sessions.CoordinationDeltaSession)
	if !ok {
		// The session cannot write a set of changes: the update reads and
		// writes the family inside one transaction of its own.
		if err := rewrite(ctx, session, fn); err != nil {
			return nil, nil, err
		}
		return r.pokeAll, nil, nil
	}
	call := &editCall{ctx: ctx, session: session, delta: delta, fn: fn}
	if swarmstate.FailOnSharedChange {
		call.site = editSite()
	}
	if lead, turn := r.edits.Join(call); lead || !<-turn {
		r.lead(call)
	}
	if call.panicked != nil {
		panic(call.panicked)
	}
	return call.poke, call.written, call.err
}

// lead runs call, its caller's own edit, and then up to a batch of the edits
// waiting behind it, under one hold of the family's state: no reader looks at
// the state meanwhile. Each waiting caller goes on as soon as its edit has
// run. The next caller in line leads after that.
func (r *Runtime) lead(call *editCall) {
	defer r.edits.Pass()
	r.editing.Lock()
	defer r.editing.Unlock()
	call.poke, call.written, call.err = r.editHeld(call)
	for _, next := range r.edits.Take(editBatch - 1) {
		r.editFor(next.Item)
		next.Complete()
	}
}

// editFor runs an edit for the caller that waits on it. A panic in the edit
// is that caller's: it is handed over with the result.
func (r *Runtime) editFor(call *editCall) {
	defer func() {
		if p := recover(); p != nil {
			slog.Error("swarm_edit_panicked", "site", call.site, "panic", p, "stack", string(debug.Stack()))
			call.panicked = p
		}
	}()
	call.poke, call.written, call.err = r.editHeld(call)
}

// editHeld is an edit while its runner holds the family's state.
func (r *Runtime) editHeld(call *editCall) (poke func(), written func(context.Context) error, err error) {
	ctx := call.ctx
	// A family that keeps changing under an edit falls back to the update
	// below, which reads and writes inside one transaction.
	for attempt := 0; attempt < 3; attempt++ {
		// The shared state is current unless something outside this runtime
		// wrote the family; the store says so, and then a read catches up.
		shared, raw, revision := swarmstate.CacheSnapshot(&r.view)
		if shared == nil || revision == 0 || attempt > 0 {
			if _, err := r.current(ctx); err != nil {
				return nil, nil, err
			}
			if shared, raw, revision = swarmstate.CacheSnapshot(&r.view); shared == nil || revision == 0 {
				break
			}
		}
		var committed *sessions.CoordinationState
		var work *State
		var changed map[string]map[string]json.RawMessage
		err := call.delta.UpdateCoordinationFrom(ctx, revision, func(state *sessions.CoordinationState) error {
			work = swarmstate.Editable(shared, raw, swarmstate.CacheUnheld(&r.view))
			if err := call.fn(state, work); err != nil {
				return err
			}
			var err error
			if changed, err = swarmstate.Changes(work); err != nil {
				return err
			}
			committed, state.Changes = state, changed
			return nil
		})
		if err != nil && work != nil {
			// Nothing was written: put the records back as they were.
			swarmstate.Revert(work)
			swarmstate.CacheKeep(&r.view, shared, work, call.site)
		}
		if errors.Is(err, sessions.ErrCoordinationStale) {
			continue
		}
		if err != nil {
			return nil, nil, err
		}
		prior := swarmstate.Prior(work)
		swarmstate.Reindex(work)
		swarmstate.CacheAdvance(&r.view, revision, committed.Revision, work, changed, call.site)
		return r.pokesFor(prior, work), committed.Written, nil
	}
	if err := rewrite(ctx, call.session, call.fn); err != nil {
		return nil, nil, err
	}
	return r.pokeAll, nil, nil
}
