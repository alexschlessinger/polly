package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/appconfig"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/turnui"
	"image"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/editor"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/style"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/termimg"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/turnfmt"
	"github.com/alexschlessinger/pollytool/internal/filelock"
	"github.com/alexschlessinger/pollytool/messages"
	"github.com/alexschlessinger/pollytool/tools"
	rw "github.com/mattn/go-runewidth"
	ui "github.com/metaspartan/gotui/v5"
)

func TestSelectConversationMode(t *testing.T) {
	cases := []struct {
		name      string
		config    *appconfig.Config
		stdinData bool
		want      turnui.ConversationMode
		wantErr   bool
	}{
		{"prompt set → oneshot", &appconfig.Config{PromptSet: true}, false, turnui.ConversationModeOneShot, false},
		{"stdin available → oneshot", &appconfig.Config{}, true, turnui.ConversationModeOneShot, false},
		{"no input, no constraints → repl", &appconfig.Config{}, false, turnui.ConversationModeREPL, false},
		{"files require prompt", &appconfig.Config{Files: []string{"x"}}, false, turnui.ConversationModeOneShot, true},
		{"schema requires prompt", &appconfig.Config{SchemaPath: "x.json"}, false, turnui.ConversationModeOneShot, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := selectConversationMode(tc.config, tc.stdinData)
			if tc.wantErr {
				if err == nil {
					t.Fatal("expected error, got nil")
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tc.want {
				t.Fatalf("got %v want %v", got, tc.want)
			}
		})
	}
}

func TestResolveConversationInputPipedStdin(t *testing.T) {
	cases := []struct {
		name       string
		config     *appconfig.Config
		stdin      string
		wantPrompt string
		wantPiped  string
	}{
		{"prompt and piped input", &appconfig.Config{PromptSet: true, Prompt: "explain this changeset"}, "diff --git a/x b/x\r\n+added\n", "explain this changeset", "diff --git a/x b/x\n+added"},
		{"piped input alone is the prompt", &appconfig.Config{}, "hello\n", "hello", ""},
		{"empty prompt takes piped input", &appconfig.Config{PromptSet: true}, "hello\n", "hello", ""},
		{"empty pipe attaches nothing", &appconfig.Config{PromptSet: true, Prompt: "hi"}, "", "hi", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var input conversationInput
			var err error
			withStdin(t, tc.stdin, func() { input, err = resolveConversationInput(tc.config) })
			if err != nil {
				t.Fatal(err)
			}
			if input.mode != turnui.ConversationModeOneShot || input.prompt != tc.wantPrompt {
				t.Fatalf("input = %+v, want one-shot prompt %q", input, tc.wantPrompt)
			}
			if tc.wantPiped == "" {
				if len(input.attached) != 0 {
					t.Fatalf("attached = %+v, want none", input.attached)
				}
				return
			}
			if len(input.attached) != 1 || input.attached[0].FileName != "stdin" || !strings.Contains(input.attached[0].Text, "\n"+tc.wantPiped+"\nEnd piped input.") {
				t.Fatalf("attached = %+v, want piped %q", input.attached, tc.wantPiped)
			}
			msg, err := buildMessageWithFiles(input.prompt, nil, input.attached...)
			if err != nil {
				t.Fatal(err)
			}
			if len(msg.Parts) != 2 || msg.Parts[0].Text != tc.wantPrompt || msg.Parts[1].FileName != "stdin" {
				t.Fatalf("message parts = %+v, want the prompt then the piped input", msg.Parts)
			}
			if display, _, _, _ := historyUserSummary(msg); display != tc.wantPrompt+" [attached: stdin]" {
				t.Fatalf("resumed display = %q", display)
			}
		})
	}
}

func TestValidateREPLConfigRejectsBoth(t *testing.T) {
	err := validateREPLConfig(&appconfig.Config{Files: []string{"a"}, SchemaPath: "s.json"})
	if err == nil || !strings.Contains(err.Error(), "--file") || !strings.Contains(err.Error(), "--schema") {
		t.Fatalf("expected combined message, got %v", err)
	}
}

func TestReplModelHistoryNavigation(t *testing.T) {
	m := newReplModel()
	m.hist.SetEntries([]string{"first", "second"})
	m.ed.SetText("draft")

	m.historyUp()
	if m.ed.Text() != "second" {
		t.Fatalf("first up should land on 'second', got %q", m.ed.Text())
	}
	m.historyUp()
	if m.ed.Text() != "first" {
		t.Fatalf("second up should land on 'first', got %q", m.ed.Text())
	}
	m.historyUp()
	if m.ed.Text() != "first" {
		t.Fatalf("upper bound should stay on 'first', got %q", m.ed.Text())
	}
	m.historyDown()
	if m.ed.Text() != "second" {
		t.Fatalf("down should return to 'second', got %q", m.ed.Text())
	}
	m.historyDown()
	if m.ed.Text() != "draft" {
		t.Fatalf("down past last should restore draft, got %q", m.ed.Text())
	}
}

func TestReplModelHistoryWorksWhileBusy(t *testing.T) {
	// The prompt stays editable during a turn, so history recall must work too
	// (the user can compose/queue the next message while the model runs).
	m := newReplModel()
	m.hist.SetEntries([]string{"one"})
	m.busy = true
	m.historyUp()
	if m.ed.Text() != "one" {
		t.Fatalf("history recall while busy = %q, want \"one\"", m.ed.Text())
	}
}

func TestReplModelAppendAssistantStreaming(t *testing.T) {
	m := newReplModel()
	m.appendAssistant("Hello ")
	m.appendAssistant("world")
	m.renderPendingMarkdown()
	if len(m.transcript) != 1 {
		t.Fatalf("streaming should accumulate into one entry, got %d", len(m.transcript))
	}
	if m.transcript[0].text != "Hello world" {
		t.Fatalf("got %q", m.transcript[0].text)
	}

	m.appendLine("tool started")
	m.appendAssistant("after-tool")
	if len(m.transcript) != 3 {
		t.Fatalf("expected new assistant entry after non-assistant line, got %d", len(m.transcript))
	}
}

func TestReplModelApprovalFlow(t *testing.T) {
	m := newReplModel()
	reply := make(chan []bool, 1)
	m.approval = &approvalState{
		calls: []messages.ChatMessageToolCall{{Name: "a"}, {Name: "b"}, {Name: "c"}},
		reply: reply,
	}

	m.handleApprovalAnswer('y')
	if m.approval == nil || m.approval.index != 1 {
		t.Fatalf("first yes should advance, got %+v", m.approval)
	}
	m.handleApprovalAnswer('n')
	if m.approval.index != 2 {
		t.Fatalf("no should advance, got %+v", m.approval)
	}
	m.handleApprovalAnswer('y')
	if m.approval != nil {
		t.Fatalf("final answer should clear approval, got %+v", m.approval)
	}
	got := <-reply
	want := []bool{true, false, true}
	if len(got) != 3 || got[0] != want[0] || got[1] != want[1] || got[2] != want[2] {
		t.Fatalf("got %v want %v", got, want)
	}
}

func TestReplModelApprovalAcceptAllShortCircuits(t *testing.T) {
	m := newReplModel()
	reply := make(chan []bool, 1)
	m.approval = &approvalState{
		calls: []messages.ChatMessageToolCall{{Name: "a"}, {Name: "b"}},
		reply: reply,
	}
	m.handleApprovalAnswer('a')
	if m.approval != nil {
		t.Fatalf("a should clear approval")
	}
	got := <-reply
	if len(got) != 2 || !got[0] || !got[1] {
		t.Fatalf("a should approve all, got %v", got)
	}
}

func TestLineEditorWordOps(t *testing.T) {
	var e editor.Line
	e.SetText("foo bar baz")

	// deleteWordBackward from end removes "baz".
	e.DeleteWordBackward()
	if e.Text() != "foo bar " {
		t.Fatalf("deleteWordBackward = %q", e.Text())
	}

	// wordLeft hops to the start of "bar"; another to start of "foo".
	e.WordLeft()
	if e.Cursor() != 4 {
		t.Fatalf("wordLeft cursor = %d, want 4", e.Cursor())
	}
	e.WordLeft()
	if e.Cursor() != 0 {
		t.Fatalf("second wordLeft cursor = %d, want 0", e.Cursor())
	}

	// deleteWordForward from start removes "foo" (cursor stays put).
	e.DeleteWordForward()
	if e.Text() != " bar " {
		t.Fatalf("deleteWordForward = %q", e.Text())
	}
	if e.Cursor() != 0 {
		t.Fatalf("deleteWordForward moved cursor to %d", e.Cursor())
	}

	// wordRight skips the leading space and lands past "bar".
	e.WordRight()
	if e.Cursor() != 4 {
		t.Fatalf("wordRight cursor = %d, want 4", e.Cursor())
	}
}

func TestLineEditorKillAndInsert(t *testing.T) {
	var e editor.Line
	e.SetText("hello world")
	e.Home()
	e.Right()
	e.Right()
	e.KillToEnd()
	if e.Text() != "he" {
		t.Fatalf("killToEnd = %q", e.Text())
	}
	e.KillToStart()
	if e.Text() != "" || e.Cursor() != 0 {
		t.Fatalf("killToStart = %q cursor %d", e.Text(), e.Cursor())
	}
	e.Insert('x')
	e.Insert('y')
	if e.Text() != "xy" || e.Cursor() != 2 {
		t.Fatalf("insert = %q cursor %d", e.Text(), e.Cursor())
	}
}

func TestLineEditorVerticalMove(t *testing.T) {
	var e editor.Line
	e.SetText("abcde\nfg\nhijkl") // lines of length 5, 2, 5
	// Cursor is at the very end (line 2, col 5).

	// up from the last line clamps to the short middle line's end (col 2)...
	if !e.Up() {
		t.Fatal("up from last line should move within the buffer")
	}
	if e.Cursor() != 8 { // "abcde\n" = 6, "fg" end at 8
		t.Fatalf("up landed at cursor %d, want 8 (end of \"fg\")", e.Cursor())
	}
	// ...but the goal column (5) is remembered, so a second up restores col 5
	// on the long first line rather than staying at the clamped col 2.
	if !e.Up() {
		t.Fatal("second up should move to the first line")
	}
	if e.Cursor() != 5 { // col 5 on "abcde"
		t.Fatalf("second up landed at cursor %d, want 5 (goal column held)", e.Cursor())
	}
	// up on the first line reports no movement (caller recalls history).
	if e.Up() {
		t.Fatal("up on the first line should return false")
	}
	if e.Cursor() != 5 {
		t.Fatalf("failed up moved cursor to %d", e.Cursor())
	}

	// down mirrors: back to the clamped middle line, then col 5 on the last line.
	if !e.Down() || e.Cursor() != 8 {
		t.Fatalf("down to middle line: cursor %d, want 8", e.Cursor())
	}
	if !e.Down() || e.Cursor() != 14 { // "abcde\nfg\n" = 9, col 5 -> 14
		t.Fatalf("down to last line: cursor %d, want 14", e.Cursor())
	}
	if e.Down() {
		t.Fatal("down on the last line should return false")
	}

	// A horizontal move resets the goal column, so the next up uses the new col.
	e.SetText("abcde\nfg\nhijkl")
	e.Up()       // -> col 2 on "fg" (goal 5)
	e.Left()     // -> col 1, goal reset
	if !e.Up() { // -> col 1 on "abcde"
		t.Fatal("up after left should move")
	}
	if e.Cursor() != 1 {
		t.Fatalf("up after left landed at cursor %d, want 1 (goal recomputed)", e.Cursor())
	}
}

func TestHandleEventUpDownLineThenHistory(t *testing.T) {
	r := &managedREPL{model: newReplModel()}
	m := r.model
	m.hist.SetEntries([]string{"old one", "old two"})

	m.ed.SetText("first\nsecond") // cursor at end (line 1)

	up := ui.Event{Type: ui.KeyboardEvent, ID: "<Up>"}

	// First Up moves within the buffer to the first line — history untouched.
	r.handleEvent(up)
	if m.ed.Text() != "first\nsecond" {
		t.Fatalf("Up within buffer altered text: %q", m.ed.Text())
	}
	if m.hist.Index() != -1 {
		t.Fatalf("Up within buffer touched history (idx %d)", m.hist.Index())
	}
	if row, _ := m.inputCursorRowCol(); row != 0 {
		t.Fatalf("cursor row after Up = %d, want 0", row)
	}

	// Now on the first line: another Up recalls the newest history entry.
	r.handleEvent(up)
	if m.ed.Text() != "old two" {
		t.Fatalf("Up on first line should recall history, got %q", m.ed.Text())
	}
}

func TestToolErrorLineRendering(t *testing.T) {
	line := toolErrorLine("bash", "1.4s", "exit 1")

	if strings.Contains(line, "\n") {
		t.Fatalf("error line should not wrap into multiple rows: %q", line)
	}
	for _, want := range []string{"bash", "1.4s", "exit 1"} {
		if !strings.Contains(line, want) {
			t.Errorf("error line %q missing %q", line, want)
		}
	}
	if got := plainStyledText(line); got != "  ✗ bash · exit 1 · 1.4s" {
		t.Fatalf("error line = %q, want label · meta · duration", got)
	}
	// Display is only ✗, command, exit code, and time — no tool output.
	for _, unwanted := range []string{"line one", "fatal: the real error"} {
		if strings.Contains(line, unwanted) {
			t.Errorf("error line should not include %q: %q", unwanted, line)
		}
	}
}

func TestRunningToolLine(t *testing.T) {
	line := runningToolLine("bash sleep 30", 15500*time.Millisecond)
	for _, want := range []string{"→", "bash sleep 30", "15.5s"} {
		if !strings.Contains(line, want) {
			t.Errorf("running tool line %q missing %q", line, want)
		}
	}
	// The arrow breathes: it's a themed hue whose modifier comes from the pulse.
	hasPulseMod := false
	for _, mod := range arrowPulse {
		if strings.Contains(line, "→](fg:run,mod:"+mod+")") {
			hasPulseMod = true
			break
		}
	}
	if !hasPulseMod {
		t.Errorf("arrow should use a pulse modifier: %q", line)
	}
}

func TestActiveToolLifecycle(t *testing.T) {
	m := newReplModel()

	// Starting a tool adds one folded chunk and tracks its semantic row.
	m.appendToolStartLine("id1", "bash sleep 30")
	if len(m.transcript) != 1 || len(m.activeTools) != 1 {
		t.Fatalf("after start: %d transcript, %d active", len(m.transcript), len(m.activeTools))
	}
	if m.activeTools[0].row != 0 {
		t.Fatalf("active tool row = %d, want 0", m.activeTools[0].row)
	}
	record := m.currentToolDisclosure()
	if record == nil || m.lineOpenOf(record) || len(record.rows) != 1 {
		t.Fatalf("started disclosure = %#v transcript=%#v", record, m.transcript)
	}

	// A render frame updates the semantic row. The folded chunk is its header
	// alone and carries no timer; the open chunk's row shows the elapsed time.
	m.activeTools[0].started = m.activeTools[0].started.Add(-15500 * time.Millisecond)
	m.refreshActiveTools()
	if !strings.Contains(record.rows[0].line, "15.5s") {
		t.Fatalf("live row did not update: %q", record.rows[0].line)
	}
	if folded := activityText(t, m, 80, 0); strings.Contains(folded, "\n") || strings.Contains(folded, "15.5s") {
		t.Fatalf("folded chunk leaked its call's row or timer: %q", folded)
	}
	if !m.toggleToolDisclosure(record.id) {
		t.Fatal("the chunk did not open")
	}
	if open := activityText(t, m, 80, 0); !strings.Contains(open, "15.5s") {
		t.Fatalf("open chunk missing elapsed: %q", open)
	}

	// Finishing frees the active slot and freezes the same semantic row.
	row, ok := m.takeActiveTool("id1")
	if !ok || row != 0 {
		t.Fatalf("takeActiveTool = (%d, %v), want (0, true)", row, ok)
	}
	if len(m.activeTools) != 0 {
		t.Fatalf("active tools should be empty, got %d", len(m.activeTools))
	}
	record.rows[row].line = toolOKLine("bash sleep 30", "30.0s", "")
	record.rows[row].settled = true
	m.refreshToolDisclosure(record)
	if len(m.transcript) != 1 || !strings.Contains(m.transcript[0].text, "✓") {
		t.Fatalf("finalized transcript = %v", m.transcript)
	}
}

func TestTakeActiveToolMatchesByIDWithFallback(t *testing.T) {
	m := newReplModel()
	m.appendToolStartLine("a", "bash one") // row 0
	m.appendToolStartLine("b", "bash two") // row 1

	// Out-of-order finish: the second tool's id resolves to its own row.
	if idx, ok := m.takeActiveTool("b"); !ok || idx != 1 {
		t.Fatalf("take(b) = (%d, %v), want (1, true)", idx, ok)
	}
	// An unknown id falls back to the oldest still-running entry (a@0).
	if idx, ok := m.takeActiveTool("missing"); !ok || idx != 0 {
		t.Fatalf("take(missing) = (%d, %v), want (0, true)", idx, ok)
	}
	if _, ok := m.takeActiveTool("anything"); ok {
		t.Fatalf("take on empty should report false")
	}
}

func TestStatusRowShowsLiveTimer(t *testing.T) {
	// While a turn runs, the elapsed timer sits at the far left of the status
	// row; the static context fields stay right-aligned and unchanged.
	plain := func(s string) string {
		var b strings.Builder
		for _, c := range ui.ParseStyles(s, ui.NewStyle(ui.ColorWhite)) {
			b.WriteRune(c.Rune)
		}
		return b.String()
	}

	m := newReplModel()
	m.status.modelName = "gpt-mini"
	m.status.contextName = "ctx"

	idle := plain(m.statusRow(120))
	if strings.HasPrefix(strings.TrimSpace(idle), "0.0s") {
		t.Fatalf("idle status row should not show a timer: %q", idle)
	}

	m.busy = true
	m.turnStarted = time.Now()
	for _, st := range []turnfmt.State{turnfmt.StateWaiting, turnfmt.StateThinking, turnfmt.StateStreaming, turnfmt.StateTool} {
		m.state = st
		row := plain(m.statusRow(120))
		if !strings.HasPrefix(row, "0.0s") {
			t.Fatalf("busy status row for state %v = %q, want timer at left", st, row)
		}
		if !strings.Contains(row, "gpt-mini") || !strings.Contains(row, "ctx") {
			t.Fatalf("busy status row for state %v lost static fields: %q", st, row)
		}
	}
}

func TestStatusRowKeepsStaticFieldsFixed(t *testing.T) {
	// Static context stays right-aligned across idle and active states, so the
	// model/context do not jump horizontally when a completion settles.
	plain := func(s string) string {
		var b strings.Builder
		for _, c := range ui.ParseStyles(s, ui.NewStyle(ui.ColorWhite)) {
			b.WriteRune(c.Rune)
		}
		return b.String()
	}

	// Display column of "gpt-mini" — measured in runes, since the spinner glyph
	// and middle-dot separators are multibyte (a byte offset would mislead).
	col := func(s string) int {
		p := plain(s)
		i := strings.Index(p, "gpt-mini")
		if i < 0 {
			t.Fatalf("model name missing from bar %q", p)
		}
		return len([]rune(p[:i]))
	}

	m := newReplModel()
	m.status.modelName = "gpt-mini"
	m.status.contextName = "ctx"

	idleCol := col(m.statusRow(120))

	m.busy = true
	busyCol := -1
	for _, st := range []turnfmt.State{turnfmt.StateWaiting, turnfmt.StateThinking, turnfmt.StateStreaming, turnfmt.StateTool} {
		m.state = st
		m.turnStarted = time.Now()
		c := col(m.statusRow(120))
		if busyCol == -1 {
			busyCol = c
		} else if c != busyCol {
			t.Fatalf("model shifted between states: %d vs %d (state %v)", busyCol, c, st)
		}
	}
	if idleCol != busyCol {
		t.Fatalf("static fields shifted at completion: idle %d, busy %d", idleCol, busyCol)
	}
}

func TestCompleteSlash(t *testing.T) {
	cases := []struct {
		in            string
		wantOK        bool
		wantCompleted string
		wantMatches   []string
	}{
		// Unique prefix completes to the full command.
		{"/h", true, "/help", []string{"/help"}},
		{"/e", true, "/exit", []string{"/exit"}},
		{"/q", true, "/quit", []string{"/quit"}},
		// Bare "/" matches everything; common prefix is just "/" (no progress).
		{"/", true, "/", slashCommands},
		// "/c" matches display, compaction, and context commands.
		{"/c", true, "/c", []string{"/clear", "/close", "/compact", "/context", "/copy"}},
		{"/cl", true, "/cl", []string{"/clear", "/close"}},
		{"/cle", true, "/clear", []string{"/clear"}},
		// "/t" is ambiguous between themes, titles, todos, and tools.
		{"/t", true, "/t", []string{"/theme", "/title", "/todo", "/tools"}},
		{"/th", true, "/theme", []string{"/theme"}},
		{"/ti", true, "/title", []string{"/title"}},
		{"/to", true, "/to", []string{"/todo", "/tools"}},
		{"/tod", true, "/todo", []string{"/todo"}},
		{"/pl", true, "/plan", []string{"/plan"}},
		// Already complete stays put but still reports its single match.
		{"/help", true, "/help", []string{"/help"}},
		// No completion when it isn't a bare slash token.
		{"hello", false, "", nil},
		{"/help me", false, "", nil},
		{"/zzz", false, "", nil},
	}
	for _, c := range cases {
		completed, matches, ok := completeSlash(c.in)
		if ok != c.wantOK {
			t.Errorf("completeSlash(%q) ok = %v, want %v", c.in, ok, c.wantOK)
			continue
		}
		if !ok {
			continue
		}
		if completed != c.wantCompleted {
			t.Errorf("completeSlash(%q) completed = %q, want %q", c.in, completed, c.wantCompleted)
		}
		if strings.Join(matches, ",") != strings.Join(c.wantMatches, ",") {
			t.Errorf("completeSlash(%q) matches = %v, want %v", c.in, matches, c.wantMatches)
		}
	}
}

func TestHandleEventTabCompletesAndLists(t *testing.T) {
	r := &managedREPL{model: newReplModel()}

	// Unique prefix: Tab fills in the whole command.
	r.model.ed.SetText("/h")
	r.handleEvent(ui.Event{Type: ui.KeyboardEvent, ID: "<Tab>"})
	if got := r.model.ed.Text(); got != "/help" {
		t.Fatalf("after Tab on /h, input = %q, want /help", got)
	}

	// Ambiguous bare "/": Tab can't extend, so the candidates live in the
	// completion popup.
	r.model.ed.SetText("/")
	r.handleEvent(ui.Event{Type: ui.KeyboardEvent, ID: "<Tab>"})
	if got := r.model.ed.Text(); got != "/" {
		t.Fatalf("after Tab on /, input = %q, want / unchanged", got)
	}
	if !popupHasChoice(r.model.referencesPopup, "/help") {
		t.Fatalf("completion popup should list /help, got %#v", r.model.referencesPopup)
	}
	if len(r.model.transcript) != 0 {
		t.Fatalf("completion popup should not append transcript lines, got %v", r.model.transcript)
	}

	// Non-slash text: Tab inserts a literal tab (legacy behavior).
	r.model.ed.SetText("ab")
	r.handleEvent(ui.Event{Type: ui.KeyboardEvent, ID: "<Tab>"})
	if got := r.model.ed.Text(); got != "ab\t" {
		t.Fatalf("after Tab on ab, input = %q, want ab\\t", got)
	}
}

func TestHandleEventSlashOpensPopupOnInsert(t *testing.T) {
	r := newManagedREPL(&appconfig.Config{}, "ctx", 0, 0)
	send := func(id string) { r.handleEvent(ui.Event{Type: ui.KeyboardEvent, ID: id}) }

	send("/")
	if got := r.model.ed.Text(); got != "/" {
		t.Fatalf("after typing /, input = %q, want /", got)
	}
	if !popupHasChoice(r.model.referencesPopup, "/help") {
		t.Fatalf("typing / should open the command popup, got %#v", r.model.referencesPopup)
	}
	if len(r.model.transcript) != 0 {
		t.Fatalf("typing / should not append transcript lines, got %v", r.model.transcript)
	}
	if got := r.model.visibleTranscript(3); got != "" {
		t.Fatalf("visible transcript = %q, want no command list outside the popup", got)
	}

	r.model.ed.SetText("ask")
	send("/")
	if got := r.model.ed.Text(); got != "ask/" {
		t.Fatalf("after typing / mid-input, input = %q, want ask/", got)
	}
	if r.model.referencesPopup != nil {
		t.Fatalf("typing / mid-input should not open the popup, got %#v", r.model.referencesPopup)
	}
	if len(r.model.transcript) != 0 {
		t.Fatalf("typing / mid-input should not list commands, got %v", r.model.transcript)
	}
}

func TestPopupDismissesOnBackspaceEnterAndHistory(t *testing.T) {
	r := newManagedREPL(&appconfig.Config{}, "ctx", 0, 0)
	send := func(id string) { r.handleEvent(ui.Event{Type: ui.KeyboardEvent, ID: id}) }

	send("/")
	send("<Backspace>")
	if got := r.model.ed.Text(); got != "" {
		t.Fatalf("after backspacing /, input = %q, want empty", got)
	}
	if r.model.referencesPopup != nil {
		t.Fatalf("popup should close after backspace, got %#v", r.model.referencesPopup)
	}
	if got := r.model.visibleTranscript(3); got != "" {
		t.Fatalf("visible transcript should be empty, got %q", got)
	}

	// Enter accepts the highlighted choice instead of sending the draft.
	send("/")
	for _, ch := range "hel" {
		send(string(ch))
	}
	send("<Enter>")
	if got := r.model.ed.Text(); got != "/help " {
		t.Fatalf("after Enter on /hel, input = %q, want /help␠", got)
	}
	if _, ok := r.takePending(); ok {
		t.Fatal("accepting a choice submitted a prompt")
	}
	send("<Enter>") // execute it
	if r.model.referencesPopup != nil {
		t.Fatalf("popup should stay dismissed after submit, got %#v", r.model.referencesPopup)
	}

	r.model.ed.Clear()
	clearTranscriptForTest(r.model)
	r.model.visual.invalidate()
	r.model.hist.SetEntries([]string{"hello"})
	send("/")
	send("<Escape>") // arrows return to history after dismissing completion
	send("<Up>")
	if got := r.model.ed.Text(); got != "hello" {
		t.Fatalf("history recall = %q, want hello", got)
	}
	if r.model.referencesPopup != nil {
		t.Fatalf("popup should stay dismissed after history recall, got %#v", r.model.referencesPopup)
	}
}

func TestPopupLiveFilterAndEscape(t *testing.T) {
	r := newManagedREPL(&appconfig.Config{}, "ctx", 0, 0)
	send := func(id string) { r.handleEvent(ui.Event{Type: ui.KeyboardEvent, ID: id}) }

	// The popup narrows with each typed rune, no Tab required.
	send("/")
	if !popupHasChoice(r.model.referencesPopup, "/help") {
		t.Fatalf("typing / should open the popup, got %#v", r.model.referencesPopup)
	}
	send("t")
	if !popupHasChoice(r.model.referencesPopup, "/tools") {
		t.Fatalf("typing /t should narrow the popup to /tools, got %#v", r.model.referencesPopup)
	}

	// Escape hides the popup without touching the input…
	send("<Escape>")
	if got := r.model.ed.Text(); got != "/t" {
		t.Fatalf("escape changed input to %q", got)
	}
	if r.model.referencesPopup != nil {
		t.Fatalf("escape should dismiss the popup, got %#v", r.model.referencesPopup)
	}

	// …and the next edit brings it back.
	send("o")
	if !popupHasChoice(r.model.referencesPopup, "/tools") {
		t.Fatalf("typing after escape should re-open the popup, got %#v", r.model.referencesPopup)
	}

	// A unique argument match fills inline without opening a menu.
	r.model.ed.SetText("/set thinking hi")
	r.handleEvent(ui.Event{Type: ui.KeyboardEvent, ID: "<Tab>"})
	if got := r.model.ed.Text(); got != "/set thinking high" {
		t.Fatalf("Tab on /set thinking hi = %q, want /set thinking high", got)
	}
	if r.model.referencesPopup != nil {
		t.Fatalf("a unique match should fill inline, got popup %#v", r.model.referencesPopup)
	}
}

func TestTabOpensArgumentChoices(t *testing.T) {
	r := newManagedREPL(&appconfig.Config{}, "ctx", 0, 0)
	send := func(id string) { r.handleEvent(ui.Event{Type: ui.KeyboardEvent, ID: id}) }

	// /set with a fresh argument: Tab lists the setting keys in the popup
	// without touching the input.
	r.model.ed.SetText("/set ")
	send("<Tab>")
	if got := r.model.ed.Text(); got != "/set " {
		t.Fatalf("Tab changed input to %q, want /set unchanged", got)
	}
	p := r.model.referencesPopup
	if p == nil || !p.args || !popupHasChoice(p, "effort") {
		t.Fatalf("Tab on /set␣ should open the argument popup, got %#v", r.model.referencesPopup)
	}

	// Arrow down and Tab insert the selected key inline, ready for its value.
	send("<Down>")
	send("<Down>")
	send("<Tab>")
	got := r.model.ed.Text()
	if got == "/set " || !strings.HasPrefix(got, "/set ") {
		t.Fatalf("Tab should insert the selected key, got %q", got)
	}
	if strings.Contains(got, "\t") {
		t.Fatalf("inserted choice should carry no literal tab, got %q", got)
	}
	if r.model.referencesPopup != nil {
		t.Fatalf("inserting a choice should close the popup, got %#v", r.model.referencesPopup)
	}
}

func TestArgumentPopupFiltersAndEscapes(t *testing.T) {
	r := newManagedREPL(&appconfig.Config{}, "ctx", 0, 0)
	send := func(id string) { r.handleEvent(ui.Event{Type: ui.KeyboardEvent, ID: id}) }

	r.model.ed.SetText("/set thinking ")
	send("<Tab>")
	if !popupHasChoice(r.model.referencesPopup, "medium") {
		t.Fatalf("Tab on /set thinking␣ should list values, got %#v", r.model.referencesPopup)
	}

	// Typing narrows the list; a unique match closes the popup so Tab fills
	// it inline.
	send("h")
	if r.model.referencesPopup != nil {
		t.Fatalf("a unique match should close the popup, got %#v", r.model.referencesPopup)
	}
	send("<Tab>")
	if got := r.model.ed.Text(); got != "/set thinking high" {
		t.Fatalf("Tab after unique match = %q, want /set thinking high", got)
	}

	// Escape dismisses the menu without touching the input, and an explicit
	// Tab reopens it.
	r.model.ed.SetText("/set thinking ")
	send("<Tab>")
	send("<Escape>")
	if got := r.model.ed.Text(); got != "/set thinking " {
		t.Fatalf("escape changed input to %q", got)
	}
	if r.model.referencesPopup != nil {
		t.Fatalf("escape should dismiss the popup, got %#v", r.model.referencesPopup)
	}
	send("<Tab>")
	if !popupHasChoice(r.model.referencesPopup, "medium") {
		t.Fatalf("Tab should reopen the choices after escape, got %#v", r.model.referencesPopup)
	}
}

func TestTabDoesNotInsertLiteralTabInSlashInput(t *testing.T) {
	r := newManagedREPL(&appconfig.Config{}, "ctx", 0, 0)
	r.model.ed.SetText("/bogus x")
	r.handleEvent(ui.Event{Type: ui.KeyboardEvent, ID: "<Tab>"})
	if got := r.model.ed.Text(); got != "/bogus x" {
		t.Fatalf("Tab on unmatched slash input = %q, want unchanged", got)
	}
}

func TestBracketedPasteInsertsMultiLine(t *testing.T) {
	r := newManagedREPL(&appconfig.Config{}, "ctx", 0, 0)
	send := func(id string) { r.handleEvent(ui.Event{Type: ui.KeyboardEvent, ID: id}) }

	send(pasteStartID)
	if !r.model.pasting {
		t.Fatal("PasteStart did not enter paste mode")
	}
	// Within a paste, an Enter is literal text, not a submit.
	send("a")
	send("<Enter>")
	send("b")
	send(pasteEndID)
	if r.model.pasting {
		t.Fatal("PasteEnd did not leave paste mode")
	}
	if r.model.ed.Text() != "a\nb" {
		t.Fatalf("pasted text = %q, want \"a\\nb\"", r.model.ed.Text())
	}
	select {
	case p := <-r.pending:
		t.Fatalf("paste should not submit, got %q", p.turn.displayText)
	default:
	}

	// A real Enter now submits the whole multi-line prompt.
	send("<Enter>")
	select {
	case p := <-r.pending:
		if p.turn.displayText != "a\nb" {
			t.Fatalf("submitted %q, want \"a\\nb\"", p.turn.displayText)
		}
	default:
		t.Fatal("Enter after paste should submit")
	}
}

func TestCtrlJInsertsNewline(t *testing.T) {
	r := newManagedREPL(&appconfig.Config{}, "ctx", 0, 0)
	send := func(id string) { r.handleEvent(ui.Event{Type: ui.KeyboardEvent, ID: id}) }
	send("a")
	send("<C-j>")
	send("b")
	if r.model.ed.Text() != "a\nb" {
		t.Fatalf("Ctrl-J editor = %q, want \"a\\nb\"", r.model.ed.Text())
	}
}

func TestRenderInputMultiLine(t *testing.T) {
	m := newReplModel()
	m.ed.SetText("foo\nbar")
	text, rows, curRow, curCol, editable := m.renderInput()
	if !editable {
		t.Fatal("editable should be true")
	}
	if rows != 2 {
		t.Fatalf("rows = %d, want 2", rows)
	}
	// Cursor sits at the end of "bar": row 1, col = prompt(2) + len("bar").
	if curRow != 1 || curCol != 5 {
		t.Fatalf("cursor = (row %d, col %d), want (1, 5)", curRow, curCol)
	}
	if !strings.Contains(text, "foo") || !strings.Contains(text, "bar") {
		t.Fatalf("text = %q", text)
	}
}

func TestRenderInputAnchorsToBottom(t *testing.T) {
	m := newReplModel()
	var lines []string
	for i := 0; i < maxInputRows+3; i++ {
		lines = append(lines, fmt.Sprintf("L%d", i))
	}
	m.ed.SetText(strings.Join(lines, "\n"))

	if got := m.inputRows(); got != maxInputRows {
		t.Fatalf("inputRows = %d, want %d", got, maxInputRows)
	}
	text, rows, curRow, _, _ := m.renderInput()
	if rows != maxInputRows {
		t.Fatalf("rows = %d, want %d", rows, maxInputRows)
	}
	// Cursor at the end lands on the last visible row; oldest lines drop off.
	if curRow != maxInputRows-1 {
		t.Fatalf("curRow = %d, want %d", curRow, maxInputRows-1)
	}
	if !strings.Contains(text, fmt.Sprintf("L%d", maxInputRows+2)) {
		t.Fatalf("newest line missing from %q", text)
	}
	if strings.Contains(text, "L0") {
		t.Fatalf("oldest line should have scrolled off: %q", text)
	}
}

func TestRenderInputHonorsSmallerRowBudget(t *testing.T) {
	m := newReplModel()
	m.ed.SetText("L0\nL1\nL2\nL3")

	text, rows, curRow, _, _ := m.renderInputWithMaxRows(2)
	if rows != 2 {
		t.Fatalf("rows = %d, want 2", rows)
	}
	if curRow != 1 {
		t.Fatalf("curRow = %d, want 1", curRow)
	}
	if !strings.Contains(text, "L3") || strings.Contains(text, "L0") {
		t.Fatalf("input should be capped to the bottom two lines, got %q", text)
	}
}

func TestRenderInputHorizontallyFollowsCursor(t *testing.T) {
	m := newReplModel()
	m.ed.SetText("0123456789abcdef")

	text, _, curCol, _ := m.renderInputForTerminal(maxInputRows, 8)
	if !strings.Contains(text, "abcdef") || strings.Contains(text, "0123") {
		t.Fatalf("long input should show the cursor-side tail, got %q", text)
	}
	if curCol != 7 {
		t.Fatalf("curCol = %d, want clamped right edge 7", curCol)
	}
}

func TestRenderInputFollowsCursorUp(t *testing.T) {
	m := newReplModel()
	var lines []string
	for i := 0; i < maxInputRows+3; i++ {
		lines = append(lines, fmt.Sprintf("L%d", i))
	}
	m.ed.SetText(strings.Join(lines, "\n"))

	// Walk the cursor up to the very first line.
	for i := 0; i < maxInputRows+2; i++ {
		if !m.ed.Up() {
			t.Fatalf("up %d returned false early", i)
		}
	}

	text, rows, curRow, _, _ := m.renderInput()
	if rows != maxInputRows {
		t.Fatalf("rows = %d, want %d", rows, maxInputRows)
	}
	// The window scrolled up to reveal the cursor: L0 is now shown and the
	// cursor sits on the top visible row, while the newest line scrolled off.
	if !strings.Contains(text, "L0") {
		t.Fatalf("cursor's line (L0) not visible: %q", text)
	}
	if curRow != 0 {
		t.Fatalf("curRow = %d, want 0 (cursor on top visible row)", curRow)
	}
	if strings.Contains(text, fmt.Sprintf("L%d", maxInputRows+2)) {
		t.Fatalf("newest line should have scrolled off the top-anchored window: %q", text)
	}
}

func TestReverseSearch(t *testing.T) {
	r := &managedREPL{model: newReplModel()}
	r.model.hist.SetEntries([]string{"git status", "go build", "git commit", "go test"})
	send := func(id string) { r.handleEvent(ui.Event{Type: ui.KeyboardEvent, ID: id}) }

	send("<C-r>")
	if !r.model.hist.Searching() {
		t.Fatal("Ctrl-R did not enter search")
	}

	// Typing "git" matches the most recent entry containing it.
	send("g")
	send("i")
	send("t")
	if r.model.hist.Match() < 0 || r.model.hist.Entries()[r.model.hist.Match()] != "git commit" {
		t.Fatalf("first match = %d, want index of \"git commit\"", r.model.hist.Match())
	}

	// Repeated Ctrl-R steps to the older match.
	send("<C-r>")
	if r.model.hist.Entries()[r.model.hist.Match()] != "git status" {
		t.Fatalf("stepped match = %q, want \"git status\"", r.model.hist.Entries()[r.model.hist.Match()])
	}

	// Enter accepts the match into the editor and leaves search (no submit).
	send("<Enter>")
	if r.model.hist.Searching() {
		t.Fatal("Enter did not exit search")
	}
	if r.model.ed.Text() != "git status" {
		t.Fatalf("accepted text = %q", r.model.ed.Text())
	}
}

func TestReverseSearchCancelKeepsDraft(t *testing.T) {
	r := &managedREPL{model: newReplModel()}
	r.model.hist.SetEntries([]string{"alpha", "beta"})
	r.model.ed.SetText("draft")

	r.handleEvent(ui.Event{Type: ui.KeyboardEvent, ID: "<C-r>"})
	r.handleEvent(ui.Event{Type: ui.KeyboardEvent, ID: "a"})

	// Ctrl-C cancels the search instead of quitting the REPL.
	if quit := r.handleEvent(ui.Event{Type: ui.KeyboardEvent, ID: "<C-c>"}); quit {
		t.Fatal("Ctrl-C during search should cancel, not quit")
	}
	if r.model.hist.Searching() {
		t.Fatal("Ctrl-C did not exit search")
	}
	if r.model.ed.Text() != "draft" {
		t.Fatalf("cancel altered editor: %q", r.model.ed.Text())
	}
}

func TestLoadHistory(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "hist")
	// Blank lines are skipped; a trailing newline is tolerated.
	if err := os.WriteFile(path, []byte("one\n\ntwo\nthree\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := loadHistory(path); strings.Join(got, ",") != "one,two,three" {
		t.Fatalf("loadHistory = %v", got)
	}
	// A missing file loads nil, not an error.
	if loadHistory(filepath.Join(dir, "nope")) != nil {
		t.Fatal("missing file should load nil")
	}
}

func TestPersistentHistoryFiltersAttachmentTokens(t *testing.T) {
	dir := t.TempDir()
	legacy := filepath.Join(dir, "legacy")
	if err := os.WriteFile(legacy, []byte("safe\ninspect [image #7]\nafter\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := loadHistory(legacy); strings.Join(got, ",") != "safe,after" {
		t.Fatalf("legacy tokenized history was not filtered: %v", got)
	}

	path := filepath.Join(dir, "current")
	file, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	r := newManagedREPL(&appconfig.Config{}, "ctx", 0, 0)
	r.histFile = file
	r.recordAcceptedInput("inspect [image #1]")
	r.recordAcceptedInput("plain prompt")
	r.closeHistory()

	if got := r.model.hist.Entries(); len(got) != 2 || got[0] != "inspect [image #1]" {
		t.Fatalf("same-process recall lost tokenized input: %v", got)
	}
	if got := loadHistory(path); len(got) != 1 || got[0] != "plain prompt" {
		t.Fatalf("tokenized input leaked into persistent history: %v", got)
	}
}

func TestInitHistoryTrimsAndPersists(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "hist")
	t.Setenv("POLLY_HISTORY_FILE", path)

	var b strings.Builder
	for i := 0; i < maxPersistedHistory+10; i++ {
		fmt.Fprintf(&b, "cmd%d\n", i)
	}
	if err := os.WriteFile(path, []byte(b.String()), 0o600); err != nil {
		t.Fatal(err)
	}

	r := newManagedREPL(&appconfig.Config{}, "ctx", 0, 0)
	r.initHistory()

	if len(r.model.hist.Entries()) != maxPersistedHistory {
		t.Fatalf("loaded %d entries, want %d", len(r.model.hist.Entries()), maxPersistedHistory)
	}
	if last := r.model.hist.Entries()[len(r.model.hist.Entries())-1]; last != fmt.Sprintf("cmd%d", maxPersistedHistory+9) {
		t.Fatalf("newest entry = %q", last)
	}

	// A new submission persists and survives a reload; the file stays trimmed.
	r.appendHistory("fresh")
	r.closeHistory()

	// loadHistory re-caps at maxPersistedHistory, so the count holds steady and
	// the freshly appended entry is the newest survivor.
	reloaded := loadHistory(path)
	if len(reloaded) != maxPersistedHistory {
		t.Fatalf("persisted %d entries, want %d", len(reloaded), maxPersistedHistory)
	}
	if last := reloaded[len(reloaded)-1]; last != "fresh" {
		t.Fatalf("appended entry not persisted; last = %q", last)
	}
}

func TestInitHistoryReadsLockedHandleAcrossRestart(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "hist")
	moved := filepath.Join(dir, "hist.moved")
	t.Setenv("POLLY_HISTORY_FILE", path)

	var b strings.Builder
	for i := 0; i < maxPersistedHistory+5; i++ {
		fmt.Fprintf(&b, "cmd%d\n", i)
	}
	b.WriteString("\ninspect [image #3]\n")
	if err := os.WriteFile(path, []byte(b.String()), 0o600); err != nil {
		t.Fatal(err)
	}

	origLock := lockHistoryFile
	origUnlock := unlockHistoryFile
	t.Cleanup(func() {
		lockHistoryFile = origLock
		unlockHistoryFile = origUnlock
	})

	var lockCalls, unlockCalls int
	lockHistoryFile = func(f *os.File) error {
		if err := origLock(f); err != nil {
			return err
		}
		lockCalls++

		// Prove f holds an exclusive lock on path.
		probe, err := os.OpenFile(path, os.O_RDWR, 0)
		if err != nil {
			t.Errorf("open probe handle: %v", err)
		} else {
			lockErr := filelock.TryLock(probe)
			if lockErr == nil {
				_ = filelock.Unlock(probe)
				t.Errorf("probe handle acquired lock while initHistory held it")
			} else if !errors.Is(lockErr, filelock.ErrLocked) && !errors.Is(lockErr, filelock.ErrUnsupported) {
				t.Errorf("probe TryLock = %v, want ErrLocked", lockErr)
			}
			_ = probe.Close()
		}

		// On Windows, mandatory LockFileEx already blocks second-handle reads.
		// On Unix, hide path while the lock is held so any second-handle read
		// by path (such as os.ReadFile) would fail and reproduce the Windows
		// history-wipe bug.
		if runtime.GOOS == "windows" {
			if _, readErr := os.ReadFile(path); readErr == nil {
				t.Errorf("expected second-handle ReadFile to fail under Windows LockFileEx")
			}
		} else if err := os.Rename(path, moved); err != nil {
			return err
		}
		return nil
	}
	unlockHistoryFile = func(f *os.File) error {
		unlockCalls++
		err := origUnlock(f)
		if runtime.GOOS != "windows" {
			if renameErr := os.Rename(moved, path); renameErr != nil && err == nil {
				err = renameErr
			}
		}
		return err
	}

	first := newManagedREPL(&appconfig.Config{}, "ctx", 0, 0)
	first.initHistory()

	if len(first.model.hist.Entries()) != maxPersistedHistory {
		t.Fatalf("first initHistory loaded %d entries, want %d", len(first.model.hist.Entries()), maxPersistedHistory)
	}
	if first.model.hist.Entries()[0] != "cmd5" || first.model.hist.Entries()[maxPersistedHistory-1] != fmt.Sprintf("cmd%d", maxPersistedHistory+4) {
		t.Fatalf("unexpected trimmed bounds: first=%q last=%q", first.model.hist.Entries()[0], first.model.hist.Entries()[maxPersistedHistory-1])
	}

	// Verify the on-disk file was rewritten from offset 0 (no NUL holes, exact line count).
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.ContainsRune(raw, 0) {
		t.Fatal("rewritten history file contains NUL bytes")
	}
	rawLines := strings.Split(strings.TrimSuffix(string(raw), "\n"), "\n")
	if len(rawLines) != maxPersistedHistory || rawLines[0] != "cmd5" || rawLines[len(rawLines)-1] != fmt.Sprintf("cmd%d", maxPersistedHistory+4) {
		t.Fatalf("on-disk trimmed lines = %d (first=%q last=%q)", len(rawLines), rawLines[0], rawLines[len(rawLines)-1])
	}

	// Append after trim, close, and reopen in a fresh REPL session.
	first.appendHistory("after-restart")
	first.closeHistory()

	second := newManagedREPL(&appconfig.Config{}, "ctx", 0, 0)
	second.initHistory()
	if len(second.model.hist.Entries()) != maxPersistedHistory {
		t.Fatalf("second initHistory loaded %d entries, want %d", len(second.model.hist.Entries()), maxPersistedHistory)
	}
	if second.model.hist.Entries()[0] != "cmd6" || second.model.hist.Entries()[maxPersistedHistory-1] != "after-restart" {
		t.Fatalf("restarted bounds = first=%q last=%q", second.model.hist.Entries()[0], second.model.hist.Entries()[maxPersistedHistory-1])
	}
	second.appendHistory("second-session")
	second.closeHistory()

	// Verify a third open preserves both sessions' appends cleanly.
	third := newManagedREPL(&appconfig.Config{}, "ctx", 0, 0)
	third.initHistory()
	defer third.closeHistory()
	if got := third.model.hist.Entries()[len(third.model.hist.Entries())-2:]; strings.Join(got, ",") != "after-restart,second-session" {
		t.Fatalf("tail after third open = %v", got)
	}
	if lockCalls != 3 || unlockCalls != 3 {
		t.Fatalf("lock/unlock calls = %d/%d, want 3/3", lockCalls, unlockCalls)
	}

	// Also verify a small canonical history file (no trim needed) survives restart without reopening while locked.
	smallPath := filepath.Join(dir, "small")
	path = smallPath
	t.Setenv("POLLY_HISTORY_FILE", smallPath)
	if err := os.WriteFile(smallPath, []byte("alpha\nbeta\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	small1 := newManagedREPL(&appconfig.Config{}, "ctx", 0, 0)
	small1.initHistory()
	if strings.Join(small1.model.hist.Entries(), ",") != "alpha,beta" {
		t.Fatalf("small1 entries = %v", small1.model.hist.Entries())
	}
	small1.appendHistory("gamma")
	small1.closeHistory()

	small2 := newManagedREPL(&appconfig.Config{}, "ctx", 0, 0)
	small2.initHistory()
	defer small2.closeHistory()
	if strings.Join(small2.model.hist.Entries(), ",") != "alpha,beta,gamma" {
		t.Fatalf("small2 entries = %v", small2.model.hist.Entries())
	}
}

func TestRunCommandSessionCommands(t *testing.T) {
	store := testOpenMemoryStore(t, nil)
	session := testAcquireSession(t, store, "ctx-test")
	testAddMessage(t, session, messages.ChatMessage{Role: messages.MessageRoleUser, Content: "hi"})
	answer := messages.ChatMessage{Role: messages.MessageRoleAssistant, Content: "hello"}
	answer.SetTokenUsage(100, 20)
	testAddMessage(t, session, answer)

	r := newManagedREPL(&appconfig.Config{}, "ctx-test", 0, 0)
	r.state = &conversationState{session: session, toolRegistry: tools.NewToolRegistry(nil), settings: appconfig.Settings{MaxHistoryTokens: 5678}}
	r.model.hydrateHistory(testSessionHistory(t, session), "ctx-test")

	// /context text reports the session name and message stats without a popup.
	if handled, quit := r.runCommand("/context text"); !handled || quit {
		t.Fatalf("/context text handled=%v quit=%v", handled, quit)
	}
	if r.model.modal != nil {
		t.Fatal("/context text opened a popup")
	}
	if joined := strings.Join(transcriptTexts(r.model), "\n"); !strings.Contains(joined, "ctx-test") || !strings.Contains(joined, "requests carry:") ||
		!strings.Contains(joined, "transcript: 2 msgs") || !strings.Contains(joined, "compactions: 0 summaries · 0 clears") || !strings.Contains(joined, "input budget: at most 5.6k") ||
		!strings.Contains(joined, "last turn: 100 in / 20 out") {
		t.Fatalf("/context output missing fields: %q", joined)
	}

	// /clear is display-only: durable history remains intact.
	r.runCommand("/clear")
	if got := len(testSessionHistory(t, session)); got != 2 {
		t.Fatalf("/clear changed durable history; got %d messages", got)
	}
	if len(r.model.transcript) != 1 || !strings.Contains(r.model.transcript[0].text, "cleared") {
		t.Fatalf("/clear transcript = %v", r.model.transcript)
	}
	if got := r.model.lastTurnSummary(); got != "100 in / 20 out" {
		t.Fatalf("/clear changed last turn summary: %q", got)
	}

	// /reset requires the literal confirmation token, then clears persistence.
	r.runCommand("/reset")
	if got := len(testSessionHistory(t, session)); got != 2 {
		t.Fatalf("unconfirmed /reset changed history; got %d messages", got)
	}
	r.runCommand("/reset confirm")
	if got := len(testSessionHistory(t, session)); got != 0 {
		t.Fatalf("/reset confirm left %d messages", got)
	}
	r.runCommand("/context text")
	if joined := strings.Join(transcriptTexts(r.model), "\n"); strings.Contains(joined, "last turn:") || r.model.lastTurnSummary() != "" {
		t.Fatalf("/reset confirm retained last turn usage: %q", joined)
	}

	// /tools on an empty registry reports none.
	clearTranscriptForTest(r.model)
	r.runCommand("/tools")
	if !strings.Contains(strings.Join(transcriptTexts(r.model), "\n"), "no tools loaded") {
		t.Fatalf("/tools = %v", r.model.transcript)
	}

	// Unknown command is not handled (caller reports it).
	if handled, _ := r.runCommand("/bogus"); handled {
		t.Fatal("/bogus should be unhandled")
	}

	// /quit signals quit.
	if _, quit := r.runCommand("/quit"); !quit {
		t.Fatal("/quit should signal quit")
	}
}

func TestAppendHelpPopulatesTranscript(t *testing.T) {
	m := newReplModel()
	m.appendHelp()
	joined := strings.Join(transcriptTexts(m), "\n")
	if !strings.Contains(joined, "Send and edit") || !strings.Contains(joined, "Ctrl-C") {
		t.Fatalf("transcript missing help content: %q", joined)
	}
}

func TestRunREPLLoopShowsHelp(t *testing.T) {
	reader := bufio.NewReader(strings.NewReader("/help\n"))
	var out bytes.Buffer
	err := runREPLLoop(context.Background(), reader, &out, func(prompt string) error {
		t.Fatalf("runTurn should not be called for /help")
		return nil
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(out.String(), "Send and edit") || !strings.Contains(out.String(), "/exit") {
		t.Fatalf("help output missing: %q", out.String())
	}
}

func TestHandleInterruptCancelsThenQuits(t *testing.T) {
	r := newManagedREPL(&appconfig.Config{}, "ctx", 0, 0)
	canceled := false
	r.visibleTab().turnCancel = func() { canceled = true }
	reply := make(chan []bool, 1)
	r.model.busy = true
	r.model.state = turnfmt.StateTool
	r.model.toolName = "bash"
	r.model.approval = &approvalState{
		calls: []messages.ChatMessageToolCall{{Name: "bash"}},
		reply: reply,
	}

	// First Ctrl-C warns without touching the turn or approval.
	if quit := r.handleInterrupt(); quit || canceled || r.model.canceling || r.model.approval == nil {
		t.Fatal("first interrupt should only warn")
	}
	// Second Ctrl-C: cancel the turn, deny the pending approval, stay open.
	if quit := r.handleInterrupt(); quit {
		t.Fatal("first interrupt should not quit")
	}
	if !canceled {
		t.Fatal("confirmed interrupt should cancel the turn context")
	}
	if !r.model.canceling {
		t.Fatal("confirmed interrupt should mark canceling")
	}
	if r.model.approval != nil {
		t.Fatal("confirmed interrupt should clear the pending approval")
	}
	if got := <-reply; len(got) != 1 || got[0] {
		t.Fatalf("pending approval should be denied, got %v", got)
	}
	if r.model.busyLabel() != "canceling" {
		t.Fatalf("busy label should read 'canceling', got %q", r.model.busyLabel())
	}

	// Third Ctrl-C while still winding down: force quit.
	if quit := r.handleInterrupt(); !quit {
		t.Fatal("third interrupt should quit")
	}
}

func TestMouseLeftOpensThumbnailUnderCursor(t *testing.T) {
	r := newManagedREPL(&appconfig.Config{}, "ctx", 0, 0)
	var opened []string
	r.openImage = func(path string) error { opened = append(opened, path); return nil }
	r.model.imagePlacements = []termimg.Placement{
		{Key: "logo", Embedded: "logo", X: 0, Y: 0, Cols: 10, Rows: 5},
		{Key: "b:image:0", Path: "/tmp/pic.png", X: 4, Y: 6, Cols: 20, Rows: 8},
	}
	click := func(x, y int) {
		r.handleEvent(ui.Event{Type: ui.MouseEvent, ID: "<MouseLeft>", Payload: ui.Mouse{X: x, Y: y}})
	}

	click(3, 6)  // left of the thumbnail
	click(4, 14) // one row below it (Y+Rows is exclusive)
	if len(opened) != 0 {
		t.Fatalf("misses should not open anything, got %v", opened)
	}
	click(2, 2) // splash logo has no backing file
	if len(opened) != 0 {
		t.Fatalf("logo click should not open anything, got %v", opened)
	}
	click(4, 6)   // top-left corner
	click(23, 13) // bottom-right corner
	if len(opened) != 2 || opened[0] != "/tmp/pic.png" || opened[1] != "/tmp/pic.png" {
		t.Fatalf("clicks inside the thumbnail should open it, got %v", opened)
	}
}

func TestEscapeCancelsTurnButNeverQuits(t *testing.T) {
	r := newManagedREPL(&appconfig.Config{}, "ctx", 0, 0)
	canceled := false
	r.visibleTab().turnCancel = func() { canceled = true }
	r.model.busy = true
	r.model.state = turnfmt.StateStreaming
	esc := ui.Event{Type: ui.KeyboardEvent, ID: "<Escape>"}

	// Escape first warns, then cancels like Ctrl-C.
	if quit := r.handleEvent(esc); quit || canceled || r.model.canceling {
		t.Fatal("first Escape should only warn")
	}
	if quit := r.handleEvent(esc); quit {
		t.Fatal("escape should not quit")
	}
	if !canceled {
		t.Fatal("escape should cancel the turn context")
	}
	if !r.model.canceling {
		t.Fatal("escape should mark canceling")
	}

	// Another Escape while winding down is a no-op, never a quit.
	if quit := r.handleEvent(esc); quit {
		t.Fatal("second escape should not quit")
	}

	// Escape at an idle prompt does nothing.
	r.model.busy = false
	r.model.canceling = false
	r.model.ed.SetText("draft")
	if quit := r.handleEvent(esc); quit {
		t.Fatal("escape at idle should not quit")
	}
	if got := r.model.ed.Text(); got != "draft" {
		t.Fatalf("escape at idle should keep the draft, got %q", got)
	}
}

func TestAbandonCanceledTurnRestoresPromptAndInvalidatesCallbacks(t *testing.T) {
	r := newManagedREPL(&appconfig.Config{}, "ctx", 0, 0)
	m := r.model
	m.busy = true
	m.canceling = true
	m.state = turnfmt.StateTool
	m.toolName = "bash"
	m.turnStarted = time.Now()
	m.turnID = 7
	tui := &gotuiTurnUI{repl: r, model: r.model, config: r.config, turnID: 7}

	r.abandonCanceledTurn(r.visibleTab())
	if m.busy || m.canceling {
		t.Fatalf("abandoned turn should restore idle prompt, busy=%v canceling=%v", m.busy, m.canceling)
	}
	if m.state != turnfmt.StateIdle {
		t.Fatalf("state = %v, want idle", m.state)
	}
	if m.turnID != 8 {
		t.Fatalf("turnID = %d, want stale callbacks invalidated to 8", m.turnID)
	}

	tui.AppendAssistantText("late text")
	tui.AppendWarning("late warning")
	tui.RecordTurnTokens(1, 2, false)
	if strings.Contains(strings.Join(transcriptTexts(m), "\n"), "late") {
		t.Fatalf("stale turn UI callback mutated transcript: %v", m.transcript)
	}
	if m.lastIn != 0 || m.lastOut != 0 {
		t.Fatalf("stale token callback mutated counts: %d/%d", m.lastIn, m.lastOut)
	}
}

func TestGotuiTurnUIDeniesApprovalWhileCanceling(t *testing.T) {
	r := newManagedREPL(&appconfig.Config{Confirm: false}, "ctx", 0, 0)
	r.model.turnID = 1
	r.model.canceling = true
	tui := &gotuiTurnUI{repl: r, model: r.model, config: r.config, turnID: 1}

	got := tui.ApproveToolCalls(context.Background(), "", []messages.ChatMessageToolCall{{Name: "bash"}})
	if len(got) != 1 || got[0] {
		t.Fatalf("canceling turn should deny tool approval, got %v", got)
	}
}

func TestEnterSlashCommandRecordsHistoryAndPersists(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "hist")
	t.Setenv("POLLY_HISTORY_FILE", path)

	r := newManagedREPL(&appconfig.Config{}, "ctx", 0, 0)
	r.initHistory()

	r.model.ed.SetText("/help")
	if quit := r.handleEvent(ui.Event{Type: ui.KeyboardEvent, ID: "<Enter>"}); quit {
		t.Fatal("/help should not quit")
	}
	if got := r.model.ed.Text(); got != "" {
		t.Fatalf("editor should clear after command submit, got %q", got)
	}
	if len(r.model.hist.Entries()) != 1 || r.model.hist.Entries()[0] != "/help" {
		t.Fatalf("slash command history = %v, want [/help]", r.model.hist.Entries())
	}
	r.model.historyUp()
	if got := r.model.ed.Text(); got != "/help" {
		t.Fatalf("history recall = %q, want /help", got)
	}

	r.closeHistory()
	if got := loadHistory(path); len(got) != 1 || got[0] != "/help" {
		t.Fatalf("persisted slash command history = %v, want [/help]", got)
	}
}

func TestEnterWhileBusyQueues(t *testing.T) {
	r := newManagedREPL(&appconfig.Config{}, "ctx", 0, 0)
	send := func(id string) { r.handleEvent(ui.Event{Type: ui.KeyboardEvent, ID: id}) }

	r.model.beginTurn("current")
	r.model.ed.SetText("queued one")
	send("<Enter>")

	if r.model.ed.Text() != "" {
		t.Fatalf("editor should clear after queueing, got %q", r.model.ed.Text())
	}
	if len(r.model.queue) != 1 || r.model.queue[0].text != "queued one" || r.model.queue[0].turn == nil {
		t.Fatalf("queue = %v, want [\"queued one\"]", r.model.queue)
	}
	if len(r.model.hist.Entries()) != 1 || r.model.hist.Entries()[0] != "queued one" {
		t.Fatalf("history should record the queued prompt, got %v", r.model.hist.Entries())
	}
	// Queueing must not start a turn.
	select {
	case p := <-r.pending:
		t.Fatalf("queueing should not submit, got %q", p.turn.displayText)
	default:
	}

	// A canceled turn leaves pending entries visibly unsent and clears the
	// internal queue. The prompt remains recoverable from input history.
	r.handleInterrupt()
	r.handleInterrupt()
	r.endTurn(context.Canceled)
	if len(r.model.queue) != 0 {
		t.Fatalf("canceled turn should clear pending queue, got %v", r.model.queue)
	}
	if got := plainStyledText(r.model.fullTranscript()); !strings.Contains(got, "▎ queued one\n▎ (not sent)") {
		t.Fatalf("canceled queued entry was not marked unsent: %q", got)
	}
}

func TestEnterWhileBusyQueuesSlashCommandInHistory(t *testing.T) {
	r := newManagedREPL(&appconfig.Config{}, "ctx", 0, 0)
	send := func(id string) { r.handleEvent(ui.Event{Type: ui.KeyboardEvent, ID: id}) }

	// A mutating command queues behind the running turn (busy-safe read-only
	// commands run immediately instead; see TestBusyReadOnlyCommandsRunImmediately).
	r.model.busy = true
	r.model.ed.SetText("/reset confirm")
	send("<Enter>")

	if r.model.ed.Text() != "" {
		t.Fatalf("editor should clear after queueing, got %q", r.model.ed.Text())
	}
	if len(r.model.queue) != 1 || r.model.queue[0].text != "/reset confirm" || r.model.queue[0].turn != nil {
		t.Fatalf("queue = %v, want [/reset confirm]", r.model.queue)
	}
	if len(r.model.hist.Entries()) != 1 || r.model.hist.Entries()[0] != "/reset confirm" {
		t.Fatalf("history should record the queued slash command, got %v", r.model.hist.Entries())
	}
	select {
	case p := <-r.pending:
		t.Fatalf("queueing slash command should not submit, got %q", p.turn.displayText)
	default:
	}
}

func TestStartNextQueuedRunsPromptAfterCommand(t *testing.T) {
	r := newManagedREPL(&appconfig.Config{}, "ctx", 0, 0)
	r.model.queue = queuedTextInputs("/help", "hello")

	ran := make(chan string, 1)
	runTurn := func(ctx context.Context, prompt string, _ turnui.TurnUI) error {
		ran <- prompt
		return nil
	}

	done := r.startNextQueued(context.Background(), runTurn)
	if done == nil {
		t.Fatal("expected a turn to start for the queued prompt")
	}
	// The queued "/help" runs inline; the queued prompt then starts a turn.
	select {
	case p := <-ran:
		if p != "hello" {
			t.Fatalf("started turn for %q, want \"hello\"", p)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("queued prompt turn did not start")
	}
	if !r.model.busy {
		t.Fatal("beginTurn should mark the model busy")
	}
	if len(r.model.queue) != 0 {
		t.Fatalf("queue should be drained, got %v", r.model.queue)
	}
}

func TestStartNextQueuedEmptyReturnsNil(t *testing.T) {
	r := newManagedREPL(&appconfig.Config{}, "ctx", 0, 0)
	runTurn := func(context.Context, string, turnui.TurnUI) error { return nil }
	if done := r.startNextQueued(context.Background(), runTurn); done != nil {
		t.Fatal("empty queue should not start a turn")
	}
}

func TestHandleInterruptQuitsWhenIdle(t *testing.T) {
	r := newManagedREPL(&appconfig.Config{}, "ctx", 0, 0)
	if quit := r.handleInterrupt(); !quit {
		t.Fatal("interrupt at an idle prompt should quit")
	}
}

func TestQuietBusyPromptStaysEditable(t *testing.T) {
	m := newReplModel()
	m.quiet = true
	m.busy = true
	m.state = turnfmt.StateTool
	m.toolName = "bash"
	m.turnStarted = time.Now().Add(-3 * time.Second)
	m.ed.SetText("compose next")

	got, _, _, _, editable := m.renderInput()
	if !editable || !strings.Contains(got, "compose next") {
		t.Fatalf("quiet busy composer should remain visible and editable, got %q editable=%v", got, editable)
	}

	m.state = turnfmt.StateThinking
	if label := m.busyLabel(); label != "thinking" {
		t.Fatalf("thinking state label = %q", label)
	}
}

func TestBusyPromptStaysEditable(t *testing.T) {
	// Outside quiet mode the prompt stays editable while a turn runs (the
	// status-line spinner shows progress instead of overlaying the input).
	m := newReplModel()
	m.busy = true
	m.state = turnfmt.StateThinking
	m.turnStarted = time.Now()
	m.ed.SetText("next message")

	text, _, _, _, editable := m.renderInput()
	if !editable {
		t.Fatal("prompt should stay editable while busy (non-quiet)")
	}
	if !strings.Contains(text, "next message") {
		t.Fatalf("busy input should show the editable draft, got %q", text)
	}
}

func TestStyleEscapeNeutralizesMarkup(t *testing.T) {
	// Every bracket leaves as a substitute rune, so nothing in the escaped
	// text can open or close gotui markup; the parser restores them.
	got := style.Escape("see [text](url) and [")
	if strings.ContainsAny(got, "[]") {
		t.Fatalf("escaped text must carry no brackets, got %q", got)
	}
	if plain := plainStyledText(got); plain != "see [text](url) and [" {
		t.Fatalf("round trip = %q", plain)
	}
}

// gotui treats any '[' as the start of markup and only leaves that state
// once brackets balance. An unmatched one in model or user text used to
// swallow the rest of the entry and drop its last rune.
func TestUnbalancedBracketRendersLiterally(t *testing.T) {
	rendered := renderMarkdown("use `[` here, then **bold** and `x` end")
	cells := style.ParseCells(rendered, ui.NewStyle(ui.ColorClear))
	if got := plainStyledText(rendered); got != "use [ here, then bold and x end" {
		t.Fatalf("rendered = %q", got)
	}
	bold := false
	for _, c := range cells {
		if c.Rune == 'b' && c.Style.Modifier&ui.ModifierBold != 0 {
			bold = true
		}
	}
	if !bold {
		t.Fatalf("bold span after the bracket lost its style: %q", rendered)
	}

	prompt := formattedUserPrompt("grep [ src/")
	if got := plainStyledText(prompt); got != "▎ grep [ src/" {
		t.Fatalf("user prompt = %q", got)
	}
}

// The stock gotui Paragraph parses its own Text, so the input, dock, status
// and modal widgets restore the substitute runes after drawing.
func TestLiteralParagraphRestoresBrackets(t *testing.T) {
	p := style.NewLiteralParagraph()
	noBorder(&p.Block)
	p.WrapText = false
	p.SetRect(0, 0, 20, 1)
	p.Text = userGutter() + style.Escape("a[b]c")
	buf := ui.NewBuffer(image.Rect(0, 0, 20, 1))
	p.Draw(buf)
	var got strings.Builder
	for x := 0; x < 7; x++ {
		got.WriteRune(buf.GetCell(image.Pt(x, 0)).Rune)
	}
	if got.String() != "▎ a[b]c" {
		t.Fatalf("drawn = %q", got.String())
	}
}

func TestAppendAssistantRendersStreamedLink(t *testing.T) {
	m := newReplModel()
	m.appendAssistant("see [text]")

	// The bracket may still become a link \u2014 held back, only settled text shows.
	m.renderPendingMarkdown()
	if got := plainStyledText(m.transcript[0].text); got != "see" {
		t.Fatalf("partial link should be held back, got %q", got)
	}

	m.appendAssistant("(url)")
	m.renderPendingMarkdown()
	if got := plainStyledText(m.transcript[0].text); got != "see text (url)" {
		t.Fatalf("completed link render = %q, want %q", got, "see text (url)")
	}
	if !strings.Contains(m.transcript[0].text, "fg:accent") {
		t.Fatalf("link text should carry the accent color: %q", m.transcript[0].text)
	}
}

func plainStyledText(s string) string {
	var rendered strings.Builder
	for _, c := range style.ParseCells(s, ui.NewStyle(ui.ColorWhite)) {
		if c.Rune != '\u200b' {
			rendered.WriteRune(c.Rune)
		}
	}
	return rendered.String()
}

func TestAppendAssistantRendersStreamingCodeFenceWithLanguage(t *testing.T) {
	m := newReplModel()
	m.appendAssistant("before\n```go\n")
	m.appendAssistant("totalIn  int  // cumulative input tokens this session\n")
	m.appendAssistant("totalOut int  // cumulative output tokens this session\n```\nafter")

	m.renderPendingMarkdown()

	got := plainStyledText(m.transcript[0].text)
	want := "before\n\n╭─ go\n│ totalIn  int  // cumulative input tokens this session\n│ totalOut int  // cumulative output tokens this session\n\nafter"
	if got != want {
		t.Fatalf("rendered code fence = %q, want %q", got, want)
	}
}

func TestAppendAssistantRendersBareCodeFenceAcrossChunks(t *testing.T) {
	m := newReplModel()
	m.appendAssistant("```")
	m.appendAssistant("\n")
	m.appendAssistant("fmt.Println([text]")
	m.appendAssistant("(url))\n``")
	m.appendAssistant("`\n")

	m.renderPendingMarkdown()

	got := plainStyledText(m.transcript[0].text)
	want := "│ fmt.Println([text](url))"
	if got != want {
		t.Fatalf("rendered bare code fence = %q, want %q", got, want)
	}
}

func TestFinishAssistantBlockFlushesPendingFenceLine(t *testing.T) {
	m := newReplModel()
	m.appendAssistant("```go\nx\n```")
	m.finishAssistantBlock("")

	m.renderPendingMarkdown()

	got := plainStyledText(m.transcript[0].text)
	want := "╭─ go\n│ x"
	if got != want {
		t.Fatalf("finished code fence = %q, want %q", got, want)
	}
}

func TestTranscriptParagraphPinsWrappedOverflowToBottom(t *testing.T) {
	p := newTranscriptParagraph()
	noBorder(&p.Block)
	p.Text = "abcdefghijkl"
	p.SetRect(0, 0, 4, 2)

	buf := ui.NewBuffer(image.Rect(0, 0, 4, 2))
	p.Draw(buf)

	line := func(y int) string {
		var b strings.Builder
		for x := 0; x < 4; x++ {
			b.WriteRune(buf.GetCell(image.Pt(x, y)).Rune)
		}
		return b.String()
	}
	if got := line(0) + "\n" + line(1); got != "efgh\nijkl" {
		t.Fatalf("bottom-pinned wrapped rows = %q, want last two rows", got)
	}

	p.PinBottom = false
	buf = ui.NewBuffer(image.Rect(0, 0, 4, 2))
	p.Draw(buf)
	if got := line(0) + "\n" + line(1); got != "abcd\nefgh" {
		t.Fatalf("top-clipped wrapped rows = %q, want first two rows", got)
	}
}

func TestTranscriptParagraphDrawsMultiRowOverlayWithoutReflow(t *testing.T) {
	p := newTranscriptParagraph()
	noBorder(&p.Block)
	p.Rows = [][]ui.Cell{
		{{Rune: 'a'}}, {{Rune: 'b'}}, {{Rune: 'c'}}, {{Rune: 'd'}},
	}
	p.UseRows = true
	p.PinBottom = false
	p.OverlayBottom = [][]ui.Cell{{{Rune: 'x'}}, {{Rune: 'y'}}}
	p.SetRect(0, 0, 2, 4)

	buf := ui.NewBuffer(image.Rect(0, 0, 2, 4))
	p.Draw(buf)
	var got strings.Builder
	for y := 0; y < 4; y++ {
		got.WriteRune(buf.GetCell(image.Pt(0, y)).Rune)
	}
	if got.String() != "abxy" {
		t.Fatalf("overlay moved transcript rows instead of covering the bottom: %q", got.String())
	}
}

func TestApprovalPromptShowsKeyHints(t *testing.T) {
	m := newReplModel()
	m.approval = &approvalState{calls: []messages.ChatMessageToolCall{{Name: "bash", Arguments: `{"command":"ls -la"}`}}}
	out := plainStyledText(m.inputDisplay())
	if !strings.HasSuffix(out, "Allow bash ls -la?  y allow · n deny") || strings.ContainsAny(out, "[]\\") {
		t.Fatalf("approval prompt = %q", out)
	}
	// "allow all" appears only while more calls wait in the batch.
	m.approval = &approvalState{calls: []messages.ChatMessageToolCall{{Name: "bash"}, {Name: "read_file"}}}
	if out := plainStyledText(m.inputDisplay()); !strings.HasSuffix(out, "Allow (1/2) bash?  y allow · n deny · a allow all") {
		t.Fatalf("batch prompt = %q", out)
	}
	m.approval.index = 1
	if out := plainStyledText(m.inputDisplay()); strings.Contains(out, "allow all") {
		t.Fatalf("last call of a batch still offers allow all: %q", out)
	}
}

// The pending call sits above the prompt, titled and guttered like a tool
// block, elided when it would push the prompt past the cap.
func TestApprovalPromptShowsCallBlockAboveKeys(t *testing.T) {
	m := newReplModel()
	m.approval = &approvalState{calls: []messages.ChatMessageToolCall{{Name: "bash", Arguments: `{"command":"rm -rf build\nmake"}`}}}
	if rows := m.inputRows(); rows != 4 {
		t.Fatalf("input rows = %d, want title, two lines, and the prompt", rows)
	}
	text, _, _, editable := m.renderInputForTerminal(4, 80)
	lines := strings.Split(plainStyledText(text), "\n")
	if editable || len(lines) != 4 || lines[0] != "  ╭─ bash" || lines[1] != "  │ rm -rf build" || lines[2] != "  │ make" || !strings.HasPrefix(lines[3], "Allow bash") {
		t.Fatalf("approval rows = %q editable=%v", lines, editable)
	}
	text, _, _, _ = m.renderInputForTerminal(3, 80)
	if lines := strings.Split(plainStyledText(text), "\n"); len(lines) != 3 || lines[1] != "  │ …" {
		t.Fatalf("capped approval rows = %q", lines)
	}
	text, _, _, _ = m.renderInputForTerminal(1, 80)
	if lines := strings.Split(plainStyledText(text), "\n"); len(lines) != 1 || !strings.HasPrefix(lines[0], "Allow bash") {
		t.Fatalf("single-row approval = %q", lines)
	}
	for width := 1; width <= 60; width++ {
		text, _, _, _ := m.renderInputForTerminal(4, width)
		for _, line := range strings.Split(plainStyledText(text), "\n") {
			if got := rw.StringWidth(line); got > width {
				t.Fatalf("approval row %q is %d wide at width %d", line, got, width)
			}
		}
	}
}

func TestScrollBackHoldsAnchor(t *testing.T) {
	m := newReplModel()
	for i := 0; i < 20; i++ {
		m.appendLine("line " + string(rune('a'+i)))
	}
	if !m.followBottom {
		t.Fatal("expected followBottom true initially")
	}

	// Viewport = 5 lines. Scrolling up should pin the anchor and disable
	// follow.
	m.scrollBy(-3, 5)
	if m.followBottom {
		t.Fatal("scrollBy(-3) should disable followBottom")
	}
	wantAnchor := 20 - 5 - 3 // total - viewport - delta
	if m.scrollAnchor != wantAnchor {
		t.Fatalf("scrollAnchor = %d, want %d", m.scrollAnchor, wantAnchor)
	}

	// New content arrives while user is scrolled up — anchor must not jump.
	m.appendLine("new line")
	if m.scrollAnchor != wantAnchor {
		t.Fatalf("appendLine moved anchor: got %d", m.scrollAnchor)
	}

	// Scrolling back down re-engages follow.
	m.scrollBy(100, 5)
	if !m.followBottom {
		t.Fatalf("scrolling past bottom should re-engage follow")
	}
}

func TestVisibleTranscriptFollowsBottom(t *testing.T) {
	m := newReplModel()
	for i := 0; i < 10; i++ {
		m.appendLine(fmt.Sprintf("line %d", i))
	}
	got := m.visibleTranscript(3)
	want := "line 7\nline 8\nline 9"
	if got != want {
		t.Fatalf("got %q want %q", got, want)
	}
}

func TestStatusRowDropsLowPriorityFields(t *testing.T) {
	m := newReplModel()
	m.status.modelName = "gpt-extra-long-name"
	m.status.contextName = "my-context"
	m.status.toolCount = 4
	m.status.skillCount = 2
	m.lastIn = 1234
	m.lastOut = 567

	wide := m.statusRow(200)
	if !strings.Contains(wide, "gpt-extra-long-name") {
		t.Fatalf("wide bar should include all fields: %q", wide)
	}
	// Tool and skill counts are inventory, not status: /tools lists them.
	if strings.Contains(wide, "tools:4") || strings.Contains(wide, "skills:2") {
		t.Fatalf("counts are not shown in the bar: %q", wide)
	}
	// Tokens moved to the post-turn summary line; the bar never shows them.
	if strings.Contains(wide, "1.2k") || strings.Contains(wide, "→") {
		t.Fatalf("status bar should not carry token counts: %q", wide)
	}

	narrow := m.statusRow(20)
	if strings.Contains(narrow, "gpt-extra-long-name") {
		t.Fatalf("narrow bar should drop higher-priority fields before context: %q", narrow)
	}
	if !strings.Contains(narrow, "my-context") {
		t.Fatalf("narrow bar should keep the context (drop:0) field: %q", narrow)
	}
}

func TestCompletedTurnMetricsMoveFromStatusToLastTurn(t *testing.T) {
	m := newReplModel()
	m.status.contextName = "ctx"
	m.startTurnDock()
	m.lastOutcome = turnfmt.OutcomeDone
	m.lastElapsed = 15500 * time.Millisecond
	m.lastIn = 1234
	m.lastOut = 567
	m.settleTurnDock()
	status := plainStyledText(m.statusRow(200))
	if strings.Contains(status, "done") || strings.Contains(status, "15.5s") || strings.Contains(status, "tok") {
		t.Fatalf("status bar retained per-turn metrics: %q", status)
	}
	dock, _ := m.turnDockRow(200)
	if plain := plainStyledText(dock); plain != "  ✓ 15.5s" {
		t.Errorf("completed dock = %q, want the outcome and time alone", plain)
	}
	if got := m.lastTurnSummary(); got != "15.5s · 1.2k in / 567 out" {
		t.Errorf("last turn summary = %q", got)
	}
	if len(m.transcript) != 0 {
		t.Fatalf("settling the dock must not add transcript rows: %v", m.transcript)
	}
}

func TestTurnTokensStayPerTurnInAttachedTrailers(t *testing.T) {
	r := newManagedREPL(&appconfig.Config{}, "ctx", 0, 0)
	m := r.model
	// A settled turn's outcome rides on its prompt's row.
	trailers := func() (docks []*turnDockState) {
		for i := range m.transcript {
			if dock := m.transcript[i].trailer; dock != nil {
				docks = append(docks, dock)
			}
		}
		return docks
	}

	m.beginTurn("first")
	first := &gotuiTurnUI{repl: r, model: r.model, config: r.config, turnID: m.turnID}
	first.RecordTurnTokens(1000, 250, false)
	first.RecordTurnTokens(1200, 300, false)
	r.endTurn(nil)
	docks := trailers()
	if len(docks) != 1 || docks[0].inputTokens != 1200 || docks[0].outputTokens != 300 || m.turnTrailers.latest() != nil {
		t.Fatalf("first completed turn: trailers=%#v status row=%#v", docks, m.turnTrailers.latest())
	}

	m.beginTurn("second")
	second := &gotuiTurnUI{repl: r, model: r.model, config: r.config, turnID: m.turnID}
	second.RecordTurnTokens(800, 200, false)
	r.endTurn(nil)

	docks = trailers()
	if len(docks) != 2 || docks[1].inputTokens != 800 || docks[0].inputTokens != 1200 || m.turnTrailers.latest() != nil {
		t.Fatalf("second completed trailer should hold only this turn: %#v", docks)
	}
	// The transcript repeats no token count; /context says the last turn's.
	if history := plainStyledText(strings.Join(transcriptTexts(m), "\n")); strings.Contains(history, " in / ") {
		t.Fatalf("transcript repeats token counts: %q", history)
	}
	if got := m.lastTurnSummary(); !strings.Contains(got, "800 in / 200 out") || strings.Contains(got, "1.2k") {
		t.Fatalf("last turn summary = %q", got)
	}
	if m.lastIn != 800 || m.lastOut != 200 {
		t.Fatalf("last turn tokens = %d/%d, want 800/200", m.lastIn, m.lastOut)
	}
}

func TestTruncatePreservesUTF8(t *testing.T) {
	got := style.Truncate(strings.Repeat("é", 20), 10)
	if !utf8.ValidString(got) {
		t.Fatalf("truncate split a UTF-8 sequence: %q", got)
	}
	if !strings.HasSuffix(got, "...") {
		t.Fatalf("truncated string should carry an ellipsis tail, got %q", got)
	}
}

func TestHumanizeTokens(t *testing.T) {
	cases := []struct {
		n    int
		want string
	}{
		{0, "0"},
		{999, "999"},
		{1234, "1.2k"},
		{99999, "99.9k"},
		{100000, "100k"},
		{1_500_000, "1.5M"},
	}
	for _, tc := range cases {
		if got := turnfmt.HumanizeTokens(tc.n); got != tc.want {
			t.Errorf("humanizeTokens(%d) = %q, want %q", tc.n, got, tc.want)
		}
	}
}

func TestFormatElapsed(t *testing.T) {
	if got := turnfmt.FormatElapsed(2300 * time.Millisecond); got != "2.3s" {
		t.Errorf("got %q", got)
	}
	if got := turnfmt.FormatElapsed(65 * time.Second); got != "1m05s" {
		t.Errorf("got %q", got)
	}
}

func TestRunREPLLoopExitOnEOF(t *testing.T) {
	reader := bufio.NewReader(strings.NewReader("hi\n"))
	var out bytes.Buffer
	calls := 0
	err := runREPLLoop(context.Background(), reader, &out, func(prompt string) error {
		calls++
		if prompt != "hi" {
			return errors.New("unexpected prompt: " + prompt)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if calls != 1 {
		t.Fatalf("expected one turn call, got %d", calls)
	}
	if !strings.Contains(out.String(), "> ") {
		t.Fatalf("prompt prefix not written: %q", out.String())
	}
}

func TestRunREPLLoopHandlesExitCommand(t *testing.T) {
	reader := bufio.NewReader(strings.NewReader("/exit\n"))
	err := runREPLLoop(context.Background(), reader, &bytes.Buffer{}, func(prompt string) error {
		t.Fatalf("runTurn should not be called for /exit")
		return nil
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestRunREPLLoopSkipsBlankLines(t *testing.T) {
	reader := bufio.NewReader(strings.NewReader("\n   \nask\n"))
	calls := 0
	err := runREPLLoop(context.Background(), reader, &bytes.Buffer{}, func(prompt string) error {
		calls++
		return nil
	})
	if err != nil {
		t.Fatalf("err: %v", err)
	}
	if calls != 1 {
		t.Fatalf("expected one turn, got %d", calls)
	}
}

func TestHistoryFileSurvivesConcurrentSessions(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "hist")
	t.Setenv("POLLY_HISTORY_FILE", path)
	if err := os.WriteFile(path, []byte("earlier\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Two pollys open the shared history; each keeps its own handle.
	first := newManagedREPL(&appconfig.Config{}, "ctx", 0, 0)
	first.initHistory()
	second := newManagedREPL(&appconfig.Config{}, "ctx", 0, 0)
	second.initHistory()

	first.appendHistory("from first")
	second.appendHistory("from second")
	first.appendHistory("first again")
	first.closeHistory()
	second.closeHistory()

	got := loadHistory(path)
	if strings.Join(got, ",") != "earlier,from first,from second,first again" {
		t.Fatalf("history after two sessions = %v", got)
	}
}

// The composer and the echoed prompt share one gutter: every row the user
// writes carries the accent bar, both while typing and once it is sent.
func TestComposerAndEchoShareTheUserGutter(t *testing.T) {
	m := newReplModel()
	m.ed.SetText("first\nsecond")
	text, _, curCol, _ := m.renderInputForTerminal(maxInputRows, 40)
	if got := plainStyledText(text); got != "▎ first\n▎ second" {
		t.Fatalf("composer rows = %q", got)
	}
	if curCol != inputPromptWidth+len("second") {
		t.Fatalf("cursor column = %d, want %d", curCol, inputPromptWidth+len("second"))
	}
	if got := plainStyledText(formattedUserPrompt("first\nsecond")); got != "▎ first\n▎ second" {
		t.Fatalf("echoed prompt rows = %q", got)
	}
	if !strings.HasPrefix(text, userGutter()) || !strings.HasPrefix(formattedUserPrompt("x"), userGutter()) {
		t.Fatal("composer and echo should use the same styled gutter")
	}
}

// The status row reads context as a count against its budget; without one
// it is a bare token count, and the used number colors by pressure: red past
// the point compaction brings requests under.
func TestStatusContextReadsAsCountAndPressure(t *testing.T) {
	m := newReplModel()
	m.status.contextName = "ctx"
	m.status.recordContextUsage(448, 0)
	if got := plainStyledText(m.statusRow(80)); !strings.Contains(got, "ctx · 448 tok") || strings.Contains(got, "░") || strings.Contains(got, "█") {
		t.Fatalf("status without a window = %q", got)
	}
	if got := m.status.contextUsageStyled(); got != style.Styled("448 tok", "muted", "") {
		t.Fatalf("unbounded usage styled = %q", got)
	}
	for _, tc := range []struct {
		used, limit int
		color       string
	}{{10_000, 100_000, "ok"}, {75_000, 100_000, "active"}, {90_000, 100_000, "active"}, {91_000, 100_000, "err"}} {
		m.status.recordContextUsage(tc.used, tc.limit)
		want := style.Styled(turnfmt.HumanizeTokens(tc.used), tc.color, "") + style.Styled("/100k", "muted", "")
		if got := m.status.contextUsageStyled(); got != want {
			t.Fatalf("usage %d/%d styled = %q, want %q", tc.used, tc.limit, got, want)
		}
		if row := m.statusRow(80); !strings.Contains(row, want) {
			t.Fatalf("status row %q lacks the colored usage %q", row, want)
		}
	}
	m.status.recordContextUsage(12_300, 100_000)
	if got := m.status.contextUsageStyled(); got != style.Styled("12.3k", "ok", "")+style.Styled("/100k", "muted", "") {
		t.Fatalf("estimated usage styled = %q", got)
	}
}
