package swarm

import (
	"fmt"
	"strings"

	"github.com/alexschlessinger/pollytool/messages"
	"github.com/alexschlessinger/pollytool/workflow"
)

// DecisionItem is one thing only the parent can settle, with its next action.
type DecisionItem struct {
	Kind   string `json:"kind"`
	ID     string `json:"id"`
	Label  string `json:"label"`
	Why    string `json:"why"`
	Action string `json:"action"`
	// Member is the task owner or the mail sender; State is its display.
	Member string `json:"member,omitempty"`
	State  string `json:"state,omitempty"`
}

// WorkingItem is work that can still change the answer without the parent.
type WorkingItem struct {
	Kind   string `json:"kind"`
	ID     string `json:"id"`
	Label  string `json:"label"`
	State  string `json:"state"`
	Task   string `json:"task,omitempty"`
	Agents int    `json:"agents,omitempty"`
}

// Counts are totals over the whole swarm, never over a truncated page.
type Counts struct {
	NeedsDecision int `json:"needsDecision"`
	Working       int `json:"working"`
	Done          int `json:"done"`
	Dormant       int `json:"dormant"`
	Delivering    int `json:"delivering,omitempty"`
	Retained      int `json:"retained,omitempty"`
	Deferred      int `json:"deferred,omitempty"`
	// Publications counts what a member of the current run can read: its
	// findings and every host fact.
	Publications int `json:"publications,omitempty"`
}

// Budget is the allowance that bounds the view's actor: the run's logical
// starts for the parent, the execution's model calls for a member.
type Budget struct {
	Unit      string `json:"unit"`
	Used      int    `json:"used"`
	Limit     int    `json:"limit"`
	Exhausted bool   `json:"exhausted"`
}

// Presentation is the swarm as its parent or a member should act on it:
// decisions in settlement order, each with one action; work that is still
// moving; totals; and the first thing to do.
type Presentation struct {
	Decisions []DecisionItem
	Working   []WorkingItem
	Counts    Counts
	Budget    *Budget
	Next      string
}

const presentationLabelBytes = 160

// Present derives the actor's view. The parent sees every decision; a member
// sees the requests awaiting its reply and its teammates.
func Present(s *State, actor, parent string) Presentation {
	return presentation(deriveFacts(s, actor), parent)
}

// StatusCounts are the parent view's totals without building its lists.
func StatusCounts(s *State, parent string) Counts {
	return Present(s, parent, parent).Counts
}

// DecisionCounts keys the parent's decisions by the member they concern and
// by workflow, for surfaces that annotate rows and headings.
func DecisionCounts(s *State, parent string) (byMember, byWorkflow map[string]int) {
	byMember, byWorkflow = map[string]int{}, map[string]int{}
	for _, item := range Present(s, parent, parent).Decisions {
		switch item.Kind {
		case KindWorkflow:
			byWorkflow[item.ID]++
		case KindTask, KindMail:
			if item.Member != "" {
				byMember[item.Member]++
			}
		}
	}
	return byMember, byWorkflow
}

// FirstDecision is the decision the parent should take first, when any.
func FirstDecision(s *State, parent string) (DecisionItem, bool) {
	items := Present(s, parent, parent).Decisions
	if len(items) == 0 {
		return DecisionItem{}, false
	}
	return items[0], true
}

func presentation(f *coordinationFacts, parent string) Presentation {
	if f.actor != parent {
		return memberPresentation(f)
	}
	s := f.s
	var p Presentation
	for _, a := range f.applies {
		p.Decisions = append(p.Decisions, DecisionItem{Kind: KindIntegration, ID: a.ID, Label: "integration " + a.ID, Why: "outcome unconfirmed", Action: fmt.Sprintf("use workflow_run with polly.integration.reconcile(%q) to observe its outcome", a.ID)})
	}
	for _, m := range f.requests {
		p.Decisions = append(p.Decisions, DecisionItem{Kind: KindMail, ID: m.ID, Label: "request " + m.ID + " from " + m.From, Why: clipInspection(m.Text, presentationLabelBytes), Action: fmt.Sprintf("send_message {target: %q, message: <reply>}", m.From), Member: m.From, State: memberDisplay(s, m.From)})
	}
	for _, m := range f.replies {
		p.Decisions = append(p.Decisions, DecisionItem{Kind: KindMail, ID: m.ID, Label: "reply " + m.ID + " from " + m.From, Why: "unread answer to your request", Action: fmt.Sprintf("swarm_read({view: %q, id: %q})", "messages", m.ID), Member: m.From, State: memberDisplay(s, m.From)})
	}
	if f.budget != nil {
		p.Decisions = append(p.Decisions, DecisionItem{Kind: KindBudget, ID: f.budget.ID, Label: "run " + f.budget.ID, Why: fmt.Sprintf("execution budget exhausted (%d/%d)", f.budget.Starts, f.budget.Limit), Action: "tell the user; only a user-directed /swarm grant N extends it"})
	}
	c := newClassifier(f)
	decisions, taskWork, repaired := c.items()
	p.Decisions = append(p.Decisions, decisions...)
	for _, w := range f.failed {
		p.Decisions = append(p.Decisions, DecisionItem{Kind: KindWorkflow, ID: w.ID, Label: "workflow " + w.ID, Why: w.Status, Action: workflowNext(w)})
	}
	p.Working = append(p.Working, workflowWork(s)...)
	for _, w := range f.outputs {
		p.Working = append(p.Working, WorkingItem{Kind: KindWorkflow, ID: w.ID, Label: "workflow " + w.ID, State: "delivering"})
	}
	p.Working = append(p.Working, memberWork(f, "", false)...)
	p.Working = append(p.Working, taskWork...)
	p.Counts = counts(f, len(p.Decisions), len(p.Working), repaired)
	if f.run != nil {
		p.Budget = &Budget{Unit: "starts", Used: f.run.Starts, Limit: f.run.Limit, Exhausted: f.run.Starts >= f.run.Limit}
	}
	delivering := deliveryCount(f)
	switch {
	case len(p.Decisions) > 0:
		p.Next = p.Decisions[0].Label + ": " + p.Decisions[0].Action
		if p.Decisions[0].Kind == KindTask && p.Decisions[0].Why == "candidate ready" {
			var refs []TaskReference
			for _, item := range p.Decisions {
				if item.Kind == KindTask && item.Why == "candidate ready" {
					task := s.Tasks[item.ID]
					refs = append(refs, TaskReference{Task: task.ID, Revision: task.Revision})
				}
			}
			if len(refs) > 1 {
				p.Next = "candidates ready: integrate them in one call: " + integrateTasksAction(refs) + " or request changes with swarm_review"
			}
		}
	case delivering > 0:
		p.Next = deliveryNext(delivering)
	case len(p.Working) > 0:
		p.Next = "Continue work you already have — results reach you automatically at each step. Park with wait_agent when you have nothing else to do; inspect decisions with swarm_read."
	case len(s.Runs) > 0:
		p.Next = "Nothing is outstanding; answer the user."
	default:
		p.Next = "No swarm work yet."
	}
	return p
}

func memberPresentation(f *coordinationFacts) Presentation {
	s := f.s
	var p Presentation
	for _, m := range f.requests {
		p.Decisions = append(p.Decisions, DecisionItem{Kind: KindMail, ID: m.ID, Label: "request " + m.ID + " from " + m.From, Why: clipInspection(m.Text, presentationLabelBytes), Action: fmt.Sprintf("send_message {target: %q, message: <reply>}", m.From), Member: m.From, State: memberDisplay(s, m.From)})
	}
	p.Working = memberWork(f, f.actor, true)
	repaired := 0
	if len(f.applies) == 0 {
		for _, tf := range f.tasks {
			if tf.controlled == "" && tf.unchanged {
				repaired++
			}
		}
	}
	p.Counts = counts(f, len(p.Decisions), len(p.Working), repaired)
	if m := s.Members[f.actor]; m != nil {
		if e := s.Executions[m.Execution]; e != nil {
			p.Budget = &Budget{Unit: "iterations", Used: e.Iterations, Limit: e.Request.MaxIterations, Exhausted: e.Request.MaxIterations > 0 && e.Iterations >= e.Request.MaxIterations}
		}
	}
	if len(p.Decisions) > 0 {
		p.Next = "Reply to the requests above, then continue your task."
	} else {
		p.Next = "Continue your task and return the final result; successful work is captured and submitted automatically. Use wait_agent to park until addressed input."
		if m := s.Members[f.actor]; m != nil {
			p.Next = completionGuidance(requirementOf(s, s.Tasks[m.Task])) + " Use wait_agent to park until addressed input."
			if e := s.Executions[m.Execution]; e != nil && e.Request.Schema != nil {
				p.Next = "Finish with swarm_complete({value: ...}) matching your assigned schema; pass the value itself, not a JSON string. Use wait_agent to park until addressed input."
			}
		}
	}
	return p
}

func memberDisplay(s *State, id string) string {
	if m := s.Members[id]; m != nil {
		return MemberState(s, m).Display
	}
	return ""
}

func memberLabel(m *Member) string {
	if m.Label != "" {
		return clipInspection(m.Label, presentationLabelBytes)
	}
	return m.Name
}

// workflowWork lists running workflows, folding the agents they own.
func workflowWork(s *State) []WorkingItem {
	type workflowAgents struct{ total, waiting int }
	var counts map[string]workflowAgents
	var out []WorkingItem
	for _, id := range sortedInspectionIDs(s.Workflows) {
		w := s.Workflows[id]
		if w.Status != "running" {
			continue
		}
		if counts == nil {
			counts = map[string]workflowAgents{}
			for _, e := range s.Executions {
				if e.Status != "queued" && e.Status != "running" && e.Status != "waiting" {
					continue
				}
				wf := ExecutionWorkflow(s, e)
				if wf == "" {
					continue
				}
				c := counts[wf]
				c.total++
				if e.Status == "waiting" {
					c.waiting++
				}
				counts[wf] = c
			}
		}
		c := counts[w.ID]
		state := "running"
		if c.total > 0 && c.waiting == c.total && !workflowStepRunning(w) {
			state = "parked"
		}
		label := clipInspection(w.Name, presentationLabelBytes)
		if label == "" {
			label = w.ID
		}
		out = append(out, WorkingItem{Kind: KindWorkflow, ID: w.ID, Label: label, State: state, Agents: c.total})
	}
	return out
}

// workflowStepRunning reports a running step that is not an agent await:
// the same host work Settle's gate waits for.
func workflowStepRunning(w *workflow.Report) bool {
	for _, step := range w.Steps {
		if step.Status == "running" && !isWorkflowAgentStep(step.Kind) {
			return true
		}
	}
	return false
}

// memberWork lists busy members. The parent view skips members a running
// workflow owns (its entry covers them), members whose parked execution waits
// on the parent's own reply (the request item covers them), and members
// parked while nothing else moves (their task is a decision); a member's view
// lists every busy teammate except itself.
func memberWork(f *coordinationFacts, except string, teammates bool) []WorkingItem {
	s := f.s
	asking := map[string]bool{}
	for _, m := range f.requests {
		asking[m.From] = true
	}
	var out []WorkingItem
	for _, id := range sortedInspectionIDs(s.Members) {
		m := s.Members[id]
		if id == except {
			continue
		}
		state := MemberState(s, m)
		if !state.Busy {
			continue
		}
		if !teammates && (memberControlled(s, m) || state.Lifecycle == LifecycleWaiting && (asking[m.ID] || !f.running)) {
			continue
		}
		out = append(out, WorkingItem{Kind: "member", ID: m.ID, Label: memberLabel(m), State: state.Display, Task: m.Task})
	}
	return out
}

func counts(f *coordinationFacts, decisions, working, repaired int) Counts {
	s := f.s
	c := Counts{NeedsDecision: decisions, Working: working, Done: repaired}
	run := ""
	if f.run != nil {
		run = f.run.ID
	}
	c.Publications = len(visiblePublications(s, run, false))
	for _, t := range s.Tasks {
		switch {
		case t.Status == "done" && t.Run == run:
			c.Done++
		case TaskDeferred(s, t):
			c.Deferred++
		}
	}
	for _, m := range s.Members {
		switch p := MemberState(s, m); {
		case p.Delivering:
			c.Delivering++
		case m.Control == MemberControlEnabled && !p.Busy && !p.Attention:
			c.Dormant++
		}
	}
	for _, context := range s.Contexts {
		if context.Release == WorkspaceRetained {
			c.Retained++
		}
	}
	return c
}

// taskBucket is where presentation files one unsettled task.
type taskBucket int

const (
	bucketDecision       taskBucket = iota // listed as its own decision
	bucketFoldedDecision                   // covered by another decision item
	bucketWorking                          // listed as task-only working entry
	bucketFoldedWorking                    // covered by a member or workflow entry
	bucketDone                             // settlement will complete it
)

type classifier struct {
	f        *coordinationFacts
	byID     map[string]taskFact
	memo     map[string]taskBucket
	reason   map[string]string
	visiting map[string]bool
	asking   map[string]bool
}

func newClassifier(f *coordinationFacts) *classifier {
	c := &classifier{f: f, byID: map[string]taskFact{}, memo: map[string]taskBucket{}, reason: map[string]string{}, visiting: map[string]bool{}, asking: map[string]bool{}}
	for _, tf := range f.tasks {
		c.byID[tf.task.ID] = tf
	}
	for _, m := range f.requests {
		c.asking[m.From] = true
	}
	return c
}

// items classifies every unsettled task, in settlement order, into decision
// items, task-only working entries and the count settlement will complete.
func (c *classifier) items() (decisions []DecisionItem, working []WorkingItem, repaired int) {
	emitted := map[string]bool{}
	for _, tf := range c.f.tasks {
		switch c.bucket(tf.task.ID) {
		case bucketDecision:
			if candidate := tf.candidate; candidate != nil {
				if emitted[candidate.ID] {
					c.memo[tf.task.ID] = bucketFoldedDecision
					continue
				}
				emitted[candidate.ID] = true
				why, action := "ready", integrateCandidateAction(candidate.ID)
				if candidate.Status == "conflicted" {
					why, action = "halted · conflicted", integrationHalt(candidate).Message
				}
				decisions = append(decisions, DecisionItem{Kind: KindIntegration, ID: candidate.ID, Label: "integration " + candidate.ID, Why: why, Action: action})
			} else {
				decisions = append(decisions, c.decision(tf))
			}
		case bucketWorking:
			working = append(working, WorkingItem{Kind: KindTask, ID: tf.task.ID, Label: "task " + tf.task.ID, State: c.reason[tf.task.ID], Task: tf.task.ID})
		case bucketDone:
			repaired++
		}
	}
	return decisions, working, repaired
}

func (c *classifier) bucket(id string) taskBucket {
	if b, ok := c.memo[id]; ok {
		return b
	}
	if c.visiting[id] {
		return bucketDecision
	}
	c.visiting[id] = true
	defer delete(c.visiting, id)
	b := c.compute(c.byID[id])
	c.memo[id] = b
	return b
}

func (c *classifier) compute(tf taskFact) taskBucket {
	f := c.f
	switch {
	case tf.controlled != "":
		return bucketFoldedWorking
	case tf.unchanged && len(f.applies) > 0:
		c.reason[tf.task.ID] = "accepted · settles after integration " + f.applies[0].ID + " is reconciled"
		return bucketWorking
	case tf.unchanged:
		return bucketDone
	case tf.delivering:
		c.reason[tf.task.ID] = "delivering"
		return bucketWorking
	case tf.advancing:
		return bucketFoldedWorking
	case tf.parked && c.asking[tf.owner.ID]:
		return bucketFoldedDecision
	case tf.parked && f.running:
		return bucketFoldedWorking
	case tf.parked:
		return bucketDecision
	case tf.task.Status == "pending":
		for _, dep := range tf.deps {
			if dep.canceled {
				c.reason[tf.task.ID] = dep.id
				return bucketDecision
			}
		}
		if len(tf.deps) == 0 {
			return bucketDecision
		}
		var ids []string
		for _, dep := range tf.deps {
			if _, open := c.byID[dep.id]; !open {
				// Deferred, or outside the run: nothing is moving it.
				return bucketDecision
			}
			c.bucket(dep.id)
			ids = append(ids, dep.id)
		}
		c.reason[tf.task.ID] = "pending · waiting on " + strings.Join(ids, ", ")
		return bucketWorking
	}
	return bucketDecision
}

func (c *classifier) decision(tf taskFact) DecisionItem {
	s := c.f.s
	task := tf.task
	item := DecisionItem{Kind: KindTask, ID: task.ID, Label: fmt.Sprintf("task %s revision %d", task.ID, task.Revision), Member: task.Owner, State: memberDisplay(s, task.Owner)}
	switch {
	case tf.execution != nil && tf.execution.Status == "paused" && tf.execution.RetryPause != nil:
		item.Why = retryPauseDescription(tf.execution.RetryPause)
		item.Action = fmt.Sprintf("continue explicitly with followup_task %s once eligible; do not replay the original request", tf.execution.Member)
	case tf.execution != nil && tf.execution.Status == "paused" && tf.execution.StopReason == messages.StopReasonMaxIterations:
		item.Why = fmt.Sprintf("paused at its iteration limit (%d/%d model calls)", tf.execution.Iterations, tf.execution.Request.MaxIterations)
		item.Action = fmt.Sprintf("tell the user; only a user-directed /swarm resume %s N grants more calls", tf.execution.Member)
	case task.Status == "pending" && c.reason[task.ID] != "":
		item.Why = "pending"
		item.Action = fmt.Sprintf("dependency %s is canceled; update its dependencies or cancel it", c.reason[task.ID])
	case task.Status == "pending" && len(tf.deps) == 0:
		item.Why = "pending"
		item.Action = "assign and run the task or cancel it"
	default:
		item.Why, item.Action = taskDisposition(s, task)
	}
	switch {
	case task.Owner != "" && tf.owner == nil:
		item.Action = "reassign it through workflow_run with polly.tasks.update or cancel it with swarm_control"
	case tf.owner != nil && tf.owner.Control == MemberControlStopped:
		if tf.execution != nil && tf.execution.RetryPause != nil {
			item.Action = "tell the user; only an explicit user resume can restart this stopped member"
		} else {
			item.Action += ", or followup_task " + tf.owner.ID
		}
	}
	return item
}
