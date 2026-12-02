// Package swarm provides durable coordination for one parent and its direct
// children. Workflow scripts and model tools share this runtime's scheduler.
package swarm

import (
	"context"
	"encoding/json"
	"errors"
	"maps"

	"github.com/alexschlessinger/pollytool/internal/ids"
	"github.com/alexschlessinger/pollytool/sessions"
	swarmstate "github.com/alexschlessinger/pollytool/swarm/internal/state"
	"github.com/alexschlessinger/pollytool/workflow"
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

// swarmFormatVersion is the record shape this build reads and writes. A root
// records it on its first coordination mutation; every read checks it.
const swarmFormatVersion = swarmstate.FormatVersion

// FormatRecord names the shape a root's swarm records were written in.
type FormatRecord = swarmstate.FormatRecord

// ErrUnsupportedFormat reports swarm records this build cannot read. There is
// no migration: delegated work continues in a new root.
var ErrUnsupportedFormat = swarmstate.ErrUnsupportedFormat

// The format is one record per root.
const formatKind, formatID = swarmstate.FormatKind, swarmstate.FormatID
