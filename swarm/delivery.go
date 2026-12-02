package swarm

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/alexschlessinger/pollytool/internal/ids"
	"github.com/alexschlessinger/pollytool/messages"
	swarmstate "github.com/alexschlessinger/pollytool/swarm/internal/state"
	"github.com/alexschlessinger/pollytool/workflow"
)

const (
	deliveryInlineBytes = inspectionBytes
	admissionBytes      = 64 * 1024
	admissionMessages   = 16
)

func deliveryPendingError() error {
	return fail("delivery_pending", "result awaits delivery; read its completion notice at the next input boundary, then issue followup_task again as a new call. This call did not start the worker; do not integrate or acknowledge ordinary research to unblock it")
}

func (r *Runtime) completionNotice(s *State, m *Member, e *Execution, t *Task) *Mail {
	mail := &Mail{ID: ids.New(), From: m.ID, To: r.ID, Kind: "info", Posted: time.Now().UTC()}
	label := clipInspection(m.Label, 512)
	if t == nil {
		mail.Text = "Agent " + label + " " + e.Status
		return mail
	}
	mail.Task, mail.Revision, mail.Execution = t.ID, t.Revision, e.ID
	if e.Status == "paused" {
		if e.RetryPause != nil {
			mail.Text = fmt.Sprintf("Agent %s paused task %s: %s. Its assignment and workspace are retained. Continue explicitly with followup_task using target %q once eligible.", label, t.ID, retryPauseDescription(e.RetryPause), agentName(m))
		} else if e.StopReason == messages.StopReasonMaxIterations {
			mail.Text = fmt.Sprintf("Agent %s paused task %s at its iteration limit. Saved results remain available. Ask the user for an additional iteration grant through the client before continuing.", label, t.ID)
		} else {
			mail.Text = fmt.Sprintf("Agent %s was interrupted during task %s. Its assignment is retained. Continue with followup_task using target %q and the remaining instructions.", label, t.ID, agentName(m))
		}
		return mail
	}
	if e.Status != "completed" {
		mail.Text = fmt.Sprintf("Agent %s failed task %s. Reason: %s. Resolve the blocker and continue with followup_task using target %q, or cancel it with swarm_control.", label, t.ID, clipInspection(e.Error, 1024), agentName(m)) + outputsText(t.Outputs)
		return mail
	}
	mail.Text = fmt.Sprintf("Agent %s completed task %s revision %d.", label, t.ID, t.Revision) + outputsText(t.Outputs)
	switch t.Requirement {
	case RequirementReviewed:
		mail.Text += fmt.Sprintf(" Review it: swarm_review({task: %q, revision: %d, accept: true}) or request changes.", t.ID, t.Revision)
	case RequirementApplied:
		result := "Editing result"
		if commit := snapshotCommit(s, t.Snapshot); commit != "" {
			result = "Submitted commit " + commit
		}
		mail.Text += fmt.Sprintf(" %s awaits integration: %s or request changes with swarm_review.", result, integrateTasksAction([]TaskReference{{Task: t.ID, Revision: t.Revision}}))
	}
	return mail
}

func deliveryBody(text, reference string) string {
	if len(text) <= deliveryInlineBytes {
		return "Result:\n" + text
	}
	return fmt.Sprintf("Result (%d bytes; full text: %s):\n%s", len(text), reference, clipInspection(text, 2048))
}

// followupProvenance describes a launched follow-up to the member it
// addresses: what it started, from which baseline, and what that means.
func followupProvenance(s *State, m *Mail) string {
	f := s.Followups[m.ID]
	if f == nil || f.Phase != "launched" {
		return ""
	}
	v := followupView(s, m)
	provenance := fmt.Sprintf("Follow-up %s: %s, task %s, execution %s; baseline origin: %s.", m.ID, v.Operation, v.Task, v.Execution, v.BaseOrigin)
	if v.BaseCommit != "" {
		provenance += " Baseline commit: " + v.BaseCommit + "."
	}
	if v.Source != "" {
		provenance += " Live source: " + v.Source + "."
	}
	return provenance + " " + v.Note
}

func admittedMailText(s *State, m *Mail) string {
	text := m.Text
	if provenance := followupProvenance(s, m); provenance != "" {
		text = provenance + "\n\n" + text
	}
	if m.Task != "" {
		if t := s.Tasks[m.Task]; t != nil {
			if t.Revision == m.Revision && t.Execution == m.Execution {
				text += "\n" + deliveryBody(agentResultText(t.Result), fmt.Sprintf("swarm_read({view: \"tasks\", id: %q, section: \"result\"})", t.ID))
			} else {
				text += fmt.Sprintf("\n(superseded: task %s is now revision %d)", t.ID, t.Revision)
			}
		}
	}
	if w := s.Workflows[m.Workflow]; w != nil {
		text += "\n" + deliveryBody(agentResultText(w.Output), fmt.Sprintf("swarm_read({view: \"workflows\", id: %q, section: \"output\"})", w.ID))
	}
	// Ordinary peer mail may itself be large. Preserve its durable original and
	// admit a bounded preview so an oversized oldest message cannot block the queue.
	if len(text) > admissionBytes/2 {
		text = clipInspection(text, admissionBytes/2-1024) + fmt.Sprintf("\nFull message: swarm_read({view: \"messages\", id: %q}).", m.ID)
	}
	return text
}

func recordDelivery(s *State, m *Mail) {
	if t := s.Tasks[m.Task]; t != nil && deliveringTask(s, t) && t.Revision == m.Revision && t.Execution == m.Execution {
		t = ownTask(s, t.ID)
		t.Delivery = &TaskDelivery{Via: "mail", Ref: m.ID, Revision: t.Revision, Execution: t.Execution, Inline: len(agentResultText(t.Result)) <= deliveryInlineBytes, At: time.Now().UTC()}
		t.Status = "done"
	}
	if w := s.Workflows[m.Workflow]; w != nil && w.Status == "completed" {
		ownWorkflowHeader(s, m.Workflow).Acknowledged = true
	}
}

func agentStepReceipt(step workflow.Step) (AgentResult, bool) {
	if step.Status != "completed" || !isWorkflowAgentStep(step.Kind) || step.Value == nil {
		return AgentResult{}, false
	}
	var result AgentResult
	switch v := step.Value.(type) {
	case AgentResult:
		result = v
	case *AgentResult:
		if v == nil {
			return AgentResult{}, false
		}
		result = *v
	case map[string]any:
		task, _ := v["task"].(string)
		session, _ := v["session"].(string)
		exec, _ := v["execution"].(string)
		var rev int
		switch r := v["revision"].(type) {
		case int:
			rev = r
		case int64:
			rev = int(r)
		case float64:
			rev = int(r)
		case json.Number:
			n, err := r.Int64()
			if err == nil {
				rev = int(n)
			}
		}
		result = AgentResult{Task: task, Session: session, Execution: exec, Revision: rev}
	default:
		data, err := json.Marshal(step.Value)
		if err != nil || json.Unmarshal(data, &result) != nil {
			return result, false
		}
	}
	return result, result.Task != "" && result.Session != "" && result.Execution != "" && result.Revision > 0
}

func recordWorkflowDeliveries(s *State, w *workflow.Report) {
	recordWorkflowStepDeliveries(s, w, nil)
}

func recordWorkflowStepDeliveries(s *State, w *workflow.Report, changedSteps []int) {
	check := func(step workflow.Step) {
		result, ok := agentStepReceipt(step)
		if !ok {
			return
		}
		e, t := s.Executions[result.Execution], s.Tasks[result.Task]
		if e == nil || e.Status != "completed" || e.Workflow != w.ID || e.Member != result.Session || e.Request.CallID != step.ID || e.Result == nil {
			return
		}
		saved := e.Result
		if saved.Task != result.Task || saved.Session != result.Session || saved.Execution != result.Execution || saved.Revision != result.Revision {
			return
		}
		if !deliveringTask(s, t) || t.Owner != result.Session || t.Execution != result.Execution || t.Revision != result.Revision {
			return
		}
		t = ownTask(s, t.ID)
		t.Delivery = &TaskDelivery{Via: "workflow_step", Ref: step.ID, Execution: result.Execution, Revision: result.Revision, Inline: true, At: time.Now().UTC()}
		t.Status = "done"
	}
	if changedSteps != nil {
		for _, idx := range changedSteps {
			if idx >= 0 && idx < len(w.Steps) {
				check(w.Steps[idx])
			}
		}
		return
	}
	for _, step := range w.Steps {
		check(step)
	}
}

func needsDeliveryNotice(s *State, t *Task) bool {
	return deliveringTask(s, t) && !TaskDeferred(s, t) && resultNotice(s, t) == nil &&
		s.Members[t.Owner] != nil && !workflowControlled(s, s.Executions[t.Execution])
}

// Waiting must not write or broadcast when there is nothing to repair: Settle
// would wake itself on every iteration. Recheck eligibility in the transaction
// so a concurrent delivery or workflow change cannot post a stale notice.
func (r *Runtime) repairDeliveryNotices(ctx context.Context, s *State) (*State, error) {
	for _, t := range s.Tasks {
		if needsDeliveryNotice(s, t) {
			if err := r.edit(ctx, func(current *State) error {
				r.ensureDeliveryNotices(current)
				return nil
			}); err != nil {
				return s, err
			}
			// The edit's state is the family's own, which the next edit
			// writes: the caller gets a read of what it left.
			return r.read(ctx)
		}
	}
	return s, nil
}

func (r *Runtime) ensureDeliveryNotices(s *State) {
	for _, id := range sortedInspectionIDs(s.Tasks) {
		t := s.Tasks[id]
		if !needsDeliveryNotice(s, t) {
			continue
		}
		notice := r.completionNotice(s, s.Members[t.Owner], s.Executions[t.Execution], t)
		put(s, "mail", &s.Messages, notice.ID, notice)
	}
}

func deliveryCount(f *coordinationFacts) int {
	n := len(f.outputs)
	for _, tf := range f.tasks {
		if tf.delivering {
			n++
		}
	}
	return n
}

func deliveryNext(n int) string {
	if n == 1 {
		return "1 result awaits delivery; its completion notice accompanies this prompt: read it, then answer"
	}
	text := countNoun(n, "result") + " await delivery; their completion notices accompany this prompt: read them, then answer"
	if n > admissionMessages {
		text += "; more follow: park with wait_agent until none remain"
	}
	return text
}

func workflowDeliveredTasks(s *State, w *workflow.Report) string {
	var tasks []string
	for _, id := range sortedInspectionIDs(s.Tasks) {
		t := s.Tasks[id]
		if t.Delivery != nil && t.Delivery.Via == "workflow_step" && strings.HasPrefix(t.Delivery.Ref, w.ID+"/") {
			tasks = append(tasks, t.ID)
		}
	}
	if len(tasks) == 0 {
		return ""
	}
	return ". Delivered to the script only: tasks " + strings.Join(tasks, ", ")
}

// CreateTaskOptions selects the obligation once, when the task is created.
type CreateTaskOptions struct {
	Review      bool
	Requirement string
}

func creationRequirement(options CreateTaskOptions, owner *Member) (string, error) {
	requirement := options.Requirement
	if requirement == "" {
		if options.Review {
			requirement = RequirementReviewed
		} else if owner != nil {
			requirement, _ = requirementFor(false, owner.ReadOnly)
		} else {
			requirement = RequirementDelivered
		}
	}
	if requirement != RequirementDelivered && requirement != RequirementReviewed && requirement != RequirementApplied {
		return "", fail("invalid_args", "unknown task completion requirement")
	}
	if options.Review && requirement != RequirementReviewed {
		return "", fail("invalid_args", "review conflicts with the task requirement")
	}
	if owner != nil {
		if err := validateRequirement(&Task{Requirement: requirement}, owner.ReadOnly); err != nil {
			return "", err
		}
	}
	return requirement, nil
}

const (
	RequirementDelivered = "delivered"
	RequirementReviewed  = "reviewed"
	RequirementApplied   = "applied"

	WorkspaceReleasing = "releasing"
	WorkspaceRetained  = "retained"
)

// TaskDelivery identifies the exact result durably returned to a parent or workflow.
type TaskDelivery = swarmstate.TaskDelivery

func requirementFor(review, readOnly bool) (string, error) {
	if review && !readOnly {
		return "", fail("invalid_args", "editing work is reviewed by integrating it; review requires read-only work")
	}
	if review {
		return RequirementReviewed, nil
	}
	if readOnly {
		return RequirementDelivered, nil
	}
	return RequirementApplied, nil
}

func completionGuidance(requirement string) string {
	switch requirement {
	case RequirementDelivered:
		return "End your turn with the result; it completes when durably delivered to the parent or workflow."
	case RequirementReviewed:
		return "Return your result for explicit parent review of this task's submitted revision."
	default:
		return "Return your changes and result; the parent completes the task by integrating the candidate."
	}
}

// Empty requirements exist only in hand-built fixtures; persisted tasks set one
// when created. Keep those fixtures' original review and integration obligations.
func requirementOf(s *State, t *Task) string {
	if t == nil {
		return ""
	}
	if t.Requirement != "" {
		return t.Requirement
	}
	if m := s.Members[t.Owner]; m != nil && !m.ReadOnly {
		return RequirementApplied
	}
	return RequirementReviewed
}

// Assignment validates a task's obligation without changing it.
func validateRequirement(t *Task, readOnly bool) error {
	if t.Requirement == "" { // fixture compatibility, never a creation default
		return nil
	}
	switch t.Requirement {
	case RequirementDelivered, RequirementReviewed:
		if readOnly {
			return nil
		}
	case RequirementApplied:
		if !readOnly {
			return nil
		}
	default:
		return fail("invalid_args", "unknown task completion requirement")
	}
	return fail("requirement_mismatch", "task "+t.ID+" requires "+t.Requirement+"; assign a compatible member or create a separate task")
}

func criteriaFor(requirement string) string {
	switch requirement {
	case RequirementDelivered:
		return "Result delivered to the parent"
	case RequirementApplied:
		return "Parent integrates the candidate"
	default:
		return "Parent reviews and accepts the submitted result"
	}
}

func deliveredTask(t *Task) bool {
	return t != nil && t.Delivery != nil && t.Delivery.Revision == t.Revision && t.Delivery.Execution == t.Execution
}

func deliveringTask(s *State, t *Task) bool {
	if t == nil || t.Status != "running" || requirementOf(s, t) != RequirementDelivered || deliveredTask(t) {
		return false
	}
	e := s.Executions[t.Execution]
	return e != nil && e.Status == "completed" && e.Member == t.Owner && e.Result != nil && e.Result.Task == t.ID && e.Result.Execution == e.ID && e.Result.Revision == t.Revision
}

// resultNotice is the mail that announces a task's current result: the first
// by ID, should there be more than one.
func resultNotice(s *State, t *Task) *Mail {
	var notice *Mail
	for _, m := range mailAbout(s, t.ID) {
		if announcesResult(m, t, notice) {
			notice = m
		}
	}
	return notice
}

// resultNotices is resultNotice for every task, from one pass over the mail.
func resultNotices(s *State) map[string]*Mail {
	notices := map[string]*Mail{}
	for _, m := range s.Messages {
		if t := s.Tasks[m.Task]; t != nil && m.Task != "" && announcesResult(m, t, notices[t.ID]) {
			notices[t.ID] = m
		}
	}
	return notices
}

// announcesResult reports whether m announces t's current result and comes
// before best, the notice found so far.
func announcesResult(m *Mail, t *Task, best *Mail) bool {
	return m.Revision == t.Revision && m.Execution == t.Execution && (best == nil || m.ID < best.ID)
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

func comparePosted(t1, t2 time.Time, id1, id2 string) int {
	if c := t1.Compare(t2); c != 0 {
		return c
	}
	return cmp.Compare(id1, id2)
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
	slices.SortFunc(out, func(a, b *Mail) int {
		return comparePosted(a.Posted, b.Posted, a.ID, b.ID)
	})
	return out
}
