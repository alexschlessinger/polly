package lineui

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/appconfig"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/engine"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/host"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/turnui"
	"io"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/style"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/turnfmt"
	"github.com/alexschlessinger/pollytool/messages"
)

// lineTurnUI streams raw output or owns a terminal Markdown tail and footer,
// according to each stream's capabilities. It also serves fallback REPL turns.
type LineTurnUI struct {
	turnui.Base
	SettledOutput bool
	// interactive marks a REPL turn: the answer streams as it arrives. Settled
	// output, one answer after the run, is for one-shot and piped runs only.
	Interactive bool
	Config      *appconfig.Config
	Writer      io.Writer
	ErrWriter   io.Writer
	Approver    *toolApprover
	// input is the reader the REPL reads, set when stdin can answer a
	// prompt, as a review of /sandbox-init's proposals needs. lineReader,
	// when set by the fallback REPL, shares a single serialized line reader
	// across turns so canceled prompts never race subsequent REPL reads.
	Input                    *bufio.Reader
	lineReader               *FallbackLineReader
	Capabilities             turnui.OutputCapabilities
	stderrCaps               turnui.OutputCapabilities
	imageBaseDir             string
	MarkdownBuffer           strings.Builder
	bufferSeparator          bool
	needsSeparator           bool
	contentPrinted           bool
	endsWithNewline          bool
	finished                 bool
	toolMu                   sync.Mutex
	StderrTTY                bool
	StdoutTTY                bool
	Activity                 *LineActivity
	Stream                   *lineStream
	statusFrame              lineTerminalFrame
	SameTerminal             bool
	renderCancel, renderDone chan struct{}
	completed                bool
	attemptOutput            bool
	answerOpen               bool // answer text has gone out since the last tool call, discarded attempt or turn end
	Size                     func(stdout bool) (columns, rows int)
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

func NewLineTurnUIWithCapabilities(config *appconfig.Config, inputReader *bufio.Reader, capabilities turnui.OutputCapabilities) *LineTurnUI {
	baseDir, _ := os.Getwd()
	stderrTTY := host.TerminalFD(int(os.Stderr.Fd()))
	ui := &LineTurnUI{
		Config:       config,
		Writer:       os.Stdout,
		ErrWriter:    os.Stderr,
		Capabilities: capabilities,
		stderrCaps:   turnui.ResolveStderrMediaCapabilities(capabilities, stderrTTY, os.Getenv),
		imageBaseDir: baseDir,
		StderrTTY:    stderrTTY,
		StdoutTTY:    host.TerminalFD(int(os.Stdout.Fd())),
	}
	// Two TTYs are one screen: /dev/tty and /dev/ttysNNN stat differently
	// yet paint the same terminal, so an inode comparison would split the
	// frame into two cursor owners that overwrite each other.
	ui.SameTerminal = ui.StdoutTTY && ui.StderrTTY
	// Only prompt for confirmation when stdin can actually answer. A piped
	// prompt or `< /dev/null` leaves the approval reader at EOF, which would
	// otherwise deny every tool call.
	if inputReader != nil && host.CanPromptOnStdin() {
		ui.Input = inputReader
		if config.Confirm {
			ui.Approver = newToolApprover(inputReader)
		}
	}
	return ui
}

func (ui *LineTurnUI) SetTurnModel(model, speed string) {
	ui.toolMu.Lock()
	defer ui.toolMu.Unlock()
	ui.model, ui.modelSpeed = model, speed
	if ui.Activity != nil {
		ui.Activity.model, ui.Activity.modelSpeed = model, speed
	}
}

func (ui *LineTurnUI) SetTurnAggregate(agg *turnfmt.Aggregate) {
	ui.toolMu.Lock()
	defer ui.toolMu.Unlock()
	ui.agg = agg
	if ui.Activity != nil {
		ui.Activity.agg = agg
	}
}

func (ui *LineTurnUI) Start() {
	ui.toolMu.Lock()
	defer ui.toolMu.Unlock()
	ui.Writer, ui.ErrWriter = checkedLineWriter(ui.Writer), checkedLineWriter(ui.ErrWriter)
	ui.MarkdownBuffer.Reset()
	ui.bufferSeparator = false
	ui.needsSeparator = false
	ui.contentPrinted = false
	ui.endsWithNewline = false
	ui.finished = false
	ui.completed = false
	ui.answerOpen = false
	ui.Activity, ui.Stream, ui.fx = nil, nil, nil
	ui.statusFrame = lineTerminalFrame{}
	if ui.Capabilities.RendersLineANSI() && ui.StdoutTTY && ui.Config.SchemaPath == "" {
		ui.Stream = &lineStream{DisplayedImages: make(map[int]bool)}
	}
	ui.startActivityLocked()
	ui.startRendererLocked()
}

func (ui *LineTurnUI) Stop() {
	ui.toolMu.Lock()
	ui.clearActivityLocked()
	if !ui.finished && ui.Config.SchemaPath == "" && ui.Capabilities.RendersLineANSI() {
		ui.flushBufferedMarkdown()
	}
	if ui.Config.SchemaPath == "" && (ui.StdoutTTY || ui.Capabilities.RendersLineANSI()) && ui.contentPrinted && !ui.endsWithNewline {
		fmt.Fprintln(ui.Writer)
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

// StopRenderer stops the background status ticker and waits for it to exit.
func (ui *LineTurnUI) StopRenderer() {
	ui.toolMu.Lock()
	ui.stopRendererLocked()
	done := ui.renderDone
	ui.toolMu.Unlock()
	if done != nil {
		<-done
	}
}

// PaintStream flushes a synchronous frame of the mutable line stream.
func (ui *LineTurnUI) PaintStream() {
	ui.toolMu.Lock()
	defer ui.toolMu.Unlock()
	if ui.Stream != nil {
		ui.Stream.draw(ui, true)
	}
}

func (ui *LineTurnUI) ShowThinking(chunk string) {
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

func (ui *LineTurnUI) ThinkingEnded() {
	ui.toolMu.Lock()
	defer ui.toolMu.Unlock()
	if ui.completed {
		return
	}
	if a := ui.Activity; a != nil && a.State == turnfmt.StateThinking {
		ui.activityStateLocked(turnfmt.StateWaiting, "")
		ui.renderActivityLocked()
	}
}

func (ui *LineTurnUI) ShowWriting() {
	ui.toolMu.Lock()
	defer ui.toolMu.Unlock()
	if ui.completed {
		return
	}
	ui.attemptOutput = true
	ui.activityStateLocked(turnfmt.StateWriting, "")
	ui.renderActivityLocked()
}

func (ui *LineTurnUI) AppendAssistantText(content string) {
	ui.toolMu.Lock()
	defer ui.toolMu.Unlock()
	if ui.completed {
		return
	}
	if !ui.Capabilities.RendersLineANSI() {
		ui.clearActivityLocked()
	}
	defer ui.renderActivityLocked()
	if content != "" && !ui.SettledOutput {
		ui.attemptOutput = true
		ui.activityStateLocked(turnfmt.StateStreaming, "")
	}
	if ui.Config.SchemaPath != "" {
		return
	}
	if content != "" {
		ui.answerOpen = true
	}
	if ui.Capabilities.RendersLineANSI() {
		if content == "" {
			return
		}
		if ui.needsSeparator {
			ui.bufferSeparator = true
			ui.needsSeparator = false
		}
		ui.MarkdownBuffer.WriteString(content)
		return
	}
	if ui.needsSeparator {
		fmt.Fprintln(ui.Writer)
		ui.endsWithNewline = true
		ui.needsSeparator = false
	}
	fmt.Fprint(ui.Writer, content)
	if content != "" {
		ui.contentPrinted = true
		ui.endsWithNewline = strings.HasSuffix(content, "\n")
	}
}

// endAnswerLocked commits the answer text so far and asks for a separator
// before the next: the boundary between two messages of one turn. The line
// ends here on a terminal; piped output gets the separator's newline alone.
func (ui *LineTurnUI) endAnswerLocked() {
	ui.flushBufferedMarkdown()
	ui.needsSeparator = !ui.SettledOutput
	if ui.contentPrinted && !ui.endsWithNewline && (ui.StdoutTTY || ui.Capabilities.RendersLineANSI()) {
		fmt.Fprintln(ui.Writer)
		ui.endsWithNewline = true
	}
	ui.answerOpen = false
}

func (ui *LineTurnUI) flushBufferedMarkdown() {
	if ui.prompting || !ui.Capabilities.RendersLineANSI() || ui.MarkdownBuffer.Len() == 0 {
		return
	}
	if ui.Stream != nil {
		ui.Stream.flush(ui)
		return
	}
	if ui.bufferSeparator {
		fmt.Fprintln(ui.Writer)
		ui.endsWithNewline = true
		ui.bufferSeparator = false
	}
	rendered := renderLineMarkdown(ui.MarkdownBuffer.String(), ui.imageBaseDir, ui.Capabilities)
	ui.MarkdownBuffer.Reset()
	if len(rendered) == 0 {
		return
	}
	_, _ = ui.Writer.Write(rendered)
	ui.contentPrinted = true
	ui.endsWithNewline = rendered[len(rendered)-1] == '\n'
}

func (ui *LineTurnUI) AppendToolStart(calls []messages.ChatMessageToolCall) {
	ui.toolMu.Lock()
	defer ui.toolMu.Unlock()
	if ui.completed {
		return
	}
	defer ui.renderActivityLocked()
	if ui.MarkdownBuffer.Len() > 0 || (ui.contentPrinted && (ui.StdoutTTY || ui.Capabilities.RendersLineANSI())) {
		ui.clearActivityLocked()
		ui.flushBufferedMarkdown()
	}
	ui.needsSeparator = !ui.SettledOutput
	ui.answerOpen = false
	if !ui.activityEnabled() {
		return
	}
	if ui.contentPrinted && (ui.StdoutTTY || ui.Capabilities.RendersLineANSI()) {
		if !ui.endsWithNewline {
			fmt.Fprintln(ui.Writer)
			ui.endsWithNewline = true
		}
		ui.contentPrinted = false
	}
	if len(calls) > 0 {
		ui.activityStateLocked(turnfmt.StateTool, calls[0].Name)
	}
	ui.activityToolsLocked("", calls)
}

func (ui *LineTurnUI) ApproveToolCalls(_ context.Context, _ string, calls []messages.ChatMessageToolCall) []bool {
	if ui.Approver == nil {
		return turnui.ApproveAllToolCalls(calls)
	}
	promptMsg := "Approval needed"
	if len(calls) > 0 {
		promptMsg = "Approve " + turnui.ToolLabel(calls[0])
	}
	var approved []bool
	ui.whilePrompting(promptMsg, func() { approved = ui.Approver.approveToolCalls(calls) })
	return approved
}

// ReviewSandboxProposal reviews the model's proposal for /sandbox-init as
// text, reading the user's answers from the terminal the REPL reads. Where stdin
// cannot answer, the review closes and allows nothing.
func (ui *LineTurnUI) ReviewSandboxProposal(ctx context.Context, try *engine.SandboxTry) engine.SandboxReview {
	if !ui.Interactive || ui.Input == nil {
		return engine.SandboxReview{Outcome: engine.SandboxReviewClosed, Why: "stdin is not a terminal, so polly cannot ask the user"}
	}
	answers := engine.SandboxTryTextIO{
		Ctx: ctx,
		ReplyLine: func(line string) error {
			_, err := fmt.Fprintln(ui.ErrWriter, line)
			return err
		},
		ReadInput: func(prompt string) (string, error) {
			if _, err := fmt.Fprint(ui.ErrWriter, prompt); err != nil {
				return "", err
			}
			if ui.lineReader != nil {
				return ui.lineReader.Read(ctx)
			}
			return readFallbackLine(ctx, ui.Input)
		},
	}
	var outcome string
	ui.whilePrompting("Review sandbox proposal", func() { outcome = engine.ReviewSandboxProposalLines(answers, try) })
	return engine.SandboxReview{Outcome: outcome}
}

// whilePrompting runs ask, which prompts on the terminal and reads stdin,
// with the activity cleared and every other write parked until it returns.
// Children forward approvals from inside the parent's tool goroutines, so
// the stdin read must not hold toolMu: siblings keep consuming their streams
// (and touching the stall watchdog) while the user decides. The prompting
// flag parks repaints and notices instead, so nothing lands on the prompt
// line; promptMu keeps concurrent prompts off the same reader.
func (ui *LineTurnUI) whilePrompting(promptMsg string, ask func()) {
	ui.promptMu.Lock()
	defer ui.promptMu.Unlock()
	ui.toolMu.Lock()
	ui.clearActivityLocked()
	ui.flushBufferedMarkdown()
	ui.fx.sync(ui.Activity, true, promptMsg)
	ui.prompting = true
	ui.toolMu.Unlock()
	ask()
	ui.toolMu.Lock()
	defer ui.toolMu.Unlock()
	ui.prompting = false
	ui.flushBufferedMarkdown()
	if ui.pending.Len() > 0 {
		_, _ = ui.ErrWriter.Write(ui.pending.Bytes())
		ui.pending.Reset()
	}
	ui.renderActivityLocked()
}

func (ui *LineTurnUI) AppendToolEnd(call messages.ChatMessageToolCall, result string, duration time.Duration, err error) {
	ui.toolMu.Lock()
	defer ui.toolMu.Unlock()
	if ui.completed || !ui.activityEnabled() {
		return
	}
	ui.activityToolEndLocked("", "", call, result, duration, err)
	ui.renderActivityLocked()
}

func (ui *LineTurnUI) AppendToolMedia(_ messages.ChatMessageToolCall, images []style.Image) {
	if len(images) == 0 || ui.Config.Quiet {
		return
	}
	ui.toolMu.Lock()
	defer ui.toolMu.Unlock()
	if ui.completed {
		return
	}
	if ui.Interactive {
		ui.clearActivityLocked()
		ui.flushBufferedMarkdown()
	}
	defer ui.renderActivityLocked()
	if ui.Activity != nil {
		ui.Activity.Images += len(images)
	}
	caps := ui.stderrCaps
	if caps == (turnui.OutputCapabilities{}) {
		caps = ui.Capabilities
	}
	for _, img := range images {
		ui.activityLineLocked("    "+style.ImageCaptionText(img), false)
		if !ui.Interactive || !caps.RendersLineANSI() || !ui.StderrTTY {
			continue
		}
		if payload := lineImagePayload(img, caps, 4); len(payload) > 0 {
			_, _ = ui.statusWriterLocked().Write(payload)
		}
	}
}

func (ui *LineTurnUI) AppendWarning(text string) {
	ui.appendActivityLine("Warning: "+text, true)
}

func (ui *LineTurnUI) AppendNotice(text string) {
	ui.appendActivityLine(text, false)
}

// appendActivityLine prints a line about the turn on stderr in interactive
// mode, or folds it into the transient one-shot live status line.
func (ui *LineTurnUI) appendActivityLine(text string, alert bool) {
	ui.toolMu.Lock()
	defer ui.toolMu.Unlock()
	if !ui.Interactive {
		ui.activityLineLocked(text, alert)
		return
	}
	defer ui.renderActivityLocked()
	ui.activityLineLocked(text, alert)
}

func (ui *LineTurnUI) RecordTurnTokens(in, out int, estimated bool) {
	ui.toolMu.Lock()
	defer ui.toolMu.Unlock()
	if ui.completed {
		return
	}
	if ui.Activity != nil {
		ui.Activity.In, ui.Activity.Out, ui.Activity.estimated = in, out, estimated
	}
}

func (ui *LineTurnUI) RecordTurnCost(usd float64, estimated bool) {
	ui.toolMu.Lock()
	defer ui.toolMu.Unlock()
	if ui.completed {
		return
	}
	if ui.Activity != nil {
		ui.Activity.cost = turnfmt.Cost{USD: usd, Known: true, Estimated: estimated}
	}
}

func (ui *LineTurnUI) ConfigureSettledOutput(stream bool) bool {
	ui.SettledOutput = !stream && !ui.Interactive
	return ui.SettledOutput
}

func (ui *LineTurnUI) FinishTextTurn() {
	ui.toolMu.Lock()
	defer ui.toolMu.Unlock()
	ui.answerOpen = false
	ui.clearActivityLocked()
	ui.flushBufferedMarkdown()
	if ui.Config.SchemaPath == "" && !ui.endsWithNewline {
		fmt.Fprintln(ui.Writer)
		ui.endsWithNewline = true
	}
	ui.finished = true
}

// The prompt shares stderr with the status line, so out is the same stream
// the line UI writes to; tests capture both to check their ordering.
type toolApprover struct {
	approveAll bool
	reader     *bufio.Reader
	Out        io.Writer
}

func newToolApprover(reader *bufio.Reader) *toolApprover {
	return &toolApprover{reader: reader, Out: os.Stderr}
}

func (ta *toolApprover) approveToolCalls(calls []messages.ChatMessageToolCall) []bool {
	approved := make([]bool, len(calls))
	if ta.approveAll {
		for i := range approved {
			approved[i] = true
		}
		return approved
	}

	for i, tc := range calls {
		summary := turnui.SummarizeToolArgs(tc.Name, tc.Arguments)
		label := tc.Name
		if summary != "" {
			label += ": " + style.Truncate(summary, 80)
		}
		fmt.Fprintf(ta.Out, "  %s\n", label)

		switch host.PromptYesNoAllWithReader(ta.Out, "  allow?", ta.reader) {
		case 'y':
			approved[i] = true
		case 'a':
			ta.approveAll = true
			for j := i; j < len(calls); j++ {
				approved[j] = true
			}
			return approved
		default:
			approved[i] = false
		}
	}
	return approved
}
