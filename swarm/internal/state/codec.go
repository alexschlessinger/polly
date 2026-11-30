package state

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"strconv"
	"strings"

	"github.com/alexschlessinger/pollytool/sessions"
	"github.com/alexschlessinger/pollytool/workflow"
)

func indexMail(s *State) mailIndex {
	index := mailIndex{}
	for id, mail := range s.Messages {
		index.add(mail.To, id)
	}
	return index
}

func indexTaskMail(s *State) mailIndex {
	index := mailIndex{}
	for id, mail := range s.Messages {
		if mail.Task != "" {
			index.add(mail.Task, id)
		}
	}
	return index
}

func indexRoots(s *State) map[string]int {
	index := map[string]int{}
	for _, c := range s.Contexts {
		index[c.Root]++
	}
	return index
}

func indexExecCallIDs(s *State) map[callIDKey]map[string]struct{} {
	index := map[callIDKey]map[string]struct{}{}
	for id, e := range s.Executions {
		if e != nil && e.Run != "" && e.Request.CallID != "" {
			key := callIDKey{run: e.Run, callID: e.Request.CallID}
			if index[key] == nil {
				index[key] = map[string]struct{}{}
			}
			index[key][id] = struct{}{}
		}
	}
	return index
}

func isIndexedROCheckout(c *ExecutionContext) bool {
	return c != nil && c.ReadOnly && !c.Disposable && c.Release == "" && c.Checkout != nil && c.Checkout.ID != "" && c.Checkout.Path != ""
}

func indexROCheckouts(s *State) map[string]map[string]struct{} {
	index := map[string]map[string]struct{}{}
	for id, c := range s.Contexts {
		if !isIndexedROCheckout(c) {
			continue
		}
		if index[c.Checkout.ID] == nil {
			index[c.Checkout.ID] = map[string]struct{}{}
		}
		index[c.Checkout.ID][id] = struct{}{}
	}
	return index
}

// Index builds the indexes a Runtime's edits then keep current.
func Index(s *State) {
	s.mailTo, s.rootUse, s.mailOn = indexMail(s), indexRoots(s), indexTaskMail(s)
	s.execCallID, s.roCheckouts = indexExecCallIDs(s), indexROCheckouts(s)
}

// WithLazyIndex attaches a lazy task-mail index to a read-only state.
func WithLazyIndex(s *State) {
	s.lazy = &lazyIndex{}
}

// HasMailIndex reports whether s carries an eager recipient mail index.
func HasMailIndex(s *State) bool {
	return s.mailTo != nil
}

// RecordsEqual reports whether a and b carry identical persisted records,
// ignoring transient read-only lazy index state.
func RecordsEqual(a, b *State) bool {
	left, right := *a, *b
	left.lazy, right.lazy = nil, nil
	return reflect.DeepEqual(&left, &right)
}

// MailFor returns the mail addressed to a member, in no order.
func MailFor(s *State, to string) []*Mail { return mailWhere(s, s.mailTo, to, false) }

// MailAbout returns the mail that names a task, in no order.
func MailAbout(s *State, task string) []*Mail {
	index := s.mailOn
	if index == nil && s.lazy != nil {
		s.lazy.once.Do(func() { s.lazy.mailOn = indexTaskMail(s) })
		index = s.lazy.mailOn
	}
	return mailWhere(s, index, task, true)
}

// mailWhere returns the mail whose task, or else recipient, is want. With no
// index it looks at all mail. An index is as the edit in progress found it,
// so the mail that edit touched is looked at directly.
func mailWhere(s *State, index mailIndex, want string, byTask bool) []*Mail {
	matches := func(mail *Mail) bool {
		if byTask {
			return mail.Task == want
		}
		return mail.To == want
	}
	var out []*Mail
	if index == nil {
		for _, mail := range s.Messages {
			if matches(mail) {
				out = append(out, mail)
			}
		}
		return out
	}
	var touched map[string]any
	if s.editing != nil {
		touched = s.editing.prior["mail"]
	}
	for id := range index[want] {
		if _, ok := touched[id]; ok {
			continue
		}
		if mail := s.Messages[id]; mail != nil {
			out = append(out, mail)
		}
	}
	for id := range touched {
		if mail := s.Messages[id]; mail != nil && matches(mail) {
			out = append(out, mail)
		}
	}
	return out
}

// Reindex brings the indexes up to date with the records an edit touched.
func Reindex(s *State) {
	if s.mailTo == nil || s.editing == nil {
		return
	}
	for id, was := range s.editing.prior["context"] {
		if old, _ := was.(*ExecutionContext); old != nil {
			if s.rootUse[old.Root]--; s.rootUse[old.Root] <= 0 {
				delete(s.rootUse, old.Root)
			}
			if isIndexedROCheckout(old) && s.roCheckouts != nil {
				delete(s.roCheckouts[old.Checkout.ID], id)
				if len(s.roCheckouts[old.Checkout.ID]) == 0 {
					delete(s.roCheckouts, old.Checkout.ID)
				}
			}
		}
		if c := s.Contexts[id]; c != nil {
			s.rootUse[c.Root]++
			if isIndexedROCheckout(c) && s.roCheckouts != nil {
				if s.roCheckouts[c.Checkout.ID] == nil {
					s.roCheckouts[c.Checkout.ID] = map[string]struct{}{}
				}
				s.roCheckouts[c.Checkout.ID][id] = struct{}{}
			}
		}
	}
	for id, was := range s.editing.prior["execution"] {
		if old, _ := was.(*Execution); old != nil && old.Run != "" && old.Request.CallID != "" && s.execCallID != nil {
			key := callIDKey{run: old.Run, callID: old.Request.CallID}
			delete(s.execCallID[key], id)
			if len(s.execCallID[key]) == 0 {
				delete(s.execCallID, key)
			}
		}
		if e := s.Executions[id]; e != nil && e.Run != "" && e.Request.CallID != "" && s.execCallID != nil {
			key := callIDKey{run: e.Run, callID: e.Request.CallID}
			if s.execCallID[key] == nil {
				s.execCallID[key] = map[string]struct{}{}
			}
			s.execCallID[key][id] = struct{}{}
		}
	}
	for id, was := range s.editing.prior["mail"] {
		if old, _ := was.(*Mail); old != nil {
			s.mailTo.remove(old.To, id)
			s.mailOn.remove(old.Task, id)
		}
		if mail := s.Messages[id]; mail != nil {
			s.mailTo.add(mail.To, id)
			if mail.Task != "" {
				s.mailOn.add(mail.Task, id)
			}
		}
	}
}

// ExecutionByCallID returns an execution in runID matching callID, using the
// eager index when available (O(1)) and accounting for in-progress edits.
func ExecutionByCallID(s *State, runID, callID string) *Execution {
	if callID == "" {
		return nil
	}
	if s.execCallID == nil {
		for _, e := range s.Executions {
			if e != nil && e.Run == runID && e.Request.CallID == callID {
				return e
			}
		}
		return nil
	}
	var touched map[string]any
	if s.editing != nil {
		touched = s.editing.prior["execution"]
	}
	for id := range s.execCallID[callIDKey{run: runID, callID: callID}] {
		if _, ok := touched[id]; ok {
			continue
		}
		if e := s.Executions[id]; e != nil {
			return e
		}
	}
	for id := range touched {
		if e := s.Executions[id]; e != nil && e.Run == runID && e.Request.CallID == callID {
			return e
		}
	}
	return nil
}

// EachROCheckoutHolder invokes fn for active non-releasing read-only checkout
// contexts. When checkoutID is non-empty, only holders of that checkout are
// visited and returning false stops iteration. When checkoutID is empty,
// returning false skips remaining holders of the current checkout ID and moves
// on to the next distinct checkout, keeping scans O(unique checkouts).
func EachROCheckoutHolder(s *State, checkoutID string, fn func(*ExecutionContext) bool) {
	if s.roCheckouts == nil {
		var done map[string]bool
		if checkoutID == "" {
			done = map[string]bool{}
		}
		for _, c := range s.Contexts {
			if !isIndexedROCheckout(c) {
				continue
			}
			if checkoutID != "" {
				if c.Checkout.ID != checkoutID {
					continue
				}
				if !fn(c) {
					return
				}
				continue
			}
			if done[c.Checkout.ID] {
				continue
			}
			if !fn(c) {
				done[c.Checkout.ID] = true
			}
		}
		return
	}
	var touched map[string]any
	if s.editing != nil {
		touched = s.editing.prior["context"]
	}
	visitGroup := func(ids map[string]struct{}) bool {
		for id := range ids {
			if _, ok := touched[id]; ok {
				continue
			}
			if c := s.Contexts[id]; isIndexedROCheckout(c) {
				if !fn(c) {
					return false
				}
			}
		}
		return true
	}
	if checkoutID != "" {
		if !visitGroup(s.roCheckouts[checkoutID]) {
			return
		}
		for id := range touched {
			c := s.Contexts[id]
			if isIndexedROCheckout(c) && c.Checkout.ID == checkoutID {
				if !fn(c) {
					return
				}
			}
		}
		return
	}
	done := map[string]bool{}
	for cid, ids := range s.roCheckouts {
		if !visitGroup(ids) {
			done[cid] = true
		}
	}
	for id := range touched {
		c := s.Contexts[id]
		if !isIndexedROCheckout(c) || done[c.Checkout.ID] {
			continue
		}
		if !fn(c) {
			done[c.Checkout.ID] = true
		}
	}
}

// OtherRoots lists the root of every context that does not share c's.
func OtherRoots(s *State, c *ExecutionContext) []string {
	if c == nil {
		return nil
	}
	var roots []string
	if s.rootUse != nil && s.editing == nil {
		for root := range s.rootUse {
			if root != c.Root {
				roots = append(roots, root)
			}
		}
		return roots
	}
	for _, other := range s.Contexts {
		if other.Root != c.Root {
			roots = append(roots, other.Root)
		}
	}
	return roots
}

// Decode decodes raw into a fresh State.
func Decode(raw *sessions.CoordinationState) (*State, error) {
	return DecodeFrom(raw, nil, &State{})
}

// DecodeFrom decodes raw, taking from previous, the decode of was, every
// record whose bytes did not change. The result shares those records with
// previous, so both are read-only. Workflow reports are always decoded: a
// report is assembled from its own record and one per step.
func DecodeFrom(raw *sessions.CoordinationState, was map[string]map[string]json.RawMessage, previous *State) (*State, error) {
	s := &State{}
	format, err := DecodeFormat(raw)
	if err != nil {
		return nil, err
	}
	if RecordsPresent(raw) && (format == nil || format.Version != FormatVersion) {
		return nil, UnsupportedFormat(raw.ParentID, format)
	}
	s.Format = format
	// Keep each domain in separately keyed records. All affected records and
	// transcript receipts commit in the same SQLite transaction.
	steps := map[string]*workflow.Step{}
	if err := errors.Join(
		decodeRecords(raw, "followup", &s.Followups, was, previous.Followups),
		decodeRecords(raw, "integration", &s.Integrations, was, previous.Integrations),
		decodeRecords(raw, "apply", &s.Applies, was, previous.Applies),
		decodeRecords(raw, "parent_turn", &s.ParentTurns, was, previous.ParentTurns),
		decodeRecords(raw, "parent", &s.Parents, was, previous.Parents),
		decodeRecords(raw, "run", &s.Runs, was, previous.Runs),
		decodeRecords(raw, "member", &s.Members, was, previous.Members),
		decodeRecords(raw, "task", &s.Tasks, was, previous.Tasks),
		decodeRecords(raw, "mail", &s.Messages, was, previous.Messages),
		decodeRecords(raw, "publication", &s.Publications, was, previous.Publications),
		decodeRecords(raw, "execution", &s.Executions, was, previous.Executions),
		decodeRecords(raw, "context", &s.Contexts, was, previous.Contexts),
		decodeRecords(raw, "snapshot", &s.Snapshots, was, previous.Snapshots),
		decodeRecords(raw, "preview", &s.Previews, was, previous.Previews),
		decodeRecords(raw, "workflow", &s.Workflows, nil, nil),
		decodeRecords(raw, "workflow_step", &steps, nil, nil),
	); err != nil {
		return nil, err
	}
	if err := attachWorkflowSteps(s.Workflows, steps); err != nil {
		return nil, err
	}
	return s, nil
}

// decodeRecords unmarshals one kind's records straight into their typed map.
// Each record is its own JSON document, so nothing is re-encoded to read it.
// A record whose bytes match was is taken from previous instead. A kind
// without records leaves an empty map so callers can index it.
func decodeRecords[T any](raw *sessions.CoordinationState, kind string, target *map[string]T, was map[string]map[string]json.RawMessage, previous map[string]T) error {
	records := raw.Records[kind]
	out := make(map[string]T, len(records))
	for id, data := range records {
		if old, ok := was[kind][id]; ok && bytes.Equal(old, data) {
			if value, ok := previous[id]; ok {
				out[id] = value
				continue
			}
		}
		var value T
		if err := json.Unmarshal(data, &value); err != nil {
			return fmt.Errorf("read swarm %s: %w", kind, err)
		}
		out[id] = value
	}
	*target = out
	return nil
}

func encodeRecords[T any](raw *sessions.CoordinationState, kind string, values map[string]T) error {
	group := make(map[string]json.RawMessage, len(values))
	for id, value := range values {
		data, err := json.Marshal(value)
		if err != nil {
			return err
		}
		group[id] = data
	}
	raw.Records[kind] = group
	return nil
}

// Encode serializes s into raw's record maps.
func Encode(raw *sessions.CoordinationState, s *State) error {
	// A workflow's steps are records of their own, so each checkpoint of a
	// long run rewrites one step instead of the whole report.
	reports, steps := detachWorkflowSteps(s.Workflows)
	if err := errors.Join(
		encodeRecords(raw, "followup", s.Followups),
		encodeRecords(raw, "integration", s.Integrations),
		encodeRecords(raw, "apply", s.Applies),
		encodeRecords(raw, "parent_turn", s.ParentTurns),
		encodeRecords(raw, "parent", s.Parents),
		encodeRecords(raw, "run", s.Runs),
		encodeRecords(raw, "member", s.Members),
		encodeRecords(raw, "task", s.Tasks),
		encodeRecords(raw, "mail", s.Messages),
		encodeRecords(raw, "publication", s.Publications),
		encodeRecords(raw, "execution", s.Executions),
		encodeRecords(raw, "context", s.Contexts),
		encodeRecords(raw, "snapshot", s.Snapshots),
		encodeRecords(raw, "preview", s.Previews),
		encodeRecords(raw, "workflow", reports),
		encodeRecords(raw, "workflow_step", steps),
	); err != nil {
		return err
	}
	format := map[string]json.RawMessage{}
	if s.Format != nil {
		data, err := json.Marshal(s.Format)
		if err != nil {
			return err
		}
		format[FormatID] = data
	}
	raw.Records[FormatKind] = format
	return nil
}

// WorkflowStepKey is the record ID of a report's step.
func WorkflowStepKey(id string, index int) string { return fmt.Sprintf("%s/%d", id, index) }

// Step records are keyed "<report>/<index>". A report that still carries
// embedded steps predates the split and is unsupported.
func detachWorkflowSteps(reports map[string]*workflow.Report) (map[string]*workflow.Report, map[string]workflow.Step) {
	headers := make(map[string]*workflow.Report, len(reports))
	steps := map[string]workflow.Step{}
	for id, report := range reports {
		header := *report
		header.Steps = nil
		headers[id] = &header
		for index, step := range report.Steps {
			steps[WorkflowStepKey(id, index)] = step
		}
	}
	return headers, steps
}

func attachWorkflowSteps(reports map[string]*workflow.Report, steps map[string]*workflow.Step) error {
	indexed := map[string]map[int]workflow.Step{}
	for key, step := range steps {
		id, number, ok := strings.Cut(key, "/")
		index, err := strconv.Atoi(number)
		if !ok || err != nil || index < 0 || reports[id] == nil {
			return fmt.Errorf("read swarm workflow_step: unexpected record %q", key)
		}
		if indexed[id] == nil {
			indexed[id] = map[int]workflow.Step{}
		}
		indexed[id][index] = *step
	}
	for id, report := range reports {
		if len(report.Steps) > 0 {
			return fmt.Errorf("read swarm workflow %s: embedded steps: %w", id, ErrUnsupportedFormat)
		}
		report.Steps = make([]workflow.Step, len(indexed[id]))
		for index, step := range indexed[id] {
			if index >= len(report.Steps) {
				return fmt.Errorf("read swarm workflow_step: %s is missing a step before %d", id, index)
			}
			report.Steps[index] = step
		}
	}
	return nil
}

// SameRecords reports whether two raw record maps carry identical bytes.
func SameRecords(a, b map[string]map[string]json.RawMessage) bool {
	if len(a) != len(b) {
		return false
	}
	for kind, group := range a {
		other, ok := b[kind]
		if !ok || len(other) != len(group) {
			return false
		}
		for id, value := range group {
			if previous, ok := other[id]; !ok || !bytes.Equal(previous, value) {
				return false
			}
		}
	}
	return true
}

// DifferingRecords names the records two states disagree on, for Cache.check.
func DifferingRecords(a, b *State) string {
	var out []string
	left, right := reflect.ValueOf(a).Elem(), reflect.ValueOf(b).Elem()
	for i := range left.NumField() {
		if left.Field(i).Kind() != reflect.Map || !left.Type().Field(i).IsExported() {
			continue
		}
		name := left.Type().Field(i).Name
		for _, key := range left.Field(i).MapKeys() {
			other := right.Field(i).MapIndex(key)
			if !other.IsValid() || !reflect.DeepEqual(left.Field(i).MapIndex(key).Interface(), other.Interface()) {
				out = append(out, name+"/"+key.String())
			}
		}
		for _, key := range right.Field(i).MapKeys() {
			if !left.Field(i).MapIndex(key).IsValid() {
				out = append(out, name+"/"+key.String())
			}
		}
	}
	sort.Strings(out)
	if len(out) == 0 {
		return "none; the index of mail by recipient is out of date"
	}
	return strings.Join(out, ", ")
}
