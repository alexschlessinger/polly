package llm

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/alexschlessinger/pollytool/artifacts"
	"github.com/alexschlessinger/pollytool/internal/ids"
	"github.com/alexschlessinger/pollytool/llm/internal/retry"
	"github.com/alexschlessinger/pollytool/llm/streaming"
	"github.com/alexschlessinger/pollytool/messages"
	"github.com/alexschlessinger/pollytool/schema"
	"github.com/alexschlessinger/pollytool/tools"
	"golang.org/x/sync/errgroup"
)

// ToolDeniedContent is the tool-result content recorded when the caller
// denies a tool call via AgentCallbacks.ApproveToolCalls. Callers can match
// on this exact string to detect denials (e.g. to filter denied exchanges
// out of persisted history).
const ToolDeniedContent = "Tool call denied by user."

// ToolInterruptedContent is the tool-result content recorded for a call whose
// batch aborted (cancellation or artifact-store failure) before a real result
// was captured. The tool may or may not have run. The stub keeps every tool
// call answered, so a partial run's messages stay valid provider history.
const ToolInterruptedContent = "Tool execution was interrupted; no result was recorded and the tool may or may not have run."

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

// multiPass returns the agent's provider router, or nil for a custom LLM
// client, which has no process-local credentials and no model catalog.
func (a *Agent) multiPass() *MultiPass {
	m, _ := a.client.(*MultiPass)
	return m
}

// HasProviderKeyOverrides reports whether the client supports process-local credentials.
func (a *Agent) HasProviderKeyOverrides() bool { return a.multiPass() != nil }

// MissingAPIKey reports whether a request for model against baseURL would be
// refused for lack of a credential, naming the variable that supplies it.
// A client without a provider router refuses nothing.
func (a *Agent) MissingAPIKey(model, baseURL string) (envVar string, missing bool) {
	if m := a.multiPass(); m != nil {
		return m.MissingAPIKey(model, baseURL)
	}
	return "", false
}

// SetProviderAPIKey installs a process-local provider credential when the
// agent is backed by MultiPass. It returns false for custom LLM clients.
func (a *Agent) SetProviderAPIKey(provider, apiKey string) bool {
	m := a.multiPass()
	if m == nil {
		return false
	}
	m.SetAPIKey(provider, apiKey)
	return true
}

// ClearProviderAPIKey removes a process-local override without changing an
// environment-provided credential.
func (a *Agent) ClearProviderAPIKey(provider string) bool {
	m := a.multiPass()
	if m == nil {
		return false
	}
	m.ClearAPIKey(provider)
	return true
}

// ProviderAPIKeySource reports "session", "environment", or "" without
// revealing credential material.
func (a *Agent) ProviderAPIKeySource(provider string) string {
	if m := a.multiPass(); m != nil {
		return m.APIKeySource(provider)
	}
	return ""
}

// HasConfiguredProviderAPIKey reports whether provider has an environment key
// beneath any process-local override.
func (a *Agent) HasConfiguredProviderAPIKey(provider string) bool {
	if m := a.multiPass(); m != nil {
		return m.HasConfiguredAPIKey(provider)
	}
	return false
}

// LoginRequired reports whether a request for model would be refused for
// lack of a sign-in. A client without a provider router refuses nothing.
func (a *Agent) LoginRequired(model string) bool {
	if m := a.multiPass(); m != nil {
		return m.LoginRequired(model)
	}
	return false
}

// ProviderAccount describes the sign-in a provider is using, without
// revealing credential material.
func (a *Agent) ProviderAccount(provider string) (Account, bool) {
	if m := a.multiPass(); m != nil {
		return m.Account(provider)
	}
	return Account{}, false
}

// DiscoverModelContextWindow uses the agent's effective process-local
// credential without exposing it to the caller.
func (a *Agent) DiscoverModelContextWindow(ctx context.Context, model string) (int, error) {
	return discoverContextWindow(ctx, a, targetForRequest(&CompletionRequest{Model: model}))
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
}

func (a *Agent) newRun(req *CompletionRequest, cb *AgentCallbacks) *agentRun {
	// Own the history's nested containers once. Projection can then share the
	// immutable prefix between iterations without exposing caller-owned slices.
	msgs := cloneMessages(req.Messages)
	// Resolve skills once before the loop to avoid double-augmentation
	// on subsequent iterations (where msgs[0] already has the augmented prompt).
	loopReq := *req
	if loopReq.Skills != nil && !loopReq.Skills.IsEmpty() {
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
	if r.cb != nil && r.cb.OnError != nil {
		r.cb.OnError(err)
	}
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
	last := stampMaxIterations(r.generated)
	r.onError(ErrMaxIterations)
	// Return the partial response so the caller can save the history
	return r.response(last, r.maxIterations), ErrMaxIterations
}

// call makes the iteration's model call: it prepares the request, compacting
// the conversation first when the request has outgrown its budget, and
// streams the reply. sent reports whether a request reached the provider. A
// rejection as too long for the context window compacts the conversation by
// summarizing it, and the request is sent again, once.
func (r *agentRun) call(ctx context.Context, iteration int) (*messages.ChatMessage, bool, error) {
	// Only this run's model/compaction path inherits the observer. Tool
	// contexts can launch independent agents and must not carry it onward.
	var attemptObserver func(ModelAttemptEvent)
	if r.cb != nil {
		attemptObserver = r.cb.OnModelAttempt
	}
	ctx = context.WithValue(ctx, modelAttemptObserverKey{}, attemptObserver)
	ctx = context.WithValue(ctx, modelAttemptIterationKey{}, iteration)
	if r.cb != nil && r.cb.OnRetry != nil {
		ctx = retry.WithObserver(ctx, r.cb.OnRetry)
	}
	req, err := r.prepare(ctx, iteration, false)
	if err != nil {
		return nil, false, err
	}
	ctx = retry.WithBudget(ctx, retry.New(requestRetryPolicy(&req)))
	response, err := r.stream(ctx, &req, iteration)
	var overflow *ContextOverflowError
	if !errors.As(err, &overflow) {
		return response, true, err
	}
	output := r.learnOverflow(overflow, &req)
	r.adapt(RequestAdaptation{Feature: "context", Count: overflow.Input, Message: overflowNote(overflow, output)})
	if req, err = r.prepare(ctx, iteration, output == 0); err != nil {
		if errors.Is(err, errNothingToCompact) {
			r.onError(overflow)
			return nil, true, overflow
		}
		return nil, true, errors.Join(overflow, err)
	}
	response, err = r.stream(ctx, &req, iteration)
	if errors.As(err, &overflow) {
		r.onError(overflow)
	}
	return response, true, err
}

// contextLimit is what a provider's rejection showed a route's requests must
// keep within: an input budget and an output reserve, 0 for none.
type contextLimit struct{ budget, output int }

// routeOf is the route req goes to, whose limits a rejection shows.
func routeOf(req *CompletionRequest) ModelTarget {
	route := targetForRequest(req)
	route.APIKey = ""
	return route
}

// limit is what the agent has learned route's requests must keep within.
func (a *Agent) limit(route ModelTarget) contextLimit {
	a.limitsMu.Lock()
	defer a.limitsMu.Unlock()
	return a.limits[route]
}

// learnOverflow keeps what a provider's rejection of req showed, for every
// later request to req's route: requests must keep within the window it
// stated, less the room their reply keeps (see ContextReserve), or, when it
// stated none, within three quarters of what it counted; an output reserve
// larger than that room is cut to it. The request sent again in
// req's place comes to at least what it counted. It returns the output
// reserve the request goes again with when cutting it is answer enough, the
// input having fit, else 0: the conversation must compact.
func (r *agentRun) learnOverflow(overflow *ContextOverflowError, req *CompletionRequest) int {
	r.rejected = max(r.lastProjection.CountedTokens, overflow.Input)
	r.rejectedEstimate, r.rejectedAt = r.lastProjection.RequestEstimatedTokens, len(r.msgs)
	learned := contextLimit{budget: r.rejected * 3 / 4}
	if window := overflow.Window; window > 0 {
		reserve := req.MaxTokens
		if overflow.Output > 0 {
			reserve = overflow.Output
		}
		var output int
		if learned.budget, output = windowFit(routeOf(req).Provider, window, reserve); output < reserve {
			learned.output = output
		}
	}
	a := r.agent
	a.limitsMu.Lock()
	defer a.limitsMu.Unlock()
	route := routeOf(req)
	known := a.limits[route]
	if known.budget == 0 || learned.budget < known.budget {
		known.budget = learned.budget
	}
	if learned.output > 0 && (known.output == 0 || learned.output < known.output) {
		known.output = learned.output
	}
	if a.limits == nil {
		a.limits = map[ModelTarget]contextLimit{}
	}
	a.limits[route] = known
	if learned.output > 0 && r.rejected <= known.budget {
		return known.output
	}
	return 0
}

// overflowNote tells the caller how a rejection is being answered: by
// sending the request again with its output reserve cut to output, or, with
// output 0, by compacting the conversation.
func overflowNote(overflow *ContextOverflowError, output int) string {
	note := "The provider rejected the request as too long for the context window"
	switch {
	case overflow.Input > 0 && overflow.Window > 0:
		note = fmt.Sprintf("The provider counted %d tokens against a %d-token context window and rejected the request", overflow.Input, overflow.Window)
	case overflow.Window > 0:
		note = fmt.Sprintf("The provider rejected the request as too long for its %d-token context window", overflow.Window)
	}
	if output > 0 {
		return fmt.Sprintf("%s; sending it again with output limited to %d tokens", note, output)
	}
	return note + "; compacting the conversation"
}

// prepare builds and projects the iteration's request, compacting the
// conversation first when the request comes to more than compactAt of its
// budget, or, with force, because a provider rejected it as too long. A
// request over its budget that no compaction can bring within it fails
// before the first request clears the caller's BeforeFirstRequest gate; the
// gate comes before any compaction calls a model, and input it has not yet
// cleared is never summarized. Staged input is admitted unless force: a
// request sent again in place of a rejected one is no larger.
func (r *agentRun) prepare(ctx context.Context, iteration int, force bool) (CompletionRequest, error) {
	var admitted []messages.ChatMessage
	if !force {
		var err error
		if admitted, err = r.admit(ctx); err != nil {
			return CompletionRequest{}, err
		}
	}
	req, size, err := r.build(ctx, admitted)
	if err != nil {
		return CompletionRequest{}, err
	}
	if force {
		size = max(size, r.rejected)
	}
	budget := req.MaxContextTokens
	var plan compactionPlan
	if force || budget > 0 && size > CompactionPoint(budget) {
		// The input a run's first request answers, which its history ends
		// in, is the turn's new request: no summary may cover it. A resumed
		// run's history ends in its last tool batch instead.
		fresh := !r.began && endsInInput(r.msgs)
		if plan = r.planCompaction(&req, size, force, fresh, admitted...); force && plan.none() {
			return CompletionRequest{}, errNothingToCompact
		}
	}
	if plan.none() && budget > 0 && size > budget {
		return CompletionRequest{}, r.overBudget(size, budget)
	}
	if iteration == 0 && !r.began && r.cb != nil && r.cb.BeforeFirstRequest != nil {
		// The request is known to be sendable; the caller may now commit
		// the input it staged, or decline before any provider tokens are spent.
		if err := r.cb.BeforeFirstRequest(r.lastProjection); err != nil {
			return CompletionRequest{}, err
		}
		// The callback can update a caller-owned tool schema before this
		// request. Refresh the stable shape after that mutation boundary.
		r.state.shape.prepareTools(req.Tools)
	}
	r.began = true
	if !plan.none() {
		// A proposed marker may be withdrawn after projection. Delay observers
		// until that decision, including on errors, so every surviving message
		// is delivered once and no withdrawn index escapes to live display.
		r.deferMessages = true
		defer func() {
			r.deferMessages = false
			r.notifyMessages()
		}()
		// The request fits as it is: a compaction that fails, or a summary
		// too long for its room, costs only the headroom it would have made.
		fits := ctx.Err() == nil && !force && (budget <= 0 || size <= budget)
		uncompacted, stats, before := req, r.lastProjection, size
		sendUncompacted := func(note string) (CompletionRequest, error) {
			r.summaryFailed = true
			r.lastProjection = stats
			r.adapt(RequestAdaptation{Feature: FeatureCompactionFailure, Message: note})
			return uncompacted, r.commitRequest(ctx, &uncompacted, admitted, iteration)
		}
		// Input admitted with the request stays verbatim after a summary:
		// a request carrying it is summarized as a transcript, without it.
		note, err := r.compact(ctx, &req, plan, fits && len(admitted) == 0)
		if err != nil {
			if !fits {
				r.onError(err)
				return CompletionRequest{}, err
			}
			return sendUncompacted(fmt.Sprintf("Compaction failed; sending the request uncompacted: %v", err))
		}
		if req, size, err = r.build(ctx, admitted); err != nil {
			return CompletionRequest{}, err
		}
		if budget := req.MaxContextTokens; budget > 0 && size > budget {
			if !fits || !plan.summarize {
				return CompletionRequest{}, r.overBudget(size, budget)
			}
			// The summary came out longer than planned: withdraw it, though
			// what it cost stays recorded.
			r.withdraw()
			return sendUncompacted("Compaction left the request over its budget; sending it uncompacted")
		}
		if plan.summarize && r.lastProjection.RequestEstimatedTokens >= stats.RequestEstimatedTokens {
			// A smaller rebased bias alone is not a shrinking conversation.
			r.withdraw()
			r.lastProjection = stats
			if !fits {
				err := errors.New("compaction did not reduce the estimated request size")
				r.onError(err)
				return CompletionRequest{}, err
			}
			return sendUncompacted("Compaction did not reduce the request size; sending it uncompacted")
		}
		r.adapt(RequestAdaptation{Feature: FeatureCompaction, Message: fmt.Sprintf("%s · %s → %s tokens", note, groupDigits(before), groupDigits(size))})
	}
	return req, r.commitRequest(ctx, &req, admitted, iteration)
}

// withdraw takes back the last message the run appended, from its history,
// its result and the transcript.
func (r *agentRun) withdraw() {
	r.msgs = r.msgs[:len(r.msgs)-1]
	r.generated = r.generated[:len(r.generated)-1]
	a := r.agent
	a.transcriptMu.Lock()
	defer a.transcriptMu.Unlock()
	a.transcript = a.transcript[:len(a.transcript)-1]
}

// endsInInput reports whether history's last message, internal ones aside,
// is a real user message.
func endsInInput(history []messages.ChatMessage) bool {
	last := lastIndex(history, func(msg messages.ChatMessage) bool { return msg.Role != messages.MessageRoleInternal })
	return last >= 0 && isRealUser(history[last])
}

// overBudget reports a request of size tokens that compaction cannot bring
// within budget.
func (r *agentRun) overBudget(size, budget int) error {
	err := &ContextLimitError{EstimatedTokens: size, Limit: budget}
	r.onError(err)
	return err
}

// admit stages peer input at this provider boundary. It is committed with
// the request that carries it.
func (r *agentRun) admit(ctx context.Context) ([]messages.ChatMessage, error) {
	if r.cb == nil || r.cb.AdmitInput == nil {
		return nil, nil
	}
	admitted, err := r.cb.AdmitInput(ctx)
	if err != nil {
		return nil, err
	}
	for _, msg := range admitted {
		if msg.Role != messages.MessageRoleUser {
			return nil, errors.New("admitted input must be a user message")
		}
	}
	return admitted, nil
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

// build prepares this iteration's request for its model from the run's
// history as requests carry it (contextView) and the admitted input, and
// projects it. It returns the request and its size in the provider's count
// where one covers it (see ProjectionStats.CountedTokens).
func (r *agentRun) build(ctx context.Context, admitted []messages.ChatMessage) (CompletionRequest, int, error) {
	a := r.agent
	sandbox, err := a.tools.SandboxContext()
	if err != nil {
		return CompletionRequest{}, 0, err
	}
	list := r.loopTools()
	caps := resolveRequestCapabilities(ctx, a.client, &r.loopReq)
	viewTools := list
	if caps != nil && caps.Tools != nil && !*caps.Tools {
		// The model takes no tools: the view's notes must not recommend one.
		viewTools = nil
	}
	baseReq := r.loopReq
	baseReq.Tools = list
	baseReq.Messages = withSandboxContext(WithModelContext(append(contextView(r.msgs, r.projectionTools(viewTools)), admitted...), baseReq.Model), sandbox)
	prepared, notes, err := prepareWithCapabilities(&baseReq, caps, !r.summaryOnly && (a.config.RequireResponseToolSuccess || a.config.ResponseTool != ""))
	if err != nil {
		return CompletionRequest{}, 0, err
	}
	req := *prepared
	limit := a.limit(routeOf(&req))
	learned := limit.budget > 0 && (req.MaxContextTokens <= 0 || req.MaxContextTokens > limit.budget)
	if learned {
		req.MaxContextTokens = limit.budget
	}
	if limit.output > 0 && (req.MaxTokens <= 0 || req.MaxTokens > limit.output) {
		req.MaxTokens = limit.output
	}
	for _, note := range notes {
		if a.firstNote(req.Model, note) {
			r.adapt(note)
		}
	}
	// Preparation may have rewritten media to text and changed the system
	// prompts the prompt-cache key covers.
	r.state.images.omit = req.Capabilities != nil && omitsImages(*req.Capabilities)
	r.state.shape.reseed(req.Messages)
	r.state.shape.prepareTools(req.Tools)
	projected, stats, err := projectCompletionRequest(ctx, &req, a.artifactStore, r.state)
	if err != nil {
		r.onError(err)
		return CompletionRequest{}, 0, err
	}
	req.Messages = projected
	// Admitted input is user messages only: the last reply is in r.msgs.
	stats.CountedTokens, stats.Counted = r.countTokens(r.msgs, &req, stats.RequestEstimatedTokens, admitted...)
	stats.Budget, stats.MaxTokens, stats.Learned = req.MaxContextTokens, req.MaxTokens, learned
	if req.Capabilities != nil {
		stats.Window = req.Capabilities.ContextWindow()
	}
	r.lastProjection = stats
	return req, stats.CountedTokens, nil
}

// commitRequest commits req, known to be sendable: it checkpoints the
// generated prefix with the admitted input, commits that input, derives the
// prompt-cache key and reports the projection.
func (r *agentRun) commitRequest(ctx context.Context, req *CompletionRequest, admitted []messages.ChatMessage, iteration int) error {
	// Admission is persisted before append observes it. Stamp the candidate
	// now so both boundaries receive exactly the same identities.
	admitted = cloneMessages(admitted)
	for i := range admitted {
		ensureDisplayID(&admitted[i])
	}
	if r.cb != nil && r.cb.Checkpoint != nil {
		candidate := append(cloneMessages(r.generated), admitted...)
		if err := r.cb.Checkpoint(ctx, AgentCheckpoint{Generated: candidate, Iterations: iteration, Request: true}); err != nil {
			return err
		}
		r.persisted = len(candidate)
	}
	r.append(admitted...)
	r.agent.indexArtifactMessages(admitted)
	r.keyPromptCache(req)
	if r.cb != nil && r.cb.OnRequestProjection != nil {
		r.cb.OnRequestProjection(iteration, r.lastProjection)
	}
	return nil
}

// keyPromptCache derives req's prompt-cache key from the run's stable
// request shape, unless the caller gave one.
func (r *agentRun) keyPromptCache(req *CompletionRequest) {
	if req.PromptCacheKey != "" {
		return
	}
	if key, err := derivePromptCacheKey(req, r.msgs, r.state.shape); err == nil {
		req.PromptCacheKey = key
	} else {
		slog.Debug("prompt_cache_key_omitted", "error", err)
	}
}

// stream retries only the current model request, never admission, persistence
// or tool execution. Failed output is provisional: a host must explicitly
// support separating it before the same request can be sent again. HTTP and
// stream failures consume one recovery budget. Only the final error is reported.
func (r *agentRun) stream(ctx context.Context, iterReq *CompletionRequest, iteration int) (*messages.ChatMessage, error) {
	budget := retry.FromContext(ctx)
	if budget == nil {
		budget = retry.New(requestRetryPolicy(iterReq))
		ctx = retry.WithBudget(ctx, budget)
	}
	if r.cb != nil && r.cb.OnRetry != nil {
		ctx = retry.WithObserver(ctx, r.cb.OnRetry)
	}
	var response *messages.ChatMessage
	for attempt := 0; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if r.cb != nil && r.cb.OnModelRequest != nil {
			r.cb.OnModelRequest(iteration, attempt)
		}
		reply, shown, usage, err := r.agent.processAttempt(ctx, iterReq, r.cb, iteration, attempt)
		if err == nil {
			response = reply
			break
		}
		// Keep reported spend, but never failed text, tool arguments, or replay
		// state. Missing usage stays missing rather than becoming a zero bill.
		if len(usage.Metadata) > 1 {
			r.append(usage)
			r.promptCache.ReadInputTokens += usage.GetCacheReadInputTokens()
			r.promptCache.WriteInputTokens += usage.GetCacheWriteInputTokens()
		}
		var reported streamEventError
		providerError := errors.As(err, &reported)
		if providerError {
			err = reported.err
		}
		canReset := r.cb != nil && r.cb.OnAttemptAborted != nil
		if canReset {
			// Terminal failures own provisional output too. Separate it before
			// returning so saved progress cannot make this attempt look durable.
			r.cb.OnAttemptAborted(iteration, attempt, err)
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if !providerError {
			return nil, err
		}
		if overflow, ok := contextOverflow(reported.err); ok && !shown {
			return nil, overflow
		}
		var exhausted *RetryExhaustedError
		recoverable := transientStreamError(reported.err) || errors.As(reported.err, &exhausted)
		if !recoverable || shown && !canReset {
			r.onError(reported.err)
			return nil, reported.err
		}
		slog.Debug("stream_retry", "iteration", iteration, "attempt", attempt+1, "error", reported.err)
		if waitErr := budget.Wait(retry.WithSource(ctx, "stream"), reported.err, -1); waitErr != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			r.onError(waitErr)
			return nil, waitErr
		}
	}
	if r.cb != nil && r.cb.OnIterationUsage != nil {
		r.cb.OnIterationUsage(iteration, response.GetInputTokens(), response.GetOutputTokens())
	}
	r.promptCache.ReadInputTokens += response.GetCacheReadInputTokens()
	r.promptCache.WriteInputTokens += response.GetCacheWriteInputTokens()
	// The next request is sized by the provider's count of this one and how
	// far its estimate moved from this one's (see countedTokens).
	response.SetRequestEstimate(r.lastProjection.RequestEstimatedTokens)
	response.Metadata[messages.MetadataKeyRequestEstimateRoute] = requestEstimateRoute(iterReq)
	r.rejected = 0 // this successful response supersedes the rejected request

	// Ensure content is never null — some providers reject null content in history
	if response.Content == "" && len(response.ToolCalls) == 0 && len(response.TextBlocks) == 0 {
		response.Content = " "
	}
	return response, nil
}

// complete makes a model call outside the conversation, such as a summary:
// req, prepared for its model, streamed without showing anything, and sent
// again after a transport failure as stream sends a conversation's request.
func (a *Agent) complete(ctx context.Context, req *CompletionRequest, failed func(messages.ChatMessage)) (*messages.ChatMessage, error) {
	ctx = context.WithValue(ctx, modelAttemptPurposeKey{}, "compaction")
	prepared, _, err := Prepare(ctx, a.client, req, false)
	if err != nil {
		return nil, err
	}
	budget := retry.New(requestRetryPolicy(prepared))
	ctx = retry.WithBudget(ctx, budget)
	for attempt := 0; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		reply, _, usage, err := a.processAttempt(ctx, prepared, nil, 0, attempt)
		if err == nil {
			return reply, nil
		}
		if failed != nil && len(usage.Metadata) > 1 {
			failed(usage)
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		var reported streamEventError
		if !errors.As(err, &reported) {
			return nil, err
		}
		if !transientStreamError(reported.err) {
			return nil, reported.err
		}
		if err := budget.Wait(retry.WithSource(ctx, "stream"), reported.err, -1); err != nil {
			return nil, err
		}
	}
}

// processAttempt owns a fresh processor, provider context and usage snapshot.
// Canceling it before the next send prevents abandoned producers from retaining
// a connection or delivering stale output. Only processEvents invokes display
// callbacks; draining a failed stream never forwards its remaining events.
func (a *Agent) processAttempt(ctx context.Context, req *CompletionRequest, cb *AgentCallbacks, iteration, attempt int) (*messages.ChatMessage, bool, messages.ChatMessage, error) {
	attemptCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	if cb != nil && cb.OnStreamActivity != nil {
		attemptCtx = streaming.WithActivityObserver(attemptCtx, func() {
			if attemptCtx.Err() == nil {
				cb.OnStreamActivity(iteration, attempt)
			}
		})
	}
	var callbacks AgentCallbacks
	if cb != nil {
		callbacks = *cb
	}
	usage := (messages.ChatMessage{}).UsageRecord()
	progress := callbacks.OnUsageProgress
	callbacks.OnUsageProgress = func(u UsageUpdate) {
		usage.SetTokenUsage(u.InputTokens, u.OutputTokens)
		usage.SetPromptCacheUsage(u.CacheReadInputTokens, u.CacheWriteInputTokens)
		if u.CostReported {
			usage.SetReportedCost(u.ReportedCostUSD)
		}
		if progress != nil {
			progress(u)
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, false, usage, err
	}
	displayID := ids.New()
	finishAttempt := observeModelAttempt(ctx, req, &callbacks, displayID, iteration, attempt)
	if callbacks.OnMessageStart != nil {
		callbacks.OnMessageStart(displayID)
	}
	events := a.client.ChatCompletionStream(attemptCtx, req, messages.NewStreamProcessor())
	reply, shown, err := a.processEvents(ctx, events, &callbacks)
	finishAttempt(reply, err)
	if err == nil && reply != nil {
		owned := reply.Clone()
		setDisplayID(&owned, displayID)
		for i := range owned.ToolCalls {
			owned.ToolCalls[i].DisplayID = ids.New()
		}
		reply = &owned
	}
	return reply, shown, usage, err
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

// dispatch runs the reply's tool batch or applies the response-tool policy,
// then lets the caller reopen a provisional final. It reports whether the run
// is complete; an error ends the run with this reply as its result.
func (r *agentRun) dispatch(ctx context.Context, response *messages.ChatMessage, iteration int) (bool, error) {
	a := r.agent
	// Classify the provider response before dispatch. All successful terminal
	// paths below converge on continuation, receipt validation, and OnComplete.
	runTools, err := responseNeedsTools(response)
	if !runTools && len(response.ToolCalls) > 0 {
		// A reply that ended for another reason, cut off at its output
		// limit or blocked, keeps calls that will not run. Each is answered
		// as interrupted, so the transcript stays one a provider accepts.
		r.append(completeAbortedToolBatch(response.ToolCalls, nil)...)
	}
	if err != nil {
		r.onError(err)
		return false, err
	}
	if runTools {
		for _, call := range response.ToolCalls {
			if a.config.ResponseTool != "" && call.Name == a.config.ResponseTool {
				r.responseToolCalled = true
			}
		}
		toolMsgs, toolErr := a.executeToolBatch(ctx, response.ToolCalls, r.generated, iteration+1, r.cb, r.inlineLimit())
		r.append(toolMsgs...)
		if toolErr != nil {
			return false, toolErr
		}
		if r.cb != nil && r.cb.AfterToolBatch != nil {
			if err := r.cb.AfterToolBatch(ctx); err != nil {
				return false, err
			}
		}

		// A denied batch ends without a model denial replay. A response tool
		// ends with its structured result instead of an extra plain-text reply.
		denied := allDenied(toolMsgs)
		if denied && a.config.RequireResponseToolSuccess {
			return false, errors.New("tool batch denied before required response")
		}
		if !denied && !r.responseToolCalled {
			return false, nil
		}
		if r.responseToolCalled && a.config.RequireResponseToolSuccess {
			for _, result := range toolMsgs {
				if success, known := result.ToolSucceeded(); result.ToolName == a.config.ResponseTool && known && success {
					r.responseToolSucceeded = true
				}
			}
		}
	} else if response.StopReason != messages.StopReasonMaxTokens && a.config.ResponseTool != "" && !a.config.RequireResponseToolSuccess && !r.responseToolCalled && !r.nudgedResponseTool {
		// The legacy response-tool reminder is sent once, only after a
		// normal text completion. Receipt-based callers own their correction.
		r.nudgedResponseTool = true
		r.append(messages.ChatMessage{
			Role:     messages.MessageRoleUser,
			Content:  "Respond using the " + a.config.ResponseTool + " tool.",
			Metadata: map[string]any{messages.MetadataKeyAgentSynthetic: true},
		})
		return false, nil
	}

	// Outstanding coordination can reopen any provisional final, including
	// a denied batch or an unsuccessful response-tool receipt.
	if r.cb != nil && r.cb.ContinueAfterFinal != nil {
		input, err := r.cb.ContinueAfterFinal(ctx, response)
		if err != nil {
			return false, err
		}
		for _, msg := range input {
			if msg.Role != messages.MessageRoleUser || len(msg.ToolCalls) != 0 {
				return false, errors.New("continuation input must be user text")
			}
		}
		if len(input) > 0 {
			if iteration+1 >= r.maxIterations {
				// Keep the answer intact instead of appending input that no
				// remaining model call can answer.
				stampMaxIterations(r.generated)
				response.StopReason = messages.StopReasonMaxIterations
				r.onError(ErrMaxIterations)
				return false, ErrMaxIterations
			}
			r.append(input...)
			a.indexArtifactMessages(input)
			r.responseToolCalled = false
			return false, nil
		}
	}
	if a.config.RequireResponseToolSuccess && !r.responseToolSucceeded {
		return false, fmt.Errorf("missing successful %s result", a.config.ResponseTool)
	}
	if response.StopReason == messages.StopReasonMaxTokens {
		slog.Debug("response_truncated", "reason", "max_tokens")
	}
	if r.cb != nil && r.cb.OnComplete != nil {
		r.cb.OnComplete(response)
	}
	return true, nil
}

// responseNeedsTools distinguishes provider failures, tool batches, and finals.
// Explicit end_turn/max_tokens remain final even if they carry tool calls;
// receipt-based response tools normalize compatible end_turn responses first.
func responseNeedsTools(response *messages.ChatMessage) (bool, error) {
	switch response.StopReason {
	case messages.StopReasonEndTurn, messages.StopReasonMaxTokens:
		return false, nil
	case messages.StopReasonContentFilter:
		return false, errors.New("response blocked by content filter")
	case messages.StopReasonError:
		return false, errors.New("model produced malformed output")
	case messages.StopReasonToolUse:
		if len(response.ToolCalls) == 0 {
			return false, errors.New("model requested tool use without any tool calls")
		}
	}
	return len(response.ToolCalls) > 0, nil
}

// executeToolBatch validates the whole batch before starting any tool. Every
// failure returns a complete set of receipts, retaining results already earned.
func (a *Agent) executeToolBatch(ctx context.Context, calls []messages.ChatMessageToolCall, generated []messages.ChatMessage, iterations int, cb *AgentCallbacks, inline int) ([]messages.ChatMessage, error) {
	abort := func(err error) ([]messages.ChatMessage, error) {
		return completeAbortedToolBatch(calls, nil), err
	}
	// Providers can return calls even when no schemas were sent. DisableTools
	// is an execution bound and must be checked before callbacks or dispatch.
	if a.config.DisableTools {
		return abort(errors.New("tool execution is disabled"))
	}
	if len(calls) > 1 && a.tools != nil {
		for _, call := range calls {
			if tool, ok := a.tools.Get(call.Name); ok {
				if exclusive, ok := tool.(tools.ExclusiveTool); ok && exclusive.ExclusiveBatch() {
					return abort(fmt.Errorf("%s must be the only tool in its batch; no tools were started", call.Name))
				}
			}
		}
	}
	if cb != nil && cb.BeforeToolBatch != nil {
		if err := cb.BeforeToolBatch(ctx, calls); err != nil {
			return abort(err)
		}
	}
	// Resolve every handle before the journal and approval: the journal is
	// decided on, and the approved arguments run against, the tools the batch
	// was resolved with, never a replacement.
	handles := a.resolveTools(calls)
	if cb != nil && cb.JournalToolBatch != nil && !readsOnly(handles) {
		if err := cb.JournalToolBatch(ctx, AgentCheckpoint{Generated: generated, Iterations: iterations}); err != nil {
			return abort(err)
		}
	}
	// Fire callback once with all tools before parallel execution.
	if cb != nil && cb.OnToolStart != nil {
		cb.OnToolStart(calls)
	}
	results, err := a.executeToolsParallel(ctx, calls, handles, cb, inline)
	if err != nil {
		results = completeAbortedToolBatch(calls, results)
	}
	a.commitToolChanges()
	a.indexArtifactMessages(results)
	return results, err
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

// processEvents drains one provider stream. The second result reports whether
// a reasoning, commentary, or content delta was handed to a callback: replay
// after displayed output requires explicit attempt recovery. On cancellation,
// buffered events from custom providers are drained while the producer shuts down.
func (a *Agent) processEvents(ctx context.Context, events <-chan *messages.StreamEvent, cb *AgentCallbacks) (*messages.ChatMessage, bool, error) {
	var response *messages.ChatMessage
	shown := false
	// Bank each observed reasoning interval until commentary, answer text, or
	// completion. Reasoning can resume after either kind of text; intervening
	// text time is not thinking time. Store the total for transcript replay.
	var thinkingStart time.Time
	var thinkingDuration time.Duration
	stopThinking := func() {
		if !thinkingStart.IsZero() {
			thinkingDuration += time.Since(thinkingStart)
			thinkingStart = time.Time{}
		}
	}

read:
	for {
		var event *messages.StreamEvent
		select {
		case <-ctx.Done():
			go drainAbandonedEvents(events)
			return nil, shown, ctx.Err()
		case next, ok := <-events:
			if !ok {
				break read
			}
			event = next
		}

		switch event.Type {
		case messages.EventTypeReasoning:
			if thinkingStart.IsZero() {
				thinkingStart = time.Now()
			}
			if cb != nil && cb.OnReasoning != nil {
				shown = true
				cb.OnReasoning(event.Content)
			}
		case messages.EventTypeCommentary:
			stopThinking()
			if cb != nil && cb.OnCommentary != nil && event.Text != nil {
				shown = true
				cb.OnCommentary(*event.Text, event.TextStart)
			}
		case messages.EventTypeContent:
			stopThinking()
			if cb != nil && cb.OnContent != nil {
				shown = true
				cb.OnContent(event.Content)
			}
		case messages.EventTypeUsage:
			if cb != nil && cb.OnUsageProgress != nil {
				cb.OnUsageProgress(UsageUpdate{
					InputTokens:           event.InputTokens,
					OutputTokens:          event.OutputTokens,
					CacheReadInputTokens:  event.CacheReadTokens,
					CacheWriteInputTokens: event.CacheWriteTokens,
					ReportedCostUSD:       event.CostUSD,
					CostReported:          event.CostReported,
				})
			}
		case messages.EventTypeComplete:
			stopThinking()
			response = event.Message
			if response != nil && thinkingDuration > 0 {
				response.SetThinkingDuration(thinkingDuration)
			}
		case messages.EventTypeError:
			go drainAbandonedEvents(events)
			return nil, shown, streamEventError{event.Error}
		}
	}

	if err := ctx.Err(); err != nil {
		return nil, shown, err
	}
	if response == nil {
		return nil, shown, errors.New("no response received from LLM")
	}

	return response, shown, nil
}

// streamEventError marks an error the provider reported through the event
// stream, as opposed to cancellation or a stream that closed without a reply.
// Only these reach OnError, and only these are candidates for a re-send.
type streamEventError struct{ err error }

func (e streamEventError) Error() string { return e.err.Error() }
func (e streamEventError) Unwrap() error { return e.err }

// transientStreamError reports the transport failures worth re-sending: a
// connection the peer or a proxy dropped, and a body that ended early. A
// provider's own refusal (a rejected request, a content policy, an exhausted
// quota) is not transient and must surface on the first attempt, and neither
// is a request that never got a response: the request layer already retried
// that, and reports it as a *url.Error.
func transientStreamError(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	var classified interface{ Retryable() bool }
	if errors.As(err, &classified) {
		return classified.Retryable()
	}
	var stall *streaming.StallError
	if errors.As(err, &stall) {
		return true
	}
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		return false
	}
	if errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF) || errors.Is(err, streaming.ErrStreamEndedEarly) {
		return true
	}
	if errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.ECONNABORTED) || errors.Is(err, syscall.EPIPE) || errors.Is(err, syscall.ETIMEDOUT) {
		return true
	}
	// A read on the established connection that failed or timed out.
	var opErr *net.OpError
	if errors.As(err, &opErr) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return true
	}
	// net/http keeps its HTTP/2 error types unexported: a stream the peer
	// reset, or a connection it closed with GOAWAY, is known by its message.
	msg := err.Error()
	return strings.Contains(msg, "stream error:") || strings.Contains(msg, "GOAWAY") || strings.Contains(msg, "http2: client connection lost")
}

// drainAbandonedEvents consumes an abandoned event stream until it closes, so the
// processor and provider goroutines feeding it can finish instead of blocking
// on a channel nobody reads.
func drainAbandonedEvents(events <-chan *messages.StreamEvent) {
	for range events {
	}
}

// resolvedTool is a tool handle looked up before approval, so the approved
// call runs exactly the tool the caller resolved; the registry rejects a
// handle replaced or disallowed in the meantime rather than substituting.
type resolvedTool struct {
	tool    tools.Tool
	exists  bool
	allowed bool
}

// resolveTool looks a call's handle up once, before approval.
func (a *Agent) resolveTool(name string) resolvedTool {
	if a.tools == nil || a.config.DisableTools {
		return resolvedTool{}
	}
	var handle resolvedTool
	handle.tool, handle.exists, handle.allowed = a.tools.GetIfAllowed(name)
	return handle
}

// readsOnly reports whether every handle is a tool that only reads. A call to
// a tool that does not exist is not one.
func readsOnly(handles []resolvedTool) bool {
	for _, handle := range handles {
		if !handle.exists || !tools.ReadsOnly(handle.tool) {
			return false
		}
	}
	return true
}

func (a *Agent) resolveTools(calls []messages.ChatMessageToolCall) []resolvedTool {
	handles := make([]resolvedTool, len(calls))
	for i, tc := range calls {
		handles[i] = a.resolveTool(tc.Name)
	}
	return handles
}

// executeTool executes a single tool call and returns the result message. Tool
// execution failures remain durable tool outcomes, while artifact persistence
// failures abort the turn because a configured store is authoritative.
func (a *Agent) executeTool(ctx context.Context, tc messages.ChatMessageToolCall, handle resolvedTool, cb *AgentCallbacks, inline int) (messages.ChatMessage, error) {
	// Parse args early so we can pass them to BeforeToolExecute
	var args map[string]any
	if err := json.Unmarshal([]byte(tc.Arguments), &args); err != nil {
		args = nil // Will be handled in executeToolCall
	}

	// Allow callback to modify context (e.g., inject IRC context)
	execCtx := ctx
	if cb != nil && cb.BeforeToolExecute != nil {
		execCtx = cb.BeforeToolExecute(ctx, tc, args)
	}

	start := time.Now()
	output, err := a.executeToolCall(pageCap(execCtx, inline), tc, args, handle)
	duration := time.Since(start)
	result := output.Text
	for _, media := range output.Media {
		result += fmt.Sprintf("\n[%s media: %s, %d bytes]", media.MIMEType, media.Name, len(media.Data))
	}

	// Once the tool has finished executing, persist its real output with a
	// bounded non-canceled context so a late cancellation does not discard
	// completed work as ToolInterruptedContent.
	storeCtx, cancelStore := context.WithTimeout(context.WithoutCancel(execCtx), 5*time.Second)
	defer cancelStore()
	msg, artifactErr := a.toolOutputMessage(storeCtx, tc, output, inline)
	if cb != nil && cb.OnToolEnd != nil {
		cb.OnToolEnd(tc, result, duration, errors.Join(err, artifactErr))
	}
	if artifactErr != nil {
		return messages.ChatMessage{}, artifactErr
	}
	// Record an explicit ordinary tool outcome so transcript hydration can
	// distinguish it from older tool messages whose outcome is unknown. Tool
	// failures must not use the terminal stream-error metadata.
	msg.SetToolSucceeded(err == nil)
	msg.SetToolDuration(duration)
	if cb != nil && cb.OnToolResult != nil {
		cb.OnToolResult(tc, msg.Clone())
	}
	return msg, nil
}

// executeToolCall performs the actual tool execution with the handle
// resolved before approval.
func (a *Agent) executeToolCall(ctx context.Context, tc messages.ChatMessageToolCall, args map[string]any, handle resolvedTool) (tools.ToolOutput, error) {
	if a.config.DisableTools {
		err := errors.New("tool execution is disabled")
		return tools.ToolOutput{Text: err.Error()}, err
	}
	// Parse args if not already parsed
	if args == nil {
		if err := json.Unmarshal([]byte(tc.Arguments), &args); err != nil {
			// Name the fault's position: some providers replay a failed
			// call's arguments as an empty object, so the message is all
			// the model gets to see where its JSON broke.
			err = schema.LocateJSONError(tc.Arguments, err)
			errMsg := fmt.Sprintf("Error parsing arguments: %v", err)
			return tools.ToolOutput{Text: errMsg}, err
		}
	}

	// Get tool from registry
	if a.tools == nil {
		errMsg := fmt.Sprintf("Tool not found: %s (no registry)", tc.Name)
		return tools.ToolOutput{Text: errMsg}, errors.New("no tool registry")
	}

	if !handle.exists {
		errMsg := fmt.Sprintf("Tool not found: %s", tc.Name)
		return tools.ToolOutput{Text: errMsg}, errors.New("tool not found: " + tc.Name)
	}
	if !handle.allowed {
		errMsg := fmt.Sprintf("Tool not allowed by active skill policy: %s", tc.Name)
		return tools.ToolOutput{Text: errMsg}, errors.New("tool not allowed: " + tc.Name)
	}

	execution, err := a.tools.ExecuteTool(ctx, handle.tool, args, a.config.ToolTimeout)
	output := execution.Output
	if !execution.Invoked {
		output.Text = err.Error()
		return output, err
	}
	if err != nil {
		if msg, ok := tools.FormatToolError(err); ok {
			output.Text = mergeToolErrorText(msg, output.Text)
			return output, err
		}
		if execution.ContextErr == context.DeadlineExceeded {
			output.Text = mergeToolErrorText(fmt.Sprintf("Error: tool execution timed out after %v", a.config.ToolTimeout), output.Text)
			return output, err
		}
		output.Text = mergeToolErrorText(fmt.Sprintf("Error: %v", err), output.Text)
		return output, err
	}

	return output, nil
}

func mergeToolErrorText(errorText, resultText string) string {
	resultText = strings.TrimSpace(resultText)
	if resultText == "" || strings.Contains(errorText, resultText) {
		return errorText
	}
	return errorText + "\n" + resultText
}

func (a *Agent) toolOutputMessage(ctx context.Context, tc messages.ChatMessageToolCall, output tools.ToolOutput, inline int) (messages.ChatMessage, error) {
	msg := messages.ChatMessage{Role: messages.MessageRoleTool, Content: output.Text, ToolCallID: tc.ID, ToolName: tc.Name}
	if output.Data != nil {
		// Keep typed data durable without feeding a second copy into model
		// text. JSON round-tripping severs caller-owned mutable containers.
		data, err := json.Marshal(output.Data)
		if err != nil {
			return messages.ChatMessage{}, fmt.Errorf("encode structured tool data: %w", err)
		}
		var value any
		if err = json.Unmarshal(data, &value); err != nil {
			return messages.ChatMessage{}, err
		}
		msg.Metadata = map[string]any{"tool_data": value}
	}
	var textArtifact *artifacts.Ref
	if !a.isRecallTool(tc.Name) && output.Text != "" && estimatedStringTokens(output.Text) > inline && a.artifactStore != nil {
		ref, err := a.artifactStore.Put(ctx, artifacts.Blob{Kind: artifacts.KindText, MIMEType: "text/plain", Name: toolArtifactName(msg), Data: []byte(output.Text)})
		if err != nil {
			return messages.ChatMessage{}, fmt.Errorf("store text artifact for tool %q: %w", tc.Name, err)
		}
		msg.Parts = append(msg.Parts, messages.ContentPart{Type: "artifact", Artifact: &ref})
		textArtifact = &ref
	}
	for _, media := range output.Media {
		kind := artifacts.KindBinary
		partType := "artifact"
		if strings.HasPrefix(strings.ToLower(media.MIMEType), "image/") {
			kind = artifacts.KindImage
			partType = "image_artifact"
		} else if (strings.HasPrefix(strings.ToLower(media.MIMEType), "text/") || strings.EqualFold(media.MIMEType, "application/json")) && utf8.Valid(media.Data) {
			kind = artifacts.KindText
		}
		if a.artifactStore != nil {
			ref, err := a.artifactStore.Put(ctx, artifacts.Blob{Kind: kind, MIMEType: media.MIMEType, Name: media.Name, Reference: media.Reference, Data: media.Data})
			if err != nil {
				return messages.ChatMessage{}, fmt.Errorf("store %s artifact %q for tool %q: %w", kind, media.Name, tc.Name, err)
			}
			msg.Parts = append(msg.Parts, messages.ContentPart{Type: partType, Artifact: &ref, MimeType: ref.MIMEType, FileName: ref.Name, Reference: ref.ImageToken})
			if textArtifact == nil {
				descriptor := artifactMediaDescriptor(ref)
				if kind == artifacts.KindText {
					descriptor = artifactReceipt(ref)
				}
				msg.Content = strings.TrimSpace(msg.Content + "\n" + descriptor)
			}
			continue
		}
		if kind == artifacts.KindImage {
			msg.Parts = append(msg.Parts, messages.ContentPart{Type: "image_base64", ImageData: base64.StdEncoding.EncodeToString(media.Data), MimeType: media.MIMEType, FileName: media.Name})
		} else {
			msg.Parts = append(msg.Parts, messages.ContentPart{Type: "file", Text: base64.StdEncoding.EncodeToString(media.Data), MimeType: media.MIMEType, FileName: media.Name})
			msg.Content = strings.TrimSpace(msg.Content + "\n" + fmt.Sprintf("[binary media %s (%s), %d bytes; payload retained outside model text]", media.Name, media.MIMEType, len(media.Data)))
		}
	}
	if textArtifact != nil {
		head, tail := previewWindows([]byte(output.Text))
		msg.Content = artifactPreviewWithDescriptors(*textArtifact, head, tail, msg)
	}
	setDisplayID(&msg, tc.DisplayID)
	return msg, nil
}

func (a *Agent) indexArtifactMessages(history []messages.ChatMessage) {
	for _, msg := range history {
		if msg.Role == messages.MessageRoleInternal {
			continue
		}
		for _, part := range msg.Parts {
			if part.Artifact != nil {
				a.indexArtifact(*part.Artifact)
			}
		}
	}
}

// resetArtifactIndex scopes read_artifact authorization to the transcript
// supplied for this run. An Agent can outlive /reset, but references from the
// cleared conversation must not remain authorized merely because a prior run
// indexed them.
func (a *Agent) resetArtifactIndex(history []messages.ChatMessage) {
	a.artifactMu.Lock()
	a.artifactRefs = make(map[string]artifacts.Ref)
	a.artifactOrder = nil
	a.artifactMu.Unlock()
	a.indexArtifactMessages(history)
}

func (a *Agent) indexArtifact(ref artifacts.Ref) {
	if !artifacts.ValidID(ref.ID) {
		return
	}
	a.artifactMu.Lock()
	current, exists := a.artifactRefs[ref.ID]
	if !exists {
		a.artifactOrder = append(a.artifactOrder, ref.ID)
	}
	if !exists || artifactKindPriority(ref.Kind) > artifactKindPriority(current.Kind) {
		a.artifactRefs[ref.ID] = ref
	}
	a.artifactMu.Unlock()
}

// listArtifactPage copies only the requested refs in first-reference order.
// The total and page share a read lock so discovery/upgrades cannot split them.
func (a *Agent) listArtifactPage(offset, limit int) ([]artifacts.Ref, int) {
	a.artifactMu.RLock()
	defer a.artifactMu.RUnlock()
	total := len(a.artifactOrder)
	if offset < 1 || offset > total || limit <= 0 {
		return nil, total
	}
	start := offset - 1
	end := start + min(limit, total-start)
	refs := make([]artifacts.Ref, 0, end-start)
	for _, id := range a.artifactOrder[start:end] {
		refs = append(refs, a.artifactRefs[id])
	}
	return refs, total
}

func artifactKindPriority(kind artifacts.Kind) int {
	switch kind {
	case artifacts.KindText:
		return 3
	case artifacts.KindImage:
		return 2
	case artifacts.KindBinary:
		return 1
	default:
		return 0
	}
}

func (a *Agent) lookupArtifact(id string) (artifacts.Ref, bool) {
	a.artifactMu.RLock()
	ref, ok := a.artifactRefs[id]
	a.artifactMu.RUnlock()
	return ref, ok
}

// executeToolsParallel executes multiple tool calls concurrently and returns results in order.
// If context is cancelled, all running tools are notified via their context.
func (a *Agent) executeToolsParallel(ctx context.Context, toolCalls []messages.ChatMessageToolCall, handles []resolvedTool, cb *AgentCallbacks, inline int) (results []messages.ChatMessage, retErr error) {
	if len(toolCalls) == 0 {
		return nil, nil
	}
	results = make([]messages.ChatMessage, len(toolCalls))
	// OnToolStart has already announced every call in toolCalls; ensure every
	// call that did not execute or settle on denial still fires OnToolEnd when
	// the batch aborts (e.g. ApproveToolCalls error or cancellation).
	settled := make([]atomic.Bool, len(toolCalls))
	defer func() {
		if retErr == nil || cb == nil || cb.OnToolEnd == nil {
			return
		}
		for i, tc := range toolCalls {
			if !settled[i].Load() {
				cb.OnToolEnd(tc, "", 0, retErr)
			}
		}
	}()
	// execute indexes handles by call, so a batch resolved for other calls
	// is refused here instead of panicking in a worker.
	if len(handles) != len(toolCalls) {
		return results, fmt.Errorf("execute tool calls: %d handles resolved for %d calls", len(handles), len(toolCalls))
	}

	// Determine which tools are approved
	approved := make([]bool, len(toolCalls))
	for i := range approved {
		approved[i] = true
	}
	if cb != nil && cb.ApproveToolCalls != nil {
		var err error
		approved, err = cb.ApproveToolCalls(ctx, toolCalls)
		if err != nil {
			return results, fmt.Errorf("approve tool calls: %w", err)
		}
		if len(approved) != len(toolCalls) {
			return results, fmt.Errorf("%w: got %d decisions for %d calls", ErrInvalidToolApproval, len(approved), len(toolCalls))
		}
	}

	if err := ctx.Err(); err != nil {
		return results, err
	}

	// Fill in denied results immediately
	var approvedIndices []int
	for i, tc := range toolCalls {
		if !approved[i] {
			results[i] = messages.ChatMessage{
				Role:       messages.MessageRoleTool,
				Content:    ToolDeniedContent,
				ToolCallID: tc.ID,
				ToolName:   tc.Name,
			}
			setDisplayID(&results[i], tc.DisplayID)
			settled[i].Store(true)
			if cb != nil && cb.OnToolEnd != nil {
				cb.OnToolEnd(tc, results[i].Content, 0, nil)
			}
		} else {
			approvedIndices = append(approvedIndices, i)
		}
	}

	execute := func(ctx context.Context, idx int) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		// executeTool always invokes OnToolEnd once it runs, even on artifact error.
		settled[idx].Store(true)
		result, err := a.executeTool(ctx, toolCalls[idx], handles[idx], cb, inline)
		if err == nil {
			results[idx] = result
		}
		return err
	}

	// A single worker executes in request order, preserving dependencies
	// between calls without launching competing goroutines.
	parallelism := a.effectiveParallelism(len(approvedIndices))
	if parallelism == 1 {
		for _, idx := range approvedIndices {
			if err := execute(ctx, idx); err != nil {
				return results, err
			}
		}
		return results, nil
	}

	// Queue positions, not goroutines. The batch already owns the calls,
	// handles and ordered result slots; only active workers need stacks. With
	// no limit there is a worker per approved call, so every call starts at once.
	g, ctx := errgroup.WithContext(ctx)
	var next atomic.Int64
	for range parallelism {
		g.Go(func() error {
			for {
				i := int(next.Add(1)) - 1
				if i >= len(approvedIndices) {
					return nil
				}
				if err := execute(ctx, approvedIndices[i]); err != nil {
					return err
				}
			}
		})
	}

	if err := g.Wait(); err != nil {
		return results, err // Return partial results + error
	}
	return results, nil
}

// effectiveParallelism returns the concurrency limit based on config and number of tools.
func (a *Agent) effectiveParallelism(n int) int {
	if a.config.MaxParallelTools <= 0 || a.config.MaxParallelTools > n {
		return n
	}
	return a.config.MaxParallelTools
}

// completeAbortedToolBatch fills the holes an aborted parallel batch left
// behind. Results from tools that finished (including denial stubs) are kept
// verbatim — their side effects are real — and every unanswered call gets an
// interrupted stub so the assistant message's tool calls all stay answered.
func completeAbortedToolBatch(calls []messages.ChatMessageToolCall, results []messages.ChatMessage) []messages.ChatMessage {
	completed := make([]messages.ChatMessage, len(calls))
	for i, tc := range calls {
		if i < len(results) && results[i].Role == messages.MessageRoleTool {
			completed[i] = results[i]
			continue
		}
		stub := messages.ChatMessage{
			Role:       messages.MessageRoleTool,
			Content:    ToolInterruptedContent,
			ToolCallID: tc.ID,
			ToolName:   tc.Name,
		}
		setDisplayID(&stub, tc.DisplayID)
		stub.SetToolSucceeded(false)
		completed[i] = stub
	}
	return completed
}

// allDenied reports whether every message in toolMsgs is a denial stub.
func allDenied(toolMsgs []messages.ChatMessage) bool {
	if len(toolMsgs) == 0 {
		return false
	}
	for _, m := range toolMsgs {
		if m.Content != ToolDeniedContent {
			return false
		}
	}
	return true
}

// StripDeniedExchanges removes tool-denial pairs from a message slice so they
// don't pollute persisted history. It drops the "Tool call denied by user."
// tool-result messages and strips the matching tool_calls from the assistant
// messages that proposed them. An assistant message left with no content and
// no remaining tool_calls becomes an internal usage record, preserving reported
// counts (or their absence) without retaining any provider replay state.
func StripDeniedExchanges(msgs []messages.ChatMessage) []messages.ChatMessage {
	// Provider IDs may repeat in later batches. New transcripts identify the
	// exact call/result pair; old transcripts retain provider-ID matching.
	key := func(displayID, providerID string) string {
		if displayID != "" {
			return "display:" + displayID
		}
		return "provider:" + providerID
	}
	deniedIDs := map[string]bool{}
	for _, m := range msgs {
		if m.Role == messages.MessageRoleTool && m.Content == ToolDeniedContent {
			deniedIDs[key(m.DisplayID(), m.ToolCallID)] = true
		}
	}
	if len(deniedIDs) == 0 {
		return msgs
	}

	out := make([]messages.ChatMessage, 0, len(msgs))
	for _, m := range msgs {
		if m.Role == messages.MessageRoleTool && deniedIDs[key(m.DisplayID(), m.ToolCallID)] {
			continue
		}
		if m.Role == messages.MessageRoleAssistant && len(m.ToolCalls) > 0 {
			remaining := make([]messages.ChatMessageToolCall, 0, len(m.ToolCalls))
			for _, tc := range m.ToolCalls {
				if !deniedIDs[key(tc.DisplayID, tc.ID)] {
					remaining = append(remaining, tc)
				}
			}
			m.ToolCalls = remaining
			if len(remaining) == 0 && m.ModelText() == "" {
				m = m.UsageRecord()
			}
		}
		out = append(out, m)
	}
	return out
}
