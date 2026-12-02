package swarm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/alexschlessinger/pollytool/artifacts"
	"github.com/alexschlessinger/pollytool/llm"
	"github.com/alexschlessinger/pollytool/messages"
	"github.com/alexschlessinger/pollytool/subagent"
	swarmstate "github.com/alexschlessinger/pollytool/swarm/internal/state"
	"github.com/alexschlessinger/pollytool/tools"
	"github.com/alexschlessinger/pollytool/workflow"
)

type workflowHost struct {
	runtime    *Runtime
	controller string
	// Opening a binding starts fresh tools and relaunches local MCP servers;
	// one binding per context serves every step run under the same scope.
	// calls keeps close from racing a step still executing.
	mu    sync.Mutex
	bound map[string]*boundRegistry
	calls sync.WaitGroup
}
type boundRegistry struct {
	scope   string
	binding tools.ToolBinding
}

// registry returns the context's bound tools, reopening only when the scope
// derived from the current coordination state differs from the cached one.
func (h *workflowHost) registry(ctx context.Context, s *State, c *ExecutionContext) (*tools.ToolRegistry, error) {
	scope, err := h.runtime.contextScope(ctx, s, c)
	if err != nil {
		return nil, err
	}
	key, err := json.Marshal(struct {
		tools.ToolScope
		PolicyRevision uint64
	}{scope, h.runtime.config.Registry.SandboxPolicyRevision()})
	if err != nil {
		return nil, err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if cached := h.bound[c.ID]; cached != nil {
		if cached.scope == string(key) {
			return cached.binding.Registry, nil
		}
		cached.binding.Close()
		delete(h.bound, c.ID)
	}
	binding, err := h.runtime.config.OpenTools(ctx, scope)
	if err != nil {
		return nil, err
	}
	if h.bound == nil {
		h.bound = map[string]*boundRegistry{}
	}
	h.bound[c.ID] = &boundRegistry{scope: string(key), binding: binding}
	return binding.Registry, nil
}

// unbind closes the context's binding, if any. Callers hold the context
// lock, which every step using the binding holds as well.
func (h *workflowHost) unbind(id string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if cached := h.bound[id]; cached != nil {
		cached.binding.Close()
		delete(h.bound, id)
	}
}

// close releases every binding once no step is still running.
func (h *workflowHost) close() {
	h.calls.Wait()
	h.mu.Lock()
	defer h.mu.Unlock()
	for id, cached := range h.bound {
		cached.binding.Close()
		delete(h.bound, id)
	}
}

func (h *workflowHost) SaveWorkflow(ctx context.Context, report workflow.Report) error {
	return h.runtime.SaveWorkflow(ctx, report)
}

func (h *workflowHost) SaveWorkflowDelta(ctx context.Context, report workflow.Report, changedSteps []int) error {
	return h.runtime.SaveWorkflowDelta(ctx, report, changedSteps)
}
func workflowAgentOutcome(result AgentResult, err error) (any, error) {
	if err == nil {
		return result, nil
	}
	code := "agent_failed"
	if llm.IsIterationLimit(err) {
		code = "iteration_limit"
	} else if errors.Is(err, subagent.ErrRetryPaused) && !retryCanceled(err) {
		code = "retry_exhausted"
	}
	return result, &workflow.Error{Code: code, Message: err.Error(), Session: result.Session, Usage: result.Usage, Result: result, Cause: err}
}

func (h *workflowHost) Call(ctx context.Context, op workflow.Operation) (value any, callErr error) {
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	h.calls.Add(1)
	defer h.calls.Done()
	defer func() { value, callErr = h.runtime.publicResult(ctx, value, callErr) }()
	r := h.runtime
	a := tools.Args(op.Args)
	if op.Kind != "agent" && op.Kind != "followup" {
		// Every operation but an agent await is work of the parent's
		// workflow call; a parallel step running a tool keeps it active.
		end := r.parentTurn.beginWork(subagent.CallID(ctx))
		defer end()
	}
	switch op.Kind {
	case "integrate":
		return r.integrateOperation(ctx, op.Args)
	case "integration":
		return r.integrationOperation(ctx, op.Args)
	case "task":
		return r.taskOperation(ctx, op.Args)
	case "release":
		var request struct {
			Context string `json:"context"`
		}
		if err := strictRequest(op.Args, &request); err != nil {
			return nil, err
		}
		return h.release(ctx, request.Context)
	case "followup":
		req, err := r.decodeCommitFollowup(ctx, op.Args)
		if err != nil {
			return nil, err
		}
		req.CallID = op.ID
		task, err := r.Followup(ctx, h.controller, req)
		if err != nil {
			return nil, err
		}
		return workflowAgentOutcome(r.Agent(ctx, h.controller, AgentRequest{Session: task.Owner, TaskID: task.ID, Task: req.Question, Label: req.Label, CallID: op.ID}))
	case "agent":
		req, err := h.decodeCommitRequest(ctx, op.Args)
		if err != nil {
			return nil, err
		}
		req.CallID = op.ID
		// A scope supplies a source for new members. Continuations inherit
		// their own authority even when invoked from another scope.
		if req.Session != "" {
			req.Context = ""
		}
		if req.Context != "" {
			if _, err = h.context(ctx, req.Context); err != nil {
				return nil, err
			}
		}
		return workflowAgentOutcome(r.Agent(ctx, h.controller, req))
	case "context":
		// Only this operation may declare a copy disposable: an agent request
		// naming the key is refused as an unknown argument.
		args, disposable := op.Args, false
		if value, present := args["disposable"]; present {
			if disposable, present = value.(bool); !present {
				return nil, fail("invalid_args", "disposable must be a boolean")
			}
			args = make(map[string]any, len(op.Args))
			for key, value := range op.Args {
				if key != "disposable" {
					args[key] = value
				}
			}
		}
		req, err := h.decodeCommitRequest(ctx, args)
		if err != nil {
			return nil, err
		}
		swarmstate.SetDisposable(&req, disposable)
		if req.Context != "" {
			unlock := r.lockContext(req.Context)
			defer unlock()
			if _, err = h.context(ctx, req.Context); err != nil {
				return nil, err
			}
		}
		c, err := r.makeContext(ctx, r.ID, req)
		if err != nil {
			return nil, err
		}
		err = r.edit(ctx, func(s *State) error { ownContext(s, c.ID).Owner = h.controller; return nil })
		return c.ID, err
	case "snapshot":
		c, err := h.context(ctx, a.String("context"))
		if err != nil {
			return nil, err
		}
		if c.Checkout == nil {
			return nil, errors.New("snapshot requires an isolated Git checkout")
		}
		if c.Disposable {
			return nil, fail("invalid_args", "a disposable context cannot be captured; create it without disposable to keep what it holds")
		}
		unlock := r.lockContext(c.ID)
		defer unlock()
		c, err = h.context(ctx, c.ID)
		if err != nil {
			return nil, err
		}
		m, err := r.manager(ctx)
		if err != nil {
			return nil, err
		}
		snapshot, err := m.Capture(ctx, c.Root)
		if err != nil {
			return nil, err
		}
		return snapshot, r.pinSnapshot(ctx, snapshot)
	case "tool", "exec":
		c, err := h.context(ctx, a.String("context"))
		if err != nil {
			return nil, err
		}
		unlock := r.lockContext(c.ID)
		defer unlock()
		c, err = h.context(ctx, c.ID)
		if err != nil {
			return nil, err
		}
		s, err := r.read(ctx)
		if err != nil {
			return nil, err
		}
		registry, err := h.registry(ctx, s, c)
		if err != nil {
			return nil, err
		}
		name := a.String("name")
		args, _ := op.Args["args"].(map[string]any)
		if op.Kind == "exec" {
			name = "bash"
			args = map[string]any{"command": a.String("command")}
		}
		tool, exists, allowed := registry.GetIfAllowed(name)
		if !exists || !allowed {
			return nil, fail("tool_denied", fmt.Sprintf("tool %q is unavailable in this context", name))
		}
		encoded, err := json.Marshal(args)
		if err != nil {
			return nil, err
		}
		call := messages.ChatMessageToolCall{ID: op.ID, Name: name, Arguments: string(encoded)}
		if r.config.Callbacks != nil {
			cb := r.config.Callbacks(ctx, Member{ID: c.Owner, Context: c.ID, ReadOnly: c.ReadOnly})
			if cb != nil {
				if cb.ApproveToolCalls != nil {
					approved, err := cb.ApproveToolCalls(ctx, []messages.ChatMessageToolCall{call})
					if err != nil {
						return nil, fmt.Errorf("approve tool call: %w", err)
					}
					if len(approved) != 1 {
						return nil, fmt.Errorf("%w: got %d decisions for one call", llm.ErrInvalidToolApproval, len(approved))
					}
					if !approved[0] {
						return nil, fail("tool_denied", "tool call was denied")
					}
				}
				if cb.BeforeToolExecute != nil {
					ctx = cb.BeforeToolExecute(ctx, call, args)
				}
			}
		}
		if op.Kind == "exec" {
			// Scripts gate on exitCode without reading output, so a failing
			// producer must not hide behind a succeeding `| tail`.
			ctx = tools.WithPipefail(ctx)
		}
		execution, err := registry.ExecuteTool(ctx, tool, args, r.currentDefaults().agent.ToolTimeout)
		if execution.ContextErr != nil {
			return nil, execution.ContextErr
		}
		output := execution.Output
		refs := []artifacts.Ref{}
		for _, media := range output.Media {
			kind := artifacts.KindBinary
			if strings.HasPrefix(media.MIMEType, "image/") {
				kind = artifacts.KindImage
			}
			ref, e := r.config.Parent.ArtifactStore().Put(ctx, artifacts.Blob{Kind: kind, Data: media.Data, MIMEType: media.MIMEType, Name: media.Name, Reference: media.Reference})
			if e != nil {
				return nil, e
			}
			refs = append(refs, ref)
		}
		value := map[string]any{"text": output.Text, "data": output.Data, "artifacts": refs, "step": op.ID}
		if op.Kind == "exec" {
			if result, ok := output.Data.(tools.CommandResult); ok {
				value["exitCode"] = result.ExitCode
			}
			if check, ok := op.Args["check"].(bool); ok && !check {
				var command *tools.CommandError
				if errors.As(err, &command) {
					err = nil
				}
			}
		}
		if err != nil {
			code := "tool_failed"
			var command *tools.CommandError
			if errors.As(err, &command) {
				code = "command_failed"
			}
			return value, &workflow.Error{Code: code, Message: err.Error(), Result: value, Cause: err}
		}
		return value, nil
	case "publications":
		var request struct {
			Kind string `json:"kind"`
		}
		if err := strictRequest(op.Args, &request); err != nil {
			return nil, err
		}
		return r.publicationsOperation(ctx, h.controller, request.Kind)
	case "log":
		r.event("workflow_log", h.controller, a.String("message"))
		return nil, nil
	default:
		return nil, fmt.Errorf("unsupported workflow operation %q", op.Kind)
	}
}

func (h *workflowHost) context(ctx context.Context, id string) (*ExecutionContext, error) {
	if id == "" {
		return nil, errors.New("operation requires an execution context; use an agent result's context or polly.context")
	}
	s, err := h.runtime.read(ctx)
	if err != nil {
		return nil, err
	}
	c := s.Contexts[id]
	if c == nil || c.Release != "" {
		return nil, errors.New("unknown or releasing execution context")
	}
	if c.Owner == h.controller {
		return c, nil
	}
	m := s.Members[c.Owner]
	if m == nil || m.Controller != h.controller {
		return nil, fail("context_denied", "execution context is not reserved by this workflow")
	}
	return c, nil
}

func strictRequest(args map[string]any, request any) error {
	data, err := json.Marshal(args)
	if err != nil {
		return err
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(request); err != nil {
		return fail("invalid_args", err.Error())
	}
	return nil
}

func (r *Runtime) ReadTask(ctx context.Context, id string) (*Task, error) {
	s, err := r.read(ctx)
	if err != nil {
		return nil, err
	}
	t := s.Tasks[id]
	if t == nil {
		return nil, fail("unknown_task", "unknown task")
	}
	return t, nil
}
func (r *Runtime) taskOperation(ctx context.Context, args map[string]any) (any, error) {
	// Decode each operation separately so unsupported fields cannot silently
	// change meaning (for example, changing a creation-only requirement).
	switch args["op"] {
	case "create":
		var req struct {
			Op           string   `json:"op"`
			Description  string   `json:"description"`
			Criteria     string   `json:"criteria"`
			Dependencies []string `json:"dependencies"`
			Owner        string   `json:"owner"`
			Review       bool     `json:"review"`
			Requirement  string   `json:"requirement"`
		}
		if err := strictRequest(args, &req); err != nil {
			return nil, err
		}
		return r.CreateTask(ctx, req.Description, req.Criteria, req.Dependencies, req.Owner, CreateTaskOptions{Review: req.Review, Requirement: req.Requirement})
	case "update":
		var req struct {
			Op           string   `json:"op"`
			Task         string   `json:"task"`
			Revision     int      `json:"revision"`
			Owner        string   `json:"owner"`
			Dependencies []string `json:"dependencies"`
		}
		if err := strictRequest(args, &req); err != nil {
			return nil, err
		}
		for _, key := range []string{"task", "revision", "owner", "dependencies"} {
			if _, ok := args[key]; !ok {
				return nil, fail("invalid_args", "task update requires "+key)
			}
		}
		if err := r.UpdateTask(ctx, req.Task, req.Revision, req.Owner, req.Dependencies); err != nil {
			return nil, err
		}
		return r.ReadTask(ctx, req.Task)
	}
	var req struct {
		Op       string `json:"op"`
		Task     string `json:"task"`
		Revision int    `json:"revision,omitempty"`
		Accept   bool   `json:"accept,omitempty"`
		Feedback string `json:"feedback,omitempty"`
	}
	if err := strictRequest(args, &req); err != nil {
		return nil, err
	}
	switch req.Op {
	case "read":
		return r.ReadTask(ctx, req.Task)
	case "review":
		if err := r.Review(ctx, req.Task, req.Revision, req.Accept, req.Feedback); err != nil {
			return nil, err
		}
		return r.ReadTask(ctx, req.Task)
	default:
		return nil, fail("invalid_args", "unknown task operation")
	}
}

// release has no blocking context-lock acquisition under a scheduler lock.
// A concurrent removal is awaited through a cancellable completion signal.
func (h *workflowHost) release(ctx context.Context, id string) (any, error) {
	r := h.runtime
	defer r.notifyRelease(id)
	for {
		signal := r.releaseSignal(id)
		s, err := r.read(ctx)
		if err != nil {
			return nil, err
		}
		c := s.Contexts[id]
		if !h.releaseAuthority(s, id) {
			return nil, fail("unknown_context", "unknown or unauthorized execution context")
		}
		if c == nil {
			h.unbind(id)
			return map[string]any{"released": id, "dormant": true}, nil
		}
		if c.Release == WorkspaceRetained {
			return nil, retainedReleaseError(c)
		}
		unlock, ok := r.tryLockContext(id)
		if !ok {
			if c.Release != WorkspaceReleasing {
				return nil, fail("context_busy", "context still has an active agent or tool")
			}
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-signal:
				continue
			}
		}
		result, err := h.releaseHeld(ctx, id)
		unlock()
		r.notifyRelease(id)
		return result, err
	}
}

func retainedReleaseError(c *ExecutionContext) error {
	return &workflow.Error{Code: "unintegrated_changes", Message: c.Reason, Result: map[string]any{"context": c.ID, "root": c.Root, "reason": c.Reason}}
}

func (h *workflowHost) releaseAuthority(s *State, id string) bool {
	if id == "" {
		return false
	}
	if c := s.Contexts[id]; c != nil {
		if c.Owner == h.controller {
			return true
		}
		if m := s.Members[c.Owner]; m != nil && m.Context == id && m.Controller == h.controller {
			return true
		}
		if c.Release != WorkspaceReleasing {
			return false
		}
	}
	for _, e := range s.Executions {
		if e.Workspace == id && e.Workflow == h.controller {
			return true
		}
	}
	if w := s.Workflows[h.controller]; w != nil {
		for _, step := range w.Steps {
			value, _ := step.Value.(string)
			if step.Kind == "context" && step.Status == "completed" && value == id {
				return true
			}
		}
	}
	return false
}

func (h *workflowHost) releaseHeld(ctx context.Context, id string) (any, error) {
	r := h.runtime
	s, err := r.read(ctx)
	if err != nil {
		return nil, err
	}
	c := s.Contexts[id]
	if c == nil || !h.releaseAuthority(s, id) {
		return nil, fail("unknown_context", "unknown or unauthorized execution context")
	}
	if ok, why := r.explicitReleaseEligibleNow(s, c, h.controller); !ok && c.Release != WorkspaceReleasing {
		return nil, fail("context_busy", why)
	}
	tree, err := r.contextCleanupTree(ctx, s, c)
	if err != nil {
		return nil, err
	}
	r.launchMu.Lock()
	r.parentTools.Lock()
	err = r.edit(ctx, func(s *State) error {
		current := ownContext(s, id)
		if current == nil || !h.releaseAuthority(s, id) {
			return fail("unknown_context", "workspace changed during release")
		}
		if r.closing {
			return context.Canceled
		}
		if current.Release == WorkspaceRetained {
			return retainedReleaseError(current)
		}
		if ok, why := r.explicitReleaseEligibleNow(s, current, h.controller); !ok && current.Release != WorkspaceReleasing {
			return fail("context_busy", why)
		}
		current.Release = WorkspaceReleasing
		current.Reason = ""
		return nil
	})
	r.parentTools.Unlock()
	r.launchMu.Unlock()
	if err != nil {
		return nil, err
	}
	if _, err := r.finishRelease([]*ExecutionContext{c}, map[string]string{id: tree}); err != nil {
		return nil, err
	}
	return map[string]any{"released": id}, nil
}
