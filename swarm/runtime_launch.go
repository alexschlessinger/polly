package swarm

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/alexschlessinger/pollytool/internal/ids"
	"github.com/alexschlessinger/pollytool/internal/scratch"
	"github.com/alexschlessinger/pollytool/sessions"
	"github.com/alexschlessinger/pollytool/subagent"
	swarmstate "github.com/alexschlessinger/pollytool/swarm/internal/state"
	"github.com/alexschlessinger/pollytool/tools"
	"github.com/alexschlessinger/pollytool/worktree"
)

// launchIntent is host authority, never model-facing. The zero value is an
// ordinary launch: a spawn or a workflow agent. A resume clears
// a terminal workflow reservation, reactivates deferred work and
// applies its grant inside the launch transaction, so a refusal changes nothing.
// Only userResume may clear a user's stop; parent follow-ups cannot.
type launchIntent struct {
	resume        bool
	userResume    bool
	grant         int
	followup      string // prepared refresh message; never supplied by a model or JS
	preCaptured   *worktree.Snapshot
	preCaptureGen uint64
	preNotRepo    bool
}

var errCallIDReplay = errors.New("spawn call ID already recorded")

func (r *Runtime) start(ctx context.Context, controller string, req AgentRequest) (*invocation, error) {
	if req.Session == "" && req.TaskID == "" && req.Context == "" {
		return r.startNewConcurrent(ctx, controller, req)
	}
	return r.startSerialized(ctx, controller, req)
}

func (r *Runtime) startSerialized(ctx context.Context, controller string, req AgentRequest) (*invocation, error) {
	intent, err := r.preCaptureForStart(ctx, req)
	if err != nil {
		return nil, err
	}
	r.launchMu.Lock()
	defer r.launchMu.Unlock()
	return r.startLocked(ctx, controller, req, intent)
}

// startNewConcurrent launches a brand-new member under r.launchMu.RLock() so
// concurrent spawns proceed together while still excluding Close, Cleanup,
// Discard, and Forget. Parallel spawns coalesce Git captures and shared
// read-only checkouts, batch SQLite session creation, and hold
// r.parentTools.RLock() across their single atomic coordination edit so dozens
// of launches share one edit-queue turn and one update-log flush while still
// excluding parent read-then-edit operations (Cleanup, Forget, Review, Task
// mutations).
func (r *Runtime) startNewConcurrent(ctx context.Context, controller string, req AgentRequest) (*invocation, error) {
	if r.ctx.Err() != nil {
		return nil, context.Canceled
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if strings.TrimSpace(req.Task) == "" {
		return nil, errors.New("agent task is required")
	}
	if req.Sandbox != "" {
		if err := tools.ValidateAgentSandboxPreset(req.Sandbox); err != nil {
			return nil, fmt.Errorf("sandbox: %w", err)
		}
	}
	var err error
	req.Label, err = subagent.NormalizeLabel(req.Label)
	if err != nil {
		return nil, err
	}
	if _, err := requirementFor(req.Review, req.ReadOnly); err != nil {
		return nil, err
	}
	defaults := r.currentDefaults()
	if req.MaxIterations <= 0 {
		req.MaxIterations = defaults.agent.MaxIterations
	}
	swarmstate.SetSandboxPresets(&req, sandboxPresets(nil, r.config.AgentSandbox))

	r.launchMu.RLock()
	launchHeld := true
	unlockLaunch := func() {
		if launchHeld {
			launchHeld = false
			r.launchMu.RUnlock()
		}
	}
	defer unlockLaunch()
	if r.closing || r.ctx.Err() != nil {
		return nil, context.Canceled
	}

	if err := r.prepare(ctx); err != nil {
		return nil, err
	}
	fallbackSerialized := false
	var preCheckErr error
	if err := r.look(ctx, func(s *State) {
		for _, run := range s.Runs {
			if run.Status != "running" && run.Status != "paused" {
				continue
			}
			if req.CallID != "" && swarmstate.ExecutionByCallID(s, run.ID, req.CallID) != nil {
				fallbackSerialized = true
				return
			}
			if run.Starts >= run.Limit || run.Status == "paused" {
				fallbackSerialized = true
				return
			}
		}
		if req.TaskName != "" {
			preCheckErr = validateAgentName(s, req.TaskName)
		}
	}); err != nil {
		return nil, err
	}
	if preCheckErr != nil {
		return nil, preCheckErr
	}
	if fallbackSerialized {
		unlockLaunch()
		return r.startSerialized(ctx, controller, req)
	}

	prep, err := r.prepareContext(ctx, r.ID, req, contextOptions{})
	if err != nil {
		return nil, err
	}
	m, name, err := r.createNewMemberRecord(ctx, controller, req, defaults, prep.c)
	if err != nil {
		err = errors.Join(err, prep.cleanupUncommitted(r))
		prep.finishFlight(r, nil)
		return nil, err
	}

	for {
		runCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
		stop := context.AfterFunc(r.ctx, cancel)
		i := &invocation{generation: 1, id: ids.New(), member: m.ID, done: make(chan struct{}), poke: make(chan struct{}, 1), cancel: func() { stop(); cancel() }}
		r.mu.Lock()
		if r.closed || r.ctx.Err() != nil {
			r.mu.Unlock()
			i.cancel()
			r.deleteMemberSession(ctx, name)
			_ = prep.cleanupUncommitted(r)
			prep.finishFlight(r, nil)
			return nil, context.Canceled
		}
		r.active[m.ID] = i
		r.wg.Add(1)
		r.mu.Unlock()

		var exhaustedRun string
		r.parentTools.RLock()
		err = r.edit(ctx, func(s *State) error {
			exhaustedRun = ""
			if req.Snapshot != "" && (prep.c.Checkout == nil || !sameCapturedCommit(s.Snapshots[req.Snapshot], &prep.c.Checkout.Base)) {
				return unavailableWorkspace()
			}
			if prep.reusedCheckout && !hasActiveCheckoutHolder(s, prep.dir, prep.c.Checkout.ID, prep.c.Checkout.Path) {
				return errSharedCheckoutGone
			}
			for _, run := range s.Runs {
				if run.Status != "running" && run.Status != "paused" {
					continue
				}
				if req.CallID != "" && swarmstate.ExecutionByCallID(s, run.ID, req.CallID) != nil {
					return errCallIDReplay
				}
				if run.Starts >= run.Limit || run.Status == "paused" {
					exhaustedRun = run.ID
					return ErrBudget
				}
			}
			if req.TaskName != "" {
				if err := validateAgentName(s, req.TaskName); err != nil {
					return err
				}
			}
			run := ownRun(s, r.currentRun(s).ID)
			if run.Status != "running" || run.Starts >= run.Limit {
				exhaustedRun = run.ID
				return ErrBudget
			}
			requirement, err := requirementFor(req.Review, m.ReadOnly)
			if err != nil {
				return err
			}
			ctxCopy := *prep.c
			ctxCopy.Owner = m.ID
			put(s, "context", &s.Contexts, ctxCopy.ID, &ctxCopy)
			if ctxCopy.Checkout != nil {
				snap := ctxCopy.Checkout.Base
				put(s, "snapshot", &s.Snapshots, snap.ID, &snap)
			}
			task := &Task{ID: ids.New(), Run: run.ID, Requirement: requirement, Description: req.Task, Criteria: criteriaFor(requirement)}
			put(s, "task", &s.Tasks, task.ID, task)
			memberCopy := *m
			if err := assignTask(s, task, &memberCopy, &ctxCopy, i.id); err != nil {
				return err
			}
			memberCopy.Execution = i.id
			memberCopy.Controller = controller
			put(s, "member", &s.Members, memberCopy.ID, &memberCopy)
			run.Starts++
			e := &Execution{Workflow: controller, ID: i.id, Run: run.ID, Member: memberCopy.ID, Status: "queued", Request: req, Generation: 1, Workspace: ctxCopy.ID}
			e.Base, e.SourceRoot = workspaceSource(&ctxCopy)
			put(s, "execution", &s.Executions, i.id, e)
			return nil
		})
		r.parentTools.RUnlock()

		if err == nil {
			prep.finishFlight(r, nil)
			go r.execute(runCtx, i)
			return i, nil
		}

		i.cancel()
		r.mu.Lock()
		delete(r.active, m.ID)
		r.mu.Unlock()
		r.wg.Done()

		if errors.Is(err, errSharedCheckoutGone) {
			prep.finishFlight(r, nil)
			if err = prep.reprepareSharedCheckout(ctx, r); err != nil {
				r.deleteMemberSession(ctx, name)
				return nil, err
			}
			continue
		}
		if errors.Is(err, errCallIDReplay) {
			_ = prep.cleanupUncommitted(r)
			prep.finishFlight(r, nil)
			r.deleteMemberSession(ctx, name)
			unlockLaunch()
			return r.startSerialized(ctx, controller, req)
		}
		if errors.Is(err, ErrBudget) {
			_ = prep.cleanupUncommitted(r)
			prep.finishFlight(r, nil)
			r.deleteMemberSession(ctx, name)
			return nil, errors.Join(ErrBudget, r.pauseBudget(ctx, exhaustedRun))
		}
		return nil, r.cleanupFailedNewMember(ctx, prep, m.ID, name, i.id, err)
	}
}

func (r *Runtime) createNewMemberRecord(ctx context.Context, controller string, req AgentRequest, defaults runtimeDefaults, c *ExecutionContext) (*Member, string, error) {
	parentName, err := r.config.Parent.GetName(ctx)
	if err != nil {
		return nil, "", err
	}
	name := "agent-" + ids.New()[:12]
	model, modelHost := req.Model, req.ModelHost
	if model == "" {
		model = defaults.request.Model
		if modelHost == "" {
			modelHost = defaults.request.ModelHost
		}
	}
	describe := func(meta *sessions.Metadata) {
		meta.Description = req.Label
		meta.SpawnCallID = req.CallID
		meta.SwarmID = r.ID
		meta.ExecutionContext = c.ID
		// The store's defaults carry its launch-time system prompt. New
		// members compose their own prompt from the current parent
		// instructions when their first request is ready to be sent.
		meta.SystemPrompt = ""
		meta.Model, meta.ModelHost = model, modelHost
	}
	// The store makes the session a member of the family as it creates
	// it, and keeps it from then on until the family's root is removed.
	session, err := r.createMemberSession(ctx, name, sessions.AcquireOptions{Auto: true, Parent: parentName, Member: true}, req.Label, describe)
	if err != nil {
		return nil, "", err
	}
	identity := session.ViewID()
	closeErr := session.Close()
	if closeErr != nil {
		r.deleteMemberSession(ctx, name)
		return nil, "", closeErr
	}
	m := &Member{ID: identity, Name: name, Label: req.Label, Controller: controller, Context: c.ID, Tools: req.Tools, Model: model, ModelHost: modelHost, SandboxPresets: sandboxPresets(c.SandboxPresets), ReadOnly: c.ReadOnly}
	m.AgentName = "/root/" + req.TaskName
	if req.TaskName == "" {
		m.AgentName = agentName(&Member{ID: identity})
	}
	return m, name, nil
}

func (r *Runtime) cleanupFailedNewMember(ctx context.Context, prep *preparedContext, memberID, sessionName, executionID string, err error) error {
	cleanupCtx, cancel := context.WithTimeout(r.config.Parent.Context(), 2*time.Minute)
	current, readErr := r.read(cleanupCtx)
	cancel()
	// Treat a failed confirmation read as potentially committed so an ambiguous
	// commit paired with a storage outage never eagerly deletes live state.
	committedContext := readErr != nil || current.Contexts[prep.c.ID] != nil
	committedMember := readErr != nil || current.Members[memberID] != nil
	if !committedContext {
		err = errors.Join(err, prep.cleanupUncommitted(r))
	}
	prep.finishFlight(r, nil)
	if !committedMember {
		r.deleteMemberSession(ctx, sessionName)
	}
	if readErr == nil && current.Executions[executionID] != nil && current.Executions[executionID].Status == "queued" {
		pauseCtx, stopPause := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		_ = r.edit(pauseCtx, func(s *State) error {
			if e := ownExecution(s, executionID); e != nil && e.Status == "queued" {
				e.Status = "paused"
				e.Error = "launch could not be confirmed; explicitly resume this execution"
			}
			return nil
		})
		stopPause()
	}
	if committedContext && !committedMember {
		r.rollbackWorkspace(prep.c)
	}
	return err
}

// preCaptureForStart captures the source snapshot outside launchMu so
// concurrent spawns coalesce into one Git capture instead of serializing
// behind launchMu. Invalid requests, CallID replays, exhausted budgets, and
// continuations skip pre-capture so startLocked preserves exact error/replay
// behavior.
func (r *Runtime) preCaptureForStart(ctx context.Context, req AgentRequest) (launchIntent, error) {
	if req.Session != "" || req.Snapshot != "" || req.Context != "" {
		return launchIntent{}, nil
	}
	if r.ctx.Err() != nil {
		return launchIntent{}, context.Canceled
	}
	if ctx.Err() != nil {
		return launchIntent{}, ctx.Err()
	}
	if strings.TrimSpace(req.Task) == "" {
		return launchIntent{}, errors.New("agent task is required")
	}
	if req.Sandbox != "" {
		if err := tools.ValidateAgentSandboxPreset(req.Sandbox); err != nil {
			return launchIntent{}, fmt.Errorf("sandbox: %w", err)
		}
	}
	if _, err := subagent.NormalizeLabel(req.Label); err != nil {
		return launchIntent{}, err
	}
	if _, err := requirementFor(req.Review, req.ReadOnly); err != nil {
		return launchIntent{}, err
	}
	r.launchMu.Lock()
	if r.closing || r.ctx.Err() != nil {
		r.launchMu.Unlock()
		return launchIntent{}, context.Canceled
	}
	r.wg.Add(1)
	r.launchMu.Unlock()
	defer r.wg.Done()

	if err := r.prepare(ctx); err != nil {
		return launchIntent{}, err
	}
	prior, err := r.read(ctx)
	if err != nil {
		return launchIntent{}, err
	}
	for _, run := range prior.Runs {
		if run.Status != "running" && run.Status != "paused" {
			continue
		}
		if req.CallID != "" {
			if swarmstate.ExecutionByCallID(prior, run.ID, req.CallID) != nil {
				return launchIntent{}, nil
			}
		}
		if run.Starts >= run.Limit || run.Status == "paused" {
			return launchIntent{}, nil
		}
	}
	if req.TaskName != "" {
		if err := validateAgentName(prior, req.TaskName); err != nil {
			return launchIntent{}, err
		}
	}
	m, err := r.manager(ctx)
	if err != nil {
		if req.ReadOnly && errors.Is(err, worktree.ErrNotRepository) {
			return launchIntent{preNotRepo: true}, nil
		}
		return launchIntent{}, err
	}
	source := req.Source
	if source == "" {
		source = r.config.Root
	}
	gen := r.snapshotGen.Load()
	snap, err := r.captureSource(ctx, m, source)
	if err != nil {
		return launchIntent{}, err
	}
	return launchIntent{preCaptured: &snap, preCaptureGen: gen}, nil
}

// workflowReserved reports whether a live workflow still owns the member.
func (r *Runtime) workflowReserved(controller string) bool {
	if controller == "" {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.workflowCancels[controller] != nil
}

func (r *Runtime) startLocked(ctx context.Context, controller string, req AgentRequest, intent launchIntent) (*invocation, error) {
	if r.closing || r.ctx.Err() != nil {
		return nil, context.Canceled
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if strings.TrimSpace(req.Task) == "" {
		return nil, errors.New("agent task is required")
	}
	if req.Sandbox != "" {
		if err := tools.ValidateAgentSandboxPreset(req.Sandbox); err != nil {
			return nil, fmt.Errorf("sandbox: %w", err)
		}
	}
	if req.Session == "" {
		var err error
		req.Label, err = subagent.NormalizeLabel(req.Label)
		if err != nil {
			return nil, err
		}
		if _, err := requirementFor(req.Review, req.ReadOnly); err != nil {
			return nil, err
		}
	}
	defaults := r.currentDefaults()
	if req.MaxIterations <= 0 {
		req.MaxIterations = defaults.agent.MaxIterations
	}
	if err := r.prepare(ctx); err != nil {
		return nil, err
	}
	prior, readErr := r.read(ctx)
	if readErr != nil {
		return nil, readErr
	}
	for _, run := range prior.Runs {
		if run.Status != "running" && run.Status != "paused" {
			continue
		}
		if req.CallID != "" {
			if e := swarmstate.ExecutionByCallID(prior, run.ID, req.CallID); e != nil {
				if req.TaskName != "" && (e.Request.TaskName != req.TaskName || e.Request.Task != req.Task) {
					return nil, errors.New("spawn call ID already used with different arguments")
				}
				r.mu.Lock()
				existing := r.active[e.Member]
				r.mu.Unlock()
				if existing != nil {
					return existing, nil
				}
				paused := e.Status == "paused" && e.RetryPause != nil && prior.Members[e.Member] != nil && prior.Members[e.Member].Control != MemberControlStopped
				if e.Status != "completed" && e.Status != "failed" && !paused {
					return nil, fail("execution_paused", "this call already started member "+e.Member+"; resume it explicitly")
				}
				i := &invocation{id: e.ID, member: e.Member, done: make(chan struct{}), poke: make(chan struct{}, 1)}
				if e.Result != nil {
					i.result = *e.Result
				}
				if e.Error != "" {
					i.err = errors.New(e.Error)
				}
				if paused {
					i.err = &RetryPauseError{Session: e.Member, Execution: e.ID, Pause: *e.RetryPause, Err: i.err}
				}
				close(i.done)
				return i, nil
			}
		}
		limit, status := run.Limit, run.Status
		if intent.grant > 0 {
			limit, status = limit+intent.grant, "running"
		}
		if run.Starts >= limit || status == "paused" {
			return nil, errors.Join(ErrBudget, r.pauseBudget(ctx, run.ID))
		}
	}
	if req.Session == "" && req.TaskName != "" {
		if err := validateAgentName(prior, req.TaskName); err != nil {
			return nil, err
		}
	}
	r.mu.Lock()
	if req.Session != "" {
		if _, ok := r.active[req.Session]; ok {
			r.mu.Unlock()
			return nil, fail("session_busy", "session already has an active invocation")
		}
	}
	r.mu.Unlock()
	var m *Member
	var observed string
	var fresh *ExecutionContext
	var prep *preparedContext
	var newSessionName string
	// scratchCarry is what became of a refreshed worker's parked scratch.
	var scratchCarry string
	launched := false
	defer func() {
		if !launched && fresh != nil {
			if scratchCarry == "carried" {
				r.rollbackWorkspaceWithScratch(fresh, intent.followup)
			} else {
				r.rollbackWorkspace(fresh)
			}
		}
	}()
	if req.Session != "" {
		s, err := r.read(ctx)
		if err != nil {
			return nil, err
		}
		m = s.Members[req.Session]
		if m == nil {
			return nil, errors.New("unknown member session")
		}
		if !intent.userResume {
			if err := userStopRefusal(m); err != nil {
				return nil, err
			}
		}
		if err := refreshReservation(s, m.ID, intent.followup); err != nil {
			return nil, err
		}
		if _, err := requirementFor(req.Review, m.ReadOnly); err != nil {
			return nil, err
		}
		if intent.resume {
			if r.workflowReserved(m.Controller) {
				return nil, fail("session_busy", "member is reserved by an active workflow; wait for it to settle or cancel it before resuming")
			}
		} else if m.Controller != "" && m.Controller != controller && r.workflowReserved(m.Controller) {
			return nil, fail("session_busy", "member is reserved by a workflow")
		}
		if req.Source != "" || req.Snapshot != "" || req.Context != "" || req.Model != "" || req.ModelHost != "" || req.Sandbox != "" || req.Tools != nil {
			return nil, errors.New("continuation inherits its context, model, sandbox and tool authority")
		}
		task := s.Tasks[req.TaskID]
		if req.TaskID == "" {
			task = s.Tasks[m.Task]
		}
		if req.TaskID != "" && task == nil {
			return nil, errors.New("unknown task")
		}
		if intent.followup != "" {
			task, err = r.refreshLaunchTask(s, m, intent.followup, "")
			if err != nil {
				return nil, err
			}
		}
		if deliveringTask(s, task) && (req.TaskID != "" || intent.resume) {
			return nil, deliveryPendingError()
		}
		var unlock func()
		observed, fresh, unlock, err = r.ensureWorkspace(ctx, s, m, task, req)
		if unlock != nil {
			defer unlock()
		}
		if err != nil {
			return nil, err
		}
		if f := s.Followups[intent.followup]; intent.followup != "" && f != nil && f.HeldScratch != "" {
			// The parked scratch becomes the new workspace's; a move that
			// fails leaves an empty scratch and says so in the brief.
			scratchCarry = "lost"
			if fresh != nil && fresh.Scratch != "" {
				if err := adoptScratch(f.HeldScratch, fresh.Scratch); err != nil {
					slog.Warn("refresh_scratch_lost", "member", m.ID, "error", err)
				} else {
					scratchCarry = "carried"
				}
			} else if err := scratch.Release(f.HeldScratch); err != nil {
				slog.Warn("refresh_held_scratch_retained", "path", f.HeldScratch, "error", err)
			}
		}
	} else {
		swarmstate.SetSandboxPresets(&req, sandboxPresets(nil, r.config.AgentSandbox))
		opts := contextOptions{savedLive: intent.preNotRepo}
		if intent.preCaptured != nil && r.snapshotGen.Load() == intent.preCaptureGen {
			opts.preCaptured = intent.preCaptured
		}
		var err error
		prep, err = r.prepareContext(ctx, r.ID, req, opts)
		if err != nil {
			return nil, err
		}
		m, newSessionName, err = r.createNewMemberRecord(ctx, controller, req, defaults, prep.c)
		if err != nil {
			err = errors.Join(err, prep.cleanupUncommitted(r))
			prep.finishFlight(r, nil)
			return nil, err
		}
	}
	// Reserve synchronously before waiting for a slot, so concurrent callers
	// cannot create two turns on the same saved session.
	r.mu.Lock()
	if r.active[m.ID] != nil {
		r.mu.Unlock()
		if prep != nil {
			r.deleteMemberSession(ctx, newSessionName)
			_ = prep.cleanupUncommitted(r)
			prep.finishFlight(r, nil)
		}
		return nil, fail("session_busy", "session already has an active invocation")
	}
	runCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	stop := context.AfterFunc(r.ctx, cancel)
	i := &invocation{generation: 1, id: ids.New(), member: m.ID, done: make(chan struct{}), poke: make(chan struct{}, 1), cancel: func() { stop(); cancel() }}
	r.active[m.ID] = i
	r.mu.Unlock()
	var err error
	for {
		r.parentTools.Lock()
		err = r.edit(ctx, func(s *State) error {
			var stored *Member
			if prep != nil {
				if req.Snapshot != "" && (prep.c.Checkout == nil || !sameCapturedCommit(s.Snapshots[req.Snapshot], &prep.c.Checkout.Base)) {
					return unavailableWorkspace()
				}
				if prep.reusedCheckout && !hasActiveCheckoutHolder(s, prep.dir, prep.c.Checkout.ID, prep.c.Checkout.Path) {
					return errSharedCheckoutGone
				}
				ctxCopy := *prep.c
				ctxCopy.Owner = m.ID
				put(s, "context", &s.Contexts, ctxCopy.ID, &ctxCopy)
				if ctxCopy.Checkout != nil {
					snap := ctxCopy.Checkout.Base
					put(s, "snapshot", &s.Snapshots, snap.ID, &snap)
				}
				memberCopy := *m
				put(s, "member", &s.Members, memberCopy.ID, &memberCopy)
				stored = &memberCopy
			} else {
				stored = ownMember(s, m.ID)
				if stored == nil {
					return errors.New("unknown member session")
				}
			}
			if err := refreshReservation(s, stored.ID, intent.followup); err != nil {
				return err
			}
			var refreshed *Task
			if intent.followup != "" {
				var err error
				refreshed, err = r.refreshLaunchTask(s, stored, intent.followup, i.id)
				if err != nil {
					return err
				}
			}
			if req.Session != "" {
				if stored.Context != observed {
					return fail("workspace_changed", "member's workspace changed during launch; retry")
				}
				if fresh != nil {
					stored.Context = fresh.ID
				}
			}
			if intent.resume {
				if r.workflowReserved(stored.Controller) {
					return fail("session_busy", "member is reserved by an active workflow; wait for it to settle or cancel it before resuming")
				}
				// Deferred work rejoins its original run before the budget is judged.
				if err := reactivateTask(s, s.Tasks[stored.Task]); err != nil {
					return err
				}
			}
			run := ownRun(s, r.currentRun(s).ID)
			if err := applyGrant(run, intent.grant); err != nil {
				return err
			}
			if run.Status != "running" || run.Starts >= run.Limit {
				return ErrBudget
			}
			if intent.resume {
				stored.Controller = ""
				if !intent.userResume {
					if err := userStopRefusal(stored); err != nil {
						return err
					}
				}
				if intent.userResume && stored.Control == MemberControlStopped {
					stored.Control = MemberControlEnabled
				}
			} else if stored.Controller != "" && stored.Controller != controller && r.workflowReserved(stored.Controller) {
				return fail("session_busy", "member reserved by another workflow")
			}
			// A workflow may retry its own member whose last execution failed: the
			// conversation continues in a new execution with fresh corrections, and
			// a start is spent. A paused execution keeps its allowance for an
			// explicit resume, and another workflow's failure is not this one's.
			previousExecution := s.Executions[stored.Execution]
			retry := !intent.resume && controller != "" && previousExecution != nil && previousExecution.Status == "failed" && previousExecution.Workflow == controller
			if err := launchRefusal(s, stored, intent.resume, retry); err != nil {
				return err
			}
			task := s.Tasks[req.TaskID]
			previous := s.Tasks[stored.Task]
			if deliveringTask(s, task) || intent.resume && deliveringTask(s, previous) {
				return deliveryPendingError()
			}
			follows := ""
			if req.Session != "" && req.TaskID == "" {
				task = s.Tasks[stored.Task]
				if task != nil && (task.Status == "done" || task.Status == "canceled" || deliveringTask(s, task) || task.Run != run.ID) {
					follows = task.ID
					task = nil
				}
			}
			if task == nil && req.TaskID != "" {
				return errors.New("unknown task")
			}
			if refreshed != nil {
				task = refreshed
				task.Run = run.ID
				put(s, "task", &s.Tasks, task.ID, task)
			} else if task == nil {
				requirement, err := requirementFor(req.Review, stored.ReadOnly)
				if err != nil {
					return err
				}
				if follows != "" && previous != nil {
					requirement = requirementOf(s, previous)
					if req.Review && requirement != RequirementReviewed {
						return fail("requirement_mismatch", "follow-up inherits its original requirement")
					}
				}
				task = &Task{ID: ids.New(), Run: run.ID, Requirement: requirement, Follows: follows, Description: req.Task, Criteria: criteriaFor(requirement)}
				if req.Session != "" {
					task.StartingSnapshot, task.SourceRoot = continuationSource(s, stored, previous)
				}
				put(s, "task", &s.Tasks, task.ID, task)
			} else {
				if req.Review && requirementOf(s, task) != RequirementReviewed {
					return fail("requirement_mismatch", "review cannot change an existing task's completion requirement")
				}
				if task.Run != run.ID || task.Owner != "" && task.Owner != m.ID || !depsDone(s, task) || task.Status == "done" || task.Status == "canceled" {
					return errors.New("task is not available for assignment")
				}
			}
			c := s.Contexts[stored.Context]
			task = ownTask(s, task.ID)
			if err := assignTask(s, task, stored, c, i.id); err != nil {
				return err
			}
			stored.Execution = i.id
			stored.Controller = controller
			run.Starts++
			e := &Execution{Workflow: controller, ID: i.id, Run: run.ID, Member: m.ID, Status: "queued", Request: req, Generation: 1}
			if intent.resume {
				swarmstate.NoteResume(e, intent.userResume)
			}
			if previousExecution != nil && previousExecution.Workspace != c.ID {
				e.Request.Task = workspaceBrief(c) + e.Request.Task
			}
			e.Workspace = c.ID
			e.Base, e.SourceRoot = workspaceSource(c)
			if retry && req.Schema == nil {
				// The retry keeps the typed contract unless the workflow restates it.
				e.Request.Schema = previousExecution.Request.Schema
			}
			if intent.followup != "" {
				f := ownFollowup(s, intent.followup)
				if previousExecution != nil {
					e.Request.Schema = previousExecution.Request.Schema
				}
				f.Phase, f.Task, f.Execution = "launched", task.ID, e.ID
				f.HeldScratch = ""
				if scratchCarry != "" {
					f.ScratchCarry = scratchCarry
				}
				// The assignment is the brief, not teammate mail: it arrives as
				// the task the member is launched with, and is delivered at
				// launch so the mailbox never admits it a second time.
				mail := ownMail(s, intent.followup)
				mail.Start, mail.Delivered = true, true
				e.Request.Task = refreshBrief(s, f) + e.Request.Task + "\n\nAssignment from your parent. " + followupProvenance(s, mail) + "\n" + mail.Text
			}
			for _, mail := range bindFollowups(s, stored, task, e) {
				e.Request.Task += "\n\nFollow-up from your parent. " + followupProvenance(s, mail) + "\n" + mail.Text
				mail.Delivered = true
			}
			put(s, "execution", &s.Executions, i.id, e)
			return nil
		})
		r.parentTools.Unlock()
		if prep != nil && errors.Is(err, errSharedCheckoutGone) {
			prep.finishFlight(r, nil)
			if err = prep.reprepareSharedCheckout(ctx, r); err != nil {
				break
			}
			continue
		}
		break
	}
	if err == nil && prep != nil {
		prep.finishFlight(r, nil)
	}
	if err != nil && intent.followup != "" {
		// A store can report an error after committing. Confirm this exact
		// execution before deciding whether to launch or roll back its context.
		checkCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		state, readErr := r.read(checkCtx)
		cancel()
		if readErr == nil {
			f := state.Followups[intent.followup]
			if f != nil && f.Phase == "launched" && f.Execution == i.id && state.Executions[i.id] != nil {
				err = nil
			}
		} else {
			// If confirmation itself fails, fence any committed startup rather
			// than leave an execution queued without a goroutine. A restart
			// applies the same pause fence if storage remains unavailable.
			pauseCtx, stop := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			pauseErr := r.edit(pauseCtx, func(s *State) error {
				f := s.Followups[intent.followup]
				if e := ownExecution(s, i.id); f != nil && f.Execution == i.id && e != nil {
					e.Status, e.Error = "paused", "refresh launch could not be confirmed; explicitly resume this execution"
					if mail := ownMail(s, intent.followup); mail != nil {
						mail.Start = false
					}
				}
				return nil
			})
			stop()
			err = errors.Join(err, readErr, pauseErr)
		}
	}
	if err != nil {
		i.cancel()
		r.mu.Lock()
		delete(r.active, m.ID)
		r.mu.Unlock()
		if prep != nil {
			err = r.cleanupFailedNewMember(ctx, prep, m.ID, newSessionName, i.id, err)
		}
		return nil, err
	}
	launched = true
	r.wg.Add(1)
	go r.execute(runCtx, i)
	return i, nil
}

func (r *Runtime) Agent(ctx context.Context, controller string, req AgentRequest) (AgentResult, error) {
	i, err := r.start(ctx, controller, req)
	if err != nil {
		return AgentResult{}, err
	}
	end := r.parentTurn.beginWait(subagent.CallID(ctx))
	defer end()
	select {
	case <-i.done:
		return i.result, i.err
	case <-ctx.Done():
		i.cancel()
		// A workflow must retain the worker's final receipt before it publishes
		// its own terminal report or hands the workspace back to the parent.
		// A completion that won the cancellation race remains a valid result.
		<-i.done
		if i.err != nil && !errors.Is(i.err, ctx.Err()) {
			return i.result, errors.Join(ctx.Err(), i.err)
		}
		return i.result, i.err
	}
}

// agentResultText keeps prose readable while retaining JSON for structured results.
func agentResultText(value any) string {
	if text, ok := value.(string); ok {
		return text
	}
	return tools.Result(value)
}

func (r *Runtime) Spawn(ctx context.Context, req subagent.Request) (subagent.Result, error) {
	r.mu.Lock()
	yield := r.yield
	r.mu.Unlock()
	i, err := r.start(ctx, "", AgentRequest{Task: req.Task, Label: req.Label, Tools: req.Tools, Model: req.Model, ModelHost: req.ModelHost, Sandbox: req.Sandbox, MaxIterations: req.MaxIterations, Source: req.Source, ReadOnly: req.ReadOnly, Review: req.Review, Session: req.Session, TaskID: req.TaskID, CallID: req.CallID})
	if err != nil {
		return subagent.Result{}, err
	}
	if req.Background {
		return subagent.Result{Started: true, Session: i.member, Done: i.done}, nil
	}
	end := r.parentTurn.beginWait(req.CallID)
	defer end()
	select {
	case <-i.done:
		res := subagent.Result{Session: i.member, Done: i.done}
		if i.result.Value != nil {
			res.Text = agentResultText(i.result.Value)
		}
		if i.result.Usage.InputTokens != nil {
			res.InputTokens = *i.result.Usage.InputTokens
		}
		if i.result.Usage.OutputTokens != nil {
			res.OutputTokens = *i.result.Usage.OutputTokens
		}
		return res, i.err
	case <-yield:
		return subagent.Result{Started: true, Yielded: true, Session: i.member, Done: i.done}, nil
	case <-ctx.Done():
		i.cancel()
		return subagent.Result{Session: i.member, Done: i.done}, ctx.Err()
	}
}
