package swarm

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/alexschlessinger/pollytool/llm"
	"github.com/alexschlessinger/pollytool/messages"
	"github.com/alexschlessinger/pollytool/sessions"
	swarmcapture "github.com/alexschlessinger/pollytool/swarm/internal/capture"
	swarmstate "github.com/alexschlessinger/pollytool/swarm/internal/state"
	"github.com/alexschlessinger/pollytool/tools"
	"github.com/alexschlessinger/pollytool/workflow"
	"github.com/alexschlessinger/pollytool/worktree"
)

type Config struct {
	// ApplyTimeout bounds the write after it stops honoring turn cancellation.
	ApplyTimeout time.Duration
	Store        sessions.SessionStore
	Parent       sessions.Session
	// Registry is the parent's already-bound tools, including its own
	// registrations and the integration gate.
	Registry *tools.ToolRegistry
	// OpenTools opens the tools of every member and workflow binding for the
	// workspace and authority the coordinator computes. Native hosts pass
	// tools.NativeOpenTools(Registry); another implementation supplies its
	// own tools and is never rebound through native construction.
	OpenTools tools.OpenTools
	// OpenWorktrees constructs the Git manager lazily. The supplied config
	// carries the runtime's root, directory, capacity and private paths;
	// pass worktree.NewGoGit for a host-managed draft, or supply an
	// administrative registry to worktree.New for native Git. A successful
	// manager is reused. Nil disables Git workspace construction.
	OpenWorktrees                func(context.Context, worktree.Config) (*worktree.Manager, error)
	Client                       llm.LLM
	Request                      llm.CompletionRequest
	Agent                        llm.AgentConfig
	Root, Directory              string
	MaxConcurrent, MaxExecutions int
	MaxWorktrees                 int
	// AgentSandbox is an optional restrictive preset floor for every member.
	// Saved members retain earlier floors when this setting changes.
	AgentSandbox string
	// PrivatePaths are denied to members and excluded from snapshots.
	// Relative paths are resolved against Root, independently of process cwd.
	PrivatePaths []string
	// Promote is called before the first coordination mutation. CLI hosts
	// use it to durably promote one-shot sessions; library memory mode can omit it.
	Promote func(context.Context) error
	// Callbacks supplies host gates, continuations and observers for each member
	// slice. The runtime copies them and rejects AdmitInput, Checkpoint and
	// JournalToolBatch with ErrCallbackOwnership before running the agent.
	// Host batch hooks run before runtime checks/parking; host continuations
	// run before runtime completion validation. Errors stop the slice.
	Callbacks    func(context.Context, Member) *llm.AgentCallbacks
	Instructions func() string
	OnEvent      func(Event)
	// DurableMessages retains host display markers while removing denied
	// provider exchanges. Nil uses llm.StripDeniedExchanges.
	DurableMessages func([]messages.ChatMessage) []messages.ChatMessage
	// PrepareMember binds host tools to the current member session and returns
	// ephemeral guidance. A nil registry means tools are disabled. Guidance is
	// omitted for tool-free structured output and is never saved in member history.
	PrepareMember func(context.Context, sessions.Session, *tools.ToolRegistry) (string, error)
}
type Event struct{ Kind, Member, Text string }
type AgentRequest = swarmstate.AgentRequest
type AgentResult = swarmstate.AgentResult
type liveCounts struct {
	mu         sync.Mutex
	active     atomic.Bool
	execution  string
	generation int
	iterations int
	usage      Usage
}

type invocation struct {
	activity    liveActivity
	transcript  liveTranscript
	counts      liveCounts
	interrupted atomic.Bool
	waitUntil   time.Time
	waitState   string
	id, member  string
	generation  int
	done        chan struct{}
	// poke holds at most one reminder that a record this member waits on
	// changed; a parked member rechecks its wake conditions when it arrives.
	poke chan struct{}
	// watch names the tasks a parked member's wake depends on: its own and
	// that one's dependencies. r.mu guards it.
	watch  []string
	cancel context.CancelFunc
	result AgentResult
	err    error
}

// Runtime coordinates one parent session, its direct child members, workflows,
// workspaces, and durable coordination state.
//
// Lock ordering (always acquire strictly from outermost to innermost; never
// acquire an earlier lock while holding a later one, except for the explicit
// non-blocking TryLock and post-slice settlement rules noted below):
//
//  0. contextLock.mu — per-context mutex (map entries live in contextLocks).
//     Outermost Runtime mutex: once held, callers acquire launchMu
//     (releaseWorkspacesLocked, workflowHost.release), parentTools
//     (executeSlice/finish, Followup, prepareRefreshWorkspace,
//     startLocked/continueExecution, releaseWorkspacesLocked,
//     workflowHost.release), prepareMu, editing, and mu.
//     Blocking lockContext is only called with no Runtime mutexes held: it
//     looks up or creates the entry and increments users under mu, drops mu
//     before blocking on entry.mu.Lock(), and unlocks entry.mu before
//     releaseContextLock re-acquires mu. Any caller already holding launchMu,
//     parentTools, or mu (Followup, prepareRefreshWorkspace, ensureWorkspace,
//     cleanupLocked), or acquiring multiple contexts (releaseWorkspacesLocked,
//     cleanupLocked), uses only non-blocking tryLockContext (entry.mu.TryLock()
//     under mu), preventing any blocking cycle. (The maintenance channel lock,
//     acquired via lockMaintenance, sits outside both contextLock.mu and
//     launchMu; it only briefly takes and drops releaseMu before blocking.)
//  1. launchMu    — RWMutex: exclusive (Lock) for continuation/workflow
//     launches, resumes, stops, cleanup, forget, workspace release marks, and
//     shutdown; shared (RLock) for concurrent brand-new member spawns
//     (startNewConcurrent), so parallel spawns proceed together while still
//     excluding Close, Cleanup, Discard, and Forget.
//  2. parentTools — RWMutex: exclusive for parent read-then-edit operations
//     (tasks, reviews, applies, serialized launches, resumes, cleanup,
//     workspace release marks, member edit-snapshot capture); shared (RLock)
//     for member finish edits and concurrent brand-new member spawns
//     (startNewConcurrent, each of which is a single atomic edit).
//     2.5 checkoutLock.mu — per-checkout mutex (map entries live in checkoutLocks,
//     guarded by mu) serializing ref-counted removal of shared read-only Git
//     checkouts across concurrent finishRelease calls. Acquired in sorted
//     checkout ID order only inside finishRelease; never acquires maintenance,
//     contextLock.mu, launchMu, or parentTools.
//  3. prepareMu   — serializes one-time durable promotion and crash recovery
//     (prepare); acquired under contextLock.mu, launchMu, or parentTools and
//     released before editOn enters editing.
//  4. editing     — RWMutex guarding in-memory StateCache reads (RLock) vs
//     batched single-leader edits (Lock, queued via edits).
//  5. mu          — fast state-map mutex guarding closed, active invocations,
//     watchers, workflow cancels/hosts, settled transcripts, context process
//     groups, contextLocks map, notify, and yield.
//  6. Per-entry true leaf locks (never acquire another Runtime lock):
//     - invocation.activity.mu (taken under mu in LiveActivities, or
//     standalone in slice callbacks).
//     - invocation.counts.mu (taken under mu in State's live-count overlay, or
//     standalone in slice callbacks).
//     - StateCache.mu (RWMutex taken under editing), EditQueue.mu (leaf).
//
// Non-leaf per-invocation exception:
//   - invocation.transcript.mu is NOT a strict leaf lock:
//     During an active slice (under contextLock.mu),
//     TranscriptBinding.Checkpoint holds i.transcript.mu across commit()
//     (editOn/editAhead -> editing -> mu via batched edits and post-edit
//     pokes/changed, plus EditQueue.mu and StateCache.mu; it never acquires
//     launchMu, parentTools, or prepareMu). LiveTranscript looks up the
//     tracker under mu and drops mu before calling tracker.Snapshot()
//     (i.transcript.mu), avoiding a mu -> i.transcript.mu vs
//     i.transcript.mu -> editing -> mu cycle against a concurrent Checkpoint.
//     settleTranscript acquires mu -> i.transcript.mu in execute's outer defer
//     strictly after executeSlice (and all of i's Checkpoint calls) has
//     returned on the same goroutine; another active invocation j's Checkpoint
//     holds a distinct j.transcript.mu.
//
// Independent leaf locks (never acquire another Runtime lock while held):
//   - captures.mu     (coalesces concurrent captures by canonical source)
//   - roCheckouts.mu  (coalesces concurrent read-only checkout creations)
//   - releaseMu       (may be acquired under contextLock.mu, launchMu, or
//     parentTools; lockMaintenance and releaseFailure drop it before blocking
//     on maintenance or calling edit)
//   - worktreeMu      (lazy Git worktree manager init; may be acquired under
//     contextLock.mu, launchMu, or parentTools, never under editing or mu)
//   - defaultsMu      (RWMutex guarding runtime model/request defaults; may be
//     acquired under contextLock.mu, launchMu, parentTools, or editing)
//   - parentTurn.mu   (parent turn lifecycle tracker)
//   - workflowHost.mu (per-workflow tool bindings; unbindContext drops mu
//     before calling host.unbind)
//
// WaitGroup / shutdown invariant:
//   - All background goroutines and tracked operations (member execute,
//     workflow run, wakeIdleMember, apply lock, refreshFollowup, release
//     pass/workspace) call wg.Add(1) while holding launchMu (with
//     closing == false), mu (with closed == false), or releaseMu (with
//     releaseStopped == false), and Close marks closing, closed, and
//     releaseStopped under launchMu -> mu and launchMu -> releaseMu before
//     calling wg.Wait().
type Runtime struct {
	// Immutable identity, configuration, and parent handles.
	ID     string
	config Config
	parent sessions.CoordinationSession
	gate   *tools.ExecutionGate
	ctx    context.Context
	cancel context.CancelFunc
	slots  chan struct{}
	yield  chan struct{}
	wg     sync.WaitGroup

	// Parent turn lifecycle and dynamic model/request defaults.
	parentTurn parentTracker
	defaultsMu sync.RWMutex
	defaults   *runtimeDefaults

	// Lifecycle, launch, and one-time durable preparation locks.
	launchMu  sync.RWMutex // guards closing; shared for new spawns, exclusive for serialized launch/resume/stop/cleanup/shutdown
	closing   bool
	prepareMu sync.Mutex // guards one-time preparation
	prepared  atomic.Bool
	// parentTools keeps an operation of the parent's, which reads the family
	// and then edits it, whole against the members' finishes: the operation
	// holds it alone, and no finish begins or is still waiting for its write
	// meanwhile. Finishes hold it together, since each is one edit.
	parentTools sync.RWMutex

	// Durable state cache and single-leader edit batching.
	// editing admits one runner of edits at a time, and no reader of the
	// family's own state meanwhile; see lead and look. edits is the edits
	// waiting for it.
	editing         sync.RWMutex
	edits           editQueue
	view            StateCache
	liveCountActive atomic.Int32

	// Live runtime membership, scheduling, and context tracking (guarded by mu).
	mu              sync.Mutex
	closed          bool
	active          map[string]*invocation
	workflowCancels map[string]context.CancelCauseFunc
	// watchers names, by task, the parked members that task can wake.
	watchers           map[string]map[*invocation]struct{}
	settledTranscripts map[string]*liveTranscript
	settledOrder       []string
	// workflowHosts are the running workflows' tool bindings, so release
	// can close a context's binding before its directory is removed.
	workflowHosts map[string]*workflowHost
	// contextProcesses are the process groups a member's commands left
	// running, adopted from each execution slice's tool binding so they
	// outlive the slice, and killed when the workspace is released or the
	// swarm shuts down.
	contextProcesses    map[string][]int
	hasContextProcesses atomic.Bool
	contextLocks        map[string]*contextLock
	checkoutLocks       map[string]*contextLock
	notify              chan struct{}

	// Workspace, worktree manager, and background release state.
	worktreeMu                                     sync.Mutex
	worktrees                                      *worktree.Manager
	worktreesReady                                 atomic.Pointer[worktree.Manager]
	runtimeDir                                     atomic.Pointer[string]
	liveScratchMu                                  sync.Mutex    // serializes liveScratch capacity checks when MaxWorktrees > 0
	snapshotGen                                    atomic.Uint64 // bumped on Forget and Apply to invalidate pre-captures
	captures                                       swarmcapture.Coalescer
	roCheckouts                                    swarmcapture.ROCheckoutCoordinator
	maintenance                                    chan struct{}
	releaseMu                                      sync.Mutex
	releasePending, releaseRunning, releaseStopped bool
	releaseSignals                                 map[string]chan struct{}
	releaseFailures                                map[string]int
}

func New(c Config) (*Runtime, error) {
	r, state, err := newRuntime(c)
	if err != nil {
		return nil, err
	}
	holds := memberHolds(state)
	for _, c := range state.Contexts {
		// Shutdown may interrupt a scheduled pass before its mark commit.
		// Retry eligible copies as well as already-marked releases on open.
		eligible, _ := releaseEligibleHeld(state, c, r.active, func(string) bool { return false }, holds)
		if c.Release == WorkspaceReleasing || eligible {
			r.scheduleRelease()
			break
		}
	}
	return r, nil
}

// newRuntime validates c and recovers the swarm's state and workspaces without
// scheduling the releases recovery found due, so a caller can hold them first.
func newRuntime(c Config) (*Runtime, *State, error) {
	if c.AgentSandbox != "" {
		if err := tools.ValidateAgentSandboxPreset(c.AgentSandbox); err != nil {
			return nil, nil, fmt.Errorf("agent sandbox: %w", err)
		}
	}
	if c.ApplyTimeout < 0 {
		return nil, nil, errors.New("apply timeout cannot be negative")
	}
	if c.ApplyTimeout == 0 {
		c.ApplyTimeout = 2 * time.Minute
	}
	if c.MaxConcurrent < 0 || c.MaxExecutions < 0 || c.MaxWorktrees < 0 {
		return nil, nil, errors.New("swarm limits cannot be negative")
	}
	parent, ok := c.Parent.(sessions.CoordinationSession)
	if !ok {
		return nil, nil, errors.New("store does not support coordination")
	}
	if _, ok := c.Store.(memberStore); c.Store != nil && !ok {
		return nil, nil, errors.New("store cannot create member sessions")
	}
	if c.Store == nil || c.Registry == nil || c.Client == nil || c.OpenTools == nil {
		return nil, nil, errors.New("swarm requires a store, registry, model client and OpenTools")
	}
	if c.MaxConcurrent <= 0 {
		c.MaxConcurrent = DefaultMaxConcurrent
	}
	if c.MaxExecutions <= 0 {
		c.MaxExecutions = DefaultMaxExecutions
	}
	if c.Agent.MaxIterations <= 0 {
		c.Agent.MaxIterations = 1024
	}
	c.PrivatePaths = append([]string(nil), c.PrivatePaths...)
	if c.Root == "" {
		var err error
		c.Root, err = os.Getwd()
		if err != nil {
			return nil, nil, err
		}
	}
	var err error
	c.Root, err = filepath.Abs(c.Root)
	if err != nil {
		return nil, nil, err
	}
	c.Root, err = filepath.EvalSymlinks(c.Root)
	if err != nil {
		return nil, nil, err
	}
	for i, path := range c.PrivatePaths {
		if path == "" {
			return nil, nil, errors.New("private paths must not be empty")
		}
		if !filepath.IsAbs(path) {
			path = filepath.Join(c.Root, path)
		}
		c.PrivatePaths[i] = filepath.Clean(path)
	}
	if c.Directory == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, nil, err
		}
		c.Directory = filepath.Join(home, ".pollytool", "worktrees", parent.ViewID())
	}
	ctx, cancel := context.WithCancel(c.Parent.Context())
	r := &Runtime{ID: parent.ViewID(), config: c, parent: parent, ctx: ctx, cancel: cancel, slots: make(chan struct{}, c.MaxConcurrent), active: map[string]*invocation{}, workflowCancels: map[string]context.CancelCauseFunc{}, workflowHosts: map[string]*workflowHost{}, contextLocks: map[string]*contextLock{}, notify: make(chan struct{}), yield: make(chan struct{})}
	r.gate = tools.NewExecutionGate()
	c.Registry.SetExecutionGate(r.gate)
	r.UpdateDefaults(c.Request, c.Agent, c.Instructions)
	if c.OpenWorktrees == nil {
		state, err := r.read(ctx)
		if err != nil {
			cancel()
			return nil, nil, err
		}
		if needsWorktrees(state) {
			cancel()
			return nil, nil, fmt.Errorf("recover swarm: %w", ErrWorktreesUnavailable)
		}
	}
	if err := r.recoverParent(ctx); err != nil {
		cancel()
		return nil, nil, err
	}
	if err := r.recoverApplies(ctx); err != nil {
		cancel()
		return nil, nil, err
	}
	state, err := r.read(ctx)
	if err != nil {
		cancel()
		return nil, nil, err
	}
	if len(state.Executions) > 0 || len(state.Workflows) > 0 || len(state.Contexts) > 0 || len(state.Members) > 0 {
		if err := r.prepare(ctx); err != nil {
			cancel()
			return nil, nil, err
		}
	}
	state, err = r.read(ctx)
	if err != nil {
		cancel()
		return nil, nil, err
	}
	return r, state, nil
}

func (r *Runtime) recoverParent(ctx context.Context) error {
	s, err := r.read(ctx)
	if err != nil {
		return err
	}
	// Check the private store before recovering an intent or scheduling a
	// release. A replacement backend cannot restore these objects.
	for _, snapshot := range s.Snapshots {
		if snapshot == nil || snapshot.StoreID == "" {
			continue
		}
		m, err := r.manager(ctx)
		if err != nil {
			return fmt.Errorf("recover private workspaces: %w", err)
		}
		if m.PrivateStoreID() != snapshot.StoreID {
			return errors.New("saved swarm requires its original private Git store")
		}
	}
	turn := s.ParentTurns[r.ID]
	if turn != nil {
		r.parentTurn.setRetryPause(turn.RetryPause)
	}
	if turn == nil || len(turn.Intent) == 0 {
		return nil
	}
	return r.parent.UpdateCoordination(ctx, func(raw *sessions.CoordinationState) error {
		s, err := decodeState(raw)
		if err != nil {
			return err
		}
		turn := s.ParentTurns[r.ID]
		if turn == nil {
			return nil
		}
		appendInterruptedIntent(raw, turn.Intent)
		turn.Intent = nil
		if turn.RetryPause == nil {
			drop(s, "parent_turn", &s.ParentTurns, r.ID)
		}
		return encodeState(raw, s)
	})
}

// appendInterruptedIntent replays a journaled tool batch into the transcript
// with an interrupted receipt for each of its calls: the agent learns what may
// have run, and the runtime never executes the uncertain calls again.
func appendInterruptedIntent(raw *sessions.CoordinationState, intent []messages.ChatMessage) {
	raw.Append = append(raw.Append, intent...)
	if len(intent) == 0 {
		return
	}
	for _, call := range intent[len(intent)-1].ToolCalls {
		raw.Append = append(raw.Append, messages.ChatMessage{Role: messages.MessageRoleTool, ToolCallID: call.ID, ToolName: call.Name, Content: llm.ToolInterruptedContent})
	}
}
func (r *Runtime) prepare(ctx context.Context) error {
	if r.prepared.Load() {
		return nil
	}
	r.prepareMu.Lock()
	defer r.prepareMu.Unlock()
	if r.prepared.Load() {
		return nil
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if r.config.Promote != nil {
		if err := r.config.Promote(ctx); err != nil {
			return fmt.Errorf("save swarm before launch: %w", err)
		}
	}
	// The parent lease fences scheduler ownership. Recovered executions are
	// paused, retaining uncertain intents; no completed effect is replayed.
	live := map[string]bool{}
	err := r.parent.UpdateCoordination(ctx, func(raw *sessions.CoordinationState) error {
		if raw.ActorID != raw.ParentID {
			return errors.New("only a root session can own a swarm")
		}
		s, err := decodeState(raw)
		if err != nil {
			return err
		}
		if s.Format == nil {
			s.Format = &FormatRecord{Version: swarmFormatVersion}
		}
		if err := r.restoreAgentSandboxes(s); err != nil {
			return err
		}
		for _, m := range s.Members {
			if m.AgentName == "" {
				m.AgentName = agentName(m)
			}
		}
		for _, c := range s.Contexts {
			if c.Scratch != "" {
				live[c.Scratch] = true
			}
		}
		// A scratch a refresh parked survives a restart for the retry.
		for _, f := range s.Followups {
			if f.HeldScratch != "" {
				live[f.HeldScratch] = true
			}
		}
		for _, e := range s.Executions {
			if e.Status == "running" || e.Status == "waiting" || e.Status == "queued" {
				e.Generation++
				e.Status = "paused"
				e.Error = "process interrupted; explicit resume required"
				// The process that ran it may have ended with calls counted
				// only in its memory.
				e.Uncounted = true
			}
		}
		for id, f := range s.Followups {
			if f.Refresh && f.Phase == "preparing" {
				f.Phase = "interrupted"
				if mail := s.Messages[id]; mail != nil {
					mail.Start = false
				}
			}
		}
		for _, w := range s.Workflows {
			if w.Status == "running" {
				w.Status = "interrupted"
				w.Error = &workflow.Error{Code: "interrupted", Message: "JavaScript was interrupted; restart or take over its members explicitly"}
				notice := r.workflowNotice(s, w)
				put(s, "mail", &s.Messages, notice.ID, notice)
			}
		}
		r.ensureDeliveryNotices(s)
		return encodeState(raw, s)
	})
	if err == nil {
		r.pruneLiveScratch(live)
		r.prepared.Store(true)
	}
	return err
}

func (r *Runtime) event(kind, member, text string) {
	if r.config.OnEvent != nil {
		r.config.OnEvent(Event{kind, member, text})
	}
}

// trackOperation registers an in-flight operation in r.wg under launchMu so
// Close waits for it to finish. Returns context.Canceled once closing begins.
func (r *Runtime) trackOperation() (func(), error) {
	r.launchMu.Lock()
	if r.closing || r.ctx.Err() != nil {
		r.launchMu.Unlock()
		return nil, context.Canceled
	}
	r.wg.Add(1)
	r.launchMu.Unlock()
	return r.wg.Done, nil
}
func (r *Runtime) Close() error {
	r.launchMu.Lock()
	r.closing = true
	// Cancel the orchestration contexts before their workers. Independent
	// AfterFunc callbacks can otherwise deliver a worker's cancellation while
	// its workflow still appears live, recording shutdown as a task failure.
	r.mu.Lock()
	r.closed = true
	for _, cancel := range r.workflowCancels {
		cancel(nil)
	}
	r.mu.Unlock()
	r.cancel()
	r.releaseMu.Lock()
	r.releaseStopped = true
	r.releaseMu.Unlock()
	r.launchMu.Unlock()
	r.wg.Wait()
	// Every slice has adopted its leftovers by now; nothing outlives the swarm.
	r.mu.Lock()
	var leftover []int
	for _, pgids := range r.contextProcesses {
		leftover = append(leftover, pgids...)
	}
	r.contextProcesses = nil
	r.mu.Unlock()
	tools.KillProcessGroups(leftover)
	return nil
}

type runtimeDefaults struct {
	request      llm.CompletionRequest
	agent        llm.AgentConfig
	instructions func() string
}

// UpdateDefaults refreshes the parent's settings for subsequent provider calls.
// Member identity, model, tools, files, and a logical execution's iteration cap
// remain fixed. The caller must not mutate shared request data afterward.
func (r *Runtime) UpdateDefaults(request llm.CompletionRequest, agent llm.AgentConfig, instructions func() string) {
	if agent.MaxIterations <= 0 {
		agent.MaxIterations = 1024
	}
	request.Messages, request.Tools, request.Skills = nil, nil, nil
	request.ResponseSchema = nil
	request.CacheSessionID, request.PromptCacheKey = "", ""
	if request.Temperature != nil {
		value := *request.Temperature
		request.Temperature = &value
	}
	r.defaultsMu.Lock()
	r.defaults = &runtimeDefaults{request, agent, instructions}
	r.defaultsMu.Unlock()
}

func (r *Runtime) currentDefaults() runtimeDefaults {
	r.defaultsMu.RLock()
	defer r.defaultsMu.RUnlock()
	if r.defaults != nil {
		return *r.defaults
	}
	return runtimeDefaults{r.config.Request, r.config.Agent, r.config.Instructions}
}

// ErrCallbackOwnership means host callbacks conflict with the runtime's sole
// ownership of durable input admission, checkpoints, or tool intent journals.
// Direct llm.Agent.Run callers may supply all three hooks themselves.
var ErrCallbackOwnership = errors.New("swarm owns execution persistence callbacks")

// copyHostCallbacks snapshots the host's hooks before runtime binding. The
// persistence hooks cannot be composed: each must have one owner for the input
// receipts, generated prefix, and in-flight tool intent to commit together.
func copyHostCallbacks(host *llm.AgentCallbacks) (llm.AgentCallbacks, error) {
	if host == nil {
		return llm.AgentCallbacks{}, nil
	}
	cb := *host
	var conflicts []string
	if cb.AdmitInput != nil {
		conflicts = append(conflicts, "AdmitInput")
	}
	if cb.Checkpoint != nil {
		conflicts = append(conflicts, "Checkpoint")
	}
	if cb.JournalToolBatch != nil {
		conflicts = append(conflicts, "JournalToolBatch")
	}
	if len(conflicts) != 0 {
		return llm.AgentCallbacks{}, fmt.Errorf("%w: %s", ErrCallbackOwnership, strings.Join(conflicts, ", "))
	}
	return cb, nil
}
