package tui

// Test seams: default-argument wrappers and transcript oracles that only tests
// call. They live here so production carries no surface reachable only from
// tests, which keeps `deadcode ./cmd/polly` a meaningful signal.

import (
	"bufio"
	"context"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/appconfig"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/commands"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/engine"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/host"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/lineui"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/turnui"
	"io"
	"strings"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/markdown"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/style"
	"github.com/alexschlessinger/pollytool/messages"
	"github.com/alexschlessinger/pollytool/tools"
	ui "github.com/metaspartan/gotui/v5"
)

var slashCommands = commands.DefaultReplCommands.CommandNames()

func renderMarkdown(src string) string {
	return markdown.RenderDocument(src)
}

// sandboxRegistryOptions waits for the probe, so tests of the options keep
// the synchronous failure the open used to have.
func sandboxRegistryOptions(config *appconfig.Config) ([]tools.RegistryOption, error) {
	opts, probe, _, err := engine.SandboxRegistryOptionsWithWarnings(config, engine.NewBroadWritablePathWarner(), nil, nil)
	if err != nil {
		return nil, err
	}
	if err := probe.Wait(context.Background()); err != nil {
		return nil, err
	}
	return opts, nil
}

func signalExitCode(err error) (int, bool) {
	code, _, ok := host.SplitSignalError(err)
	return code, ok
}

func preparedMessageTranscriptImages(msg messages.ChatMessage) []style.Image {
	return turnui.PreparedMessageTranscriptImagesWithStore(msg, nil)
}

func (m *replModel) appendHelp() {
	for _, line := range commands.DefaultReplCommands.HelpLines() {
		m.appendNoticeLine(line)
	}
}

func completeSlash(input string) (completed string, matches []string, ok bool) {
	return commands.DefaultReplCommands.Complete(input, nil)
}

func textManagedTurn(prompt string) managedTurnInput {
	return managedTurnInput{
		displayText: prompt,
		userMessage: messages.ChatMessage{Role: messages.MessageRoleUser, Content: prompt},
	}
}

func (m *replModel) appendToolStartLine(id, label string) {
	record := m.appendToolStartRow(id, label)
	m.refreshToolDisclosure(record)
}

func (m *replModel) beginTurn(prompt string) {
	m.beginManagedTurn(textManagedTurn(prompt))
}

func (m *replModel) renderInput() (text string, rows, curRow, curCol int, editable bool) {
	return m.renderInputWithMaxRows(maxInputRows)
}

// renderInputWithMaxRows also reports the row count the region occupies,
// derived as frameLayoutFor derives it, for the layout assertions.
func (m *replModel) renderInputWithMaxRows(maxRows int) (text string, rows, curRow, curCol int, editable bool) {
	text, curRow, curCol, editable = m.renderInputForTerminal(maxRows, 0)
	return text, min(max(maxRows, 1), m.inputRows()), curRow, curCol, editable
}

// inputDisplay returns just the input region's text, for assertions on the
// busy/approval overlays.
func (m *replModel) inputDisplay() string {
	text, _, _, _, _ := m.renderInput()
	return text
}

// The turn-lifecycle seams address the visible tab, the only one a
// screen-level test drives; the loop itself works per tab.
func (r *managedREPL) startTurn(ctx context.Context, prompt string, runTurn turnRunner) chan error {
	tab := r.visibleTab()
	r.startManagedTurn(ctx, tab, textManagedTurn(prompt), runTurn)
	return tab.turnDone
}

func (r *managedREPL) endTurn(err error) {
	r.settleTurn(r.visibleTab(), err)
}

func (r *managedREPL) startNextQueued(ctx context.Context, runTurn turnRunner) chan error {
	tab := r.visibleTab()
	r.startQueued(ctx, tab, runTurn)
	return tab.turnDone
}

func (r *managedREPL) takePending() (managedTurnInput, bool) {
	p, ok := r.takePendingTurn()
	return p.turn, ok
}

// transcriptTexts returns the transcript entries' text, for the tests that
// assert against the joined transcript.
func transcriptTexts(m *replModel) []string {
	m.renderPendingMarkdown()
	m.refreshReasoningRecords(m.disclosureLayoutWidth(0))
	out := make([]string, len(m.transcript))
	for i, entry := range m.transcript {
		out[i] = entry.text
	}
	return out
}

// flattenTranscript expands embedded "\n" within entries into separate lines,
// the logical-line view tests assert against.
func (m *replModel) flattenTranscript() []string {
	m.renderPendingMarkdown()
	m.refreshReasoningRecords(m.disclosureLayoutWidth(0))
	out := make([]string, 0, len(m.transcript))
	for i, entry := range m.transcript {
		e := entry.text
		if i == m.currentAssistant {
			// A provider often streams its final newline as its own chunk. Keep it
			// provisional until more text arrives so completion does not create and
			// then remove a visible blank row.
			e = strings.TrimRight(e, "\r\n")
			if e == "" {
				continue
			}
		}
		if strings.Contains(e, "\n") {
			out = append(out, strings.Split(e, "\n")...)
		} else {
			out = append(out, e)
		}
	}
	return out
}

// visibleTranscript returns the slice of transcript lines that would fill the
// pane, honoring scroll state on logical lines.
func (m *replModel) visibleTranscript(maxLines int) string {
	lines := m.flattenTranscript()
	total := len(lines)
	if total == 0 {
		return ""
	}

	if m.followBottom {
		if total <= maxLines {
			return strings.Join(lines, "\n")
		}
		return strings.Join(lines[total-maxLines:], "\n")
	}

	top := m.scrollAnchor
	if top < 0 {
		top = 0
	}
	if top+maxLines >= total {
		// User scrolled all the way down; re-engage follow.
		m.followBottom = true
		top = total - maxLines
		if top < 0 {
			top = 0
		}
	}
	end := top + maxLines
	if end > total {
		end = total
	}
	return strings.Join(lines[top:end], "\n")
}

// fullTranscript returns every semantic block joined the way the pre-cache
// renderer saw them.
func (m *replModel) fullTranscript() string {
	return strings.Join(m.flattenTranscript(), "\n")
}

// popupHasChoice reports whether the reference completion popup is open and
// shows the given choice text (a command name or an argument value).
func popupHasChoice(p *referenceCompletion, name string) bool {
	if p == nil {
		return false
	}
	for _, choice := range p.choices {
		if choice.text == name {
			return true
		}
	}
	return false
}

func (m *replModel) transcriptDisplayBlocks() []string {
	m.renderPendingMarkdown()
	m.refreshReasoningRecords(m.disclosureLayoutWidth(0))
	entries := m.transcriptDisplayEntries(m.disclosureLayoutWidth(0))
	blocks := make([]string, len(entries))
	for i, entry := range entries {
		blocks[i] = entry.text
	}
	return blocks
}

func transcriptBlockRows(text string, followed bool, width int) [][]ui.Cell {
	rows, _ := transcriptBlockRowsWithImages(text, followed, width, nil, false, 0, 0)
	return rows
}

func (m *replModel) scrollBy(delta, viewportHeight int) {
	width, _ := ui.TerminalDimensions()
	if width < 1 {
		width = 80
	}
	m.scrollByWidth(delta, viewportHeight, width)
}

func runREPLLoop(ctx context.Context, reader *bufio.Reader, promptWriter io.Writer, runTurn func(string) error) error {
	return lineui.RunREPLLoopWithCommands(ctx, reader, promptWriter, commands.NewWriterReplCommandContext(nil, nil, promptWriter), runTurn)
}

func newLineTurnUI(config *appconfig.Config, inputReader *bufio.Reader) *lineui.LineTurnUI {
	return lineui.NewLineTurnUIWithCapabilities(
		config,
		inputReader,
		turnui.OutputCapabilities{Surface: turnui.OutputSurfaceLineRaw, Columns: 80},
	)
}

// fullViewport is the window that shows every transcript row at width, the
// common case for placement assertions.
func fullViewport(totalRows, width int) transcriptViewport {
	return frameLayout{width: width, transcriptHeight: totalRows}.transcriptViewport(totalRows, 0, false, 0)
}
