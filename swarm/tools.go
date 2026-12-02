package swarm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/alexschlessinger/pollytool/artifacts"
	"github.com/alexschlessinger/pollytool/schema"
	"github.com/alexschlessinger/pollytool/subagent"
	"github.com/alexschlessinger/pollytool/tools"
	"github.com/alexschlessinger/pollytool/workflow"
)

// Mutations have no successful outcome to report when they fail. Keep this
// separate from tool serialization, where partial workflow reports are useful.
func mutationResult(value any, err error) (any, error) {
	if err != nil {
		return nil, err
	}
	return value, nil
}

func coordinationToolResult(value any, err error) (string, error) {
	var detail *workflow.Error
	if errors.As(err, &detail) {
		// Keep the workflow identity for Go callers while exposing its stable
		// code to model tools, which otherwise render only Error() text.
		err = coordinationToolError{err, tools.NewToolError(detail.Message, detail.Code)}
	}
	if err != nil && value == nil {
		return "", err
	}
	data, encodeErr := json.MarshalIndent(value, "", "  ")
	if encodeErr != nil {
		return "", errors.Join(err, encodeErr)
	}
	return string(data), err
}

type coordinationToolError struct {
	cause error
	tool  *tools.ToolError
}

func (e coordinationToolError) Error() string   { return e.cause.Error() }
func (e coordinationToolError) Unwrap() []error { return []error{e.cause, e.tool} }

// Coordination effects must run outside ordinary parent filesystem batches.
// In particular, cancellation and acknowledgment retain the workflow tools'
// coordinator and timeout traits after moving into swarm_control.
func registerCoordinationTool(registry *tools.ToolRegistry, name, desc string, params schema.Params, required []string, fn func(context.Context, tools.Args) (any, error)) {
	coordinator := name == "workflow_run" || name == "wait_agent" || name == "followup_task" || name == "interrupt_agent" || name == "spawn_agent" || name == "swarm_control"
	// These read the family, or wait on it, and write nothing.
	readOnly := name == "list_agents" || name == "swarm_read" || name == "wait_agent"
	registry.Register(&inspectionTool{&tools.Func{Name: name, LongRunning: coordinator, Coordinator: coordinator, ReadOnly: readOnly, ParentOnly: true, Desc: desc, Params: params, Required: required, Run: func(ctx context.Context, a tools.Args) (string, error) {
		v, err := fn(ctx, a)
		return coordinationToolResult(v, err)
	}}})
	registry.MarkAlwaysAllowed(name)
}

func (r *Runtime) registerMemberTools(registry *tools.ToolRegistry, actor string, store artifacts.Store) {
	r.registerReader(registry, actor)
	r.registerDelegationTools(registry, actor)
	if actor != r.ID {
		registerSwarmHelp(registry, memberCoordinationGuide)
		registerCoordinationTool(registry, "swarm_block", "Record a blocker on your assigned task. In a workflow this interrupts the whole attempt, preserves unfinished work, and returns control to the parent. The parent updates dependencies or resumes work explicitly.", schema.Params{"task": schema.S("Task ID"), "revision": schema.Int("Observed revision"), "reason": schema.S("Blocker")}, []string{"task", "revision", "reason"}, func(ctx context.Context, a tools.Args) (any, error) {
			return mutationResult("blocked", r.BlockTask(ctx, actor, a.String("task"), a.Int("revision", 0), a.String("reason")))
		})
	}
	registerCoordinationTool(registry, "swarm_publish", "Publish attributed evidence another worker needs. Use a stable key for reusable facts and read existing publications by key before repeating a probe. Matching scoped key/value claims coalesce delivery even when evidence text differs; each author and evidence record remains available. Different values remain visible as conflicting evidence. Without value, only exact text coalesces. Use scope:workspace or snapshot for worker setup, permissions or captured-file observations; only independently established machine facts use kind:host, scope:machine and reach later runs. Local environment observations reach the parent and this run only. Correct your own record with supersedes. Final results need no separate publication unless handing off files: files captures exact local file bytes as durable artifacts before workspace cleanup; include reproduction commands and restore destinations in text. Recipients use restore_artifact({id,path}) to create local copies.", schema.Params{"value": schema.S("Short canonical claim, up to 256 bytes, e.g. absent or requires-short-tmpdir. Requires key. Same scoped key/value coalesces paraphrased confirmations; different values remain visible. Put supporting evidence in text."), "key": schema.S("Stable fact key, e.g. macos/unix-socket-tmpdir; lowercase letters, digits, dots, underscores, slashes and hyphens, up to 128 characters. Reuse an existing key and value for a confirmation; use supersedes for a correction to your own record."), "scope": schema.Enum("Scope of evidence: run (default finding), machine (default host), workspace (this run local environment), or snapshot (this run captured commit; member baseline inferred or supply commit). Workspace restrictions are not machine facts.", PublicationScopeRun, PublicationScopeMachine, PublicationScopeWorkspace, PublicationScopeSnapshot), "files": schema.Strings("Local regular files to capture and publish byte-for-byte (up to 16 files, 16 MiB each, 64 MiB total). Paths resolve against your working directory, not the shell; use literal paths, not $TMPDIR. Read policy applies. The result maps each path to a durable artifact ID."), "artifacts": schema.Strings("IDs of your own artifacts to publish"), "text": schema.S("Finding and evidence"), "kind": schema.Enum("finding (default): evidence about this run, workspace or snapshot. host: independently established machine-wide evidence, read by the parent and later workers; a denied command or missing file in one workspace is not a host fact", PublicationKindFinding, PublicationKindHost), "sources": schema.Strings("Source references"), "supersedes": schema.S("Earlier publication ID"), "commit": schema.S("Full Git commit from a retained capture")}, []string{"text"}, func(ctx context.Context, a tools.Args) (any, error) {
		if err := delegationArgs(a, "files", "artifacts", "text", "kind", "key", "value", "scope", "sources", "supersedes", "commit"); err != nil {
			return nil, err
		}
		snapshot, err := r.commitArgument(ctx, a)
		if err != nil {
			return nil, err
		}
		refs, err := capturePublicationFiles(ctx, registry, store, a)
		if err != nil {
			return nil, err
		}
		for _, id := range a.StringSlice("artifacts") {
			refs = append(refs, artifacts.Ref{ID: id, Kind: artifacts.KindBinary})
		}
		value, err := r.Publish(ctx, actor, Publication{Artifacts: refs, Kind: a.String("kind"), Key: a.String("key"), Value: a.String("value"), Scope: a.String("scope"), Text: a.String("text"), Sources: a.StringSlice("sources"), Supersedes: a.String("supersedes"), Snapshot: snapshot})
		if err != nil {
			return nil, err // A rolled-back publication has no successful receipt.
		}
		return r.publicResult(ctx, value, nil)
	})
}

// parentWake says why a parked parent resumed. The two are independent, not
// alternatives: the last agent finishing is both news and an empty swarm, so
// reporting only one of them would drop a fact the parent acts on.
type parentWake struct {
	News bool // mail arrived, or a coordination record the parent can see changed
	Idle bool // no member or workflow is still active
}

// waitParent parks the parent until news arrives or nothing is left running.
func (r *Runtime) waitParent(ctx context.Context) (wake parentWake, err error) {
	end := r.parentTurn.beginWait(subagent.CallID(ctx))
	defer end()
	s, err := r.read(ctx)
	if err != nil {
		return parentWake{}, err
	}
	before, _ := coordinationEntries(s)
	// A state a read hands back again is unchanged, so it needs no second look.
	checked := s
	for {
		r.mu.Lock()
		notify := r.notify
		active := len(r.active) + len(r.workflowCancels)
		r.mu.Unlock()
		s, err = r.read(ctx)
		if err != nil {
			return parentWake{}, err
		}
		// Evaluated before the branch so the reason survives it. Both are pure
		// reads of the state just fetched, so hoisting them past the || only
		// costs one extra scan of an in-memory map, once, on the last iteration.
		mail := len(inbox(s, r.ID, true)) > 0
		changed := s != checked && parentWaitChanged(before, s)
		checked = s
		if active == 0 || mail || changed {
			_, err := r.repairDeliveryNotices(ctx, s)
			return parentWake{News: mail || changed, Idle: active == 0}, err
		}
		select {
		case <-ctx.Done():
			return parentWake{}, ctx.Err()
		case <-notify:
		}
	}
}

// coordinationEntries derives one comparable record per task, member and
// workflow, and marks the records a running workflow controls. Members hash
// by lifecycle, control and execution identity: a wake that moves the same
// execution from queued to running is not a transition, and labels never are.
func coordinationEntries(s *State) (entries map[string]any, controlled map[string]bool) {
	entries, controlled = map[string]any{}, map[string]bool{}
	notices := resultNotices(s)
	for id, t := range s.Tasks {
		notice := notices[id]
		entries["task:"+id] = struct {
			Status, Owner, Execution, Snapshot, Feedback string
			Revision, Accepted                           int
			Deferred, PendingNotice                      bool
		}{t.Status, t.Owner, t.Execution, t.Snapshot, t.Feedback, t.Revision, t.AcceptedRevision, TaskDeferred(s, t), notice != nil && !notice.Delivered}
		controlled["task:"+id] = workflowControlled(s, s.Executions[t.Execution])
	}
	for id, m := range s.Members {
		generation := 0
		e := s.Executions[m.Execution]
		if e != nil {
			generation = e.Generation
		}
		lifecycle, _ := memberLifecycle(m, e)
		entries["member:"+id] = struct {
			Lifecycle  Lifecycle
			Control    MemberControl
			Execution  string
			Generation int
		}{lifecycle, m.Control, m.Execution, generation}
		controlled["member:"+id] = memberControlled(s, m)
	}
	for id, w := range s.Workflows {
		entries["workflow:"+id] = struct {
			Status       string
			Acknowledged bool
		}{w.Status, w.Acknowledged}
	}
	return entries, controlled
}

// coordinationFingerprint hashes every entry. The settlement nudge in
// bindParent compares it: any coordination change, workflow-internal or not,
// earns the parent another nudge rather than a blocked turn.
func coordinationFingerprint(s *State) string {
	entries, _ := coordinationEntries(s)
	return tools.Result(entries)
}

// parentWaitChanged is what ends a parked parent's wait: an entry that
// differs from before, unless a running workflow controls it now. Workflow
// progress reaches the parent once, through the workflow's own status entry,
// and a record a workflow takes over during the wait is not news either. A
// member that was already parked when the wait began is not news at all.
func parentWaitChanged(before map[string]any, s *State) bool {
	entries, controlled := coordinationEntries(s)
	for key, value := range entries {
		if !controlled[key] && before[key] != value {
			return true
		}
	}
	return false
}

// RegisterParentTools binds parent-only authority in closures, never in model
// arguments. A child cannot gain it by supplying a different caller identity.
func (r *Runtime) RegisterParentTools(registry *tools.ToolRegistry) {
	registerHelpTools(registry)
	r.registerIntegrationTool(registry)
	r.registerMemberTools(registry, r.ID, r.config.Parent.ArtifactStore())
	registerCoordinationTool(registry, "swarm_review", "Accept the current submitted revision of research you asked to review, or request changes with feedback on any submitted task. Editing work is accepted by integrating it: use swarm_integrate. Ordinary research completes on delivery and refuses review; use followup_task for a correction. Read the returned status and next action.", schema.Params{"task": schema.S("Task ID"), "revision": schema.Int("Submitted revision"), "accept": schema.Bool("Accept result"), "feedback": schema.S("Changes requested")}, []string{"task", "revision", "accept"}, func(ctx context.Context, a tools.Args) (any, error) {
		if err := r.Review(ctx, a.String("task"), a.Int("revision", 0), a.Bool("accept"), a.String("feedback")); err != nil {
			return nil, err
		}
		s, err := r.read(ctx)
		if err != nil {
			return nil, err
		}
		task := s.Tasks[a.String("task")]
		if task == nil {
			return nil, errors.New("reviewed task is no longer available")
		}
		result := map[string]any{"task": task.ID, "revision": task.Revision, "acceptedRevision": task.AcceptedRevision, "status": task.Status, "displayStatus": TaskStatusIn(s, task)}
		if task.Status == "awaiting_review" && task.AcceptedRevision == task.Revision && task.Snapshot != "" {
			if base, _ := taskSnapshots(s, task); base == nil {
				result["nextAction"] = "Captured commit provenance is unavailable; cancel the task with swarm_control and start a new assignment."
			} else {
				result["nextAction"] = fmt.Sprintf("Integrate task %s revision %d with swarm_integrate; cleanup does not integrate this result.", task.ID, task.Revision)
			}
		} else if task.Status == "changes_requested" {
			owner := s.Members[task.Owner]
			var execution *Execution
			if owner != nil {
				execution = s.Executions[owner.Execution]
			}
			switch {
			case owner == nil:
				result["nextAction"] = "The previous member cannot resume; use polly.tasks.update in workflow_run to reassign the task to an available member, or cancel the task."
			case owner.Controller != "":
				if w := s.Workflows[owner.Controller]; w != nil && w.Status == "running" {
					result["nextAction"] = "Explicitly continue the member through its owning workflow to produce a revised submission."
				} else {
					result["nextAction"] = "Use followup_task with the member ID after other active work settles. The terminal workflow is not replayed."
				}
			case owner.Control == MemberControlStopped || execution != nil && (execution.Status == "paused" || execution.Status == "failed"):
				result["nextAction"] = "Use followup_task with the member ID to request a revised submission; an exhausted iteration allowance requires a user-directed grant."
			default:
				result["nextAction"] = "Use followup_task with the member target and revision instructions, or explicitly reassign through workflow_run."
			}
		}
		return result, nil
	})
	registerCoordinationTool(registry, "swarm_control", "Cancel a task or workflow, acknowledge a terminal workflow, or release an eligible workspace. Completed reports need no acknowledgment. After reporting a failure, acknowledge_workflow with defer:true and a nonblank note retains unresolved work without accepting, applying or canceling it. Release preserves member/task provenance and returns context, status and a reason when not released. Iteration exhaustion and extra execution budgets require a user-directed client grant.", schema.Params{
		"action": schema.Enum("Control operation", "cancel_task", "release", "cancel_workflow", "acknowledge_workflow"),
		"id":     schema.S("Member, task, workflow or context ID for the action; release uses list_agents({details:true}) items[].context"),
		"defer":  schema.Bool("acknowledge_workflow: explicitly defer unresolved work from a terminal failure"),
		"note":   schema.S("Required explanation when deferring"),
	}, []string{"action", "id"}, func(ctx context.Context, a tools.Args) (any, error) {
		switch a.String("action") {
		case "cancel_task":
			return mutationResult("canceled", r.CancelTask(ctx, a.String("id")))
		case "release":
			return r.releaseWorkspace(ctx, a.String("id"))
		case "cancel_workflow":
			return mutationResult("canceled", r.CancelWorkflow(a.String("id")))
		case "acknowledge_workflow":
			if a.Bool("defer") {
				return mutationResult("acknowledged and deferred", r.DeferWorkflow(ctx, a.String("id"), a.String("note")))
			}
			return mutationResult("acknowledged", r.AcknowledgeWorkflow(ctx, a.String("id")))
		default:
			return nil, errors.New("unknown control action; budget grants require explicit user-directed resume through the client")
		}
	})
	r.registerWorkflowTool(registry)
}

func decodeRequest(args map[string]any) (AgentRequest, error) {
	// JavaScript is model-supplied orchestration, not host configuration.
	// Reject case variants too: encoding/json matches struct keys loosely.
	for key := range args {
		if strings.EqualFold(strings.ReplaceAll(key, "_", ""), "maxIterations") {
			return AgentRequest{}, fail("invalid_args", "maxIterations is controlled by the host; omit it to inherit the configured limit")
		}
	}
	if err := delegationArgs(tools.Args(args), "taskName", "task", "label", "session", "taskID", "source", "commit", "context", "readOnly", "review", "tools", "modelHost", "model", "sandbox", "schema", "input", "callID"); err != nil {
		return AgentRequest{}, err
	}
	if _, err := agentSandboxArgument(args); err != nil {
		return AgentRequest{}, err
	}
	data, err := json.Marshal(args)
	if err != nil {
		return AgentRequest{}, err
	}
	var req AgentRequest
	err = json.Unmarshal(data, &req)
	return req, err
}

func delegationArgs(a tools.Args, allowed ...string) error {
	if err := rejectSnapshotArgument(a); err != nil {
		return err
	}
	for key := range a {
		if !slices.Contains(allowed, key) {
			return fmt.Errorf("unknown argument %q", key)
		}
	}
	return nil
}

func optionalBoolArg(a tools.Args, name string) error {
	if value, present := a[name]; present {
		if _, ok := value.(bool); !ok {
			return fail("invalid_args", name+" must be a boolean")
		}
	}
	return nil
}

func optionalStringSliceArg(a tools.Args, name, invalidMsg string) ([]string, error) {
	value, present := a[name]
	if !present {
		return nil, nil
	}
	out := []string{}
	switch v := value.(type) {
	case []string:
		return append(out, v...), nil
	case []any:
		for _, item := range v {
			s, ok := item.(string)
			if !ok {
				return nil, fail("invalid_args", invalidMsg)
			}
			out = append(out, s)
		}
		return out, nil
	default:
		return nil, fail("invalid_args", invalidMsg)
	}
}

func (r *Runtime) registerDelegationTools(registry *tools.ToolRegistry, actor string) {
	registerCoordinationTool(registry, "list_agents", "List workers with compact execution and task state, including idle workers after workspace release. An idle worker may still have unfinished work. Use details:true for context/task/execution IDs, budgets and full state; swarm_read shows decisions. Filter by canonical path_prefix and page with offset/limit.", inspectionParams(schema.Params{"path_prefix": schema.S("Canonical path prefix, for example /root/cache_audit"), "details": schema.Bool("Include workspace and execution provenance (default false)")}), nil, func(ctx context.Context, a tools.Args) (any, error) {
		if err := delegationArgs(a, "path_prefix", "offset", "limit", "details"); err != nil {
			return nil, err
		}
		if err := optionalBoolArg(a, "details"); err != nil {
			return nil, err
		}
		return r.inspectAgents(ctx, actor, a)
	})
	registerCoordinationTool(registry, "send_message", "Deliver information to a teammate without starting an idle worker. Active workers receive it at the next safe input boundary. The parent uses followup_task to start an idle worker.", schema.Params{"target": schema.S("Member ID, canonical name or relative teammate name"), "message": schema.S("Complete message")}, []string{"target", "message"}, func(ctx context.Context, a tools.Args) (any, error) {
		if err := delegationArgs(a, "target", "message"); err != nil {
			return nil, err
		}
		var id, request string
		var resolveErr error
		if err := r.look(ctx, func(s *State) {
			if id, resolveErr = r.resolveTarget(s, actor, a.String("target")); resolveErr != nil {
				return
			}
			// Old Go/API request records remain answerable through the current
			// model interface, oldest first. New messages are informational.
			for _, mail := range inbox(s, actor, false) {
				if mail.From == id && mail.Kind == "request" && mail.ReplyID == "" {
					request = mail.ID
					return
				}
			}
		}); err != nil {
			return nil, err
		}
		if resolveErr != nil {
			return nil, resolveErr
		}
		if request != "" {
			return r.Send(ctx, actor, id, "reply", request, a.String("message"))
		}
		return r.Send(ctx, actor, id, "info", "", a.String("message"))
	})
	registerCoordinationTool(registry, "wait_agent", "Wait for addressed messages, directly delegated work or a workflow reaching terminal status. Use this instead of sleeping or polling. A running workflow's internal workers do not wake its parent. Returns a brief update summary; content arrives through durable addressed delivery. Use swarm_read for saved results or decisions. Omit timeout_ms to wait until an event or cancellation; an explicit timeout must be 10000-3600000 milliseconds. A child yields its slot until input or timeout, and also wakes for unread visible teammate publications.", schema.Params{"timeout_ms": schema.Int("Optional wait timeout in milliseconds (10000-3600000); omitted waits for an event or cancellation")}, nil, func(ctx context.Context, a tools.Args) (any, error) {
		if err := delegationArgs(a, "timeout_ms"); err != nil {
			return nil, err
		}
		n := a.Int("timeout_ms", 0)
		_, hasTimeout := a["timeout_ms"]
		if hasTimeout && (n < 10000 || n > 3600000) {
			return nil, errors.New("timeout_ms must be between 10000 and 3600000")
		}
		duration := time.Duration(n) * time.Millisecond
		if actor != r.ID {
			park, ok := ctx.Value(waitKey{}).(func(time.Duration))
			if !ok {
				return nil, errors.New("wait requires an active member execution")
			}
			park(duration)
			return map[string]any{"message": "Waiting for teammate input or timeout; execution resumes at its next input boundary.", "timed_out": false}, nil
		}
		waitCtx := ctx
		if hasTimeout {
			var cancel context.CancelFunc
			waitCtx, cancel = context.WithTimeout(ctx, duration)
			defer cancel()
		}
		wake, err := r.waitParent(waitCtx)
		if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
			// waitCtx is expired here and ReadCoordination fails fast on a dead
			// context, so the summary reads through the outer ctx, which the
			// guard above just proved live.
			return map[string]any{"message": r.timeoutMessage(ctx, duration), "timed_out": true}, nil
		}
		if err != nil {
			return nil, err
		}
		return map[string]any{"message": wakeText(wake), "timed_out": false}, nil
	})
	if actor != r.ID {
		return
	}
	params := schema.Params{
		"task_name":  schema.S("Unique worker name: lowercase letters, digits and underscores; begins with a letter, maximum 64 characters"),
		"message":    schema.S("Complete assignment, including relevant paths, constraints, authorization, validation and expected result"),
		"label":      schema.S("Optional short human-readable purpose for the worker's session title; defaults to task_name"),
		"source":     schema.S("Absolute source checkout root in the parent's repository; seeds the assigned isolated snapshot"),
		"commit":     schema.S("Full Git commit from the source repository or a retained capture; omitting it captures current files"),
		"read_only":  schema.Bool("Required: true for research or review without edits; false for editing that requires parent integration"),
		"review":     schema.Bool("Require explicit parent acceptance for research (default false)"),
		"tools":      schema.Strings("Inherit when omitted; [] disables all tools; otherwise select compatible tools"),
		"model":      schema.S("Optional provider/model; inherits the parent by default"),
		"model_host": schema.S("Optional upstream routing identifier"),
		"sandbox":    schema.S("Optional child sandbox preset, for example workspace+private-home. Enables sandboxing even under an unsandboxed parent; can only tighten the parent policy and configured child default. Omit to inherit."),
	}
	desc := "Delegate a complete assignment with scope, authorization, validation and expected result; private conversations are separate. Choose read_only:true for research or false for editing. Git workers receive isolated copies of current files; use repository-relative paths in briefs. Tasks and result capture are automatic. Returns immediately; delivered results reach you automatically at each step, so continue work you already have and park with wait_agent when you have nothing else to do. Continue with followup_task; accept editing results through swarm_integrate. Research needs acceptance only with review:true."
	registerCoordinationTool(registry, "spawn_agent", desc, params, []string{"task_name", "message", "read_only"}, func(ctx context.Context, a tools.Args) (any, error) {
		if err := delegationArgs(a, "task_name", "message", "label", "source", "commit", "read_only", "review", "tools", "model", "model_host", "sandbox"); err != nil {
			return nil, err
		}
		readOnly, ok := a["read_only"].(bool)
		if !ok {
			return nil, fail("invalid_args", "read_only is required and must be a boolean: use true for research or false for editing")
		}
		if _, err := requirementFor(a.Bool("review"), readOnly); err != nil {
			return nil, err
		}
		if !taskNamePattern.MatchString(a.String("task_name")) {
			return nil, errors.New("task_name must be 1-64 lowercase letters, digits or underscores, starting with a letter")
		}
		label := a.String("label")
		if label == "" {
			label = strings.ReplaceAll(a.String("task_name"), "_", " ")
		}
		selected, err := optionalStringSliceArg(a, "tools", "tools must be an array of strings; omit it to inherit tools")
		if err != nil {
			return nil, err
		}
		sandbox, err := agentSandboxArgument(a)
		if err != nil {
			return nil, err
		}
		snapshot, err := r.baselineCommitArgument(ctx, a, a.String("source"))
		if err != nil {
			return nil, err
		}
		i, err := r.start(ctx, "", AgentRequest{TaskName: a.String("task_name"), Label: label, Task: a.String("message"), Source: a.String("source"), Snapshot: snapshot, ReadOnly: readOnly, Review: a.Bool("review"), Tools: selected, Model: a.String("model"), ModelHost: a.String("model_host"), Sandbox: sandbox, CallID: subagent.CallID(ctx)})
		if err != nil {
			return nil, err
		}
		return map[string]any{"task_name": "/root/" + a.String("task_name"), "member": i.member}, nil
	})
	registerCoordinationTool(registry, "followup_task", "Give an existing worker a correction or more work. Steers active work or starts an idle worker using its saved code. A delivery_pending refusal means its completed result must reach your next input boundary first; read the notice, then issue a new followup_task call. The refused call does not start later automatically. To examine current parent files, use refresh:true after its assignment is done; conversation and authority are preserved. Read the returned baseline before assuming which files it sees. Extra budget requires a client grant; use a new worker for independent review.", schema.Params{"target": schema.S("Worker ID, canonical or relative name"), "message": schema.S("Complete follow-up assignment or correction"), "refresh": schema.Bool("Select current parent code for a finished, settled worker; default false. Live research keeps its saved source.")}, []string{"target", "message"}, func(ctx context.Context, a tools.Args) (any, error) {
		if err := delegationArgs(a, "target", "message", "refresh"); err != nil {
			return nil, err
		}
		if err := optionalBoolArg(a, "refresh"); err != nil {
			return nil, err
		}
		mail, err := r.followupTask(ctx, a.String("target"), a.String("message"), subagent.CallID(ctx), a.Bool("refresh"))
		if err != nil {
			return nil, err
		}
		return r.followupResult(ctx, mail)
	})
	registerCoordinationTool(registry, "interrupt_agent", "Interrupt a worker's current turn, preserving its assignment, evidence and availability. Idle workers are unchanged. Returns the previous execution status. Continue with followup_task; additional budget requires a client grant.", schema.Params{"target": schema.S("Worker ID, canonical or relative name")}, []string{"target"}, func(ctx context.Context, a tools.Args) (any, error) {
		if err := delegationArgs(a, "target"); err != nil {
			return nil, err
		}
		return r.InterruptAgent(ctx, a.String("target"))
	})
}

// Room for the wait notice: enough to name what is running without turning a
// park into a second swarm_read.
const (
	waitTextItems = 5
	waitTextBytes = 1 << 10
	// waitSummaryFloor is the shortest park that earns a summary when it
	// expires. timeout_ms bottoms out at ten seconds, so summarising every
	// expiry would make wait_agent a cheaper swarm_read — the polling this
	// tool exists to replace. A park long enough to reach this is not polling.
	waitSummaryFloor = 10 * time.Minute
)

const waitNoUpdate = "No update before timeout."

// timeoutMessage is the notice for an expired park. A park that expired is not
// a failure, so a state read that fails keeps the bare notice rather than
// turning the whole call into an error.
func (r *Runtime) timeoutMessage(ctx context.Context, waited time.Duration) string {
	if waited < waitSummaryFloor {
		return waitNoUpdate
	}
	s, err := r.read(ctx)
	if err != nil {
		return waitNoUpdate
	}
	return waitText(Present(s, r.ID, r.ID))
}

// waitText says what is still in flight when a park expires, so the parent can
// decide without a second swarm_read. Bounded like nudgeText; labels and states
// arrive pre-clipped from Present.
func waitText(p Presentation) string {
	var b strings.Builder
	b.WriteString("No update before timeout.")
	if len(p.Working) == 0 {
		b.WriteString(" Nothing is running.")
	} else {
		shown, parts := 0, make([]string, 0, waitTextItems)
		used := b.Len() + len(" Still running: ")
		for _, item := range p.Working {
			part := item.Label + " (" + item.State + ")"
			if item.Agents > 0 {
				part = fmt.Sprintf("%s (%s, %d agents)", item.Label, item.State, item.Agents)
			}
			// The parts are joined only after the loop, so the builder's
			// length does not count them; used does.
			if shown == waitTextItems || used+len(part)+len(", ") > waitTextBytes {
				break
			}
			parts = append(parts, part)
			used += len(part) + len(", ")
			shown++
		}
		b.WriteString(" Still running: " + strings.Join(parts, ", "))
		if rest := len(p.Working) - shown; rest > 0 {
			fmt.Fprintf(&b, ", and %d more", rest)
		}
		b.WriteString(".")
	}
	if p.Counts.NeedsDecision == 0 {
		b.WriteString(" No decisions are waiting.")
	} else {
		fmt.Fprintf(&b, " %d need your decision; swarm_read lists them.", p.Counts.NeedsDecision)
	}
	b.WriteString(" Continue your own work or park again.")
	return b.String()
}

// wakeText names why the park ended. News and an empty swarm are independent,
// so a wake that is both says both rather than picking one.
func wakeText(wake parentWake) string {
	switch {
	case wake.News && wake.Idle:
		return "An agent or workflow update is available, and no workers remain active. Read addressed delivery and use swarm_read for decisions."
	case wake.News:
		return "An agent or workflow update is available. Read addressed delivery and use swarm_read for decisions."
	default:
		return "No workers remain active."
	}
}
