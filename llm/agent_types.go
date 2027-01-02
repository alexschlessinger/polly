package llm

import (
	"context"
	"errors"
	"io"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/alexschlessinger/pollytool/artifacts"
	"github.com/alexschlessinger/pollytool/llm/internal/recall"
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

// IsIterationLimit reports whether every cause of err is ErrMaxIterations.
// A concurrent persistence or provider failure must remain a failure, even
// when the agent also exhausted its iteration allowance.
func IsIterationLimit(err error) bool {
	if err == ErrMaxIterations {
		return true
	}
	if multi, ok := err.(interface{ Unwrap() []error }); ok {
		children := multi.Unwrap()
		if len(children) == 0 {
			return false
		}
		for _, child := range children {
			if !IsIterationLimit(child) {
				return false
			}
		}
		return true
	}
	if wrapped, ok := err.(interface{ Unwrap() error }); ok {
		return IsIterationLimit(wrapped.Unwrap())
	}
	return false
}

// ErrInvalidToolApproval means the host returned a different number of approval
// decisions than requested. No tool in the batch is executed.
var ErrInvalidToolApproval = errors.New("invalid tool approval decisions")

// Agent handles the agentic loop without owning session state.
// It executes completions with automatic tool call handling.
type Agent struct {
	client        LLM
	selected      atomic.Pointer[MultiPass]
	tools         *tools.ToolRegistry
	sourceTools   *tools.ToolRegistry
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
	limits       routeLimits
	sharedLimits *routeLimits

	// noted holds the preparation notes already reported, keyed by model and
	// message, for every run of the agent: a model that drops the same
	// parameter on each request says so once, not on every iteration and turn.
	notedMu sync.Mutex
	noted   map[string]bool

	// replay memoizes provider wire conversions across turns of this agent so
	// multi-turn sessions at large active contexts reuse prefix encodings.
	replay *ReplayCache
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

// Names of the private built-ins NewAgent installs; see AgentConfig.Builtins.
const (
	BuiltinListArtifacts   = recall.ListArtifacts
	BuiltinReadArtifact    = recall.ReadArtifact
	BuiltinReadTranscript  = recall.ReadTranscript
	BuiltinRestoreArtifact = recall.RestoreArtifact
)

// BuiltinToolNames is the catalog of tools NewAgent can register privately
// on an agent. Recall built-ins are present whatever the caller's registry
// allows; restore_artifact is a mutation subject to tool selections and skill
// policies. AgentConfig.BuiltinTools narrows the catalog to one configuration.
// view_image is not among them: it belongs to the registry's tool setup and is
// visible through its own built-in marker.
func BuiltinToolNames() []string {
	return []string{BuiltinListArtifacts, BuiltinReadArtifact, BuiltinReadTranscript, BuiltinRestoreArtifact}
}

// readOnlyBuiltinNames returns the non-mutating private recall built-ins
// (omitting restore_artifact). Hosts that do not want artifact restoration
// writing files on the host pass this as AgentConfig.Builtins.
func readOnlyBuiltinNames() []string {
	return []string{BuiltinListArtifacts, BuiltinReadArtifact, BuiltinReadTranscript}
}

// BuiltinTools lists the built-ins NewAgent installs for this configuration,
// in BuiltinToolNames order: the catalog narrowed by Builtins, without the
// artifact tools when ArtifactStore is nil, and nothing under DisableTools.
// Selection validators pass it where they would pass BuiltinToolNames, so a
// selection can only name a built-in the agent will have.
func (c AgentConfig) BuiltinTools() []string {
	if c.DisableTools {
		return nil
	}
	names := BuiltinToolNames()
	installed := make([]string, 0, len(names))
	for _, name := range names {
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
	// BeforeToolGroup prepares the next nonempty group of approved calls,
	// after earlier groups have finished. An exclusive call forms a group
	// of one. An error aborts this and later groups, preserving prior results.
	BeforeToolGroup func(context.Context, []messages.ChatMessageToolCall) error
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
