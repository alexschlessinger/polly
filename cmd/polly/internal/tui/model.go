package tui

import (
	"context"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/engine"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/turnui"
	"image"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/alexschlessinger/pollytool/artifacts"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/editor"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/markdown"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/style"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/termimg"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/turnfmt"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/typewriter"
	"github.com/alexschlessinger/pollytool/messages"
	"github.com/alexschlessinger/pollytool/swarm"
	ui "github.com/metaspartan/gotui/v5"
)

// transcriptEntry is one transcript block: its rendered text and the explicit
// local image references it carries (nil when none), kept in one value so the
// two cannot drift apart.
type transcriptEntry struct {
	text         string
	images       []style.Image
	contextFiles []messages.ContentPart
	assistant    bool   // semantic provenance survives Markdown materialization
	displayID    string // host identity, when supplied by saved or observed messages
	activityTurn uint64 // owning display turn for activity, independent of prompt echo position
	// Completed assistant Markdown is materialized on the next visible paint.
	markdown string
	// markdownSource survives materialization so pane resizing can reflow
	// tables; it is kept only for a rendering that has one.
	markdownSource string
	markdownWidth  int
	codeCache      *markdown.CodeCache
	// promptLines is how many lines of an echoed prompt are the user's own
	// words, before any attachment or file rows. promptTurn marks the
	// prompt that started a display turn, by the turn's number. trailer,
	// once that turn settles, is what the prompt's last text row carries at
	// its right edge: how long the turn took and, when it did not finish,
	// how it ended.
	promptLines  int
	promptTurn   uint64
	trailer      *turnDockState
	trailerCache *promptTrailerCache
}

// replModel holds the state for one TUI session tab.
//
// Concurrency and ownership boundaries:
//
//   - mu guards all cross-goroutine state embedded below (replTranscriptState,
//     replStreamState, replTurnState, replActivityState, replApprovalState) as
//     well as cross-goroutine reads of composer fields during session handoff.
//     Turn goroutines, tool approval/ask goroutines, child-session observers,
//     and the event loop all acquire mu before reading or mutating these fields.
//   - replComposerState and replViewState are mutated exclusively on the TUI
//     event loop (replViewState is never mutated by turn goroutines;
//     replComposerState fields such as ed/queue/pasting/attachments are still
//     read/updated under mu when synchronizing tabs).
//   - notificationMu is an independent short lock guarding notices so painting
//     one tab never blocks on another tab's transcript mutations.
type replModel struct {
	mu sync.Mutex

	// Cross-goroutine state (all reads and writes must hold mu).
	replTranscriptState
	replStreamState
	replTurnState
	replActivityState
	replApprovalState

	// Event-loop-owned UI state (mutated only on the TUI event loop).
	replComposerState
	replViewState

	// Notifications and hidden-tab signals have their own short lock so painting
	// one tab never waits for another tab's transcript mutations.
	notificationMu sync.Mutex
	notices        []string
	// signals are what happened on this tab while it was hidden — a turn
	// settling, a tool call needing approval — for the event loop to relay
	// into the visible transcript as notice lines named after the tab.
	// Showing the tab drops them: the user now sees the tab itself.
	signals []tabSignal
}

// replTranscriptState holds the session transcript, hydration continuation,
// visual wrap cache, media/artifact metadata, workspace/plan snapshots, and
// scrollback anchoring. Guarded by replModel.mu (turn goroutines adjust
// transcript blocks and scroll anchoring via mutateAnchored).
type replTranscriptState struct {
	toolBaseDir    string // the inspected conversation's own execution root
	affordances    affordanceState
	displayCatalog displayCatalog

	workspaceChanges *turnui.FileChanges

	planProgress *engine.PlanProgress

	// transcript is the accumulated content rendered into the upper pane.
	// Each entry is a logical "block" (user prompt, assistant turn, notice,
	// tool line) whose text may contain inline style markup; entries are
	// joined with "\n" at render time. Grown only by appendTranscriptEntry,
	// shrunk only by deleteTranscriptEntry, reset only by clearDisplay,
	// rewritten in place only by setTranscriptText/setTranscriptEntry/
	// setTranscriptImages — so every mutation invalidates the visual cache.
	// A direct write outside those owners is a bug.
	transcript []transcriptEntry
	// activityTurn advances only when a live or replayed turn starts, not
	// when queued input is echoed. Unlike turnID's callback generation, it
	// survives settlement and is also carried by copied history displays.
	activityTurn uint64
	activityHold collapsedActivityHold
	// pendingPrompt is the echoed prompt of the turn about to start, as a
	// transcript index plus one; zero when a turn starts without one.
	pendingPrompt  int
	userPromptSeen bool
	hydrating      bool   // hydrateHistory in progress: its records take the default level at the end
	assignment     string // latest genuine prompt whose turn has started
	showCommentary bool   // read-only agent inspection, not the main chat
	// Saved-display continuation excludes the trailing display-only completion
	// or incomplete notice, so a live observer can append without replaying history.
	historyContinuation   *historyHydrator
	historyContinuationAt int
	// displayCleared records that /clear or Ctrl+L emptied the transcript, so
	// it no longer projects the session's saved history: a child view must
	// not be cached as that history's display until it is rebuilt from it.
	displayCleared         bool
	imageBaseDir           string
	nativeImages           bool
	imageCellWidth         int
	imageCellHeight        int
	imageTranscriptEntries map[int]struct{}
	imageToolDisclosureIDs map[int64]struct{}
	lastImageRefresh       time.Time
	artifactStore          artifacts.Store
	artifactOrigins        map[string]artifactOrigin

	visual transcriptVisualCache

	// Scrollback. When followBottom is true, the render trims to the most
	// recent lines that fit. When false, scrollAnchor names the absolute
	// transcript-line index of the top visible row.
	followBottom bool
	scrollAnchor int
}

// replStreamState holds the in-flight assistant Markdown streaming buffer,
// typewriter progress, and caret pulse state. Guarded by replModel.mu.
type replStreamState struct {
	// currentAssistant points at the entry that the agent is currently
	// streaming into, or -1 when no streaming entry exists.
	currentAssistant int

	// streamRaw accumulates the in-flight assistant message's raw markdown;
	// streamShown is how many of its bytes are currently rendered. The visible
	// prefix renders at most once per frame, reusing code highlighting, while unclosed inline
	// markup near the tail is held back (safeVisibleLen) so text lands on
	// screen already styled instead of visibly transforming.
	streamRaw               strings.Builder
	streamShown             int
	streamMD                markdown.StreamState
	streamFrozenRenderedLen int
	streamTypewriter        typewriter.Assistant
	streamCodeCache         *markdown.CodeCache
	markdownPending         bool
	markdownPendingFrom     int
	markdownWidth           int

	// streamCursorFrame is the styled caret currently appended to the
	// streaming assistant block ("" when hidden). Tracked like the breathing
	// tool arrows so a pulse flip invalidates the visual cache.
	streamCursorFrame string
}

// replTurnState holds active turn lifecycle, status, retry, usage/cost,
// turn dock/trailers, draft recovery, and background-tab signals.
// Guarded by replModel.mu.
type replTurnState struct {
	busy      bool
	canceling bool
	turnID    int64

	state       turnfmt.State
	retry       turnfmt.RetryStatus
	toolName    string
	turnStarted time.Time
	// turnStep numbers the model response in progress within the turn, from
	// zero; turnSteps counts the responses begun. The thought segments and
	// tool rows a response produces carry its number and, when the turn's
	// clock is known, turnStepAt: how long after the prompt it began.
	// Activity lines lay a turn out step by step in that order.
	turnStep      int
	turnSteps     int
	turnStepAt    time.Duration
	turnStepKnown bool
	lastIn        int
	lastOut       int
	// lastEstimated marks token counts that include an estimate for a
	// response still streaming; lastCost is the turn's cost when known.
	lastEstimated  bool
	lastCost       turnfmt.Cost
	lastThroughput turnfmt.Throughput
	lastElapsed    time.Duration
	lastOutcome    turnfmt.Outcome
	completion     *turnfmt.Completion
	turnAgg        *turnfmt.Aggregate

	turnDock     turnDockState
	turnTrailers transcriptRegistry[*turnTrailerRecord]
	// settledDock is the latest settled turn's dock, kept after it has been
	// handed to its activity line or trailer row, for /context.
	settledDock turnDockState

	status sessionStatus
	quiet  bool
	// hidden is set while this model's tab is off screen. Streamed text is
	// then kept raw and rendered when the tab shows again, since markdown
	// rendering per chunk only serves a visible transcript.
	hidden bool

	// runningTools counts tool calls currently in flight this turn. A parallel
	// batch starts several at once; the turn state returns to "waiting" only
	// when the last finishes, so quiet-mode/title activity stays accurate.
	runningTools int

	// Failed/canceled input is restored to the composer. When submitted again
	// unchanged, restoreDraftNext reuses its already-persisted user message;
	// edited drafts are ordinary new turns.
	currentPrompt       string
	currentTurn         managedTurnInput
	currentPersistence  *turnPersistenceAck
	restoredDraft       *managedTurnInput
	restoredPersistence *turnPersistenceAck
	restoreDraftNext    bool
	turnHasOutput       bool
	outcomeLabeled      bool

	// unseenOutcome is how the turn that settled while the tab was hidden
	// ended, kept for the status-row badge until the tab is shown.
	unseenOutcome turnfmt.Outcome
}

// replActivityState holds live tool calls, tool/reasoning disclosures, fold
// overrides, and swarm activity projections. Guarded by replModel.mu.
type replActivityState struct {
	// activeTools tracks tool calls currently executing, each pinned to its row
	// inside the current disclosure. While expanded, render() rewrites those
	// rows with a breathing arrow and live elapsed time. Parallel calls finish
	// out of order, so each is matched back to its row by call ID.
	activeTools []activeTool
	// activeToolsPhase is the arrow-pulse phase of the last refreshActiveTools
	// repaint; -1 forces a repaint on the first tick of a new batch.
	activeToolsPhase int
	// depth is the view's bulk state, collapsed or expanded: what Ctrl-O last
	// set, and what a chunk nobody folded or opened by hand follows. Per
	// view, not persisted.
	depth disclosureDepth
	// chunkFolds are the chunks folded or opened by hand since the last
	// Ctrl-O, by chunk key. Per view, not persisted.
	chunkFolds map[string]bool
	// followThoughts is set while the reader follows the running turn's
	// thinking: each thought the turn starts opens with its text showing.
	followThoughts bool
	// Tool activity is a semantic record from its first call. Which of its
	// rows show is the fold of the chunk each belongs to.
	toolDisclosures       transcriptRegistry[*toolDisclosureRecord]
	turnToolDisclosureID  int64
	turnToolDisclosureIDs []int64 // every disclosure opened this turn

	// Reasoning disclosures are semantic per-turn records rather than free-form
	// transcript strings. The UI retains only a bounded tail; successful turns
	// already persist their complete provider reasoning on ChatMessage and
	// hydrate it back into a fresh bounded record after restart.
	reasoningRecords     transcriptRegistry[*reasoningRecord]
	reasoningOrder       []int64 // creation order, newest last
	dirtyReasoningIDs    map[int64]struct{}
	reasoningSweepAll    bool
	turnReasoningID      int64
	turnReasoningIDs     []int64 // every reasoning record opened this turn
	thinkingSegmentOpen  bool
	thinkingSegmentBreak bool // tools/new responses separate text; clock pauses alone do not
	thinkingSegmentStart time.Time
	reasoningWidth       int // last renderer width; avoids terminal access from provider callbacks

	// swarmParent is the identity the swarm snapshot's decisions are read
	// for; empty in views that never learn it.
	swarmParent     string
	swarmActivities map[string]swarm.LiveActivity
	// unshownCallIDs are the calls stored history holds before the resumed
	// window; members they launched stay out of the transcript.
	unshownCallIDs map[string]bool
	// settledAgentsShown lists the workflows whose settled members are
	// expanded under their heading; the default folds them into a count.
	settledAgentsShown map[string]bool
}

// replApprovalState holds pending tool-approval batches queued by in-flight
// turns. Guarded by replModel.mu.
type replApprovalState struct {
	approval        *approvalState
	approvalQueue   []*approvalState
	approvalsClosed bool
}

// replComposerState holds interactive composer input, prompt history, queued
// submissions, paste buffering, attachments, and @-reference completion.
// Mutated on the TUI event loop (accesses coordinate with replModel.mu where
// tab handoff or draft restoration reads composer state).
type replComposerState struct {
	ed        editor.Line
	hist      editor.History
	cancelKey string // pending keyboard cancellation confirmation, never persisted
	pasting   bool   // inside a bracketed paste; runes go in verbatim
	// pasteBuf accumulates one bracketed paste so its complete text can be
	// inspected (drag-dropped image paths become attachments) before anything
	// reaches the editor.
	pasteBuf []rune

	// queue holds inputs submitted while a turn is in flight (the prompt stays
	// editable during a turn). Commands remain text-only; prompts carry the
	// exact prepared message accepted from the composer.
	queue []queuedREPLInput

	// attachments maps "[image #N]" composer tokens to validated local images
	// or durable image artifacts for this session. Tokens resolve once when the
	// composer accepts a prompt; queues and restored drafts retain prepared references.
	attachments          map[int]composerAttachment
	ambiguousAttachments map[int]bool
	attachmentSeq        int
	// clipboardCapture serializes Ctrl+V: one platform clipboard read may be
	// in flight at a time.
	clipboardCapture      bool
	referencePasting      bool
	referencePasteSeq     uint64
	referenceFilesAt      time.Time
	referencePreparing    bool
	referenceSnapshots    map[string]messages.ContentPart
	referencesPopup       *referenceCompletion
	referenceDismissed    string
	referenceFiles        []string
	referenceFilesLoading bool
	referenceFilesLoaded  bool
}

// replViewState holds event-loop-only frame geometry, hit-testing placements,
// pointer hover hints, terminal focus tracking, masthead state, and the last
// painted approval snapshot. Never mutated by turn goroutines.
type replViewState struct {
	// imagePlacements is the last rendered frame's native thumbnail geometry,
	// in absolute screen cells, kept for mouse-click hit-testing.
	imagePlacements         []termimg.Placement
	referenceFilePlacements []referenceFilePlacement
	// disclosurePlacements is the last rendered frame's chunk headers, in
	// absolute screen cells, for mouse hit-testing.
	disclosurePlacements [turnfmt.ActivityKindCount][]disclosurePlacement
	toolOutputLinks      []toolOutputLink
	inlineKeyboardAction string
	agentLinkPlacements  []agentLink

	parentLink   image.Rectangle
	todoLink     image.Rectangle
	dividerCache dividerRowCache
	// masthead heads the transcript flow in root sessions; see mastheadBlock.
	masthead mastheadState
	// hoverHint names the wordless target under the pointer in the status
	// row's idle slot; the frame that paints the status row sets it.
	hoverHint string

	// focusKnown/focused mirror the terminal's focus reports (tcell
	// EnableFocus). Desktop notifications fire only when the terminal has
	// explicitly said the user is elsewhere; with no reports they stay silent.
	focusKnown bool
	focused    bool

	// Inline answers belong to the request and batch index shown by the last
	// input frame, which may differ after a concurrent cancellation.
	paintedApproval      *approvalState
	paintedApprovalIndex int

	// Event-loop-owned modal dialog state (turn goroutines enqueue dialogs via
	// postUI rather than mutating these directly).
	modal *replModal
	// pendingModal waits for the open modal to close: the review of a model's
	// sandbox proposal, which a turn waits on and must not be lost.
	pendingModal *replModal
}

type transcriptVisualBlock struct {
	key               string
	firstEntry        int // index in m.transcript, or -1 for masthead
	lastEntry         int // exclusive end index in m.transcript, or -1 for masthead
	text              string
	cells             []ui.Cell
	followed          bool
	startRow          int
	rowCount          int // display row count (exact len(rows) when fresh; estimate when stale)
	rows              [][]ui.Cell
	lineStarts        []int // logical-line offsets from the same wrap pass as rows
	images            []style.Image
	baseImages        []style.Image
	imageSpans        []transcriptImageSpan
	reasoningIDs      []int64
	toolDisclosureIDs []int64
	turnTrailerID     int64
	activityTurn      uint64
	chunks            []chunkMark
	currentActivity   bool
	activityShift     int
	activityFields    []turnfmt.DockPlacement // chunk headers, in display rows
	activityLabels    []turnfmt.DockPlacement // label paint bounds, independent of hitboxes

	agentLinks      []agentLink
	toolOutputLinks []toolOutputLink

	renderedWidth     int
	renderedEpoch     uint64
	renderedDepth     disclosureDepth
	renderedNative    bool
	renderedCellW     int
	renderedCellH     int
	renderedLayoutGen uint64
	dirty             bool

	// Incremental wrap state for the live streaming assistant block.
	streamFrozenPrefix string
	streamFrozenRows   int
	streamFrozenLines  int
}

// isActivity reports whether the block owns a thought or tool record.
func (b *transcriptVisualBlock) isActivity() bool {
	return len(b.reasoningIDs)+len(b.toolDisclosureIDs) > 0
}

// rowHeight returns the block's height in display rows.
func (b *transcriptVisualBlock) rowHeight() int {
	if b.rowCount > 0 {
		return b.rowCount
	}
	return len(b.rows)
}

// isFresh reports whether the block's rendered rows match the target layout
// geometry, style epoch, disclosure depth, and layout generation.
func (b *transcriptVisualBlock) isFresh(width int, epoch uint64, depth disclosureDepth, native bool, cellW, cellH int, layoutGen uint64) bool {
	if b.dirty || b.renderedWidth != width || b.renderedEpoch != epoch ||
		b.renderedNative != native || b.renderedCellW != cellW || b.renderedCellH != cellH {
		return false
	}
	if b.isActivity() && (b.renderedDepth != depth || b.renderedLayoutGen != layoutGen) {
		return false
	}
	return true
}

// reasoningRecord is the display projection of one user turn's provider
// reasoning. tail is intentionally bounded; the durable ChatMessage remains
// the authoritative complete copy for successful turns.
type reasoningRecord struct {
	transcriptAnchor
	sectionKey     string
	tail           []rune
	tailPrefix     string // fenced-block context for a truncated Markdown tail
	tailVersion    uint64
	previewVersion uint64
	previewWidth   int
	previewActive  bool
	previewLines   []string
	previewCode    *markdown.CodeCache
	dirty          bool
	// tailCut says the retained text itself lost its beginning to the
	// tail bound.
	tailCut  bool
	active   bool
	complete bool
	unsaved  bool
	elapsed  time.Duration
	// segments splits the tail by the model response that produced each
	// part, in order; none means the whole tail is one step's. The preview
	// renders each on its own, and previewSegments counts the rows each
	// contributed to previewLines.
	segments        []reasoningSegment
	previewSegments []int
}

// reasoningSegment is the part of a thought one model response produced:
// the tail from start to the next segment's start, the response's step
// number within its turn, and, when known, how long after the prompt the
// response began.
type reasoningSegment struct {
	elapsed time.Duration // thinking time of this response alone
	step    int
	start   int
	at      time.Duration
	known   bool
	// open shows the part's retained text under its row. Only a click on
	// that row sets it, or the reader following a running turn's thinking;
	// no fold and no Ctrl-O press changes it.
	open bool
}

// disclosurePlacement is the last rendered header-row geometry for one
// disclosure. Like native image placements, it is viewport-aware and exists
// only for mouse hit-testing.
type disclosurePlacement struct {
	// key names the chunk whose header this is.
	key string
	// recordIDs and thoughtIDs are the tool and reasoning records of the
	// line the chunk belongs to, for re-anchoring a held viewport.
	recordIDs  []int64
	thoughtIDs []int64
	X, Y       int
	Cols       int
}

type statusSessionPlacement struct {
	X, Cols int
}

func (p statusSessionPlacement) rect(terminalHeight int) image.Rectangle {
	if p.Cols <= 0 || terminalHeight <= 0 {
		return image.Rectangle{}
	}
	return image.Rect(p.X, terminalHeight-1, p.X+p.Cols, terminalHeight)
}

func (p statusSessionPlacement) hit(x, y, terminalHeight int) bool {
	return image.Pt(x, y).In(p.rect(terminalHeight))
}

type toolDisclosureRow struct {
	sectionKey       string
	callID           string
	displayID        string
	toolName         string
	arguments        string // original call JSON; detail only, never the fitted preview
	agent            *agentActivity
	label            string
	line             string
	inline           *inlineToolLine
	bash             *turnfmt.BashSummary
	batchStart       bool   // first call of one explicit live tool request batch
	runtimeOnly      bool   // inspector fallback without a transcript proposal
	testCommand      bool   // conservative classification of the original, unfitted command
	imageSource      string // original view_image source, before an inspection receipt exists
	file             *inlineFileSummary
	recall           *inlineRecallSummary
	inspectionImages []style.Image
	settled          bool
	output           *inlineToolOutput
	outputExpanded   bool
	outputLoading    bool
	// pres is what the row shows about its result; changeText is the
	// canonical change block rendered under the row.
	pres       turnui.ToolPresentation
	changeText string
	// step is the model response within the turn that made the call, and
	// stepAt, when known, how long after the prompt that response began.
	step      int
	stepAt    time.Duration
	stepKnown bool
}

type toolDisclosureRecord struct {
	transcriptAnchor
	rows []toolDisclosureRow
	// displayRows snapshots the ordinary rows with the canonical transcript
	// update, so width projection cannot observe a half-applied mutation.
	displayRows []toolDisclosureRow
	complete    bool
}

type approvalState struct {
	ctx       context.Context
	requester string
	calls     []messages.ChatMessageToolCall
	index     int
	out       []bool
	reply     chan []bool
	// waiting is when the call at index began to wait for its answer, and
	// hosted how many of the calls the terminal's host has been asked about
	// too (see repl_pane_approve.go).
	waiting time.Time
	hosted  int
}

func newReplModel() *replModel {
	baseDir, _ := os.Getwd()
	m := &replModel{
		replTranscriptState: replTranscriptState{
			imageBaseDir: baseDir,
			toolBaseDir:  baseDir,
			followBottom: true,
		},
		replStreamState: replStreamState{
			currentAssistant: -1,
		},
		replTurnState: replTurnState{
			state: turnfmt.StateIdle,
		},
		replActivityState: replActivityState{
			reasoningWidth:   80,
			activeToolsPhase: -1,
		},
	}
	return m
}
