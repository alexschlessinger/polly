package llm

import (
	"context"
	"errors"
	"io"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/alexschlessinger/pollytool/artifacts"
	"github.com/alexschlessinger/pollytool/internal/ids"
	"github.com/alexschlessinger/pollytool/messages"
	"github.com/alexschlessinger/pollytool/tools"
)

type iterationLimitKey struct{}

// WithIterationLimit bounds model calls for this run and runs using its context.
// It can only lower the agent's configured limit and does not mutate the agent.
func WithIterationLimit(ctx context.Context, limit int) context.Context {
	if limit <= 0 {
		return ctx
	}
	if existing, ok := ctx.Value(iterationLimitKey{}).(int); ok && existing < limit {
		limit = existing
	}
	return context.WithValue(ctx, iterationLimitKey{}, limit)
}

// ErrMaxIterations is returned (with a partial AgentResponse) when the agent
// loop reaches its MaxIterations cap before the model finishes.
var ErrMaxIterations = errors.New("max iterations exceeded")

// ErrInvalidToolApproval means the host returned a different number of approval
// decisions than requested. No tool in the batch is executed.
var ErrInvalidToolApproval = errors.New("invalid tool approval decisions")

// Agent handles the agentic loop without owning session state.
// It executes completions with automatic tool call handling.
type Agent struct {
	client      LLM
	tools       *tools.ToolRegistry
	sourceTools *tools.ToolRegistry
	// The completion builder can advertise an explicit WithTools selection.
	// Dispatch still uses the registry's current execution policy.
	requestTools  []tools.Tool
	config        AgentConfig
	artifactStore artifacts.Store
	artifactMu    sync.RWMutex
	artifactRefs  map[string]artifacts.Ref
	artifactOrder []string

	// transcript is the durable conversation snapshot served by
	// read_transcript, refreshed as the run generates messages.
	transcriptMu sync.RWMutex
	transcript   []messages.ChatMessage

	// limits are what providers' rejections showed each route's requests
	// must keep within (see learnOverflow), for every run of the agent.
	limitsMu sync.Mutex
	limits   map[ModelTarget]contextLimit

	// noted holds the preparation notes already reported, keyed by model and
	// message, for every run of the agent: a model that drops the same
	// parameter on each request says so once, not on every iteration and turn.
	notedMu sync.Mutex
	noted   map[string]bool
}

// AgentConfig configures agent behavior
type AgentConfig struct {
	MaxIterations    int           // Maximum LLM calls before giving up (default: 1024)
	ToolTimeout      time.Duration // Per-tool execution timeout (0 = no timeout)
	MaxParallelTools int           // Maximum parallel tool executions (0 = unlimited)
	ResponseTool     string        // If set, require final response via this tool
	// RequireResponseToolSuccess requires a successful receipt, not merely a
	// named call. ContinueAfterFinal owns recovery; the legacy nudge is disabled.
	RequireResponseToolSuccess bool
	ArtifactStore              artifacts.Store // Optional private store for context artifacts
	// OpenArtifact authorizes and opens an artifact not referenced by this
	// conversation, such as explicitly published swarm evidence. The host must
	// enforce access, return matching metadata, and leave the reader at byte zero.
	// It is used by read_artifact and restore_artifact; private store access is
	// not widened.
	OpenArtifact func(context.Context, string) (artifacts.Ref, io.ReadCloser, error)
	// Builtins selects, by name, which private built-ins NewAgent installs
	// (see BuiltinToolNames). Nil installs every built-in the configuration
	// supports: read_transcript, plus list_artifacts, read_artifact and
	// restore_artifact when ArtifactStore is set. A non-nil list installs only
	// the named ones, so an empty list installs none; unknown names are ignored.
	// Unlike recall tools, restore_artifact obeys registry tool selections.
	// Compaction notes recommend read_transcript only when the model has it.
	// Omitting the artifact readers while ArtifactStore is set leaves the
	// model unable to open the receipts written for stored tool output, so a
	// host that omits them should serve that need itself. DisableTools still
	// overrides everything.
	Builtins []string
	// DisableTools is an absolute upper bound, including private built-ins.
	DisableTools bool
	// InlineToolResultTokens is the estimated size above which a tool's text
	// result is stored as an artifact the moment it is produced and shown to
	// the model as a bounded head/tail preview with a receipt, when
	// ArtifactStore is set. Results at or below it stay inline until
	// compaction clears them. Recall tools are never stored this way. Zero
	// keeps the default of 10,000 tokens. A run holds it within a tenth of
	// its request budget, but no lower than 1,000 tokens, and holds the
	// pages its tools return to the same size.
	InlineToolResultTokens int
	// CompactionModel is the provider-qualified model that summarizes the
	// conversation when it outgrows its context budget; empty uses the
	// request's own model.
	CompactionModel string
}

// inlineToolResultTokens is the effective InlineToolResultTokens.
func (c AgentConfig) inlineToolResultTokens() int {
	if c.InlineToolResultTokens > 0 {
		return c.InlineToolResultTokens
	}
	return toolInlineTokenLimit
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

// Names of the private built-ins NewAgent installs; see AgentConfig.Builtins.
const (
	BuiltinListArtifacts   = "list_artifacts"
	BuiltinReadArtifact    = "read_artifact"
	BuiltinReadTranscript  = "read_transcript"
	BuiltinRestoreArtifact = "restore_artifact"
)

// BuiltinTools lists the built-ins NewAgent installs for this configuration,
// in BuiltinToolNames order: the catalog narrowed by Builtins, without the
// artifact tools when ArtifactStore is nil, and nothing under DisableTools.
// Selection validators pass it where they would pass BuiltinToolNames, so a
// selection can only name a built-in the agent will have.
func (c AgentConfig) BuiltinTools() []string {
	if c.DisableTools {
		return nil
	}
	installed := make([]string, 0, len(BuiltinToolNames()))
	for _, name := range BuiltinToolNames() {
		if c.installsBuiltin(name) {
			installed = append(installed, name)
		}
	}
	return installed
}

// installsBuiltin reports whether NewAgent installs the named built-in.
func (c AgentConfig) installsBuiltin(name string) bool {
	if c.DisableTools {
		return false
	}
	if (name == BuiltinListArtifacts || name == BuiltinReadArtifact || name == BuiltinRestoreArtifact) && c.ArtifactStore == nil {
		return false
	}
	return c.Builtins == nil || slices.Contains(c.Builtins, name)
}

// AgentCallbacks provides host gates, observers and execution controls. A direct
// Agent.Run caller owns all hooks. A coordinator that runs agents on a host's
// behalf may own AdmitInput, Checkpoint and JournalToolBatch to commit its input
// receipts and tool intent atomically; it rejects host-supplied versions of those
// hooks and composes the rest on a private copy of the host's callbacks.
type AgentCallbacks struct {
	OnAdaptation func(RequestAdaptation)
	// ContinueAfterFinal keeps a coordinator's answer provisional while work
	// remains. Returning input continues this same iteration budget.
	ContinueAfterFinal func(context.Context, *messages.ChatMessage) ([]messages.ChatMessage, error)
	// AdmitInput stages peer input at a provider boundary, after the complete
	// preceding tool batch. Checkpoint commits it only after projection succeeds.
	AdmitInput func(context.Context) ([]messages.ChatMessage, error)
	// Checkpoint persists the generated prefix (including admitted input).
	// It is opt-in; legacy callers still persist AllMessages once at turn end.
	Checkpoint func(context.Context, AgentCheckpoint) error
	// BeforeToolBatch runs before any call starts. It can reject incompatible
	// parallel operations and journal intent without persisting an unanswered
	// assistant tool-use message into replayable conversation history.
	BeforeToolBatch func(context.Context, []messages.ChatMessageToolCall) error
	// JournalToolBatch stores an in-flight prefix separately from replayable
	// history so recovery can report uncertain effects without re-running them.
	// It is not called for a batch whose tools all only read (see
	// tools.ReadOnlyTool): such a batch leaves no effect to be uncertain of.
	JournalToolBatch func(context.Context, AgentCheckpoint) error
	// AfterToolBatch may park an execution at a provider-valid boundary.
	AfterToolBatch func(context.Context) error
	// OnMessageStart announces a fresh host display identity for each actual
	// provider stream attempt, before any reasoning, commentary or content
	// deltas. Failed attempts remain provisional; a successful assistant
	// message carries this same identity in its metadata.
	OnMessageStart func(displayID string)

	// OnMessage observes each accepted generated message, including admitted
	// input, with its host display identity. generatedIndex is its zero-based
	// position in AgentResponse.AllMessages. The message is a clone; acceptance
	// does not imply durability. Compaction notifications wait until projection
	// has decided which generated messages to retain. Checkpoint may precede
	// this callback for compaction or admitted input, and a failed checkpoint
	// does not retract earlier events.
	OnMessage func(generatedIndex int, message messages.ChatMessage)

	// OnReasoning is called when reasoning/thinking content is streamed
	OnReasoning func(content string)

	// OnCommentary receives interim assistant updates. It never receives final text.
	OnCommentary func(text messages.AssistantText, start bool)

	// OnContent is called when answer or unspecified content is streamed
	OnContent func(content string)

	// BeforeToolExecute is called before each tool executes.
	// Returns a (possibly modified) context to pass to the tool.
	// Use this to inject context values that tools need (e.g., IRC context).
	// If nil, context passes through unchanged.
	// May run concurrently across parallel tool worker goroutines; must be safe
	// for concurrent use whenever MaxParallelTools != 1.
	BeforeToolExecute func(ctx context.Context, call messages.ChatMessageToolCall, args map[string]any) context.Context

	// OnToolStart is called once before parallel tool execution begins with all tool calls
	OnToolStart func(calls []messages.ChatMessageToolCall)

	// ApproveToolCalls is called before parallel execution with all pending tool calls.
	// Returns exactly one decision per call, in order. Errors or malformed
	// decisions abort the entire batch before any tool executes.
	// If nil, all tools are approved.
	ApproveToolCalls func(context.Context, []messages.ChatMessageToolCall) ([]bool, error)

	// OnToolEnd is called after each tool executes (or settles on denial/abort).
	// May run concurrently across parallel tool worker goroutines; must be safe
	// for concurrent use whenever MaxParallelTools != 1.
	OnToolEnd func(call messages.ChatMessageToolCall, result string, duration time.Duration, err error)

	// OnToolResult follows OnToolEnd with the durable typed result that will be
	// replayed to the model. Unlike the textual observer above, it preserves
	// image/artifact parts for human-facing inspection receipts.
	// May run concurrently across parallel tool worker goroutines; must be safe
	// for concurrent use whenever MaxParallelTools != 1.
	OnToolResult func(call messages.ChatMessageToolCall, result messages.ChatMessage)

	// BeforeFirstRequest is called once per Run, after the initial projection
	// succeeds and before the first provider call (including a compaction's),
	// with that projection's statistics. A caller that must persist new input
	// before spending provider tokens does so here, knowing the request can
	// be built: a projection failure returns from Run before this point with
	// nothing generated. Returning an error aborts the run with that error
	// and no provider call; OnError is not called for it.
	BeforeFirstRequest func(stats ProjectionStats) error

	// OnRequestProjection observes each sendable request, after the initial
	// persistence gate. Iteration is zero-based within this Run.
	OnRequestProjection func(iteration int, stats ProjectionStats)

	// OnModelRequest observes each provider stream attempt. Both counters are
	// zero-based within this Run. HTTP retries inside a provider attempt are
	// reported separately through OnRetry.
	OnModelRequest func(iteration, attempt int)

	// OnModelAttempt observes the start and finish of each provider stream,
	// including compaction calls. It is observational: unlike OnAttemptAborted,
	// it never permits replay of displayed output. The ID is the assistant's
	// display identity on success, and is still reported for failed attempts.
	OnModelAttempt func(ModelAttemptEvent)

	// OnAttemptAborted separates or discards provisional output from any failed
	// attempt, including cancellation and terminal errors. A nonnil hook also
	// explicitly permits retry after output was shown; legacy callers without
	// it never receive replacement output. It runs synchronously before retry
	// or return, including attempts with no displayed text. It does not imply a
	// retry will follow and must not execute or replay model tool calls.
	OnAttemptAborted func(iteration, attempt int, err error)

	// OnRetry observes HTTP and stream backoff. Waiting is true when a wait
	// starts and false when it ends (including cancellation). This hook does
	// not authorize replay of displayed output. It may run on the provider
	// goroutine and must be safe for concurrent use with the other callbacks.
	OnRetry func(RetryEvent)

	// OnStreamActivity observes provider data, including tool argument chunks
	// that do not produce text events. It runs on the provider goroutine, may
	// overlap the other callbacks, and must be fast and safe for concurrent use.
	OnStreamActivity func(iteration, attempt int)

	// OnIterationUsage reports completed provider usage once per iteration,
	// before its tools run. Counts are for this iteration, not cumulative.
	// Missing provider usage is reported as zero.
	OnIterationUsage func(iteration, inputTokens, outputTokens int)

	// OnCompactionUsage reports what a compaction summary spent, on model,
	// once it is made; model is "" when the request's own model made it.
	// Summaries report through no other usage callback.
	OnCompactionUsage func(model string, usage UsageUpdate)

	// OnUsageProgress reports provider usage for the in-flight iteration while
	// its response is still streaming, whenever the provider reports a change.
	// It may fire repeatedly with rising counts, including from an attempt
	// that is later re-sent; OnIterationUsage remains the authoritative close
	// of each iteration.
	OnUsageProgress func(usage UsageUpdate)

	// OnComplete is called when the final response is ready (no more tool calls)
	OnComplete func(response *messages.ChatMessage)

	// OnError is called for the final failure, never for an attempt that
	// will be retried. Cancellation is returned without invoking OnError.
	OnError func(err error)
}

type AgentCheckpoint struct {
	Generated  []messages.ChatMessage
	Iterations int
	Final      bool
	Request    bool
	// Err is the run's outcome and is set only on the Final checkpoint: nil
	// for a completed turn, otherwise the error Run is returning (a host park
	// sentinel, ErrMaxIterations, cancellation). Persistence uses it to tell a
	// parked execution from a finished one inside the same commit.
	Err error
}

// AgentResponse contains the results after Run completes
type AgentResponse struct {
	Message           *messages.ChatMessage  // Final assistant message (no tool calls)
	AllMessages       []messages.ChatMessage // Generated messages, admitted input, and internal usage records
	IterationCount    int                    // Number of LLM calls made
	Projection        ProjectionStats        // Final provider-visible context projection
	PromptCache       PromptCacheStats       // Provider-reported cache use across all LLM calls
	PersistedMessages int                    // Prefix already acknowledged by Checkpoint.
}

// UsageUpdate is the provider usage reported so far for one iteration's
// response. Cache counts are subsets of InputTokens. ReportedCostUSD is the
// provider-billed cost, meaningful only when CostReported.
type UsageUpdate struct {
	InputTokens           int
	OutputTokens          int
	CacheReadInputTokens  int
	CacheWriteInputTokens int
	ReportedCostUSD       float64
	CostReported          bool
}

// TokenUsage separates total provider usage from peak per-request context usage.
// Counts are provider-reported; unreported usage contributes zero. Cache
// counts are subsets of TotalInput. ReportedCostUSD sums the cost providers
// billed and is zero when none reported one.
type TokenUsage struct {
	TotalInput      int
	TotalOutput     int
	PeakInput       int
	CacheRead       int
	CacheWrite      int
	ReportedCostUSD float64
	// Compaction is the part of the totals that compaction summaries spent
	// on a model other than the conversation's, to be priced at its rates;
	// summaries the conversation's model made price as its requests do.
	// Summaries are not the conversation's requests and never count toward
	// PeakInput.
	Compaction CompactionUsage
}

// CompactionUsage is what a run's compaction summaries on Model, a model
// other than the conversation's, spent.
type CompactionUsage struct {
	Model           string
	Input, Output   int
	CacheRead       int
	CacheWrite      int
	ReportedCostUSD float64
}

// TokenUsage reports totals and peak input across this run's assistant
// messages and the internal usage records of its compaction summaries.
func (r *AgentResponse) TokenUsage() TokenUsage {
	var usage TokenUsage
	for _, m := range r.AllMessages {
		if !m.ReportsUsage() {
			continue
		}
		cost, _ := m.GetReportedCost()
		usage.TotalInput += m.GetInputTokens()
		usage.TotalOutput += m.GetOutputTokens()
		usage.CacheRead += m.GetCacheReadInputTokens()
		usage.CacheWrite += m.GetCacheWriteInputTokens()
		usage.ReportedCostUSD += cost
		if !m.IsUsageRecord() {
			usage.PeakInput = max(usage.PeakInput, m.GetInputTokens())
			continue
		}
		model := m.UsageModel()
		if model == "" {
			continue
		}
		c := &usage.Compaction
		c.Model = model
		c.Input += m.GetInputTokens()
		c.Output += m.GetOutputTokens()
		c.CacheRead += m.GetCacheReadInputTokens()
		c.CacheWrite += m.GetCacheWriteInputTokens()
		c.ReportedCostUSD += cost
	}
	return usage
}

// PromptCacheStats is provider-reported prompt-cache accounting. Zero values
// mean either no cache activity or that the provider did not report details;
// Polly never estimates cache hits.
type PromptCacheStats struct {
	ReadInputTokens  int
	WriteInputTokens int
}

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
		reader := &readArtifactTool{store: config.ArtifactStore, lookup: agent.lookupArtifact, open: config.OpenArtifact}
		install(reader)
		install(&listArtifactsTool{page: agent.listArtifactPage})
		if config.installsBuiltin(BuiltinRestoreArtifact) {
			registry.RegisterPrivateMutation(&restoreArtifactTool{registry: registry, reader: reader})
		}
	}
	install(&readTranscriptTool{open: agent.openTranscript})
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
	return NewAgent(a.client, registry, config)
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

// BuiltinToolNames is the catalog of tools NewAgent can register privately
// on an agent. Recall built-ins are present whatever the caller's registry
// allows; restore_artifact is a mutation subject to tool selections and skill
// policies. AgentConfig.BuiltinTools narrows the catalog to one configuration.
// view_image is not among them: it belongs to the registry's tool setup and is
// visible through its own built-in marker.
func BuiltinToolNames() []string {
	return []string{BuiltinListArtifacts, BuiltinReadArtifact, BuiltinReadTranscript, BuiltinRestoreArtifact}
}

// ReadOnlyBuiltinNames returns the non-mutating private recall built-ins
// (omitting restore_artifact). Hosts that do not want artifact restoration
// writing files on the host pass this as AgentConfig.Builtins.
func ReadOnlyBuiltinNames() []string {
	return []string{BuiltinListArtifacts, BuiltinReadArtifact, BuiltinReadTranscript}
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
	snapshot := append([]messages.ChatMessage(nil), history...)
	a.transcriptMu.Lock()
	a.transcript = snapshot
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
func (a *Agent) openTranscript(ctx context.Context) *transcriptReader {
	a.transcriptMu.RLock()
	r := newTranscriptReader(ctx, a.transcript, a.projectionTools().recall)
	r.release = a.transcriptMu.RUnlock
	return r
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
	shape  *requestShapeCache
	images *imageCache
	// notes are the cleared notes the run's requests carry.
	notes map[clearedKey]string
}

// agentRun is the loop-carried state of one Agent.Run. Its methods are the
// phases of an iteration, in order: prepare, stream, dispatch.
type agentRun struct {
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
	// Own the history's nested containers once. Projection can then share the
	// immutable prefix between iterations without exposing caller-owned slices.
	msgs := cloneMessages(req.Messages)
	// Resolve skills once before the loop to avoid double-augmentation
	// on subsequent iterations (where msgs[0] already has the augmented prompt).
	loopReq := *req
	if loopReq.HasSkills() {
		loopReq.Messages = msgs
		msgs = loopReq.ResolvedMessages()
		loopReq.Skills = nil
	}
	loopReq.Replay = &ReplayCache{}
	return &agentRun{
		agent: a, cb: cb, loopReq: loopReq, msgs: msgs, maxIterations: a.config.MaxIterations,
		state: &runState{shape: newRequestShapeCache(msgs), images: &imageCache{}, notes: map[clearedKey]string{}},
	}
}

// response is the run's result after iterations model calls.
func (r *agentRun) response(message *messages.ChatMessage, iterations int) *AgentResponse {
	return &AgentResponse{
		Message: message, AllMessages: r.generated, IterationCount: iterations,
		Projection: r.lastProjection, PromptCache: r.promptCache,
	}
}

// append records generated messages in the model history, the caller's
// result, and the transcript served by read_transcript.
func (r *agentRun) append(msgs ...messages.ChatMessage) {
	for _, msg := range msgs {
		ensureDisplayID(&msg)
		r.msgs = append(r.msgs, msg)
		r.generated = append(r.generated, msg)
		r.agent.appendTranscript(msg)
		if !r.deferMessages {
			r.notifyMessages()
		}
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
	r.msgs = r.msgs[:len(r.msgs)-1]
	r.generated = r.generated[:len(r.generated)-1]
	if len(r.generatedSnapshots) > len(r.generated) {
		// Clip so a future append cannot overwrite a prefix slice retained by
		// an earlier checkpoint callback.
		r.generatedSnapshots = slices.Clip(r.generatedSnapshots[:len(r.generated)])
	}
	a := r.agent
	a.transcriptMu.Lock()
	defer a.transcriptMu.Unlock()
	a.transcript = a.transcript[:len(a.transcript)-1]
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
	switch {
	case a.config.DisableTools:
		return nil
	case len(a.requestTools) > 0:
		return a.requestTools
	case a.tools != nil:
		return a.tools.All()
	}
	return nil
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
		persistCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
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

	for iteration := 0; iteration < r.maxIterations; iteration++ {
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
