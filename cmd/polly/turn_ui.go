package main

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/style"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/turnfmt"
	"github.com/alexschlessinger/pollytool/llm"
	"github.com/alexschlessinger/pollytool/messages"
)

// attemptTurnUI is deliberately optional, not a no-op on turnUIBase. A
// non-nil abort callback opts the caller into replay after displayed output.
type attemptTurnUI interface {
	SupportsAttemptRecovery() bool
	ModelAttemptStarted(iteration, attempt int)
	ModelAttemptAborted(iteration, attempt int, err error)
}

type retryStatusUI interface {
	ModelRetry(llm.RetryEvent)
}

// TurnUI is the semantic output surface for a single assistant turn.
// Implementations are free to render these events however they want.
type TurnUI interface {
	Start()
	Stop()
	// ShowThinking reports one streamed reasoning chunk verbatim;
	// implementations accumulate for running totals or live excerpts.
	ShowThinking(chunk string)
	// ThinkingEnded stops the current reasoning clock, including when the next
	// phase's text is intentionally hidden. Later reasoning may resume it.
	ThinkingEnded()
	AppendAssistantText(content string)
	AppendToolStart(calls []messages.ChatMessageToolCall)
	// ApproveToolCalls asks for each call's approval. ctx ends a pending
	// request when the execution behind it ends; requester names the swarm
	// member asking, or is "" for this turn's own calls.
	ApproveToolCalls(ctx context.Context, requester string, calls []messages.ChatMessageToolCall) []bool
	AppendToolEnd(call messages.ChatMessageToolCall, result string, duration time.Duration, err error)
	// AppendToolResult surfaces the exact tool result the model saw, for
	// surfaces that inspect it.
	AppendToolResult(call messages.ChatMessageToolCall, result messages.ChatMessage)
	// AppendToolMedia surfaces exact typed image parts that entered the model's
	// tool result. It is separate from text/path discovery so UIs can pin a
	// trustworthy inspection receipt without exposing arbitrary tool output.
	AppendToolMedia(call messages.ChatMessageToolCall, images []style.Image)
	AppendWarning(text string)
	// AppendNotice reports something routine the turn did, such as a
	// compaction, that the user may want to know of but need not act on.
	AppendNotice(text string)
	// RecordTurnTokens reports the turn's peak input and total output so
	// far; estimated marks counts that include an estimate for a response
	// still streaming.
	RecordTurnTokens(in, out int, estimated bool)
	// RecordTurnCost reports the turn's cost in US dollars, when one is
	// known; estimated marks a cost derived from advertised rates rather
	// than billed by the provider.
	RecordTurnCost(usd float64, estimated bool)
	// RecordContextUsage reports the size of the turn's latest request, in
	// the provider's count unless estimated, and how the agent sized it.
	RecordContextUsage(used int, estimated bool, budget turnfmt.BudgetDetails)
	FinishTextTurn()
	CompleteTurn(turnfmt.Completion)
	// UserMessagePersistenceStarted and UserMessagePersistenceFinished bracket
	// the durable write of the user message, so a UI that projects history
	// concurrently can serialize against it.
	UserMessagePersistenceStarted()
	UserMessagePersistenceFinished(persisted bool)
	// TurnPersistenceAllowed reports whether the settled turn may still be
	// written to the session; a detached REPL turn vetoes the write.
	TurnPersistenceAllowed() bool
}

// approveToolCalls asks ui for approval unless the execution asking has
// already ended.
func approveToolCalls(ctx context.Context, ui TurnUI, requester string, calls []messages.ChatMessageToolCall) []bool {
	if ctx.Err() != nil {
		return denyToolCalls(calls)
	}
	return ui.ApproveToolCalls(ctx, requester, calls)
}

func denyToolCalls(calls []messages.ChatMessageToolCall) []bool {
	return make([]bool, len(calls))
}

func approveAllToolCalls(calls []messages.ChatMessageToolCall) []bool {
	approved := make([]bool, len(calls))
	for i := range approved {
		approved[i] = true
	}
	return approved
}

// turnUIBase is the no-op behaviour a TurnUI embeds for the events it has
// no use for: lifecycle brackets, TUI-only meters, and persistence gates
// that always allow.
type turnUIBase struct{}

func (turnUIBase) Start()                                                              {}
func (turnUIBase) Stop()                                                               {}
func (turnUIBase) ThinkingEnded()                                                      {}
func (turnUIBase) AppendToolResult(messages.ChatMessageToolCall, messages.ChatMessage) {}
func (turnUIBase) AppendNotice(string)                                                 {}
func (turnUIBase) RecordContextUsage(int, bool, turnfmt.BudgetDetails)                 {}
func (turnUIBase) RecordTurnCost(float64, bool)                                        {}
func (turnUIBase) FinishTextTurn()                                                     {}
func (turnUIBase) UserMessagePersistenceStarted()                                      {}
func (turnUIBase) UserMessagePersistenceFinished(bool)                                 {}
func (turnUIBase) TurnPersistenceAllowed() bool                                        { return true }

type aggregateTurnUI interface {
	SetTurnAggregate(*turnfmt.Aggregate)
}

type modelLabelTurnUI interface {
	SetTurnModel(model, speed string)
}

type writingTurnUI interface {
	ShowWriting()
}

func setTurnAggregate(ui TurnUI, agg *turnfmt.Aggregate) {
	if target, ok := ui.(aggregateTurnUI); ok {
		target.SetTurnAggregate(agg)
	}
}

func setTurnModel(ui TurnUI, model, speed string) {
	if target, ok := ui.(modelLabelTurnUI); ok {
		target.SetTurnModel(model, speed)
	}
}

func notifyAssistantWriting(ui TurnUI) {
	if target, ok := ui.(writingTurnUI); ok {
		target.ShowWriting()
	}
}

func turnModelSpeed(config *Config, state *conversationState, settings *Settings) string {
	ctx := replCommandContext{config: config, state: state}
	name, usable, _ := paidSpeed(&ctx, settings)
	if usable {
		return name
	}
	return ""
}

// lineTurnUI streams raw output or owns a terminal Markdown tail and footer,
// according to each stream's capabilities. It also serves fallback REPL turns.
type lineTurnUI struct {
	turnUIBase
	settledOutput bool
	// interactive marks a REPL turn: the answer streams as it arrives. Settled
	// output, one answer after the run, is for one-shot and piped runs only.
	interactive bool
	config      *Config
	writer      io.Writer
	errWriter   io.Writer
	approver    *toolApprover
	// input is the reader the REPL reads, set when stdin can answer a
	// prompt, as a review of /sandbox-init's proposals needs.
	input                    *bufio.Reader
	capabilities             outputCapabilities
	imageBaseDir             string
	markdownBuffer           strings.Builder
	bufferSeparator          bool
	needsSeparator           bool
	contentPrinted           bool
	endsWithNewline          bool
	finished                 bool
	toolMu                   sync.Mutex
	stderrTTY                bool
	stdoutTTY                bool
	activity                 *lineActivity
	stream                   *lineStream
	statusFrame              lineTerminalFrame
	sameTerminal             bool
	renderCancel, renderDone chan struct{}
	completed                bool
	attemptOutput            bool
	answerOpen               bool // answer text has gone out since the last tool call, discarded attempt or turn end
	size                     func(stdout bool) (columns, rows int)
	model                    string
	modelSpeed               string
	agg                      *turnfmt.Aggregate
	fx                       *lineTerminalFX
	// promptMu serializes approval prompts on the shared stdin reader; it is
	// always taken before toolMu, never while holding it. prompting and
	// pending are guarded by toolMu.
	promptMu  sync.Mutex
	prompting bool
	pending   bytes.Buffer
}

func newLineTurnUIWithCapabilities(config *Config, inputReader *bufio.Reader, capabilities outputCapabilities) *lineTurnUI {
	baseDir, _ := os.Getwd()
	ui := &lineTurnUI{
		config:       config,
		writer:       os.Stdout,
		errWriter:    os.Stderr,
		capabilities: capabilities,
		imageBaseDir: baseDir,
		stderrTTY:    terminalFD(int(os.Stderr.Fd())),
		stdoutTTY:    terminalFD(int(os.Stdout.Fd())),
	}
	// Two TTYs are one screen: /dev/tty and /dev/ttysNNN stat differently
	// yet paint the same terminal, so an inode comparison would split the
	// frame into two cursor owners that overwrite each other.
	ui.sameTerminal = ui.stdoutTTY && ui.stderrTTY
	// Only prompt for confirmation when stdin can actually answer. A piped
	// prompt or `< /dev/null` leaves the approval reader at EOF, which would
	// otherwise deny every tool call.
	if inputReader != nil && canPromptOnStdin() {
		ui.input = inputReader
		if config.Confirm {
			ui.approver = newToolApprover(inputReader)
		}
	}
	return ui
}

func (ui *lineTurnUI) SetTurnModel(model, speed string) {
	ui.toolMu.Lock()
	defer ui.toolMu.Unlock()
	ui.model, ui.modelSpeed = model, speed
	if ui.activity != nil {
		ui.activity.model, ui.activity.modelSpeed = model, speed
	}
}

func (ui *lineTurnUI) SetTurnAggregate(agg *turnfmt.Aggregate) {
	ui.toolMu.Lock()
	defer ui.toolMu.Unlock()
	ui.agg = agg
	if ui.activity != nil {
		ui.activity.agg = agg
	}
}

func (ui *lineTurnUI) Start() {
	ui.toolMu.Lock()
	defer ui.toolMu.Unlock()
	ui.writer, ui.errWriter = checkedLineWriter(ui.writer), checkedLineWriter(ui.errWriter)
	ui.markdownBuffer.Reset()
	ui.bufferSeparator = false
	ui.needsSeparator = false
	ui.contentPrinted = false
	ui.endsWithNewline = false
	ui.finished = false
	ui.completed = false
	ui.answerOpen = false
	ui.activity, ui.stream, ui.fx = nil, nil, nil
	ui.statusFrame = lineTerminalFrame{}
	if ui.capabilities.rendersLineANSI() && ui.stdoutTTY && ui.config.SchemaPath == "" {
		ui.stream = &lineStream{displayedImages: make(map[int]bool)}
	}
	ui.startActivityLocked()
	ui.startRendererLocked()
}

func (ui *lineTurnUI) Stop() {
	ui.toolMu.Lock()
	ui.clearActivityLocked()
	if !ui.finished && ui.config.SchemaPath == "" && ui.capabilities.rendersLineANSI() {
		ui.flushBufferedMarkdown()
	}
	if ui.config.SchemaPath == "" && (ui.stdoutTTY || ui.capabilities.rendersLineANSI()) && ui.contentPrinted && !ui.endsWithNewline {
		fmt.Fprintln(ui.writer)
		ui.endsWithNewline = true
	}
	ui.finishActivityLocked()
	ui.fx.shutdown()
	ui.fx = nil
	ui.completed = true
	ui.stopRendererLocked()
	done := ui.renderDone
	ui.toolMu.Unlock()
	if done != nil {
		<-done
	}
}

func (ui *lineTurnUI) ShowThinking(chunk string) {
	ui.toolMu.Lock()
	defer ui.toolMu.Unlock()
	if ui.completed {
		return
	}
	if chunk != "" {
		ui.attemptOutput = true
		ui.activityStateLocked(turnfmt.StateThinking, "")
	}
	ui.renderActivityLocked()
}

func (ui *lineTurnUI) ThinkingEnded() {
	ui.toolMu.Lock()
	defer ui.toolMu.Unlock()
	if ui.completed {
		return
	}
	if a := ui.activity; a != nil && a.state == turnfmt.StateThinking {
		ui.activityStateLocked(turnfmt.StateWaiting, "")
		ui.renderActivityLocked()
	}
}

func (ui *lineTurnUI) ShowWriting() {
	ui.toolMu.Lock()
	defer ui.toolMu.Unlock()
	if ui.completed {
		return
	}
	ui.attemptOutput = true
	ui.activityStateLocked(turnfmt.StateWriting, "")
	ui.renderActivityLocked()
}

func (ui *lineTurnUI) AppendAssistantText(content string) {
	ui.toolMu.Lock()
	defer ui.toolMu.Unlock()
	if ui.completed {
		return
	}
	if !ui.capabilities.rendersLineANSI() {
		ui.clearActivityLocked()
	}
	defer ui.renderActivityLocked()
	if content != "" && !ui.settledOutput {
		ui.attemptOutput = true
		ui.activityStateLocked(turnfmt.StateStreaming, "")
	}
	if ui.config.SchemaPath != "" {
		return
	}
	if content != "" {
		ui.answerOpen = true
	}
	if ui.capabilities.rendersLineANSI() {
		if content == "" {
			return
		}
		if ui.needsSeparator {
			ui.bufferSeparator = true
			ui.needsSeparator = false
		}
		ui.markdownBuffer.WriteString(content)
		return
	}
	if ui.needsSeparator {
		fmt.Fprintln(ui.writer)
		ui.endsWithNewline = true
		ui.needsSeparator = false
	}
	fmt.Fprint(ui.writer, content)
	if content != "" {
		ui.contentPrinted = true
		ui.endsWithNewline = strings.HasSuffix(content, "\n")
	}
}

// endAnswerLocked commits the answer text so far and asks for a separator
// before the next: the boundary between two messages of one turn. The line
// ends here on a terminal; piped output gets the separator's newline alone.
func (ui *lineTurnUI) endAnswerLocked() {
	ui.flushBufferedMarkdown()
	ui.needsSeparator = !ui.settledOutput
	if ui.contentPrinted && !ui.endsWithNewline && (ui.stdoutTTY || ui.capabilities.rendersLineANSI()) {
		fmt.Fprintln(ui.writer)
		ui.endsWithNewline = true
	}
	ui.answerOpen = false
}

func (ui *lineTurnUI) flushBufferedMarkdown() {
	if ui.prompting || !ui.capabilities.rendersLineANSI() || ui.markdownBuffer.Len() == 0 {
		return
	}
	if ui.stream != nil {
		ui.stream.flush(ui)
		return
	}
	if ui.bufferSeparator {
		fmt.Fprintln(ui.writer)
		ui.endsWithNewline = true
		ui.bufferSeparator = false
	}
	rendered := renderLineMarkdown(ui.markdownBuffer.String(), ui.imageBaseDir, ui.capabilities)
	ui.markdownBuffer.Reset()
	if len(rendered) == 0 {
		return
	}
	_, _ = ui.writer.Write(rendered)
	ui.contentPrinted = true
	ui.endsWithNewline = rendered[len(rendered)-1] == '\n'
}

func (ui *lineTurnUI) AppendToolStart(calls []messages.ChatMessageToolCall) {
	ui.toolMu.Lock()
	defer ui.toolMu.Unlock()
	if ui.completed {
		return
	}
	defer ui.renderActivityLocked()
	if ui.markdownBuffer.Len() > 0 || (ui.contentPrinted && (ui.stdoutTTY || ui.capabilities.rendersLineANSI())) {
		ui.clearActivityLocked()
		ui.flushBufferedMarkdown()
	}
	ui.needsSeparator = !ui.settledOutput
	ui.answerOpen = false
	if !ui.activityEnabled() {
		return
	}
	if ui.contentPrinted && (ui.stdoutTTY || ui.capabilities.rendersLineANSI()) {
		if !ui.endsWithNewline {
			fmt.Fprintln(ui.writer)
			ui.endsWithNewline = true
		}
		ui.contentPrinted = false
	}
	if len(calls) > 0 {
		ui.activityStateLocked(turnfmt.StateTool, calls[0].Name)
	}
	ui.activityToolsLocked("", calls)
}

func (ui *lineTurnUI) ApproveToolCalls(_ context.Context, _ string, calls []messages.ChatMessageToolCall) []bool {
	if ui.approver == nil {
		return approveAllToolCalls(calls)
	}
	promptMsg := "Approval needed"
	if len(calls) > 0 {
		promptMsg = "Approve " + toolLabel(calls[0])
	}
	var approved []bool
	ui.whilePrompting(promptMsg, func() { approved = ui.approver.approveToolCalls(calls) })
	return approved
}

// ReviewSandboxProposal reviews the model's proposal for /sandbox-init as
// text, reading the user's answers from the terminal the REPL reads. Where stdin
// cannot answer, the review closes and allows nothing.
func (ui *lineTurnUI) ReviewSandboxProposal(ctx context.Context, try *sandboxTry) sandboxReview {
	if !ui.interactive || ui.input == nil {
		return sandboxReview{outcome: sandboxReviewClosed, why: "stdin is not a terminal, so polly cannot ask the user"}
	}
	answers := &replCommandContext{
		ctx: ctx,
		reply: func(line string) error {
			_, err := fmt.Fprintln(ui.errWriter, line)
			return err
		},
		readInput: func(prompt string) (string, error) {
			if _, err := fmt.Fprint(ui.errWriter, prompt); err != nil {
				return "", err
			}
			return readFallbackLine(ctx, ui.input)
		},
	}
	var outcome string
	ui.whilePrompting("Review sandbox proposal", func() { outcome = reviewSandboxProposalLines(answers, try) })
	return sandboxReview{outcome: outcome}
}

// whilePrompting runs ask, which prompts on the terminal and reads stdin,
// with the activity cleared and every other write parked until it returns.
// Children forward approvals from inside the parent's tool goroutines, so
// the stdin read must not hold toolMu: siblings keep consuming their streams
// (and touching the stall watchdog) while the user decides. The prompting
// flag parks repaints and notices instead, so nothing lands on the prompt
// line; promptMu keeps concurrent prompts off the same reader.
func (ui *lineTurnUI) whilePrompting(promptMsg string, ask func()) {
	ui.promptMu.Lock()
	defer ui.promptMu.Unlock()
	ui.toolMu.Lock()
	ui.clearActivityLocked()
	ui.flushBufferedMarkdown()
	ui.fx.sync(ui.activity, true, promptMsg)
	ui.prompting = true
	ui.toolMu.Unlock()
	ask()
	ui.toolMu.Lock()
	defer ui.toolMu.Unlock()
	ui.prompting = false
	ui.flushBufferedMarkdown()
	if ui.pending.Len() > 0 {
		_, _ = ui.errWriter.Write(ui.pending.Bytes())
		ui.pending.Reset()
	}
	ui.renderActivityLocked()
}

func (ui *lineTurnUI) AppendToolEnd(call messages.ChatMessageToolCall, result string, duration time.Duration, err error) {
	ui.toolMu.Lock()
	defer ui.toolMu.Unlock()
	if ui.completed || !ui.activityEnabled() {
		return
	}
	ui.activityToolEndLocked("", "", call, result, duration, err)
	ui.renderActivityLocked()
}

func (ui *lineTurnUI) AppendToolMedia(_ messages.ChatMessageToolCall, images []style.Image) {
	if len(images) == 0 || ui.config.Quiet {
		return
	}
	ui.toolMu.Lock()
	defer ui.toolMu.Unlock()
	if ui.completed {
		return
	}
	if ui.interactive {
		ui.clearActivityLocked()
		ui.flushBufferedMarkdown()
	}
	defer ui.renderActivityLocked()
	if ui.activity != nil {
		ui.activity.images += len(images)
	}
	caps := ui.capabilities
	if ui.activity != nil {
		caps = ui.activity.imageCaps
	}
	for _, img := range images {
		ui.activityLineLocked("    " + style.ImageCaptionText(img))
		if !ui.interactive || !caps.rendersLineANSI() || !ui.stderrTTY {
			continue
		}
		if payload := lineImagePayload(img, caps, 4); len(payload) > 0 {
			_, _ = ui.statusWriterLocked().Write(payload)
		}
	}
}

func (ui *lineTurnUI) AppendWarning(text string) {
	ui.appendActivityLine("Warning: " + text)
}

func (ui *lineTurnUI) AppendNotice(text string) {
	ui.appendActivityLine(text)
}

// appendActivityLine prints a line about the turn on stderr in interactive
// mode, or folds it into the transient one-shot live status line.
func (ui *lineTurnUI) appendActivityLine(text string) {
	ui.toolMu.Lock()
	defer ui.toolMu.Unlock()
	if !ui.interactive {
		ui.activityLineLocked(text)
		return
	}
	ui.clearActivityLocked()
	defer ui.renderActivityLocked()
	ui.flushBufferedMarkdown()
	// Warnings and notices ride stderr so a captured stdout answer stays clean. Terminate
	// any unfinished stdout line first so a shared terminal doesn't glue the
	// warning onto the tail of the streamed answer.
	if ui.sameTerminal && ui.contentPrinted && !ui.endsWithNewline {
		fmt.Fprintln(ui.writer)
		ui.endsWithNewline = true
	}
	ui.activityLineLocked(text)
}

func (ui *lineTurnUI) RecordTurnTokens(in, out int, estimated bool) {
	ui.toolMu.Lock()
	defer ui.toolMu.Unlock()
	if ui.completed {
		return
	}
	if ui.activity != nil {
		ui.activity.in, ui.activity.out, ui.activity.estimated = in, out, estimated
	}
}

func (ui *lineTurnUI) RecordTurnCost(usd float64, estimated bool) {
	ui.toolMu.Lock()
	defer ui.toolMu.Unlock()
	if ui.completed {
		return
	}
	if ui.activity != nil {
		ui.activity.cost = turnfmt.Cost{USD: usd, Known: true, Estimated: estimated}
	}
}

func (ui *lineTurnUI) FinishTextTurn() {
	ui.toolMu.Lock()
	defer ui.toolMu.Unlock()
	ui.answerOpen = false
	ui.clearActivityLocked()
	ui.flushBufferedMarkdown()
	if ui.config.SchemaPath == "" && !ui.endsWithNewline {
		fmt.Fprintln(ui.writer)
		ui.endsWithNewline = true
	}
	ui.finished = true
}

func trimLeadingResponseNewlines(content string) string {
	return strings.TrimLeft(content, "\r\n")
}
