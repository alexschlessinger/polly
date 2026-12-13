package tui

import (
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/commands"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/host"
	"image"
	"strings"
	"time"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/editor"
	ui "github.com/metaspartan/gotui/v5"
)

func (r *managedREPL) requestQuit() {
	host.Nudge(r.quit)
}

// requestSuspend queues a Ctrl-Z suspension on the UI loop, which restores
// the terminal before stopping the foreground process group.
func (r *managedREPL) requestSuspend() {
	host.Nudge(r.suspend)
}

// handleEvent mutates the model in response to a UI event. Returns true on
// quit.
func (r *managedREPL) handleEvent(e ui.Event) bool {
	if e.Type == ui.ResizeEvent {
		// The floating windows sit over polly's pane, wherever that is now,
		// and a window docked beside polly is what resizes polly most.
		r.painter.invalid = true
		r.panes.reflow = true
		r.locateWindows()
		return false
	}

	r.model.mu.Lock()
	defer r.model.mu.Unlock()

	quit := r.handleEventLocked(e)
	if !quit {
		r.model.pruneReferenceSnapshots()
		r.refreshReferenceCompletionLocked()
	}
	return quit
}

func (r *managedREPL) handleEventLocked(e ui.Event) bool {
	m := r.model
	// Confirmation belongs to consecutive presses in this turn and workspace.
	if !m.busy || m.canceling || m.modal != nil || m.hist.Searching() || e.Type == ui.KeyboardEvent && e.ID != m.cancelKey || e.Type == ui.MouseEvent && e.ID == "<MouseLeft>" {
		m.cancelKey = ""
	}
	// Track motion even while a dialog, search, or paste owns input, so hover
	// highlights (grip, thumbs) follow the pointer. Keys never depend on it.
	if e.Type == ui.MouseEvent {
		if mouse, ok := e.Payload.(ui.Mouse); ok {
			next := image.Pt(mouse.X, mouse.Y)
			r.chromeHoverChanged = r.inspectorDragging || r.scrollDrag.pane != ""
			for _, rect := range []image.Rectangle{r.chrome.divider, r.surface.scrollbar.track, r.modalScrollbar.track, r.panelScrollbar.track} {
				r.chromeHoverChanged = r.chromeHoverChanged || next.In(rect) != (r.mousePositionKnown && r.mousePosition.In(rect))
			}
			r.mousePosition = image.Pt(mouse.X, mouse.Y)
			r.mousePositionKnown = true
			r.followPointerFocus(next)
			// A new target under the pointer repaints, like the grip and
			// thumb highlights; motion within one target does not.
			r.chromeHoverChanged = r.chromeHoverChanged || r.hoverTargetAt(next) != r.hover
			if r.passiveDrag(mouse) {
				// Held-button motion is not a click; only an active divider
				// drag consumes it.
				return false
			}
		}
	}
	// Focus reports update notification gating and are never input, whatever
	// mode (paste, search, approval) is active.
	switch e.ID {
	case focusGainedID:
		m.focusKnown, m.focused = true, true
		return false
	case focusLostID:
		m.focusKnown, m.focused = true, false
		r.mousePositionKnown = false
		m.resetAffordances()
		return false
	}
	if e.Type == ui.KeyboardEvent {
		m.affordances.inputAt = time.Now()
		r.keyAt = m.affordances.inputAt
	}

	// The warning that turns run in other tabs holds for the very next
	// quit key only; any other key withdraws it.
	if e.Type == ui.KeyboardEvent && e.ID != "<C-c>" {
		r.quitWarned = false
	}

	// A window of polly's own screen takes the keys with a press and gives
	// them back to whatever else is pressed or typed.
	if r.ownWindowEvent(e) {
		m.cancelKey = ""
		return false
	}
	// Selection and credential modals own all remaining input. In particular,
	// key material never passes through paste handling or the composer.
	if m.modal != nil {
		if r.handleScrollbar(e, true) {
			return false
		}
		r.handleModalEvent(e)
		return false
	}

	// Tab shortcuts work in every mode: a turn or an approval on the tab
	// left behind keeps waiting there.
	if e.Type == ui.KeyboardEvent {
		if i, ok := r.workspaceShortcut(e.ID); ok {
			r.requestShowTabLocked(i)
			return false
		}
	}
	// A detached view's scrollbar is on its own screen, not under this pointer.
	if r.handleInlineActionKey(e) || !r.viewDetached && r.handleScrollbar(e, false) || r.handleInspectorEvent(e) {
		m.cancelKey = ""
		return false
	}
	// The frame is measured once, after the returns that never use it (mouse
	// motion is the most frequent event and needs none of this).
	terminalWidth, terminalHeight := ui.TerminalDimensions()
	if terminalWidth < 1 {
		terminalWidth = 80
	}
	if terminalHeight < 2 {
		terminalHeight = 24
	}
	layout := r.frameLayoutFor(terminalWidth, terminalHeight)
	terminalWidth = layout.mainWidth()
	keys := keyContext{event: e, viewport: max(1, layout.transcriptHeight), width: terminalWidth}
	// Scroll keys work in every mode (idle, busy, approval) so the user
	// can review history without interrupting the agent.
	if handled, quit := r.runKey(scrollPhase, keys); handled {
		return quit
	}
	switch e.ID {
	case "<MouseLeft>":
		if mouse, ok := e.Payload.(ui.Mouse); ok {
			point := image.Pt(mouse.X, mouse.Y)
			if point.In(m.todoLink) {
				r.OpenTodoPanel()
				return false
			}
			if point.In(m.parentLink) {
				r.requestParentLocked()
				return false
			}
			if m.status.modelField.hit(mouse.X, mouse.Y, terminalHeight) {
				r.OpenSetupForm()
				return false
			}
			if m.status.sessionField.hit(mouse.X, mouse.Y, terminalHeight) {
				r.OpenSessionsPicker()
				return false
			}
			if m.status.agentsField.hit(mouse.X, mouse.Y, terminalHeight) {
				r.openAttention()
				return false
			}
			if m.status.contextField.hit(mouse.X, mouse.Y, terminalHeight) {
				r.OpenContextPopover()
				return false
			}
			if r.openReferenceFilesAt(mouse.X, mouse.Y) {
				return false
			}
			if r.openAgentAt(mouse.X, mouse.Y) {
				return false
			}
			if !m.toggleDisclosureAt(mouse.X, mouse.Y, terminalWidth) && !r.toggleToolOutputAt(m, image.Pt(mouse.X, mouse.Y), nil) {
				r.openImageAt(mouse.X, mouse.Y)
			}
		}
		return false
	}

	// Drop any other mouse events (release, drag, unknown buttons). gotui
	// returns "Unknown_Mouse_Button" — a bare string — for events it
	// doesn't recognize, which would otherwise be typed into the prompt
	// by the default input case below.
	if e.Type == ui.MouseEvent {
		return false
	}

	// Bracketed-paste markers bound a run of literal input. While pasting, keys
	// are buffered verbatim — newlines included — instead of triggering
	// actions, so a multi-line paste lands as one prompt rather than firing a
	// submit per line. The buffer is inspected once at the closing marker:
	// terminal drag-drops (a paste that is purely image paths) become
	// attachment tokens; everything else enters the editor as literal text.
	// (gotui drops these markers; our own event pump surfaces them.)
	if e.ID == pasteStartID || e.ID == pasteEndID {
		m.pasting = e.ID == pasteStartID
		if m.pasting {
			m.pasteBuf = m.pasteBuf[:0]
		} else {
			r.flushReferencePasteLocked()
		}
		return false
	}
	if m.pasting {
		m.bufferPasted(e)
		return false
	}

	if r.handleReferenceCompletionKey(e) {
		m.cancelKey = ""
		return false
	}

	// Global keys stay available during turns, searches, and approval prompts.
	if handled, quit := r.runKey(globalPhase, keys); handled {
		return quit
	}

	// Reverse-incremental search owns the keyboard while active, so Ctrl-C
	// cancels the search rather than quitting. Scroll still works (handled above).
	if m.hist.Searching() {
		r.handleSearchKey(e)
		return false
	}

	if r.bench != nil {
		if handled, quit := r.handleBenchEventLocked(e); handled {
			return quit
		}
	}

	// Ctrl-C warns before canceling a turn, then confirms on a second press.
	// A further press while cancellation winds down quits. See handleInterrupt.
	if e.ID == "<C-c>" {
		return r.handleInterrupt()
	}

	// Approval has its own keyset, answered only once the painted prompt is
	// the one being answered.
	if m.approval != nil {
		if m.approval == m.paintedApproval && m.approval.index == m.paintedApprovalIndex {
			r.runKey(approvalPhase, keys)
		}
		return false
	}

	// While a turn is in flight the prompt stays editable so the user can
	// compose the next message; Enter queues it (see submitComposerLocked)
	// rather than submitting immediately. Editing/history/search keys all
	// work as usual.
	if handled, quit := r.runKey(composerPhase, keys); handled {
		return quit
	}
	if ch, ok := printableRune(e); ok {
		m.ed.Insert(ch)
	}
	return false
}

// keyPhase is where in handleEventLocked a binding is consulted: scroll keys
// before any mode owns input, global keys after paste but before search and
// approval, approval keys while a tool approval is pending, composer keys
// last, once the composer has the keyboard.
type keyPhase int

const (
	scrollPhase keyPhase = iota
	globalPhase
	approvalPhase
	composerPhase
)

// keyContext is the frame geometry a binding may need: the transcript rows
// on screen and the main pane's width.
type keyContext struct {
	event           ui.Event
	viewport, width int
}

// keyBinding is one action and the event IDs that trigger it. label names it
// in /keys; an empty label keeps an alias out of the help. run reports quit.
type keyBinding struct {
	keys  []string
	label string
	desc  string
	phase keyPhase
	run   func(r *managedREPL, k keyContext) bool
}

// keyGroup is a /keys section: its bindings, then notes for keys and mouse
// actions that other handlers own (Ctrl-C, dialogs, the inspector, mouse
// affordances, the computed Alt workspace family).
type keyGroup struct {
	title    string
	bindings []keyBinding
	notes    []keyHelpRow
}

type keyHelpRow struct{ key, desc string }

func init() {
	commands.HelpKeyGroups = func() []commands.KeyHelpGroup {
		out := make([]commands.KeyHelpGroup, 0, len(keyTable))
		for _, g := range keyTable {
			rows := g.helpRows()
			helpRows := make([]commands.KeyHelpRow, len(rows))
			for i, r := range rows {
				helpRows[i] = commands.KeyHelpRow{Key: r.key, Desc: r.desc}
			}
			out = append(out, commands.KeyHelpGroup{Title: g.title, Rows: helpRows})
		}
		return out
	}
}

// helpRows is the group's /keys rows: labeled bindings, then notes.
func (g keyGroup) helpRows() []keyHelpRow {
	rows := make([]keyHelpRow, 0, len(g.bindings)+len(g.notes))
	for _, b := range g.bindings {
		if b.label != "" {
			rows = append(rows, keyHelpRow{b.label, b.desc})
		}
	}
	return append(rows, g.notes...)
}

// replKey binds keys to run, which decides whether the REPL quits.
func replKey(label, desc string, phase keyPhase, run func(r *managedREPL, k keyContext) bool, keys ...string) keyBinding {
	return keyBinding{keys: keys, label: label, desc: desc, phase: phase, run: run}
}

// action binds keys to a REPL action that never quits.
func action(label, desc string, phase keyPhase, do func(*managedREPL), keys ...string) keyBinding {
	return replKey(label, desc, phase, func(r *managedREPL, _ keyContext) bool {
		do(r)
		return false
	}, keys...)
}

// editorKey binds composer keys to a line-editor operation.
func editorKey(label, desc string, edit func(*editor.Line), keys ...string) keyBinding {
	return action(label, desc, composerPhase, func(r *managedREPL) { edit(&r.model.ed) }, keys...)
}

// approvalKey binds keys to one answer for the pending tool approval.
func approvalKey(label, desc string, answer byte, keys ...string) keyBinding {
	return action(label, desc, approvalPhase, func(r *managedREPL) { r.model.handleApprovalAnswer(answer) }, keys...)
}

func scrollKey(label, desc string, lines func(viewport int) int, keys ...string) keyBinding {
	return replKey(label, desc, scrollPhase, func(r *managedREPL, k keyContext) bool {
		r.model.scrollByWidth(lines(k.viewport), k.viewport, k.width)
		return false
	}, keys...)
}

// keyTable is the single source for key dispatch and the /keys help. It is
// built in init: the bindings reach the command registry, whose help reads
// the table back, and a package-level initializer would close that cycle.
var (
	keyTable []keyGroup
	keyIndex map[keyPhase]map[string]keyBinding
)

func init() {
	keyTable = keyBindingGroups()
	keyIndex = indexKeyBindings(keyTable)
}

func keyBindingGroups() []keyGroup {
	return []keyGroup{
		{title: "Send and edit", bindings: []keyBinding{
			replKey("Enter", "Send the message", composerPhase, func(r *managedREPL, _ keyContext) bool { return r.submitComposerLocked() }, "<Enter>"),
			editorKey("Ctrl-J", "Insert a newline", func(ed *editor.Line) { ed.Insert('\n') }, "<C-j>"),
			replKey("Tab", "Complete a reference · focus the next open panel", composerPhase, completeOrFocusInspector, "<Tab>"),
			action("Ctrl-R", "Search history", composerPhase, func(r *managedREPL) { r.model.hist.StartSearch() }, "<C-r>"),
			action("Ctrl-V", "Attach the clipboard image", composerPhase, func(r *managedREPL) { r.captureClipboardToComposer() }, "<C-v>"),
			action("Ctrl-L", "Clear the display", composerPhase, func(r *managedREPL) { r.model.clearScreen() }, "<C-l>"),
			// tcell runs the terminal in raw mode, so the terminal driver cannot
			// turn Ctrl-Z into SIGTSTP. Suspension is queued on the UI loop, which
			// restores the terminal before stopping the foreground process group.
			action("Ctrl-Z", "Suspend to the shell (fg resumes)", globalPhase, (*managedREPL).requestSuspend, "<C-z>"),
			// Escape cancels an in-flight turn like Ctrl-C, but never quits.
			action("Esc", "Dismiss a dialog, search, or the inspector · interrupt", composerPhase, func(r *managedREPL) {
				if r.model.busy && !r.model.canceling {
					r.confirmCancelBusyTurn("<Escape>")
				}
			}, "<Escape>"),
			editorKey("Home Ctrl-A", "Line start", (*editor.Line).Home, "<Home>", "<C-a>"),
			action("End Ctrl-E", "Line end · scroll to the bottom", composerPhase, func(r *managedREPL) {
				r.model.ed.End()
				r.model.scrollToBottom()
			}, "<End>", "<C-e>"),
			editorKey("Ctrl-U", "Clear to the line start", (*editor.Line).KillToStart, "<C-u>"),
			editorKey("Ctrl-K", "Clear to the line end", (*editor.Line).KillToEnd, "<C-k>"),
			editorKey("Ctrl-W", "Delete the previous word", (*editor.Line).DeleteWordBackward, "<C-w>"),
			editorKey("Alt-D", "Delete the next word", (*editor.Line).DeleteWordForward, "<M-d>"),
			editorKey("Alt-B", "Previous word", (*editor.Line).WordLeft, "<M-b>"),
			editorKey("Alt-F", "Next word", (*editor.Line).WordRight, "<M-f>"),
			editorKey("Ctrl-D Delete", "Delete the next character", (*editor.Line).DeleteForward, "<C-d>", "<Delete>"),
			editorKey("", "", (*editor.Line).Backspace, "<Backspace>", "<C-h>"),
			editorKey("", "", (*editor.Line).Left, "<Left>"),
			editorKey("", "", (*editor.Line).Right, "<Right>"),
			editorKey("", "", func(ed *editor.Line) { ed.Insert(' ') }, "<Space>"),
		}, notes: []keyHelpRow{
			{"Ctrl-C", "Press twice to cancel · again to quit"},
		}},
		{title: "Navigate", bindings: []keyBinding{
			// Move within a multi-line prompt; recall history only from its first
			// or last line (zsh up-line-or-history).
			action("Up", "Move up a line or recall older history", composerPhase, func(r *managedREPL) {
				if !r.model.ed.Up() {
					r.model.historyUp()
				}
			}, "<Up>"),
			action("Down", "Move down a line or recall newer history", composerPhase, func(r *managedREPL) {
				if !r.model.ed.Down() {
					r.model.historyDown()
				}
			}, "<Down>"),
			scrollKey("PgUp", "Page the transcript up · the inspector when focused", func(v int) int { return -v / 2 }, "<PageUp>"),
			scrollKey("PgDn", "Page the transcript down · the inspector when focused", func(v int) int { return v / 2 }, "<PageDown>"),
			scrollKey("", "", func(int) int { return -3 }, "<MouseWheelUp>"),
			scrollKey("", "", func(int) int { return 3 }, "<MouseWheelDown>"),
			// Ctrl-G opens the root-session list.
			action("Ctrl-G", "Open the sessions picker", composerPhase, func(r *managedREPL) {
				r.OpenSessionsPicker()
			}, "<C-g>"),
		}, notes: []keyHelpRow{
			{"Alt-1..9 Alt-] Alt-[", "Switch open sessions"},
			{"Shift-drag", "Select terminal text"},
		}},
		{title: "Agent panel", bindings: []keyBinding{
			// Collapses or expands every chunk of activity in the view the
			// keys address — the inspector's selected view while it has
			// focus, otherwise the visible conversation — and holds that
			// state for activity that arrives later.
			replKey("Ctrl-O", "Collapse or expand all activity", globalPhase, (*managedREPL).toggleSelectedViewDisclosures, "<C-o>"),
		}, notes: []keyHelpRow{
			{"Left / Right", "Navigate agents or switch swarm sections"},
			{"Alt-P", "Dock the focused panel, or float it again"},
			{"Shift-Tab", "Inline/panel actions: Left/Right choose, Enter activates"},
			{"PgUp / PgDn", "Reach offscreen actions · Esc leaves inline selection"},
			{"Output pages", "Previous/Next reads all recorded output"},
			{"Backspace", "Return to the agent panel parent"},
			{"Click task marks", "Open the checklist · PLAN and /todo also open it"},
			{"Click header", "Fold or open that run of calls"},
			{"Click thought row", "Show or hide that step's thinking"},
			{"Click tool row", "Show or hide its output inline"},
			{"Click agent", "Open its conversation"},
			{"Click thumbnail", "Open the image"},
			{"Fold state", "New activity follows the last Ctrl-O press"},
		}},
		{title: "Approve", bindings: []keyBinding{
			approvalKey("y", "Allow", 'y', "y", "Y"),
			approvalKey("n Enter Esc", "Deny", 'n', "n", "N", "<Enter>", "<Escape>"),
			approvalKey("a", "Allow the rest of the batch", 'a', "a", "A"),
		}},
	}
}

// toggleSelectedViewDisclosures is Ctrl-O: it collapses or expands every
// chunk of the focused pane, without changing the conversation beside an
// inspector. Caller holds r.model.mu. Reports quit, which it never does.
func (r *managedREPL) toggleSelectedViewDisclosures(k keyContext) bool {
	if !r.inspectorFocused() {
		if r.model.toggleAllDisclosures(k.width) {
			r.model.noteDepth(r.model.depth)
		}
		return false
	}
	// A focused inspector owns the key even while its projection is still
	// landing: the conversation behind it is never the fallback.
	r.toggleViewDisclosures()
	return false
}

// toggleViewDisclosures collapses or expands every chunk of the inspected
// view. Caller holds r.model.mu.
func (r *managedREPL) toggleViewDisclosures() {
	// The inspector pane wraps its own activity, at the width the click
	// path lays it out with. The toggle runs on a projection copy whose
	// state dies with it, so the bulk state is carried back into the view
	// state along with the cleared hand folds, where later projections
	// re-apply them.
	s := r.workspace().viewState(r.workspace().inspector.target)
	r.mutateInspectedView(func(m *replModel) bool {
		if !m.toggleAllDisclosures(r.surface.inner.Dx()) {
			return false
		}
		s.depth = m.depth
		r.model.noteDepth(m.depth)
		return true
	})
}

// completeOrFocusInspector is Tab: an open inspector receives focus without
// changing the composer draft. Otherwise it completes with the live command
// context so completers can see session state (loaded tools for "/tools show").
// Inline completion fills the longest common prefix; when matches remain, the
// choices go into the popup so Up/Down and another Tab or Enter insert them.
func completeOrFocusInspector(r *managedREPL, _ keyContext) bool {
	m := r.model
	// The first open panel takes the keys, on polly's own screen or in a
	// window of the host's, without the draft changing: always beside an
	// inspector in polly's frame, and otherwise unless a slash command is
	// being typed, which Tab completes.
	if r.framed() && !r.workspace().inspector.searching || !strings.HasPrefix(m.ed.Text(), "/") {
		if r.tabToNextPanel(noPanel, false) {
			return false
		}
	}
	cur := m.ed.Text()
	ctx := newManagedReplCommandContext(r)
	if completed, matches, ok := commands.DefaultReplCommands.Complete(cur, ctx); ok {
		if completed != cur {
			m.ed.SetText(completed)
		}
		if len(matches) > 1 {
			r.openArgChoices()
		}
		return false
	}
	if strings.HasPrefix(cur, "/") {
		// A slash command with no completer matches: Tab does nothing rather
		// than dropping a literal tab into the input.
		return false
	}
	m.ed.Insert('\t')
	return false
}

func indexKeyBindings(groups []keyGroup) map[keyPhase]map[string]keyBinding {
	index := make(map[keyPhase]map[string]keyBinding)
	for _, g := range groups {
		for _, b := range g.bindings {
			if index[b.phase] == nil {
				index[b.phase] = make(map[string]keyBinding)
			}
			for _, id := range b.keys {
				index[b.phase][id] = b
			}
		}
	}
	return index
}

// runKey dispatches the event to the binding registered for phase, if any.
// Caller must hold r.model.mu.
func (r *managedREPL) runKey(phase keyPhase, k keyContext) (handled, quit bool) {
	b, ok := keyIndex[phase][k.event.ID]
	if !ok {
		return false, false
	}
	return true, b.run(r, k)
}

// passiveDrag reports held-button motion that no divider or scrollbar drag
// owns: it updates the pointer and nothing else.
func (r *managedREPL) passiveDrag(mouse ui.Mouse) bool {
	return mouse.Drag && !r.inspectorDragging && r.scrollDrag.pane == ""
}
