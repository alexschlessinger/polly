package state

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"sync"

	"github.com/alexschlessinger/pollytool/sessions"
	"github.com/alexschlessinger/pollytool/workflow"
)

// Cache hands back the previous decode whenever a fresh read finds every
// record unchanged, and decodes only the records that did change. A display
// polling a swarm between checkpoints pays for the comparison, not for
// decoding megabytes of unchanged records.
type Cache struct {
	mu       sync.RWMutex
	raw      map[string]map[string]json.RawMessage
	revision uint64
	// state is the family's own: a Runtime's edits change its maps in place.
	// lent is the state readers were handed, which shares those maps, and
	// cloned names the kinds whose map has been copied since, so that no
	// reader holds it.
	state  *State
	lent   *State
	cloned map[string]bool
}

// ReadView observes a root's coordination state for a display that polls: an
// unchanged root returns the previous decode, which the caller must treat as
// read-only.
func (c *Cache) ReadView(ctx context.Context, store sessions.CoordinationViewStore, rootID string) (*State, error) {
	raw, err := store.ReadCoordinationView(ctx, rootID)
	if err != nil {
		return nil, err
	}
	return CacheDecode(c, raw)
}

// CacheAt returns the cached state when it was decoded from the records the
// store calls revision.
func CacheAt(c *Cache, revision uint64) *State {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.state == nil || revision == 0 || revision != c.revision {
		return nil
	}
	c.check("")
	return c.state
}

// CacheDecode decodes raw incrementally against c's previous snapshot.
func CacheDecode(c *Cache, raw *sessions.CoordinationState) (*State, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.state != nil && (raw.Revision != 0 && raw.Revision == c.revision || SameRecords(c.raw, raw.Records)) {
		c.check("")
		c.revision = raw.Revision
		return c.state, nil
	}
	previous := c.state
	if previous == nil {
		previous = &State{}
	} else {
		c.check("")
	}
	s, err := DecodeFrom(raw, c.raw, previous)
	if err != nil {
		return nil, err
	}
	Index(s)
	c.raw, c.revision, c.state, c.lent, c.cloned = raw.Records, raw.Revision, s, nil, nil
	return s, nil
}

// CacheSnapshot returns the family's state with the records and revision it
// was decoded from, for an edit.
func CacheSnapshot(c *Cache) (*State, map[string]map[string]json.RawMessage, uint64) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.state, c.raw, c.revision
}

func (c *Cache) forget() {
	c.raw, c.revision, c.state, c.lent, c.cloned = nil, 0, nil, nil, nil
}

// CacheUnheld names the kinds whose map no reader holds, for an edit to add to.
func CacheUnheld(c *Cache) map[string]bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.cloned == nil {
		c.cloned = map[string]bool{}
	}
	return c.cloned
}

// CacheLend returns s for a reader to keep. The family's own state changes
// under its edits, so a reader gets a state of its own that shares the maps;
// from then on an edit copies a map before it first writes it. Readers share
// one such state until an edit changes something.
func CacheLend(c *Cache, s *State) *State {
	c.mu.Lock()
	defer c.mu.Unlock()
	if s != c.state {
		// The cache has moved to a newer decode, so nothing writes s again.
		return s
	}
	if c.lent == nil {
		lent := *s
		lent.mailTo, lent.rootUse, lent.mailOn, lent.execCallID, lent.roCheckouts, lent.lazy = nil, nil, nil, nil, nil, &lazyIndex{}
		c.lent, c.cloned = &lent, nil
	}
	return c.lent
}

// CacheKeep makes work, a failed edit's state with its changes taken back, the
// family's state in place of shared: it holds the maps the edit copied.
func CacheKeep(c *Cache, shared, work *State, site string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	work.editing = nil
	if c.state == shared {
		c.state = work
		c.check(site)
	}
}

// CacheAdvance moves the family's state from revision known to committed by
// the changes an edit just wrote, so the next read needs no copy of the
// family. work is the edit's state, which becomes the family's, with each
// changed record decoded again from what was stored.
func CacheAdvance(c *Cache, known, committed uint64, work *State, changed map[string]map[string]json.RawMessage, site string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	fail := c.forget
	if c.state == nil || c.revision != known || committed == 0 {
		// The edit changed maps this cache no longer answers for.
		fail()
		return
	}
	var priorWorkflows map[string]any
	if work.editing != nil {
		priorWorkflows = work.editing.prior["workflow"]
	}
	work.editing = nil
	if committed == known {
		restorePriorWorkflows(work, priorWorkflows, nil)
		c.state = work
		c.check(site)
		return
	}
	for kind, group := range changed {
		for id, data := range group {
			if data == nil {
				delete(c.raw[kind], id)
			} else {
				setChange(c.raw, kind, id, data)
			}
		}
	}
	for name, group := range changed {
		kind, ok := kindsByName[name]
		if !ok {
			continue
		}
		for id, data := range group {
			if err := kind.adopt(work, id, data); err != nil {
				fail()
				return
			}
		}
	}
	if data, ok := changed[FormatKind][FormatID]; ok {
		work.Format = nil
		if data != nil {
			work.Format = &FormatRecord{}
			if err := json.Unmarshal(data, work.Format); err != nil {
				fail()
				return
			}
		}
	}
	if len(changed["workflow"]) > 0 || len(changed["workflow_step"]) > 0 {
		if err := c.advanceWorkflows(work, changed, priorWorkflows); err != nil {
			fail()
			return
		}
	} else {
		restorePriorWorkflows(work, priorWorkflows, nil)
	}
	c.revision, c.state, c.lent = committed, work, nil
	c.check(site)
}

func priorWorkflowOf(c *Cache, priorWorkflows map[string]any, id string) *workflow.Report {
	if priorWorkflows != nil {
		if old, ok := priorWorkflows[id]; ok {
			if prev, ok := old.(*workflow.Report); ok {
				return prev
			}
			return nil
		}
	}
	return c.state.Workflows[id]
}

// restorePriorWorkflows restores any workflow entry that an edit overwrote in
// place with caller-owned data when neither its header nor its steps produced
// a persisted change.
func restorePriorWorkflows(work *State, priorWorkflows map[string]any, skip map[string]struct{}) {
	if len(priorWorkflows) == 0 || work.Workflows == nil {
		return
	}
	for id, old := range priorWorkflows {
		if _, handled := skip[id]; handled {
			continue
		}
		if prev, ok := old.(*workflow.Report); ok && prev != nil {
			work.Workflows[id] = prev
		} else {
			delete(work.Workflows, id)
		}
	}
}

// advanceWorkflows decodes only the workflow headers and step keys touched by
// changed, preserving all untouched workflows and unchanged steps.
func (c *Cache) advanceWorkflows(work *State, changed map[string]map[string]json.RawMessage, priorWorkflows map[string]any) error {
	type stepUpdate struct {
		index int
		data  json.RawMessage
	}
	affected := map[string]struct{}{}
	stepUpdates := map[string][]stepUpdate{}
	for id := range changed["workflow"] {
		affected[id] = struct{}{}
	}
	for key, data := range changed["workflow_step"] {
		id, index, err := parseWorkflowStepKey(key)
		if err != nil {
			return err
		}
		affected[id] = struct{}{}
		stepUpdates[id] = append(stepUpdates[id], stepUpdate{index: index, data: data})
	}
	if work.Workflows == nil {
		work.Workflows = map[string]*workflow.Report{}
	}
	workflows := work.Workflows
	for id := range affected {
		headerRaw, exists := c.raw["workflow"][id]
		if !exists || headerRaw == nil {
			delete(workflows, id)
			continue
		}
		prev := priorWorkflowOf(c, priorWorkflows, id)
		var prevSteps []workflow.Step
		if prev != nil {
			prevSteps = prev.Steps
		}
		var report *workflow.Report
		if _, headerChanged := changed["workflow"][id]; headerChanged || prev == nil {
			report = &workflow.Report{}
			if err := json.Unmarshal(headerRaw, report); err != nil {
				return fmt.Errorf("read swarm workflow: %w", err)
			}
			if len(report.Steps) > 0 {
				return fmt.Errorf("read swarm workflow %s: embedded steps: %w", id, ErrUnsupportedFormat)
			}
		} else {
			copied := *prev
			report = &copied
		}
		updates := stepUpdates[id]
		deleted := false
		maxIdx := len(prevSteps) - 1
		for _, u := range updates {
			if u.data == nil {
				deleted = true
			} else if u.index > maxIdx {
				maxIdx = u.index
			}
		}
		if deleted {
			// A step deletion shrinks the tail; rebuild contiguous steps for
			// this single workflow from c.raw["workflow_step"].
			steps := make([]workflow.Step, 0)
			for i := 0; ; i++ {
				rawStep, ok := c.raw["workflow_step"][WorkflowStepKey(id, i)]
				if !ok || rawStep == nil {
					break
				}
				var step workflow.Step
				if err := json.Unmarshal(rawStep, &step); err != nil {
					return fmt.Errorf("read swarm workflow_step: %w", err)
				}
				steps = append(steps, step)
			}
			report.Steps = steps
		} else {
			steps := make([]workflow.Step, maxIdx+1)
			copy(steps, prevSteps)
			for _, u := range updates {
				var step workflow.Step
				if err := json.Unmarshal(u.data, &step); err != nil {
					return fmt.Errorf("read swarm workflow_step: %w", err)
				}
				steps[u.index] = step
			}
			report.Steps = steps
		}
		workflows[id] = report
	}
	restorePriorWorkflows(work, priorWorkflows, affected)
	return nil
}

// check confirms, in a test, that the shared state is what its records decode
// to: nothing changed a record but an edit through Own, Put or Drop. site
// names the edit that just ran, empty for a read. The caller holds c.mu.
func (c *Cache) check(site string) {
	if !FailOnSharedChange {
		return
	}
	fresh, err := Decode(&sessions.CoordinationState{Records: c.raw})
	if err == nil {
		Index(fresh)
	}
	if err != nil || reflect.DeepEqual(fresh, c.state) {
		return
	}
	if site != "" {
		panic("swarm: the edit at " + site + " changed records without own, put or drop: " + DifferingRecords(fresh, c.state))
	}
	panic("swarm: a State returned by a read was modified; change records inside an edit: " + DifferingRecords(fresh, c.state))
}
