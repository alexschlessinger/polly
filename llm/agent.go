package llm

import (
	"context"
	"errors"
	"maps"
	"slices"
	"time"

	"github.com/alexschlessinger/pollytool/artifacts"
	"github.com/alexschlessinger/pollytool/internal/ids"
	"github.com/alexschlessinger/pollytool/llm/internal/imgproj"
	"github.com/alexschlessinger/pollytool/llm/internal/recall"
	"github.com/alexschlessinger/pollytool/messages"
	"github.com/alexschlessinger/pollytool/tools"
)

// newAgent initializes the shared execution engine over a private view of
// the caller's registry; NewAgent also installs the private recall tools.
func newAgent(client LLM, registry *tools.ToolRegistry, config AgentConfig) *Agent {
	if config.MaxIterations <= 0 {
		config.MaxIterations = 1024
	}
	source := registry
	if registry != nil {
		var opts []tools.DeriveOption
		// An agent passed as the source must not confer restoration authority
		// on a child that cannot install its own tool. An enabled tool is
		// replaced below with this agent's reader.
		if !config.installsBuiltin(BuiltinRestoreArtifact) {
			opts = append(opts, tools.DenyTools(BuiltinRestoreArtifact))
		}
		registry = registry.Derive(opts...)
	} else if config.ArtifactStore != nil {
		registry = tools.NewToolRegistry(nil)
	}
	return &Agent{
		client: client, tools: registry, sourceTools: source, config: config,
		artifactStore: config.ArtifactStore,
		artifactRefs:  make(map[string]artifacts.Ref),
		replay:        &ReplayCache{},
	}
}

// NewAgent creates an agent that handles the agentic loop and keeps the
// conversation within its context budget by compacting it. The agent does not own transcript state:
// callers provide messages and persist the generated messages themselves.
// Agent built-ins are private to this agent, and config.Builtins chooses
// which of them it gets. The caller retains ownership of registry and its
// configured tools; later registry changes remain visible. view_image is not
// an agent built-in: the registry's tool setup supplies it (natively through
// tools.WithNativeTools, or an independent toolset's own), and the agent
// never constructs or replaces it.
func NewAgent(client LLM, registry *tools.ToolRegistry, config AgentConfig) *Agent {
	agent := newAgent(client, registry, config)
	registry = agent.tools
	if registry == nil {
		return agent
	}
	install := func(tool tools.Tool) {
		if config.installsBuiltin(tool.GetName()) {
			registry.Register(tool)
			registry.MarkAlwaysAllowed(tool.GetName())
		}
	}
	if config.ArtifactStore != nil {
		reader := recall.NewReadArtifactTool(config.ArtifactStore, agent.lookupArtifact, config.OpenArtifact)
		install(reader)
		install(recall.NewListArtifactsTool(agent.listArtifactPage))
		if config.installsBuiltin(BuiltinRestoreArtifact) {
			registry.RegisterPrivateMutation(recall.NewRestoreArtifactTool(registry, reader))
		}
	}
	install(recall.NewReadTranscriptTool(agent.openTranscript))
	return agent
}

// WithToolRegistry constructs an independent agent over exactly the supplied
// source registry, sharing this agent's client and configuration, not its live
// tool handles or transcript. A non-nil builtins list further narrows private
// built-ins (an empty list installs none). Close the returned agent after use.
func (a *Agent) WithToolRegistry(registry *tools.ToolRegistry, builtins []string) *Agent {
	config := a.config
	if builtins != nil {
		config.Builtins = []string{}
		for _, name := range builtins {
			if a.config.installsBuiltin(name) {
				config.Builtins = append(config.Builtins, name)
			}
		}
	}
	derived := NewAgent(a.currentClient(), registry, config)
	if derived.router() == nil {
		derived.sharedLimits = a.routeLimitStore(derived.client)
	}
	return derived
}

// ToolRegistry returns the agent's effective tools, including its private
// built-ins. Configured tools and policies are inherited from the caller.
func (a *Agent) ToolRegistry() *tools.ToolRegistry { return a.tools }

// projectionTools describes registered recall tools for durable transcript
// rendering, independently of capability filtering on a model request.
func (a *Agent) projectionTools() projectionTools {
	if a.tools != nil && !a.config.DisableTools {
		return projectionToolsFor(a.tools.All())
	}
	return projectionToolsFor(nil)
}

// isRecallTool reports whether name is a registered recall tool.
func (a *Agent) isRecallTool(name string) bool {
	if a.tools == nil {
		return false
	}
	tool, ok := a.tools.Get(name)
	if !ok {
		return false
	}
	_, recall := tools.RecallStub(tool)
	return recall
}

// Close releases only the agent's private registry. The caller still owns its
// registry, MCP clients, and artifact store. Do not call it during Run.
func (a *Agent) Close() error {
	if a.tools != nil {
		return a.tools.Close()
	}
	return nil
}

func (a *Agent) commitToolChanges() {
	// Inherited skill tools stage changes in the registry they were created
	// with. Publish those changes at the same iteration boundary as before.
	if a.sourceTools != nil {
		a.sourceTools.CommitPendingChanges()
	}
	if a.tools != nil {
		a.tools.CommitPendingChanges()
	}
}

func (a *Agent) setTranscript(history []messages.ChatMessage) {
	a.transcriptMu.Lock()
	if cap(a.transcript) >= len(history) {
		prevLen := len(a.transcript)
		a.transcript = a.transcript[:len(history)]
		copy(a.transcript, history)
		if prevLen > len(history) {
			clear(a.transcript[len(history):prevLen])
		}
	} else {
		next := make([]messages.ChatMessage, len(history), max(len(history)+32, cap(a.transcript)*2))
		copy(next, history)
		a.transcript = next
	}
	a.transcriptMu.Unlock()
}

func (a *Agent) appendTranscript(history ...messages.ChatMessage) {
	a.transcriptMu.Lock()
	a.transcript = append(a.transcript, history...)
	a.transcriptMu.Unlock()
}

// openTranscript holds a stable view until Close, without copying the message
// slice or rendering retained content. Concurrent readers may share the view;
// append, withdrawal and replacement wait until each bounded read finishes.
func (a *Agent) openTranscript(ctx context.Context) *recall.TranscriptReader {
	a.transcriptMu.RLock()
	return recall.NewTranscriptReader(ctx, a.transcript, a.projectionTools().recall, a.transcriptMu.RUnlock)
}

// SetCompactionModel sets the model that summarizes the conversation for
// subsequent runs; empty uses each request's own model. Not safe to call
// while a Run is in flight.
func (a *Agent) SetCompactionModel(model string) {
	a.config.CompactionModel = model
}

// SetToolTimeout updates the per-tool-call timeout for subsequent runs. Not
// safe to call while a Run is in flight.
func (a *Agent) SetToolTimeout(d time.Duration) {
	a.config.ToolTimeout = d
}

// runState is the state one Run owns across its iterations: the stable
// request shape for prompt-cache keys and the images its requests hydrate.
// Requests never carry it; Run passes it to projection explicitly.
type runState struct {
	scope      projectionScope
	shape      *requestShapeCache
	images     *imgproj.Cache
	compaction summaryPrefixCache
	// notes are the cleared notes the run's requests carry.
	notes map[clearedKey]string
}

// agentRun is the loop-carried state of one Agent.Run. Its methods are the
// phases of an iteration, in order: prepare, stream, dispatch.
type agentRun struct {
	client        LLM
	limits        *routeLimits
	maxIterations int
	// began is set once the first request has been cleared to send.
	began bool
	agent *Agent
	cb    *AgentCallbacks
	// loopReq is the caller's request with skills resolved and the run's
	// replay cache attached; every iteration's request is a copy of it.
	loopReq CompletionRequest
	state   *runState
	// msgs is the owned history sent to the model; generated is what the
	// caller receives back, including admitted input.
	msgs      []messages.ChatMessage
	generated []messages.ChatMessage
	// generatedSnapshots is an append-only, deep-cloned prefix of generated
	// handed to Checkpoint callbacks so request checkpoints clone each new
	// message once instead of re-cloning the entire prefix on every iteration.
	// Any mutation or truncation of generated must keep this prefix consistent.
	generatedSnapshots []messages.ChatMessage
	// observed is the generated prefix already delivered to OnMessage.
	// Compaction defers notifications while its marker can be withdrawn.
	observed              int
	deferMessages         bool
	nudgedResponseTool    bool
	responseToolCalled    bool
	responseToolSucceeded bool
	lastProjection        ProjectionStats
	promptCache           PromptCacheStats
	persisted             int
	// summaryFailed is set once a summary has failed, or come out too long
	// for its room, while the request fit without it: the run stops paying
	// for summaries it will not use, and clears instead.
	summaryFailed bool
	// summaryOnly projects a manual compaction's conversation without enforcing
	// the response-tool requirement, which applies only to continuation requests.
	summaryOnly bool
	// rejected is the size a provider's rejection counted, for the request
	// sent again in its place; its estimate and history boundary let compaction
	// rebase that count just like a successful response's calibration.
	rejected, rejectedEstimate, rejectedAt int
	// errorReported tracks whether onError already fired during the current call.
	errorReported bool
}

func (a *Agent) newRun(req *CompletionRequest, cb *AgentCallbacks) *agentRun {
	// Own the history's nested containers once unless the caller already
	// guarantees req.Messages and its nested containers stay immutable for
	// the duration of Run. Clipping ensures appends never touch caller backing
	// arrays.
	var msgs []messages.ChatMessage
	if req.ImmutableHistory {
		msgs = slices.Clip(req.Messages)
	} else {
		msgs = cloneMessages(req.Messages)
	}
	// Resolve skills once before the loop to avoid double-augmentation
	// on subsequent iterations (where msgs[0] already has the augmented prompt).
	loopReq := *req
	if loopReq.HasSkills() {
		loopReq.Messages = msgs
		msgs = loopReq.ResolvedMessages()
		loopReq.Skills = nil
	}
	if loopReq.Replay == nil {
		if a.replay == nil {
			a.replay = &ReplayCache{}
		}
		loopReq.Replay = a.replay
	}
	client := a.currentClient()
	return &agentRun{
		client: client, limits: a.routeLimitStore(client),
		agent: a, cb: cb, loopReq: loopReq, msgs: msgs, maxIterations: a.config.MaxIterations,
		state: &runState{
			scope: scopeForRequest(client, req), shape: newRequestShapeCache(msgs),
			images: &imgproj.Cache{}, notes: map[clearedKey]string{},
		},
	}
}

// inlineLimit is the most a tool result of the run may estimate at and
// stay inline: AgentConfig.InlineToolResultTokens, within a tenth of the
// budget the last request was sized to (but no less than two previews), so a
// batch of results the model has yet to read cannot by itself push a request
// into compaction, which cannot clear them.
func (r *agentRun) inlineLimit() int {
	limit := r.agent.config.inlineToolResultTokens()
	if budget := r.lastProjection.Budget; budget > 0 {
		limit = min(limit, max(budget/10, 2*toolPreviewTokenLimit))
	}
	return limit
}

// pageCap holds the pages a tool returns under ctx to an inline limit, so a
// read is never itself stored; a page keeps room for at least two previews,
// however low a host set the limit.
func pageCap(ctx context.Context, limit int) context.Context {
	return tools.WithPageBytes(ctx, 4*max(limit, 2*toolPreviewTokenLimit)-4)
}

// response is the run's result after iterations model calls.
func (r *agentRun) response(message *messages.ChatMessage, iterations int) *AgentResponse {
	return &AgentResponse{
		Message: message, AllMessages: r.generated, IterationCount: iterations,
		Projection: r.lastProjection, PromptCache: r.promptCache,
	}
}

const detachedPersistTimeout = 5 * time.Second

func detachedPersistContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), detachedPersistTimeout)
}

func (a *Agent) shouldFlattenDisabledTools(caps *ModelCapabilities) bool {
	return a.config.DisableTools && !disablesTools(caps)
}

func (r *agentRun) addPromptCacheUsage(msg messages.ChatMessage) {
	r.promptCache.ReadInputTokens += msg.GetCacheReadInputTokens()
	r.promptCache.WriteInputTokens += msg.GetCacheWriteInputTokens()
}

// append records generated messages in the model history, the caller's
// result, and the transcript served by read_transcript.
func (r *agentRun) append(msgs ...messages.ChatMessage) {
	if len(msgs) == 0 {
		return
	}
	start := len(r.msgs)
	if need := start + len(msgs); need > cap(r.msgs) {
		// Avoid doubling a large historical prefix just to append one turn's
		// messages; allocate modest spare capacity for the turn's iterations.
		growCap := max(need+32, cap(r.msgs)+len(msgs)+32)
		if cap(r.msgs) < 64 {
			growCap = max(need, cap(r.msgs)*2)
		}
		next := make([]messages.ChatMessage, start, growCap)
		copy(next, r.msgs)
		r.msgs = next
	}
	for _, msg := range msgs {
		ensureDisplayID(&msg)
		r.msgs = append(r.msgs, msg)
		r.generated = append(r.generated, msg)
	}
	r.agent.appendTranscript(r.msgs[start:]...)
	if !r.deferMessages {
		r.notifyMessages()
	}
}

// notifyMessages delivers only the surviving generated prefix, in order.
func (r *agentRun) notifyMessages() {
	for r.observed < len(r.generated) {
		index := r.observed
		r.observed++
		if r.cb != nil && r.cb.OnMessage != nil {
			r.cb.OnMessage(index, r.generated[index].Clone())
		}
	}
}

// setDisplayID keeps host identity separate from provider IDs and avoids
// modifying metadata owned by a caller or provider.
func setDisplayID(msg *messages.ChatMessage, id string) {
	if id == "" {
		return
	}
	msg.Metadata = maps.Clone(msg.Metadata)
	if msg.Metadata == nil {
		msg.Metadata = make(map[string]any)
	}
	msg.Metadata[messages.MetadataKeyDisplayID] = id
}

func ensureDisplayID(msg *messages.ChatMessage) {
	if msg.DisplayID() == "" {
		setDisplayID(msg, ids.New())
	}
}

func (r *agentRun) onError(err error) {
	r.errorReported = true
	if r.cb != nil && r.cb.OnError != nil {
		r.cb.OnError(err)
	}
}

// syncCheckpointSnapshots deep-clones any newly appended suffix of generated
// into generatedSnapshots so Checkpoint callbacks receive isolated copies in
// O(1) amortized work per iteration.
func (r *agentRun) syncCheckpointSnapshots() {
	if len(r.generatedSnapshots) >= len(r.generated) {
		return
	}
	r.generatedSnapshots = slices.Grow(r.generatedSnapshots, len(r.generated)-len(r.generatedSnapshots))
	for i := len(r.generatedSnapshots); i < len(r.generated); i++ {
		r.generatedSnapshots = append(r.generatedSnapshots, r.generated[i].Clone())
	}
}

// withdraw takes back the last message the run appended, from its history,
// its result and the transcript.
func (r *agentRun) withdraw() {
	r.msgs = slices.Clip(r.msgs[:len(r.msgs)-1])
	r.generated = r.generated[:len(r.generated)-1]
	if len(r.generatedSnapshots) > len(r.generated) {
		// Clip so a future append cannot overwrite a prefix slice retained by
		// an earlier checkpoint callback.
		r.generatedSnapshots = slices.Clip(r.generatedSnapshots[:len(r.generated)])
	}
	a := r.agent
	a.transcriptMu.Lock()
	defer a.transcriptMu.Unlock()
	a.transcript = slices.Clip(a.transcript[:len(a.transcript)-1])
}

// firstNote reports whether note is the first of its message for model, and
// records it. A request may be built more than once per iteration, and every
// iteration and turn of a conversation prepares it again.
func (a *Agent) firstNote(model string, note RequestAdaptation) bool {
	key := model + "\x00" + note.Message
	a.notedMu.Lock()
	defer a.notedMu.Unlock()
	if a.noted[key] {
		return false
	}
	if a.noted == nil {
		a.noted = map[string]bool{}
	}
	a.noted[key] = true
	return true
}

// projectionTools describes list for the run's requests, keeping the notes
// they clear results to across them.
func (r *agentRun) projectionTools(list []tools.Tool) projectionTools {
	p := projectionToolsFor(list)
	p.notes = r.state.notes
	return p
}

// loopTools is what a request offers, as build builds it.
func (r *agentRun) loopTools() []tools.Tool {
	a := r.agent
	if a.config.DisableTools || a.tools == nil {
		return nil
	}
	return a.tools.All()
}

// Run executes a completion with automatic tool call handling.
// It loops until the LLM returns a response with no tool calls,
// or until MaxIterations is reached.
//
// The caller provides messages in req.Messages and receives back
// all generated messages (assistant responses + tool results) in
// AgentResponse.AllMessages. The caller is responsible for adding
// these to their session.
//
// On error, Run still returns an AgentResponse carrying whatever was
// generated before the failure (Message may be nil) so callers can account
// for iterations and tokens actually spent. AllMessages always ends at a
// provider-valid boundary — a tool batch the failure cut short is completed
// with interrupted-tool stubs — so callers can persist the partial turn and
// replay it in later requests.
func (a *Agent) Run(ctx context.Context, req *CompletionRequest, cb *AgentCallbacks) (result *AgentResponse, runErr error) {
	if a.config.RequireResponseToolSuccess && a.config.ResponseTool == "" {
		return nil, errors.New("a successful response tool requires a tool name")
	}
	r := a.newRun(req, cb)
	if limit, ok := ctx.Value(iterationLimitKey{}).(int); ok {
		r.maxIterations = min(r.maxIterations, limit)
	}
	defer func() {
		if result == nil || cb == nil || cb.Checkpoint == nil {
			return
		}
		// Cancellation cannot erase a completed tool result. The persistence
		// implementation must still enforce the session lease/generation fence.
		persistCtx, cancel := detachedPersistContext(ctx)
		defer cancel()
		if err := cb.Checkpoint(persistCtx, AgentCheckpoint{Generated: result.AllMessages, Iterations: result.IterationCount, Final: true, Err: runErr}); err != nil {
			runErr = errors.Join(runErr, err)
		} else {
			r.persisted = len(result.AllMessages)
		}
		result.PersistedMessages = r.persisted
	}()
	a.resetArtifactIndex(r.msgs)
	a.setTranscript(r.msgs)

	for iteration := range r.maxIterations {
		if a.config.RequireResponseToolSuccess {
			r.responseToolCalled, r.responseToolSucceeded = false, false
		}
		select {
		case <-ctx.Done():
			return r.response(nil, iteration), ctx.Err()
		default:
		}
		response, sent, err := r.call(ctx, iteration)
		if err != nil {
			if !sent {
				return r.response(nil, iteration), err
			}
			return r.response(nil, iteration+1), err
		}
		// The streaming core already reports a reply with tool calls as a
		// tool turn; an LLM implementation that bypasses it is held to the
		// same rule before dispatch classifies it.
		if response.StopReason == messages.StopReasonEndTurn && len(response.ToolCalls) > 0 {
			response.StopReason = messages.StopReasonToolUse
		}
		r.append(*response)
		done, err := r.dispatch(ctx, response, iteration)
		if err != nil || done {
			return r.response(response, iteration+1), err
		}
	}

	// Stamp the last generated assistant message (the one whose tool calls
	// exhausted the budget) so callers that persist AllMessages record why the
	// turn ended. The stamp must land in generated itself — msgs holds
	// separate copies that are never returned.
	last := r.stampMaxIterations()
	r.onError(ErrMaxIterations)
	// Return the partial response so the caller can save the history
	return r.response(last, r.maxIterations), ErrMaxIterations
}

func (r *agentRun) stampMaxIterations() *messages.ChatMessage {
	last := stampMaxIterations(r.generated)
	if last == nil {
		return nil
	}
	// The snapshots trail generated: stamp the same message, if they hold it.
	for i := len(r.generated) - 1; i >= 0; i-- {
		if &r.generated[i] != last {
			continue
		}
		if i < len(r.generatedSnapshots) {
			// Copy-on-write so any slice already retained by a prior
			// checkpoint callback keeps its pre-stamp value.
			r.generatedSnapshots = slices.Clone(r.generatedSnapshots)
			r.generatedSnapshots[i].StopReason = messages.StopReasonMaxIterations
		}
		break
	}
	return last
}

// stampMaxIterations marks the last generated assistant message as ended by
// the iteration budget and returns it.
func stampMaxIterations(generated []messages.ChatMessage) *messages.ChatMessage {
	for i := len(generated) - 1; i >= 0; i-- {
		if generated[i].Role == messages.MessageRoleAssistant {
			generated[i].StopReason = messages.StopReasonMaxIterations
			return &generated[i]
		}
	}
	return nil
}
