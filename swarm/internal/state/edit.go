package state

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"runtime"
	"strings"

	"github.com/alexschlessinger/pollytool/sessions"
	"github.com/alexschlessinger/pollytool/workflow"
	"github.com/alexschlessinger/pollytool/worktree"
)

// FailOnSharedChange makes tests confirm the shared state on every read of it
// and after every edit. Enabled from package tests so production builds do not
// import testing.
var FailOnSharedChange bool

// EditSite names the caller of the edit its goroutine is making, for the
// edit's diagnostics.
func EditSite() string {
	for skip := 2; skip < 40; skip++ {
		pc, file, line, ok := runtime.Caller(skip)
		if !ok {
			break
		}
		name := runtime.FuncForPC(pc).Name()
		if !strings.Contains(name, "pollytool/swarm.") ||
			strings.HasSuffix(name, ").edit") ||
			strings.HasSuffix(name, ").editOn") ||
			strings.HasSuffix(name, ").editAhead") ||
			strings.HasSuffix(name, ").editLive") ||
			strings.HasSuffix(name, ").editFamily") ||
			strings.HasSuffix(name, ".editSite") ||
			strings.Contains(name, ".put[") ||
			strings.Contains(name, ".drop[") {
			continue
		}
		return fmt.Sprintf("%s:%d", file[strings.LastIndex(file, "/")+1:], line)
	}
	return "an unknown caller"
}

// editBase marks a State handed to an edit. Its maps are the family's own:
// the callback's changes are made in them, and taken back if the edit fails.
// Its records are shared with every reader until the callback takes one
// through Own.
type editBase struct {
	raw map[string]map[string]json.RawMessage
	// prior holds, by kind, what each record the callback took through Own,
	// Put or Drop was when the edit began, nil for one it added, and undo
	// puts each back. Its keys name the only records an edit looks at when
	// it finishes.
	prior map[string]map[string]any
	undo  []func()
	// format is the format record the edit began with.
	format *FormatRecord
	// cloned names the kinds whose map no reader holds, so a write needs no
	// copy. It outlives the edit: see Cache.Lend.
	cloned map[string]bool
	// workflowSteps optionally names the exact step indices modified for a
	// workflow ID during this edit, allowing workflowChanges to skip
	// re-marshaling unchanged steps.
	workflowSteps map[string][]int
}

func (b *editBase) has(kind, id string) bool {
	_, ok := b.prior[kind][id]
	return ok
}

// IsEditing reports whether s is currently carrying copy-on-write edit tracking.
func IsEditing(s *State) bool { return s.editing != nil }

// Prior returns the map of prior record values captured during s's edit.
func Prior(s *State) map[string]map[string]any {
	if s.editing == nil {
		return nil
	}
	return s.editing.prior
}

// NoteWorkflowSteps records the exact step indices modified for workflow id
// during this edit, allowing Changes to skip re-marshaling unchanged steps.
func NoteWorkflowSteps(s *State, id string, indices []int) {
	if s.editing == nil {
		return
	}
	if s.editing.workflowSteps == nil {
		s.editing.workflowSteps = map[string][]int{}
	}
	s.editing.workflowSteps[id] = indices
}

// writable makes table, s's map for kind, safe to write: a map some reader
// may still hold is copied before the first write to it.
func writable[T any](s *State, kind string, table *map[string]*T) {
	if s.editing == nil || s.editing.cloned[kind] {
		return
	}
	s.editing.cloned[kind] = true
	if *table == nil {
		*table = map[string]*T{}
		return
	}
	*table = maps.Clone(*table)
}

// remember notes what record id was before an edit first writes it.
func remember[T any](s *State, kind string, table *map[string]*T, id string) {
	b := s.editing
	if b == nil || b.has(kind, id) {
		return
	}
	old, had := (*table)[id]
	if b.prior == nil {
		b.prior = map[string]map[string]any{}
	}
	if b.prior[kind] == nil {
		b.prior[kind] = map[string]any{}
	}
	if had {
		b.prior[kind][id] = old
	} else {
		b.prior[kind][id] = nil
	}
	b.undo = append(b.undo, func() {
		if had {
			(*table)[id] = old
		} else {
			delete(*table, id)
		}
	})
}

// Revert takes back everything an edit's callback did.
func Revert(s *State) {
	for i := len(s.editing.undo) - 1; i >= 0; i-- {
		s.editing.undo[i]()
	}
	s.Format = s.editing.format
}

// Put adds or replaces a record. table is s's map for kind. Every write to a
// State's maps goes through Put, Drop or an Own helper: inside an edit the
// maps are the family's, and a write has to be noted and may need a copy.
func Put[T any](s *State, kind string, table *map[string]*T, id string, value *T) {
	if FailOnSharedChange && s.editing != nil && value != nil && kind != "workflow" && !s.editing.has(kind, id) && (*table)[id] == value {
		// A test's edit puts the shared record back under its own name: it
		// must still be what is stored. A report is stored in parts, and
		// is checked with the whole family after the edit.
		if data, err := json.Marshal(value); err == nil && !bytes.Equal(data, s.editing.raw[kind][id]) {
			panic("swarm: the edit at " + EditSite() + " changed the shared " + kind + " " + id + " in place before putting it back; take it through own")
		}
	}
	writable(s, kind, table)
	remember(s, kind, table, id)
	(*table)[id] = value
}

// Drop deletes a record, as Put adds one.
func Drop[T any](s *State, kind string, table *map[string]*T, id string) {
	writable(s, kind, table)
	remember(s, kind, table, id)
	delete(*table, id)
}

// recordKind is one kind of record an edit can change, apart from workflow
// reports, which span several records.
type recordKind struct {
	kind string
	// touched adds to out what an edit did to the one record it says it touched.
	touched func(work *State, raw, out map[string]map[string]json.RawMessage, id string) error
	// adopt replaces work's record with a decode of data, or drops it.
	adopt func(work *State, id string, data json.RawMessage) error
	// decode unmarshals all records of this kind from raw into target, reusing
	// unchanged entries from previous when raw bytes match was.
	decode func(raw *sessions.CoordinationState, target *State, was map[string]map[string]json.RawMessage, previous *State) error
	// encode marshals all records of this kind from s into raw.
	encode func(raw *sessions.CoordinationState, s *State) error
}

func kindOf[T any](kind string, table func(*State) *map[string]*T) recordKind {
	return recordKind{
		kind: kind,
		touched: func(work *State, raw, out map[string]map[string]json.RawMessage, id string) error {
			value, ok := (*table(work))[id]
			if !ok {
				if _, stored := raw[kind][id]; stored {
					setChange(out, kind, id, nil)
				}
				return nil
			}
			return encodeChange(raw, out, kind, id, value)
		},
		adopt: func(work *State, id string, data json.RawMessage) error {
			m := *table(work)
			if data == nil {
				delete(m, id)
				return nil
			}
			value := new(T)
			if err := json.Unmarshal(data, value); err != nil {
				return fmt.Errorf("read swarm %s: %w", kind, err)
			}
			m[id] = value
			return nil
		},
		decode: func(raw *sessions.CoordinationState, target *State, was map[string]map[string]json.RawMessage, previous *State) error {
			var prev map[string]*T
			if previous != nil {
				prev = *table(previous)
			}
			return decodeRecords(raw, kind, table(target), was, prev)
		},
		encode: func(raw *sessions.CoordinationState, s *State) error {
			return encodeRecords(raw, kind, *table(s))
		},
	}
}

func setChange(out map[string]map[string]json.RawMessage, kind, id string, data json.RawMessage) {
	if out[kind] == nil {
		out[kind] = map[string]json.RawMessage{}
	}
	out[kind][id] = data
}

// encodeChange adds value to out as record kind/id unless raw already stores
// those bytes.
func encodeChange(raw, out map[string]map[string]json.RawMessage, kind, id string, value any) error {
	data, err := json.Marshal(value)
	if err != nil || bytes.Equal(data, raw[kind][id]) {
		return err
	}
	setChange(out, kind, id, data)
	return nil
}

var recordKinds = []recordKind{
	kindOf("followup", func(s *State) *map[string]*FollowupCall { return &s.Followups }),
	kindOf("integration", func(s *State) *map[string]*IntegrationCandidate { return &s.Integrations }),
	kindOf("apply", func(s *State) *map[string]*ApplyRecord { return &s.Applies }),
	kindOf("parent_turn", func(s *State) *map[string]*ParentTurn { return &s.ParentTurns }),
	kindOf("parent", func(s *State) *map[string]*ParentRecord { return &s.Parents }),
	kindOf("run", func(s *State) *map[string]*Run { return &s.Runs }),
	kindOf("member", func(s *State) *map[string]*Member { return &s.Members }),
	kindOf("task", func(s *State) *map[string]*Task { return &s.Tasks }),
	kindOf("mail", func(s *State) *map[string]*Mail { return &s.Messages }),
	kindOf("publication", func(s *State) *map[string]*Publication { return &s.Publications }),
	kindOf("execution", func(s *State) *map[string]*Execution { return &s.Executions }),
	kindOf("context", func(s *State) *map[string]*ExecutionContext { return &s.Contexts }),
	kindOf("snapshot", func(s *State) *map[string]*worktree.Snapshot { return &s.Snapshots }),
	kindOf("preview", func(s *State) *map[string]*worktree.Preview { return &s.Previews }),
}

var kindsByName = func() map[string]recordKind {
	out := map[string]recordKind{}
	for _, kind := range recordKinds {
		out[kind.kind] = kind
	}
	return out
}()

// Editable returns a state for an edit's callback, which changes it through
// Put, Drop and the Own helpers. Those write s's own maps, copying one first
// unless cloned says no reader holds it.
func Editable(s *State, raw map[string]map[string]json.RawMessage, cloned map[string]bool) *State {
	if cloned == nil {
		cloned = map[string]bool{}
	}
	work := *s
	work.editing = &editBase{raw: raw, format: s.Format, cloned: cloned}
	return &work
}

// Own returns record id for a callback that is about to change it. Inside an
// edit that is a copy of the caller's own, put in the record's place; a state
// that is already private returns the record itself.
func Own[T any](s *State, kind string, table *map[string]*T, id string) *T {
	value := (*table)[id]
	if value == nil || s.editing == nil || s.editing.has(kind, id) {
		// A record the callback already owns or added may change again.
		return value
	}
	mine := new(T)
	if err := json.Unmarshal(s.editing.raw[kind][id], mine); err != nil {
		panic(fmt.Sprintf("swarm: stored %s %s no longer decodes: %v", kind, id, err))
	}
	Put(s, kind, table, id, mine)
	return mine
}

func OwnExecution(s *State, id string) *Execution { return Own(s, "execution", &s.Executions, id) }
func OwnMember(s *State, id string) *Member       { return Own(s, "member", &s.Members, id) }
func OwnTask(s *State, id string) *Task           { return Own(s, "task", &s.Tasks, id) }
func OwnMail(s *State, id string) *Mail           { return Own(s, "mail", &s.Messages, id) }
func OwnRun(s *State, id string) *Run             { return Own(s, "run", &s.Runs, id) }
func OwnContext(s *State, id string) *ExecutionContext {
	return Own(s, "context", &s.Contexts, id)
}
func OwnIntegration(s *State, id string) *IntegrationCandidate {
	return Own(s, "integration", &s.Integrations, id)
}
func OwnFollowup(s *State, id string) *FollowupCall { return Own(s, "followup", &s.Followups, id) }
func OwnParent(s *State, id string) *ParentRecord   { return Own(s, "parent", &s.Parents, id) }
func OwnPublication(s *State, id string) *Publication {
	return Own(s, "publication", &s.Publications, id)
}

// OwnWorkflow is Own for a report, which is stored as one record and one per
// step: the copy comes from the report itself.
func OwnWorkflow(s *State, id string) *workflow.Report {
	value := s.Workflows[id]
	if value == nil || s.editing == nil || s.editing.has("workflow", id) {
		return value
	}
	data, err := json.Marshal(value)
	mine := &workflow.Report{}
	if err == nil {
		err = json.Unmarshal(data, mine)
	}
	if err != nil {
		panic(fmt.Sprintf("swarm: workflow %s no longer encodes: %v", id, err))
	}
	Put(s, "workflow", &s.Workflows, id, mine)
	return mine
}

// OwnWorkflowHeader shallow-copies only the report header and marks no steps
// changed, avoiding full step re-serialization for header-only mutations such
// as setting Acknowledged. Callers must not mutate the returned report's Steps.
func OwnWorkflowHeader(s *State, id string) *workflow.Report {
	value := s.Workflows[id]
	if value == nil || s.editing == nil || s.editing.has("workflow", id) {
		return value
	}
	mine := *value
	Put(s, "workflow", &s.Workflows, id, &mine)
	NoteWorkflowSteps(s, id, []int{})
	return &mine
}

// workflowChanges adds to out what an edit did to one report, which is stored
// as a record of its own and one per step. previous is the report as the
// edit began, nil for one it added.
func workflowChanges(s *State, out map[string]map[string]json.RawMessage, id string, previous *workflow.Report) error {
	raw, was := s.editing.raw, previous != nil
	report, ok := s.Workflows[id]
	if !ok {
		if was {
			setChange(out, "workflow", id, nil)
			for index := range previous.Steps {
				setChange(out, "workflow_step", WorkflowStepKey(id, index), nil)
			}
		}
		return nil
	}
	header := *report
	header.Steps = nil
	if err := encodeChange(raw, out, "workflow", id, &header); err != nil {
		return err
	}
	if indices, incremental := s.editing.workflowSteps[id]; incremental && was && len(report.Steps) >= len(previous.Steps) {
		for _, index := range indices {
			if index < 0 || index >= len(report.Steps) {
				continue
			}
			if err := encodeChange(raw, out, "workflow_step", WorkflowStepKey(id, index), report.Steps[index]); err != nil {
				return err
			}
		}
		// Any newly appended steps beyond previous.Steps not explicitly listed
		// must also be encoded so no step is ever dropped.
		for index := len(previous.Steps); index < len(report.Steps); index++ {
			key := WorkflowStepKey(id, index)
			if _, written := out["workflow_step"][key]; written {
				continue
			}
			if err := encodeChange(raw, out, "workflow_step", key, report.Steps[index]); err != nil {
				return err
			}
		}
		return nil
	}
	for index, step := range report.Steps {
		if err := encodeChange(raw, out, "workflow_step", WorkflowStepKey(id, index), step); err != nil {
			return err
		}
	}
	if was {
		for index := len(report.Steps); index < len(previous.Steps); index++ {
			setChange(out, "workflow_step", WorkflowStepKey(id, index), nil)
		}
	}
	return nil
}

// formatChanges adds the format record to out when an edit replaced it.
func formatChanges(s *State, out map[string]map[string]json.RawMessage) error {
	if s.Format == s.editing.format {
		return nil
	}
	if s.Format == nil {
		setChange(out, FormatKind, FormatID, nil)
		return nil
	}
	return encodeChange(s.editing.raw, out, FormatKind, FormatID, s.Format)
}

// Changes returns what an edit did to the shared state it started from, as
// records to write: those its callback took through Own, Put or Drop.
func Changes(s *State) (out map[string]map[string]json.RawMessage, err error) {
	raw := s.editing.raw
	out = map[string]map[string]json.RawMessage{}
	for name, ids := range s.editing.prior {
		if name == "workflow" {
			for id, was := range ids {
				previous, _ := was.(*workflow.Report)
				if err := workflowChanges(s, out, id, previous); err != nil {
					return nil, err
				}
			}
			continue
		}
		kind, ok := kindsByName[name]
		if !ok {
			return nil, fmt.Errorf("swarm: no record kind %q", name)
		}
		for id := range ids {
			if err := kind.touched(s, raw, out, id); err != nil {
				return nil, err
			}
		}
	}
	if err := formatChanges(s, out); err != nil {
		return nil, err
	}
	return out, nil
}
