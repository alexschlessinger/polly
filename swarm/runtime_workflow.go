package swarm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/alexschlessinger/pollytool/internal/ids"
	"github.com/alexschlessinger/pollytool/messages"
	"github.com/alexschlessinger/pollytool/schema"
	"github.com/alexschlessinger/pollytool/subagent"
	"github.com/alexschlessinger/pollytool/tools"
	"github.com/alexschlessinger/pollytool/workflow"
)

func (r *Runtime) SaveWorkflow(ctx context.Context, report workflow.Report) error {
	return r.SaveWorkflowDelta(ctx, report, nil)
}

// SaveWorkflowDelta persists report, encoding only changedSteps when non-nil
// (empty slice means header-only change) to avoid O(N^2) re-serialization on
// long workflows.
func (r *Runtime) SaveWorkflowDelta(ctx context.Context, report workflow.Report, changedSteps []int) error {
	defer r.scheduleRelease()
	return r.edit(ctx, func(s *State) error {
		prior := s.Workflows[report.ID]
		if prior != nil {
			report.Run, report.Acknowledged = prior.Run, prior.Acknowledged
			report.CallID = prior.CallID
		}
		if report.Run == "" {
			report.Run = r.currentRun(s).ID
		}
		put(s, "workflow", &s.Workflows, report.ID, &report)
		if changedSteps != nil {
			noteWorkflowSteps(s, report.ID, changedSteps)
		}
		recordWorkflowStepDeliveries(s, &report, changedSteps)
		// The checkpoint that turns a report terminal is the workflow's one
		// notice to the parent. It shares the transaction with the status
		// change, so a parked parent wakes once and finds the mail waiting.
		if report.Status != "running" && (prior == nil || prior.Status == "running") {
			r.ensureDeliveryNotices(s)
			mail := r.workflowNotice(s, &report)
			put(s, "mail", &s.Messages, mail.ID, mail)
		}
		return nil
	})
}

// workflowNotice summarizes a terminal workflow for the parent. Agents are
// counted through the host-authored Execution.Workflow, as deferral does.
func (r *Runtime) workflowNotice(s *State, w *workflow.Report) *Mail {
	return &Mail{ID: ids.New(), From: w.ID, To: r.ID, Workflow: w.ID, Kind: "info", Text: workflowTerminalText(s, w), Posted: time.Now().UTC()}
}

// Both foreground results and recovery notices carry the same next actions.
func workflowTerminalText(s *State, w *workflow.Report) string {
	agents, unsettled := 0, 0
	for _, e := range s.Executions {
		if e.Workflow == w.ID {
			agents++
			if e.Status != "completed" {
				unsettled++
			}
		}
	}
	name := clipInspection(w.Name, 512)
	if name == "" {
		name = w.ID
	}
	text := fmt.Sprintf("Workflow %s %s: %d agents", name+" ("+w.ID+")", w.Status, agents)
	if unsettled > 0 {
		text += fmt.Sprintf(", %d failed or paused", unsettled)
	}
	if w.Status == "completed" {
		text += ". Completed; the output accompanies this result. Inspect: swarm_read({view: \"workflows\", id: \"" + w.ID + "\"})."
	} else {
		text += ". Inspect: swarm_read({view: \"workflows\", id: \"" + w.ID + "\"}), then recover its unresolved work or report the failure and swarm_control({action: \"acknowledge_workflow\", id: \"" + w.ID + "\", defer: true, note: \"...\"}) to retain it."
		text += workflowDeliveredTasks(s, w)
		if w.Error != nil {
			text += " Reason: " + clipInspection(w.Error.Code+": "+w.Error.Message, 1024)
		}
	}
	return text
}

// AcknowledgeWorkflow records handling of a terminal failure. Completed reports
// are acknowledged by delivery; calling this on one is harmless.
func (r *Runtime) AcknowledgeWorkflow(ctx context.Context, id string) error {
	r.parentTools.Lock()
	defer r.parentTools.Unlock()
	return r.edit(ctx, func(s *State) error {
		w := s.Workflows[id]
		if w == nil {
			return errors.New("unknown workflow")
		}
		if w.Status == "running" {
			return errors.New("workflow is still running")
		}
		if w.Status != "completed" {
			ownWorkflowHeader(s, id).Acknowledged = true
		}
		return nil
	})
}

// RunWorkflow reserves invoked members to this attempt. Restart is another
// call with explicit inputs; it never resumes a JavaScript heap or replays steps.
func (r *Runtime) RunWorkflow(ctx context.Context, source string, input any) (*workflow.Report, error) {
	run, err := r.launchWorkflow(ctx, source, input, false)
	if err != nil {
		return nil, err
	}
	// Cancellation stops the script, but the host must finish active writes and
	// their receipts before the foreground caller observes completion.
	<-run.done
	return run.report, run.err
}

type workflowInvocation struct {
	id     string
	done   chan struct{}
	report *workflow.Report
	err    error
}

// launchWorkflow owns persistence, registration and teardown for both launch
// modes. Only the caller's cancellation lifetime differs.
func (r *Runtime) launchWorkflow(ctx context.Context, source string, input any, background bool) (*workflowInvocation, error) {
	r.launchMu.Lock()
	defer r.launchMu.Unlock()
	if r.closing {
		return nil, context.Canceled
	}
	// Checked before the report is saved: a path submitted as source is a
	// caller's mistake, not a run, and must not leave a failed workflow record.
	if err := workflow.CheckSource(source); err != nil {
		return nil, err
	}
	run := &workflowInvocation{id: ids.New(), done: make(chan struct{})}
	callID, _ := ctx.Value(workflowCallIDKey{}).(string)
	if err := r.SaveWorkflow(ctx, workflow.Report{ID: run.id, CallID: callID, Source: source, Input: input, Status: "running", Started: time.Now().UTC()}); err != nil {
		return nil, err
	}
	if background {
		// A background workflow outlives the call that started it, so its
		// agent awaits belong to no parent tool call.
		ctx = subagent.WithCallID(context.WithoutCancel(ctx), "")
	}
	runCtx, cancel := context.WithCancelCause(ctx)
	stop := context.AfterFunc(r.ctx, func() { cancel(nil) })
	r.mu.Lock()
	r.workflowCancels[run.id] = cancel
	r.mu.Unlock()
	r.wg.Add(1)
	go func() {
		defer r.wg.Done()
		defer close(run.done)
		defer func() {
			cancel(nil)
			stop()
			r.mu.Lock()
			delete(r.workflowCancels, run.id)
			r.mu.Unlock()
			r.scheduleRelease()
			r.changed()
		}()
		run.report, run.err = r.runWorkflow(runCtx, run.id, source, input)
	}()
	return run, nil
}

func (r *Runtime) runWorkflow(ctx context.Context, controller, source string, input any) (*workflow.Report, error) {
	host := &workflowHost{runtime: r, controller: controller}
	r.mu.Lock()
	r.workflowHosts[controller] = host
	r.mu.Unlock()
	runner := workflow.Runner{Host: host, Config: workflow.Config{RunID: controller}}
	report, err := runner.Run(ctx, source, input)
	r.mu.Lock()
	delete(r.workflowHosts, controller)
	r.mu.Unlock()
	host.close()
	persistCtx, stop := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer stop()
	var released []string
	finishErr := r.edit(persistCtx, func(s *State) error {
		for id, m := range s.Members {
			if err == nil && m.Controller == controller {
				ownMember(s, id).Controller = ""
				released = append(released, id)
			}
		}
		return nil
	})
	for _, id := range released {
		r.wake(id)
	}
	return report, errors.Join(err, finishErr)
}

func (r *Runtime) StartWorkflow(ctx context.Context, source string, input any) (string, error) {
	run, err := r.launchWorkflow(ctx, source, input, true)
	if err != nil {
		return "", err
	}
	return run.id, nil
}

func (r *Runtime) CancelWorkflow(id string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	cancel := r.workflowCancels[id]
	if cancel == nil {
		return errors.New("workflow is not running")
	}
	cancel(nil)
	return nil
}

// workflowTool keeps delivery provenance outside model-authored source/output.
// Execute retains the full Go result; ExecuteOutput uses the usual attachments.
type workflowTool struct {
	*tools.Func
	runtime *Runtime
	// registry is where the tool is registered; its read_skill_file tool
	// loads a script named by skill and path.
	registry *tools.ToolRegistry
}

func (t *workflowTool) Unwrap() tools.Tool { return t.Func }

type workflowDelivery struct {
	Kind     string `json:"kind"`
	Workflow string `json:"workflow"`
	CallID   string `json:"callID"`
	Status   string `json:"status"`
}

const workflowDeliveryKind = "workflow_result"

func terminalWorkflow(status string) bool {
	return status == "completed" || status == "failed" || status == "interrupted" || status == "canceled"
}

func (r *Runtime) registerWorkflowTool(registry *tools.ToolRegistry) {
	t := &workflowTool{runtime: r, registry: registry, Func: &tools.Func{
		Name: "workflow_run", LongRunning: true, Coordinator: true, ParentOnly: true,
		Desc: "Run a JavaScript workflow with JSON-encoded input, using the swarm scheduler and existing authority. Name a script that ships with a skill by skill and path, and the host reads the file; never retype one as source, because a copy differs from the file. Otherwise pass your own source text (never a file path). Default foreground waits for the report and delivers its output once in this tool result. background:true returns an ID immediately; continue your own work if you have any, since results reach you at each step, and park with wait_agent when you have nothing else to do. Act on needs_decision when it finishes. Inspect saved reports through swarm_read view=workflows. Use workflow_help for task dependencies, captured commits and integration repair. Interrupted JavaScript is never automatically replayed.",
		Params: schema.Params{
			"skill":      schema.S("Name of a discovered skill whose script to run. Give path too and omit source."),
			"path":       schema.S("Script path inside that skill's directory, as read_skill_file takes it."),
			"source":     schema.S("Omit when skill and path name the script. JavaScript source defining one polly.workflow(name, inputSchema, async run(input){...}) (or the object form polly.defineWorkflow({name,inputSchema,run})). polly.agent(label, task, options?) requires a short label for new agents; continuations inherit it. polly.research forces readOnly. taskID selects a precreated task. Read polly.tasks.get(result.task) for its current revision."),
			"input":      schema.S("JSON-encoded input string"),
			"background": schema.Bool("Return immediately with the workflow ID (default false)"),
		}, Required: []string{"input"},
	}}
	t.Run = func(ctx context.Context, args tools.Args) (string, error) {
		text, _, err := t.run(ctx, args)
		return text, err
	}
	registry.Register(t)
	registry.MarkAlwaysAllowed(t.Name)
}

func (t *workflowTool) ExecuteOutput(ctx context.Context, args map[string]any) (tools.ToolOutput, error) {
	text, delivery, err := t.run(ctx, tools.Args(args))
	output := inspectionOutput(t.Name, text)
	if delivery != nil {
		output.Data = *delivery
	}
	return output, err
}

// skillFileReader is the part of read_skill_file the workflow tool needs: the
// file's exact text under the skill catalog and sandbox read policy.
type skillFileReader interface {
	ReadSkillFile(skill, path string) (string, error)
}

// source returns the script to run. A model that copies a skill's script into
// the source argument re-emits every byte and changes some: a live run dropped
// a string operand and a sentence of a prompt from a 14 KB script. Naming the
// file lets the host load it instead; the saved report still holds the text
// that ran.
func (t *workflowTool) source(args tools.Args) (string, error) {
	source, skill, file := args.String("source"), strings.TrimSpace(args.String("skill")), strings.TrimSpace(args.String("path"))
	switch {
	case skill == "" && file == "":
		if strings.TrimSpace(source) == "" {
			return "", fail("invalid_args", "workflow_run needs source, or skill and path")
		}
		// The usual path passed as source names a skill's script.
		var refused *workflow.Error
		if err := workflow.CheckSource(source); errors.As(err, &refused) {
			return "", &workflow.Error{Code: refused.Code, Message: refused.Message + ", or name a skill's script by skill and path"}
		}
		return source, nil
	case strings.TrimSpace(source) != "":
		return "", fail("invalid_args", "pass either source or skill and path, not both")
	case skill == "" || file == "":
		return "", fail("invalid_args", "skill and path name a script together")
	}
	tool, ok := t.registry.Get("read_skill_file")
	if !ok {
		return "", fail("invalid_args", "no skills are available in this session; pass source instead")
	}
	reader, ok := tool.(skillFileReader)
	if !ok {
		return "", fail("invalid_args", "read_skill_file cannot load a script here; pass source instead")
	}
	text, err := reader.ReadSkillFile(skill, file)
	if err != nil {
		return "", fail("invalid_source", fmt.Sprintf("cannot read %s from skill %s: %v", file, skill, err))
	}
	return text, nil
}

func (t *workflowTool) run(ctx context.Context, args tools.Args) (string, *workflowDelivery, error) {
	input, err := schema.DecodeJSON(args.String("input"))
	if err != nil {
		return "", nil, err
	}
	source, err := t.source(args)
	if err != nil {
		return "", nil, err
	}
	r := t.runtime
	if args.Bool("background") {
		id, err := r.StartWorkflow(ctx, source, input)
		var value any
		if err == nil {
			value = map[string]any{"id": id, "status": "started", "next": "Continue your own work if you have any; results reach you at each step. Park with wait_agent when you have nothing else to do. Read the output delivered with its notice and act on needs_decision."}
		}
		text, err := coordinationToolResult(value, err)
		return text, nil, err
	}
	report, runErr := r.RunWorkflow(ctx, source, input)
	if report == nil {
		return "", nil, runErr
	}
	// Cancellation must not hide an earned terminal result or its guidance.
	readCtx, stop := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer stop()
	state, readErr := r.read(readCtx)
	if state == nil {
		state = &State{}
	}
	value := map[string]any{"id": report.ID, "status": report.Status, "output": report.Output, "steps": len(report.Steps), "next": workflowTerminalText(state, report)}
	if report.Error != nil {
		value["error"] = report.Error
	}
	text, encodeErr := coordinationToolResult(value, nil)
	if encodeErr != nil {
		return "", nil, errors.Join(runErr, readErr, encodeErr)
	}
	var delivery *workflowDelivery
	callID := subagent.CallID(ctx)
	if saved := state.Workflows[report.ID]; saved != nil && callID != "" && saved.CallID == callID && saved.Status == report.Status && terminalWorkflow(saved.Status) {
		delivery = &workflowDelivery{Kind: workflowDeliveryKind, Workflow: report.ID, CallID: callID, Status: report.Status}
	}
	return text, delivery, errors.Join(runErr, readErr)
}

// workflowDeliveries stages only results actually produced by the tool runner.
// It belongs to one parent turn, never to the runtime or persisted workflow.
// Tool callbacks may run concurrently; admission/checkpoint follow the batch.
type workflowDeliveries struct {
	mu      sync.Mutex
	pending map[workflowDelivery]workflowResultProof
}

type workflowResultProof struct {
	text  string
	parts []string
}

func workflowPartKey(part messages.ContentPart) string {
	if part.Artifact != nil {
		return part.Artifact.ID
	}
	data, _ := json.Marshal(part)
	return string(data)
}

func workflowDeliveryOf(m messages.ChatMessage) (workflowDelivery, bool) {
	if m.Role != messages.MessageRoleTool || m.ToolName != "workflow_run" || m.ToolCallID == "" {
		return workflowDelivery{}, false
	}
	data, ok := m.Metadata["tool_data"].(map[string]any)
	if !ok {
		return workflowDelivery{}, false
	}
	d := workflowDelivery{}
	d.Kind, _ = data["kind"].(string)
	d.Workflow, _ = data["workflow"].(string)
	d.CallID, _ = data["callID"].(string)
	d.Status, _ = data["status"].(string)
	return d, d.Kind == workflowDeliveryKind && d.Workflow != "" && d.CallID == m.ToolCallID && terminalWorkflow(d.Status)
}

func (d workflowDelivery) matches(s *State) bool {
	w := s.Workflows[d.Workflow]
	return w != nil && w.ID == d.Workflow && w.CallID == d.CallID && w.Status == d.Status && terminalWorkflow(w.Status)
}

func (p *workflowDeliveries) stage(call messages.ChatMessageToolCall, result messages.ChatMessage) {
	d, ok := workflowDeliveryOf(result)
	if !ok || call.Name != "workflow_run" || call.ID != d.CallID {
		return
	}
	proof := workflowResultProof{text: result.Content}
	for _, part := range result.Parts {
		proof.parts = append(proof.parts, workflowPartKey(part))
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.pending == nil {
		p.pending = map[workflowDelivery]workflowResultProof{}
	}
	p.pending[d] = proof
}

func (p *workflowDeliveries) suppress(s *State, mail *Mail) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	for d := range p.pending {
		if mail.Workflow == d.Workflow && mail.From == d.Workflow && d.matches(s) {
			return true
		}
	}
	return false
}

func (proof workflowResultProof) retained(m messages.ChatMessage) bool {
	parts := map[string]bool{}
	for _, part := range m.Parts {
		parts[workflowPartKey(part)] = true
	}
	for _, required := range proof.parts {
		if !parts[required] {
			return false
		}
	}
	// Metadata alone, or the text without its attachments, is not delivery.
	return m.Content == proof.text
}

func (p *workflowDeliveries) record(s *State, actor string, appended []messages.ChatMessage) {
	p.mu.Lock()
	defer p.mu.Unlock()
	calls := map[string]bool{}
	for _, m := range appended {
		if m.Role == messages.MessageRoleAssistant {
			for _, call := range m.ToolCalls {
				if call.Name == "workflow_run" {
					calls[call.ID] = true
				}
			}
		}
	}
	for _, m := range appended {
		d, ok := workflowDeliveryOf(m)
		proof, staged := p.pending[d]
		if !ok || !staged || !calls[d.CallID] || !d.matches(s) || !proof.retained(m) {
			continue
		}
		for _, mail := range mailFor(s, actor) {
			if mail.From == d.Workflow && mail.Workflow == d.Workflow && !mail.Delivered {
				mail = ownMail(s, mail.ID)
				mail.Delivered = true
				recordDelivery(s, mail)
			}
		}
	}
}

func (p *workflowDeliveries) clear() {
	p.mu.Lock()
	defer p.mu.Unlock()
	clear(p.pending)
}

type workflowCallIDKey struct{}

// WithWorkflowCallID attaches display provenance for a workflow launched by a
// host tool call. Typed and library launches may omit it. It grants no authority.
func WithWorkflowCallID(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, workflowCallIDKey{}, id)
}
