package main

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/markdown"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/style"
	"github.com/alexschlessinger/pollytool/messages"
	rw "github.com/mattn/go-runewidth"
	ui "github.com/metaspartan/gotui/v5"
)

// The composer: prompt history, search, approval prompts, paste, and submit.

// promptHistory is the composer's recall state: the accepted inputs, the ↑/↓
// cursor with the draft it displaced, and the reverse-incremental search.
type promptHistory struct {
	entries []string
	idx     int    // entry being recalled, -1 while editing the draft
	draft   string // composer text displaced by the first ↑

	searching bool
	query     string
	match     int // entry of the current search hit, -1 when nothing matches
}

// record appends one accepted input and returns recall to the live draft.
func (h *promptHistory) record(input string) {
	h.idx = -1
	h.draft = ""
	h.entries = append(h.entries, input)
}

// rewrite replaces the newest entry equal to old, so a prompt whose display
// text changed after acceptance recalls in its final form.
func (h *promptHistory) rewrite(old, text string) {
	for i := len(h.entries) - 1; i >= 0; i-- {
		if h.entries[i] == old {
			h.entries[i] = text
			return
		}
	}
}

func (h *promptHistory) up(ed *lineEditor) {
	if len(h.entries) == 0 {
		return
	}
	if h.idx == -1 {
		h.draft = ed.text()
		h.idx = len(h.entries) - 1
	} else if h.idx > 0 {
		h.idx--
	}
	ed.setText(h.entries[h.idx])
}

func (h *promptHistory) down(ed *lineEditor) {
	if h.idx == -1 {
		return
	}
	if h.idx < len(h.entries)-1 {
		h.idx++
		ed.setText(h.entries[h.idx])
	} else {
		h.idx = -1
		ed.setText(h.draft)
	}
}

// historyUp and historyDown recall older and newer inputs into the composer.
// An approval prompt owns the keyboard, so recall is inert while one is up.
func (m *replModel) historyUp() {
	if m.approval == nil {
		m.hist.up(&m.ed)
	}
}

func (m *replModel) historyDown() {
	if m.approval == nil {
		m.hist.down(&m.ed)
	}
}

// startSearch enters reverse-incremental search with an empty query.
func (h *promptHistory) startSearch() {
	h.searching = true
	h.query = ""
	h.match = -1
}

func (h *promptHistory) endSearch() {
	h.searching = false
	h.query = ""
	h.match = -1
}

// searchFrom scans backward from index from, returning the newest entry
// containing query, or -1.
func (h *promptHistory) searchFrom(from int, query string) int {
	if query == "" || from >= len(h.entries) {
		return -1
	}
	for i := from; i >= 0; i-- {
		if strings.Contains(h.entries[i], query) {
			return i
		}
	}
	return -1
}

// searchType extends the query by one rune and re-matches from the newest entry.
func (h *promptHistory) searchType(r rune) {
	h.query += string(r)
	h.match = h.searchFrom(len(h.entries)-1, h.query)
}

// searchBackspace shortens the query by one rune and re-matches.
func (h *promptHistory) searchBackspace() {
	if h.query == "" {
		return
	}
	q := []rune(h.query)
	h.query = string(q[:len(q)-1])
	h.match = h.searchFrom(len(h.entries)-1, h.query)
}

// searchNext steps to the next older match (repeated Ctrl-R). Stays put when
// there's no earlier hit.
func (h *promptHistory) searchNext() {
	start := len(h.entries) - 1
	if h.match >= 0 {
		start = h.match - 1
	}
	if next := h.searchFrom(start, h.query); next >= 0 {
		h.match = next
	}
}

// acceptSearch places the current match into the editor and leaves search
// mode. The text is not submitted; the user can edit it and press Enter.
func (h *promptHistory) acceptSearch(ed *lineEditor) {
	if h.match >= 0 && h.match < len(h.entries) {
		ed.setText(h.entries[h.match])
	}
	h.endSearch()
}

// searchDisplay renders the reverse-i-search prompt and the current match.
func (h *promptHistory) searchDisplay() string {
	matched := ""
	if h.match >= 0 && h.match < len(h.entries) {
		matched = h.entries[h.match]
	}
	prompt := fmt.Sprintf("(reverse-i-search)`%s`: ", h.query)
	return style.Styled(prompt, "accent", "bold") + style.Escape(matched)
}

// handleApprovalAnswer applies one answer to the pending approval batch.
// Returns true when the batch is complete and the reply was sent.
func (m *replModel) handleApprovalAnswer(answer byte) bool {
	return m.answerApprovalRequest(m.approval, answer)
}

// The inspector may answer a queued member directly; its captured request
// must still belong to this model when the user submits the dialog.
func (m *replModel) answerApprovalRequest(a *approvalState, answer byte) bool {
	if !m.hasApprovalRequest(a) {
		return false
	}
	if a.out == nil {
		a.out = make([]bool, len(a.calls))
	}
	switch answer {
	case 'a':
		for i := a.index; i < len(a.out); i++ {
			a.out[i] = true
		}
		m.resolveApprovalLocked(a, append([]bool(nil), a.out...))
		return true
	case 'y':
		a.out[a.index] = true
		a.index++
	case 'n':
		a.out[a.index] = false
		a.index++
	}
	a.waiting = time.Now()
	if a.index >= len(a.out) {
		m.resolveApprovalLocked(a, append([]bool(nil), a.out...))
		return true
	}
	return false
}

// approvalCallLines is the pending call as the block above the approval
// prompt shows it: the bash command itself, or the redacted arguments.
// Caller must hold m.mu.
func (m *replModel) approvalCallLines() []string {
	a := m.approval
	if a == nil || a.index >= len(a.calls) {
		return nil
	}
	return strings.Split(expandToolCall(a.calls[a.index]), "\n")
}

// approvalCallBlock renders a call as a titled payload, "╭─ name" over "│ "
// gutter rows, truncated to width (zero means unbounded) and to rows (the
// last row elided when the block does not fit). Fewer than two rows, or a
// terminal too narrow for a gutter, leaves no room for a block.
func approvalCallBlock(call messages.ChatMessageToolCall, lines []string, width, rows int) []string {
	if rows < 2 || width > 0 && width < 8 {
		return nil
	}
	fit := func(s string, room int) string {
		if width <= 0 {
			return s
		}
		return rw.Truncate(s, max(0, room), "…")
	}
	out := []string{"  " + style.Styled(fit("╭─ "+call.Name, width-2), "muted", "")}
	if len(lines) > rows-1 {
		lines = append(append([]string(nil), lines[:rows-2]...), "…")
	}
	for _, line := range lines {
		out = append(out, "  "+style.Styled("│ ", "muted", "")+style.Styled(fit(line, width-4), "code", ""))
	}
	return out
}

// approvalPromptRows is the composer region while an approval waits: the
// call block, then the prompt with its key hints on the last row.
func (m *replModel) approvalPromptRows(maxRows, width int) string {
	a := m.approval
	rows := approvalCallBlock(a.calls[a.index], m.approvalCallLines(), width, maxRows-1)
	rows = append(rows, m.approvalPrompt(width))
	return strings.Join(rows, "\n")
}

// inputPromptWidth is the visible column count of the "▎ " gutter (and
// of the matching indent on wrapped continuation lines).
const inputPromptWidth = 2

// maxInputRows caps how tall the editable input region can grow for multi-line
// prompts. Beyond this the region anchors to the bottom so the cursor stays
// visible while composing or after a paste.
const maxInputRows = 8

// approvalPromptMaxRows caps the composer region while an approval waits: the
// call block above the prompt shows what is about to run, elided past this.
const approvalPromptMaxRows = 10

// inputRows is how many terminal rows the input region currently occupies. The
// search overlay is single-line; an approval shows its call block above the
// prompt; the composer remains visible and editable while a turn runs,
// including in quiet mode.
func (m *replModel) inputRows() int {
	if m.cancelKey != "" && m.busy && !m.canceling {
		return 1
	}
	if m.hist.searching {
		return 1
	}
	if m.approval != nil {
		return min(approvalPromptMaxRows, 2+len(m.approvalCallLines()))
	}
	return min(maxInputRows, 1+strings.Count(m.ed.text(), "\n"))
}

// inputCursorRowCol is the cursor's row (0-based, within the full input text)
// and on-screen column, accounting for the prompt/indent prefix and wide runes.
// Caller must hold m.mu.
func (m *replModel) inputCursorRowCol() (row, col int) {
	before := m.ed.buf[:m.ed.cursor]
	lineStart := 0
	for i, r := range before {
		if r == '\n' {
			row++
			lineStart = i + 1
		}
	}
	col = inputPromptWidth + rw.StringWidth(string(before[lineStart:]))
	return row, col
}

// renderInputForTerminal produces the bottom input region: its display text
// (possibly multiple lines), the cursor's row/col within that region, and
// whether the cursor should be shown. The region occupies min(maxRows,
// inputRows()) rows, which frameLayoutFor has already fixed as l.inputRows.
// The busy/approval/search overlays are single-line and hide the cursor; the
// editable prompt may span several rows, anchored to the bottom when it
// overflows maxRows. Caller must hold m.mu.
func (m *replModel) renderInputForTerminal(maxRows, width int) (text string, curRow, curCol int, editable bool) {
	if maxRows < 1 {
		maxRows = 1
	}
	m.paintedApproval = nil
	switch {
	case m.cancelKey != "" && m.busy && !m.canceling:
		key := "Esc"
		if m.cancelKey == "<C-c>" {
			key = "Ctrl-C"
		}
		hint := key + " again to cancel"
		detail := " · any other key dismisses"
		if width <= 0 || rw.StringWidth(hint+detail) <= width {
			hint += detail
		}
		if width > 0 {
			hint = rw.Truncate(hint, width, "…")
		}
		return style.Styled(hint, "active", ""), 0, 0, false
	case m.hist.searching:
		return m.hist.searchDisplay(), 0, 0, false
	case m.approval != nil:
		m.paintedApproval, m.paintedApprovalIndex = m.approval, m.approval.index
		return m.approvalPromptRows(maxRows, width), 0, 0, false
	}

	lines := strings.Split(m.ed.text(), "\n")
	cr, cc := m.inputCursorRowCol()

	// Window the visible lines to maxRows. Anchor to the bottom so the
	// newest lines (and the cursor after a paste) stay visible — but if the
	// cursor has moved up above that window (editing higher in a long paste),
	// scroll up just enough to keep the cursor's line on screen.
	start := 0
	if len(lines) > maxRows {
		start = len(lines) - maxRows
		if cr < start {
			start = cr
		}
	}
	visible := lines[start : start+min(maxRows, len(lines)-start)]

	parts := make([]string, len(visible))
	for i, ln := range visible {
		if width > inputPromptWidth {
			contentWidth := width - inputPromptWidth
			if start+i == cr {
				cursorContentCol := cc - inputPromptWidth
				lineStartCol := cursorContentCol - contentWidth
				if lineStartCol < 0 {
					lineStartCol = 0
				}
				var skipped int
				ln, skipped = sliceDisplayWidth(ln, lineStartCol, contentWidth)
				cc = inputPromptWidth + cursorContentCol - skipped
				if cc > width-1 {
					cc = width - 1
				}
				if cc < inputPromptWidth {
					cc = inputPromptWidth
				}
			} else {
				ln, _ = sliceDisplayWidth(ln, 0, contentWidth)
			}
		}
		parts[i] = userGutter() + style.Escape(ln)
	}

	curRow = cr - start
	if curRow < 0 {
		curRow = 0
	}
	if curRow > len(visible)-1 {
		curRow = len(visible) - 1
	}
	return strings.Join(parts, "\n"), curRow, cc, true
}

// approvalPrompt asks the question and lists the keys as the dialogs do:
// "Allow bash ls? y allow · n deny", with "a allow all" only while more calls
// in the batch wait behind this one. Narrow terminals keep the keys alone.
func (m *replModel) approvalPrompt(width int) string {
	a := m.approval
	call := a.calls[a.index]
	prefix := "Allow "
	if a.requester != "" {
		prefix += "agent " + style.Truncate(a.requester, 16) + " · "
	}
	if len(a.calls) > 1 {
		prefix += fmt.Sprintf("(%d/%d) ", a.index+1, len(a.calls))
	}
	pairs := [][2]string{{"y", "allow"}, {"n", "deny"}}
	if len(a.calls)-a.index > 1 {
		pairs = append(pairs, [2]string{"a", "allow all"})
	}
	if width > 0 && width < 40 {
		for i := range pairs {
			pairs[i][1] = ""
		}
	}
	hints, hintsText := style.KeyHints(pairs...), style.KeyHintsText(pairs...)
	const gap = "?  "
	label := toolLabel(call)
	if width > 0 {
		budget := width - rw.StringWidth(prefix) - rw.StringWidth(gap) - rw.StringWidth(hintsText)
		if budget < 0 {
			prefix = ""
			budget = width - rw.StringWidth(gap) - rw.StringWidth(hintsText)
		}
		if budget < 0 {
			return style.Escape(rw.Truncate(hintsText, width, "…"))
		}
		label = ""
		if budget > 0 {
			label = rw.Truncate(toolLabel(call), budget, "…")
		}
	}
	return style.Styled(prefix, "", "bold") + style.Escape(label) + gap + hints
}

func sliceDisplayWidth(s string, start, width int) (string, int) {
	if start <= 0 && (width <= 0 || rw.StringWidth(s) <= width) {
		return s, 0
	}
	if width <= 0 {
		return "", 0
	}
	var b strings.Builder
	col := 0
	skipped := 0
	outWidth := 0
	for _, r := range s {
		runeWidth := rw.RuneWidth(r)
		if runeWidth > 0 && col+runeWidth <= start {
			col += runeWidth
			skipped = col
			continue
		}
		if runeWidth > 0 && outWidth+runeWidth > width {
			break
		}
		b.WriteRune(r)
		col += runeWidth
		outWidth += runeWidth
	}
	return b.String(), skipped
}

// busyLabel maps the current turn state to the word shown on the input row.
func (m *replModel) busyLabel() string {
	if m.busy && !m.canceling && m.retry.waiting {
		return m.retry.label(time.Now())
	}
	return turnBusyLabel(m.state, m.toolName, m.canceling)
}

// turnBusyLabel names what a live turn is doing, shared by the TUI's window
// title and scrolled-away ticker and by the one-shot status line.
func turnBusyLabel(state turnState, toolName string, canceling bool) string {
	if canceling {
		return "canceling"
	}
	switch state {
	case turnStateThinking:
		return "thinking"
	case turnStateStreaming:
		return "streaming"
	case turnStateWriting:
		return "writing"
	case turnStateTool:
		if toolName != "" {
			return "running " + toolName
		}
		return "running tool"
	default:
		return "waiting"
	}
}

// maxPersistedHistory bounds how many input lines are kept across runs. On
// startup the history file is rewritten to its trailing maxPersistedHistory
// lines, so it never grows without limit.
const maxPersistedHistory = 500

// replHistoryPath is where input history persists. POLLY_HISTORY_FILE overrides
// it (used by tests); otherwise it sits beside the session store under
// ~/.pollytool.
func replHistoryPath() (string, error) {
	if p := os.Getenv("POLLY_HISTORY_FILE"); p != "" {
		return p, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".pollytool", "repl_history"), nil
}

// loadHistory reads the last maxPersistedHistory non-blank lines from path.
// A missing or unreadable file yields nil — history is always best-effort.
func loadHistory(path string) []string {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	return parseHistoryBytes(data)
}

func parseHistoryBytes(data []byte) []string {
	var lines []string
	for _, l := range strings.Split(string(data), "\n") {
		if strings.TrimSpace(l) != "" && !attachmentTokenPattern.MatchString(l) {
			lines = append(lines, l)
		}
	}
	if len(lines) > maxPersistedHistory {
		lines = lines[len(lines)-maxPersistedHistory:]
	}
	return lines
}

func formatHistoryBytes(lines []string) []byte {
	if len(lines) == 0 {
		return nil
	}
	var b strings.Builder
	for _, l := range lines {
		b.WriteString(l)
		b.WriteByte('\n')
	}
	return []byte(b.String())
}

func readHistoryFile(f *os.File) ([]byte, []string, error) {
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return nil, nil, err
	}
	data, err := io.ReadAll(f)
	if err != nil {
		return nil, nil, err
	}
	return data, parseHistoryBytes(data), nil
}

var (
	lockHistoryFile   = lockFile
	unlockHistoryFile = unlockFile
)

// initHistory loads prior history into the model and opens an append handle,
// rewriting the file to its trimmed tail so it stays bounded. The file is
// shared by every polly the user runs: the handle appends (so entries from
// concurrent sessions land whole, after one another) and the trim happens
// under an exclusive lock, so two sessions starting together cannot splice
// each other's rewrite. All failures are silent: a REPL with no persisted
// history is still fully functional.
func (r *managedREPL) initHistory() {
	path, err := replHistoryPath()
	if err != nil {
		return
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		r.model.hist.entries = loadHistory(path)
		return
	}
	// Open without O_APPEND for the locked read-and-trim phase: on Windows,
	// O_APPEND omits FILE_WRITE_DATA so Truncate(0) fails with access denied.
	// Read directly from this handle while locked (Windows LockFileEx blocks
	// reads through a second handle), then switch to an O_APPEND handle for
	// concurrent session appends.
	rw, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		r.model.hist.entries = loadHistory(path)
		return
	}
	if err := lockHistoryFile(rw); err != nil {
		if _, entries, readErr := readHistoryFile(rw); readErr == nil {
			r.model.hist.entries = entries
		}
		_ = rw.Close()
		if f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600); err == nil {
			r.histFile = f
		}
		return
	}
	if data, entries, err := readHistoryFile(rw); err == nil {
		r.model.hist.entries = entries
		formatted := formatHistoryBytes(entries)
		if !bytes.Equal(data, formatted) {
			if _, err := rw.Seek(0, io.SeekStart); err == nil {
				if err := rw.Truncate(0); err == nil && len(formatted) > 0 {
					_, _ = rw.Write(formatted)
				}
			}
		}
	}
	_ = unlockHistoryFile(rw)
	_ = rw.Close()
	if f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600); err == nil {
		r.histFile = f
	}
}

func (r *managedREPL) closeHistory() {
	if r.histFile != nil {
		_ = r.histFile.Close()
		r.histFile = nil
	}
}

// appendHistory persists one submitted prompt. Single-line only — multi-line
// prompts would break the line-per-entry format and are not stored.
func (r *managedREPL) appendHistory(prompt string) {
	if r.histFile == nil || strings.ContainsRune(prompt, '\n') || attachmentTokenPattern.MatchString(prompt) {
		return
	}
	fmt.Fprintln(r.histFile, prompt)
}

// recordAcceptedInput records one accepted input for recall/search and
// best-effort persistence. It does not echo a prompt or start a turn.
func (r *managedREPL) recordAcceptedInput(input string) {
	if input == "" {
		return
	}
	r.model.hist.record(input)
	r.appendHistory(input)
}

// handleSearchKey processes one key while reverse-i-search is active. Enter (or
// any non-editing key) accepts the current match into the editor; Esc/Ctrl-C/
// Ctrl-G cancel; Ctrl-R steps to the next older match; printable runes extend
// the query. Caller must hold m.mu.
func (r *managedREPL) handleSearchKey(e ui.Event) {
	m := r.model
	switch e.ID {
	case "<C-c>", "<Escape>", "<C-g>":
		m.hist.endSearch()
	case "<C-r>":
		m.hist.searchNext()
	case "<Enter>":
		m.hist.acceptSearch(&m.ed)
	case "<Backspace>", "<Delete>":
		m.hist.searchBackspace()
	case "<Space>":
		m.hist.searchType(' ')
	default:
		if ch, ok := printableRune(e); ok {
			m.hist.searchType(ch)
			return
		}
		// Any other key (cursor moves, etc.) accepts the match and exits.
		m.hist.acceptSearch(&m.ed)
	}
}

// bufferPasted adds one key from a bracketed paste to the paste buffer as
// literal text, mapping newline keys to '\n'. The composer remains available
// while a turn runs, so busy paste behaves exactly like busy typing.
func (m *replModel) bufferPasted(e ui.Event) {
	switch e.ID {
	case "<Enter>", "<C-j>":
		m.pasteBuf = append(m.pasteBuf, '\n')
	case "<Space>":
		m.pasteBuf = append(m.pasteBuf, ' ')
	case "<Tab>":
		m.pasteBuf = append(m.pasteBuf, '\t')
	default:
		if ch, ok := printableRune(e); ok {
			m.pasteBuf = append(m.pasteBuf, ch)
		}
	}
}

// flushPasteBuffer lands a completed bracketed paste. A paste that is nothing
// but existing local image paths — the terminal drag-drop signature — attaches
// those images and leaves "[image #N]" tokens in the composer; any other paste
// is inserted verbatim. Search and approval modes swallow pastes, as they
// swallowed each key before buffering existed.
func (m *replModel) flushPasteBuffer() {
	text := string(m.pasteBuf)
	m.pasteBuf = m.pasteBuf[:0]
	if text == "" || m.approval != nil || m.hist.searching {
		return
	}
	if images := m.pastedImageAttachments(text); len(images) > 0 {
		for _, img := range images {
			m.insertEditorText(m.registerAttachment(img.Path, filepath.Base(img.Path)) + " ")
		}
		return
	}
	m.insertEditorText(text)
}

func (m *replModel) insertEditorText(s string) {
	for _, r := range s {
		m.ed.insert(r)
	}
}

// captureClipboardToComposer reads an image from the system clipboard in the
// background and, on success, attaches it and leaves its "[image #N]" token at
// the cursor. The read happens off the event loop — osascript and friends can
// take a beat — and lands via a UI task. Caller must hold r.model.mu.
func (r *managedREPL) captureClipboardToComposer() {
	// The capture belongs to the tab it started on: by the time the read
	// lands, another tab may be visible, and the image (and the flag reset)
	// must still go to the composer that asked for it.
	m := r.model
	if m.clipboardCapture {
		return
	}
	capture := r.captureClipboard
	if capture == nil {
		capture = captureClipboardImage
	}
	m.clipboardCapture = true
	if !r.background(func() {
		dir, err := attachmentCacheDir()
		var path string
		if err == nil {
			path, err = capture(r.work.ctx, dir)
		}
		posted := r.postUI(r.work.ctx, func() {
			m.mu.Lock()
			defer m.mu.Unlock()
			m.clipboardCapture = false
			if err != nil {
				m.appendNoticeLine("Clipboard capture failed · " + err.Error())
				return
			}
			img, ok := markdown.ResolveLocalImage(path, "clipboard image", m.imageBaseDir)
			if !ok {
				m.appendNoticeLine("Clipboard image could not be used")
				return
			}
			m.insertEditorText(m.registerAttachment(img.Path, "clipboard image") + " ")
		})
		if !posted {
			m.mu.Lock()
			m.clipboardCapture = false
			m.mu.Unlock()
		}
	}) {
		m.clipboardCapture = false
	}
}

// runComposerCommandLocked submits a slash command typed into the composer and
// reports whether it asked the REPL to quit. Caller must hold m.mu.
func (r *managedREPL) runComposerCommandLocked(trimmed string) bool {
	m := r.model
	m.ed.clear()
	r.recordAcceptedInput(trimmed)
	m.followBottom = true
	handled, quit := r.runCommand(trimmed)
	if quit {
		r.requestQuit()
		return true
	}
	if !handled {
		m.appendNoticeLine(defaultReplCommands.unknownCommandNotice(trimmed))
	}
	return false
}

// submitComposerLocked handles Enter on the composer. Only a single-line "/…"
// is a command; a multi-line prompt that happens to start with "/" is real
// input. While a turn runs, busy-safe commands still execute and everything
// else queues behind it. Reports whether the REPL should quit. Caller must
// hold m.mu.
func (r *managedREPL) submitComposerLocked() bool {
	m := r.model
	trimmed := strings.TrimSpace(m.ed.text())
	if trimmed == "" {
		return false
	}
	if r.quitting {
		m.appendNoticeLine("Leaving · input not sent")
		return false
	}
	if tab := r.visibleTab(); tab.childView != nil && !(strings.HasPrefix(trimmed, "/") && !strings.Contains(trimmed, "\n") && childViewLocalCommand(trimmed)) {
		r.activateChildViewLocked(tab)
		return false
	}
	if m.referencePasting {
		m.appendNoticeLine("Preparing pasted files")
		return false
	}
	if m.clipboardCapture {
		m.appendNoticeLine("Clipboard capture still running")
		m.followBottom = true
		return false
	}
	// A plan action is an immediate decision, not a queued mode change or
	// a delayed implementation approval. Refuse it during initialization.
	if f := strings.Fields(trimmed); !strings.Contains(trimmed, "\n") && len(f) > 0 && strings.EqualFold(f[0], "/plan") && r.state.workspaceChangesPending() {
		return r.runComposerCommandLocked(trimmed)
	}
	if r.state.workspaceChangesPending() && startupSafeCommand(trimmed) {
		return r.runComposerCommandLocked(trimmed)
	}
	if !r.state.workspaceChangesPending() && (m.busy || r.opening != "") && defaultReplCommands.busySafeCommand(trimmed) {
		return r.runComposerCommandLocked(trimmed)
	}
	if r.opening != "" {
		// The draft stays put: it can go to the new tab once it is live.
		m.appendNoticeLine("Opening " + r.opening + " · input held until it opens")
		m.followBottom = true
		return false
	}
	isCommand := !strings.Contains(trimmed, "\n") && strings.HasPrefix(trimmed, "/") && !leadingSkillReference(trimmed, r.composerCatalog())
	if !isCommand {
		_, _, restored := m.acceptedRestoredTurn(trimmed)
		if !restored && (hasComposerReferences(trimmed, r.composerCatalog()) || strings.Contains(trimmed, "[image #")) {
			r.prepareComposerAsyncLocked(trimmed)
			return false
		}
	}
	if m.busy || r.state.workspaceChangesPending() {
		r.queueComposerInputLocked(trimmed, isCommand)
		return false
	}
	if isCommand {
		return r.runComposerCommandLocked(trimmed)
	}
	r.submitComposerTurnLocked(trimmed)
	return false
}

// queueComposerInputLocked parks input behind the running turn. Commands
// remain text-only, while prompts are fully prepared before joining the queue.
func (r *managedREPL) queueComposerInputLocked(trimmed string, isCommand bool) {
	m := r.model
	queued := queuedREPLInput{text: trimmed}
	if !isCommand {
		turn, _, reuse := m.acceptedRestoredTurn(trimmed)
		var err error
		if !reuse {
			turn, err = r.prepareManagedTurnLocked(trimmed)
		}
		if err != nil {
			m.appendErrorLine(err.Error())
			return
		}
		queued.turn = &turn
	}
	m.ed.clear()
	r.recordAcceptedInput(trimmed)
	m.queue = append(m.queue, queued)
	m.appendQueuedInput(&m.queue[len(m.queue)-1])
}

// submitComposerTurnLocked starts a turn from the idle composer. A restored
// draft resubmitted unchanged reuses its already-persisted user message.
func (r *managedREPL) submitComposerTurnLocked(trimmed string) {
	m := r.model
	turn, restoredPersistence, reuseRestored := m.acceptedRestoredTurn(trimmed)
	if !reuseRestored {
		var err error
		turn, err = r.prepareManagedTurnLocked(trimmed)
		if err != nil {
			m.appendErrorLine(err.Error())
			return
		}
	}
	select {
	case r.pending <- pendingTurn{model: m, turn: turn}:
		m.ed.clear()
		r.recordAcceptedInput(trimmed)
		m.currentPersistence = restoredPersistence
		m.restoreDraftNext = reuseRestored
		m.clearRestoredDraft()
		m.beginManagedTurn(turn)
	default:
		m.appendErrorLine("turn queue is unavailable")
	}
}

// printableRune returns the single printable rune a keyboard event carries.
// Any multi-character event ID — bracketed key names like "<F1>" as well as
// gotui's bare "Unknown_Mouse_Button" — and any control rune is rejected, so
// stray events never get typed into an input.
func printableRune(e ui.Event) (rune, bool) {
	if e.Type != ui.KeyboardEvent {
		return 0, false
	}
	runes := []rune(e.ID)
	if len(runes) != 1 || runes[0] < 0x20 {
		return 0, false
	}
	return runes[0], true
}

// prepareManagedTurnLocked resolves every attachment, externalizes prepared
// bytes when possible, and validates only this immutable queued turn. Earlier
// images are selected later by llm.Agent's model projection.
// Caller must hold r.model.mu.
func (r *managedREPL) prepareManagedTurnLocked(prompt string) (managedTurnInput, error) {
	attachments, err := r.model.promptAttachments(prompt)
	if err != nil {
		return managedTurnInput{}, fmt.Errorf("error processing attachments: %w", err)
	}
	userMessage, err := buildREPLUserMessage(prompt, attachments)
	if err != nil {
		return managedTurnInput{}, fmt.Errorf("error processing attachments: %w", err)
	}
	if r.state != nil {
		userMessage, err = externalizeMessageImages(r.state.session.Context(), userMessage, r.state.artifactStore)
		if err != nil {
			return managedTurnInput{}, fmt.Errorf("persist attachment: %w", err)
		}
	}
	r.model.rememberArtifactAttachments(userMessage)
	turn := cloneManagedTurn(managedTurnInput{displayText: prompt, userMessage: userMessage})
	if err := messages.ValidateImageMessage(turn.userMessage); err != nil {
		return managedTurnInput{}, err
	}
	return turn, nil
}
