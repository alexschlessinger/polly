package main

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/appconfig"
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
type lineTurnUI struct {
	turnui.Base
	settledOutput bool
	// interactive marks a REPL turn: the answer streams as it arrives. Settled
	// output, one answer after the run, is for one-shot and piped runs only.
	interactive bool
	config      *appconfig.Config
	writer      io.Writer
	errWriter   io.Writer
	approver    *toolApprover
	// input is the reader the REPL reads, set when stdin can answer a
	// prompt, as a review of /sandbox-init's proposals needs. lineReader,
	// when set by the fallback REPL, shares a single serialized line reader
	// across turns so canceled prompts never race subsequent REPL reads.
	input                    *bufio.Reader
	lineReader               *fallbackLineReader
	capabilities             turnui.OutputCapabilities
	stderrCaps               turnui.OutputCapabilities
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

func newLineTurnUIWithCapabilities(config *appconfig.Config, inputReader *bufio.Reader, capabilities turnui.OutputCapabilities) *lineTurnUI {
	baseDir, _ := os.Getwd()
	stderrTTY := host.TerminalFD(int(os.Stderr.Fd()))
	ui := &lineTurnUI{
		config:       config,
		writer:       os.Stdout,
		errWriter:    os.Stderr,
		capabilities: capabilities,
		stderrCaps:   turnui.ResolveStderrMediaCapabilities(capabilities, stderrTTY, os.Getenv),
		imageBaseDir: baseDir,
		stderrTTY:    stderrTTY,
		stdoutTTY:    host.TerminalFD(int(os.Stdout.Fd())),
	}
	// Two TTYs are one screen: /dev/tty and /dev/ttysNNN stat differently
	// yet paint the same terminal, so an inode comparison would split the
	// frame into two cursor owners that overwrite each other.
	ui.sameTerminal = ui.stdoutTTY && ui.stderrTTY
	// Only prompt for confirmation when stdin can actually answer. A piped
	// prompt or `< /dev/null` leaves the approval reader at EOF, which would
	// otherwise deny every tool call.
	if inputReader != nil && host.CanPromptOnStdin() {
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
	if ui.capabilities.RendersLineANSI() && ui.stdoutTTY && ui.config.SchemaPath == "" {
		ui.stream = &lineStream{displayedImages: make(map[int]bool)}
	}
	ui.startActivityLocked()
	ui.startRendererLocked()
}

func (ui *lineTurnUI) Stop() {
	ui.toolMu.Lock()
	ui.clearActivityLocked()
	if !ui.finished && ui.config.SchemaPath == "" && ui.capabilities.RendersLineANSI() {
		ui.flushBufferedMarkdown()
	}
	if ui.config.SchemaPath == "" && (ui.stdoutTTY || ui.capabilities.RendersLineANSI()) && ui.contentPrinted && !ui.endsWithNewline {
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
	if !ui.capabilities.RendersLineANSI() {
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
	if ui.capabilities.RendersLineANSI() {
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
	if ui.contentPrinted && !ui.endsWithNewline && (ui.stdoutTTY || ui.capabilities.RendersLineANSI()) {
		fmt.Fprintln(ui.writer)
		ui.endsWithNewline = true
	}
	ui.answerOpen = false
}

func (ui *lineTurnUI) flushBufferedMarkdown() {
	if ui.prompting || !ui.capabilities.RendersLineANSI() || ui.markdownBuffer.Len() == 0 {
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
	if ui.markdownBuffer.Len() > 0 || (ui.contentPrinted && (ui.stdoutTTY || ui.capabilities.RendersLineANSI())) {
		ui.clearActivityLocked()
		ui.flushBufferedMarkdown()
	}
	ui.needsSeparator = !ui.settledOutput
	ui.answerOpen = false
	if !ui.activityEnabled() {
		return
	}
	if ui.contentPrinted && (ui.stdoutTTY || ui.capabilities.RendersLineANSI()) {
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
		return turnui.ApproveAllToolCalls(calls)
	}
	promptMsg := "Approval needed"
	if len(calls) > 0 {
		promptMsg = "Approve " + turnui.ToolLabel(calls[0])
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
			if ui.lineReader != nil {
				return ui.lineReader.read(ctx)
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
	caps := ui.stderrCaps
	if caps == (turnui.OutputCapabilities{}) {
		caps = ui.capabilities
	}
	for _, img := range images {
		ui.activityLineLocked("    "+style.ImageCaptionText(img), false)
		if !ui.interactive || !caps.RendersLineANSI() || !ui.stderrTTY {
			continue
		}
		if payload := lineImagePayload(img, caps, 4); len(payload) > 0 {
			_, _ = ui.statusWriterLocked().Write(payload)
		}
	}
}

func (ui *lineTurnUI) AppendWarning(text string) {
	ui.appendActivityLine("Warning: "+text, true)
}

func (ui *lineTurnUI) AppendNotice(text string) {
	ui.appendActivityLine(text, false)
}

// appendActivityLine prints a line about the turn on stderr in interactive
// mode, or folds it into the transient one-shot live status line.
func (ui *lineTurnUI) appendActivityLine(text string, alert bool) {
	ui.toolMu.Lock()
	defer ui.toolMu.Unlock()
	if !ui.interactive {
		ui.activityLineLocked(text, alert)
		return
	}
	defer ui.renderActivityLocked()
	ui.activityLineLocked(text, alert)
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

func (ui *lineTurnUI) ConfigureSettledOutput(stream bool) bool {
	ui.settledOutput = !stream && !ui.interactive
	return ui.settledOutput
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

// The prompt shares stderr with the status line, so out is the same stream
// the line UI writes to; tests capture both to check their ordering.
type toolApprover struct {
	approveAll bool
	reader     *bufio.Reader
	out        io.Writer
}

func newToolApprover(reader *bufio.Reader) *toolApprover {
	return &toolApprover{reader: reader, out: os.Stderr}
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
		fmt.Fprintf(ta.out, "  %s\n", label)

		switch host.PromptYesNoAllWithReader(ta.out, "  allow?", ta.reader) {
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
