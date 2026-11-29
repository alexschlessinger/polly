package swarm

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/alexschlessinger/pollytool/internal/ids"
	"github.com/alexschlessinger/pollytool/subagent"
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
		recordWorkflowDeliveries(s, &report)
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
			ownWorkflow(s, id).Acknowledged = true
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
