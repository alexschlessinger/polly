package tui

import (
	"context"
	"fmt"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/appconfig"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/engine"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/turnui"
	"image"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/alexschlessinger/pollytool/artifacts"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/sessiontree"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/termimg"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/turnfmt"
	"github.com/alexschlessinger/pollytool/messages"
	"github.com/alexschlessinger/pollytool/sessions"
	"github.com/gdamore/tcell/v3"
	ui "github.com/metaspartan/gotui/v5"
)

func waitInspector(t *testing.T, r *managedREPL, width int) *viewInstance {
	t.Helper()
	r.refreshInspector(width)
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	for {
		v := r.workspace().inspector.current
		if v != nil && !v.loading && v.model != nil {
			return v
		}
		select {
		case fn := <-r.uiTasks:
			fn()
		case <-deadline.C:
			t.Fatal("inspector did not load")
		}
	}
}

func inspectorText(v *viewInstance) string {
	return plainStyledText(strings.Join(transcriptTexts(v.model), "\n"))
}

func TestAgentInspectorShowsLaunchPromptInBody(t *testing.T) {
	history := []messages.ChatMessage{
		{Role: messages.MessageRoleUser, Content: "private launch task\nwith another line"},
		{Role: messages.MessageRoleAssistant, Content: "First agent message."},
		{Role: messages.MessageRoleUser, Content: "visible follow-up"},
		{Role: messages.MessageRoleAssistant, Content: "Second agent message."},
	}
	rendered := func(v *viewInstance, width int) string {
		var rows []string
		for _, row := range v.model.paintTranscriptRows(width) {
			rows = append(rows, plainCells(row))
		}
		return strings.Join(rows, "\n")
	}
	for _, live := range []bool{true, false} {
		t.Run(fmt.Sprintf("live=%v", live), func(t *testing.T) {
			store := testOpenMemoryStore(t, nil)
			r := newTabTestREPL(t, store, "root")
			r.model.hydrateHistory(history, "root")
			var target viewTarget
			var source *replModel
			if live {
				r = newTabTestREPL(t, store, "live-root", "agent")
				child := r.tabs[1]
				r.showTab(0)
				r.model.hydrateHistory(history, "live-root")
				child.model.hydrateHistory(history, "agent")
				source, target = child.model, tabViewTarget(child)
			} else {
				child, err := store.Acquire(context.Background(), "agent", sessions.AcquireOptions{Parent: "root"})
				if err != nil {
					t.Fatal(err)
				}
				if err := child.AddMessages(context.Background(), history); err != nil {
					t.Fatal(err)
				}
				if err := child.Close(); err != nil {
					t.Fatal(err)
				}
				target = viewTarget{session: sessions.ViewTarget{Name: "agent"}}
			}
			r.inspect(target)
			for _, width := range []int{140, 240} {
				v := waitInspector(t, r, width)
				got := rendered(v, r.inspectorGeometry(width).width)
				// The view reads as the agent's transcript: the task first,
				// then the turns, like the main buffer.
				task, first := strings.Index(got, "private launch task"), strings.Index(got, "First agent message.")
				if task < 0 || first < task || !strings.Contains(got, "with another line") || !strings.Contains(got, "visible follow-up") || !strings.Contains(got, "Second agent message.") {
					t.Fatalf("unexpected agent inspector transcript: %q", got)
				}
			}
			if source != nil {
				got := rendered(&viewInstance{model: source}, 80)
				if !strings.Contains(got, "private launch task") {
					t.Fatal("inspector changed the live agent transcript")
				}
			}
			r.closeInspector()
			r.inspect(target)
			if got := rendered(waitInspector(t, r, 140), 50); !strings.Contains(got, "private launch task") {
				t.Fatal("cached inspector lost the launch prompt")
			}
		})
	}
}

func TestInspectorWholeConversationAndDuplicateCallIDs(t *testing.T) {
	m := newReplModel()
	var history []messages.ChatMessage
	for n := 0; n < 8; n++ {
		call := messages.ChatMessageToolCall{ID: "reused", Name: "bash", Arguments: fmt.Sprintf(`{"command":"echo %d"}`, n)}
		history = append(history, messages.ChatMessage{Role: messages.MessageRoleUser, Content: fmt.Sprint(n)}, messages.ChatMessage{Role: messages.MessageRoleAssistant, ToolCalls: []messages.ChatMessageToolCall{call}}, messages.ChatMessage{Role: messages.MessageRoleTool, ToolCallID: call.ID, ToolName: call.Name, Content: fmt.Sprint(n)})
	}
	m.hydrateHistory(history, "history")
	if len(m.displayCatalog.tools) != 8 {
		t.Fatalf("catalog size %d", len(m.displayCatalog.tools))
	}
	seen := map[string]bool{}
	for n, tool := range m.displayCatalog.tools {
		if seen[tool.key] || tool.call.Arguments != fmt.Sprintf(`{"command":"echo %d"}`, n) {
			t.Fatalf("incorrect pairing: %#v", tool)
		}
		seen[tool.key] = true
	}
	for _, record := range m.toolDisclosures.all() {
		for _, row := range record.rows {
			if !seen[row.sectionKey] {
				t.Fatal("inline row has no catalogue identity")
			}
		}
	}
}

// Tab hands the navigation keys to the inspector without changing the draft; the
// editor's control-key shortcuts and typing always reach the composer.
func TestFocusedNavigationAddressesInspector(t *testing.T) {
	withDisplayTTY(t)
	r, screen := affordanceTestREPL(t)
	t.Cleanup(func() { _ = r.work.close() })
	r.model.appendLine(strings.Repeat("main transcript line\n", 100))
	r.model.appendLine(strings.Repeat("inspected thought\n", 100))
	r.inspect(tabViewTarget(r.visibleTab()))
	key := func(id string) { r.handleEvent(ui.Event{Type: ui.KeyboardEvent, ID: id}); r.render() }
	for _, mode := range []struct {
		width     int
		maximized bool
	}{{140, false}, {100, false}, {140, true}} {
		screen.SetSize(mode.width, 40)
		i := &r.workspace().inspector
		i.maximized = mode.maximized
		i.focused = false
		waitInspector(t, r, mode.width)
		r.render()
		s := r.workspace().viewState(i.target)
		r.model.ed.SetText("draft")
		key("<Tab>")
		if !i.focused || r.model.ed.Text() != "draft" {
			t.Fatal("Tab did not focus the inspector while preserving the draft")
		}
		key("<Tab>")
		if i.focused {
			t.Fatal("Tab did not return focus to the composer")
		}
		r.model.ed.SetText("")
		key("<Tab>")
		if !i.focused {
			t.Fatal("Tab on an empty composer did not focus the inspector")
		}
		if _, _, visible := screenSnapshot(t, screen).GetCursor(); visible {
			t.Fatal("composer cursor shown while the inspector has the keys")
		}
		key("<Home>")
		key("<Down>")
		if s.top != 1 || s.follow {
			t.Fatalf("inspector line scrolling at width %d: %+v", mode.width, s)
		}
		key("<PageDown>")
		top := s.top
		if top <= 1 {
			t.Fatal("Page Down did not page inspector")
		}
		key("<Up>")
		if s.top != top-1 {
			t.Fatal("Up did not scroll inspector one row")
		}
		key("<PageUp>")
		if s.top != 0 {
			t.Fatal("Page Up did not restore inspector top")
		}
		key("<End>")
		if !s.follow {
			t.Fatal("End failed to follow inspector")
		}
		if !r.model.followBottom {
			t.Fatal("inspector paging scrolled the conversation")
		}
		r.model.ed.SetText("draft")
		key("<C-a>")
		if r.model.ed.Cursor() != 0 || !i.focused {
			t.Fatal("Ctrl-A stopped addressing the editor")
		}
		key("<C-e>")
		if r.model.ed.Cursor() != 5 {
			t.Fatal("Ctrl-E stopped addressing the editor")
		}
		key("<Escape>")
		if i.focused || !i.open {
			t.Fatal("Escape did not hand the keys back")
		}
		top = s.top
		key("<Up>")
		if s.top != top || !s.follow {
			t.Fatal("unfocused Up scrolled the inspector")
		}
		r.model.ed.SetText("")
		key("<Tab>")
		key("x")
		if r.model.ed.Text() != "x" || i.focused {
			t.Fatal("typing did not return focus to the composer")
		}
		r.model.ed.SetText("")
	}
}

func TestInspectorCacheEvictionPreservesViewState(t *testing.T) {
	store := testOpenMemoryStore(t, nil)
	r := newTabTestREPL(t, store, "root")
	r.model.appendLine(strings.Repeat("line\n", 100))
	r.inspect(tabViewTarget(r.visibleTab()))
	waitInspector(t, r, 140)
	w := r.workspace()
	target := w.inspector.target
	s := w.viewState(target)
	s.follow = false
	s.top = 12
	s.search = "line"
	r.retireInspector(w)
	if r.childViews.entries["inspector:"+target.key()] == nil {
		t.Fatal("view was not cached")
	}
	r.childViews.take("inspector:" + target.key())
	waitInspector(t, r, 160)
	if s.top != 12 || s.follow || s.search != "line" {
		t.Fatalf("eviction changed state: %#v", s)
	}
	if r.workspace().inspector.current.geometry.width != 63 {
		t.Fatalf("geometry = %#v", r.workspace().inspector.current.geometry)
	}
}

func TestInspectorEscapeClosesBeforeCancelAndTypingStaysInComposer(t *testing.T) {
	store := testOpenMemoryStore(t, nil)
	r := newTabTestREPL(t, store, "root")
	r.model.appendThinking("inspect me")
	r.inspect(tabViewTarget(r.visibleTab()))
	r.handleEvent(ui.Event{Type: ui.KeyboardEvent, ID: "x"})
	if r.model.ed.Text() != "x" {
		t.Fatal("opening inspection took keyboard focus")
	}
	r.handleEvent(ui.Event{Type: ui.KeyboardEvent, ID: "<F6>"})
	for _, key := range []string{"z", "[", "]", "b", "f", "/", "n", "m", "-", "+", "a", "r"} {
		r.handleEvent(ui.Event{Type: ui.KeyboardEvent, ID: key})
	}
	if r.model.ed.Text() != "xz[]bf/nm-+ar" {
		t.Fatal("inspector consumed composer input after F6")
	}
	r.model.busy = true
	r.handleEvent(ui.Event{Type: ui.KeyboardEvent, ID: "<Escape>"})
	if r.workspace().inspector.open || r.model.canceling {
		t.Fatal("Escape canceled instead of closing inspection")
	}
	r.model.busy = false
}

func TestWorkspaceParentIdentitySurvivesDeletionAndNameReuse(t *testing.T) {
	store := testOpenMemoryStore(t, nil)
	ctx := context.Background()
	parent := testAcquireSession(t, store, "parent")
	child, err := store.Acquire(ctx, "child", sessions.AcquireOptions{Parent: "parent"})
	if err != nil {
		t.Fatal(err)
	}
	testAddMessages(t, child, []messages.ChatMessage{{Role: messages.MessageRoleUser, Content: "kept"}})
	if err := child.Close(); err != nil {
		t.Fatal(err)
	}
	if err := parent.Close(); err != nil {
		t.Fatal(err)
	}
	e, err := sessiontree.ResolveWorkspace(ctx, store.(sessions.ViewStore), "child")
	if err != nil {
		t.Fatal(err)
	}
	if e.Root.Metadata.Name != "parent" || e.Orphan {
		t.Fatalf("entry = %#v", e)
	}
	if err := store.Delete(ctx, "parent"); err != nil {
		t.Fatal(err)
	}
	replacement := testAcquireSession(t, store, "parent")
	defer replacement.Close()
	e, err = sessiontree.ResolveWorkspace(ctx, store.(sessions.ViewStore), "child")
	if err != nil {
		t.Fatal(err)
	}
	if e.Root.ID != e.Selected.ID || !e.Orphan {
		t.Fatal("reattached agent to unrelated reused parent name")
	}
}

func TestInspectorLateLoadCannotReplaceNewSelection(t *testing.T) {
	r, store, activity := savedChildViewFixture(t)
	gate := make(chan struct{})
	r.state.SessionStore = &gatedChildViewStore{SessionStore: store, reader: store, gate: gate}
	r.inspect(viewTarget{session: sessions.ViewTarget{Name: activity.session}})
	r.refreshInspector(140)
	old := r.workspace().inspector.current
	r.model.appendLine("stay on this thought")
	r.inspect(tabViewTarget(r.visibleTab()))
	want := r.workspace().inspector.target
	waitInspector(t, r, 140)
	close(gate)
	r.work.wg.Wait()
	drainUITasks(r)
	if r.workspace().inspector.target != want || r.workspace().inspector.current == old || !strings.Contains(inspectorText(r.workspace().inspector.current), "stay on this thought") {
		t.Fatal("late saved load replaced the selected view")
	}
}

func TestInspectorSectionsAndLogicalAnchorSurviveRefreshAndEviction(t *testing.T) {
	withDisplayTTY(t)
	store := testOpenMemoryStore(t, nil)
	r := newTabTestREPL(t, store, "root")
	call := messages.ChatMessageToolCall{ID: "call", Name: "bash"}
	r.model.appendToolCallStart(call)
	for n := 0; n < 100; n++ {
		r.model.appendLine(fmt.Sprintf("line %03d: %s", n, strings.Repeat("content ", 12)))
	}
	r.inspect(tabViewTarget(r.visibleTab()))
	v := waitInspector(t, r, 140)
	s := r.workspace().viewState(v.target)
	// The view opens collapsed; a chunk opened by hand has to stay open.
	for _, rec := range v.model.toolDisclosures.all() {
		if v.model.lineOpenOf(rec) {
			t.Fatal("an inspected view did not open collapsed")
		}
		v.model.setLineOpenOf(rec, true)
	}
	rememberViewSections(v.model, s)
	rows := v.model.paintTranscriptRows(v.geometry.width)
	s.follow = false
	for n, row := range rows {
		if strings.Contains(plainCells(row), "line 060:") {
			s.top = n
			break
		}
	}
	r.model.appendLine("new output")
	r.retireInspector(r.workspace())
	for key := range r.childViews.entries {
		r.childViews.take(key)
	}
	v = waitInspector(t, r, 120)
	if !strings.Contains(plainCells(v.model.visual.rows[s.top]), "line 060:") {
		t.Fatalf("lost logical anchor: %d %s", s.top, plainCells(v.model.visual.rows[s.top]))
	}
	for _, rec := range v.model.toolDisclosures.all() {
		if !v.model.lineOpenOf(rec) {
			t.Fatal("a chunk opened by hand folded back")
		}
	}
}

// Ctrl-O follows the focused pane: with the inspector holding the keys it
// folds or opens that view's chunks, and the state persists in the view for
// the next projection instead of on the conversation beside it.
func TestFocusedInspectorCtrlOTogglesItsOwnView(t *testing.T) {
	withDisplayTTY(t)
	store := testOpenMemoryStore(t, nil)
	r := newTabTestREPL(t, store, "root")
	r.model.appendThinking("thought for the inspected view")
	r.model.appendToolCallStart(messages.ChatMessageToolCall{ID: "call", Name: "bash"})
	r.inspect(tabViewTarget(r.visibleTab()))
	v := waitInspector(t, r, 140)
	if v.model.reasoningRecords.count() == 0 || v.model.toolDisclosures.count() == 0 {
		t.Fatalf("inspector view carried no activity: thoughts=%d tools=%d",
			v.model.reasoningRecords.count(), v.model.toolDisclosures.count())
	}
	// Both the inspected view and the main conversation open collapsed.
	if v.model.depth != depthCollapsed || r.model.depth != depthCollapsed {
		t.Fatalf("fresh views: inspected=%v conversation=%v", v.model.depth, r.model.depth)
	}
	r.workspace().inspector.focused = true
	// The conversation behind the inspector keeps whatever state it has.
	behind := disclosureStates(r.model)
	r.handleEvent(ui.Event{Type: ui.KeyboardEvent, ID: "<C-o>"})
	v = waitInspector(t, r, 140)
	if v.model.depth != depthExpanded {
		t.Fatal("focused Ctrl-O did not expand the inspected view")
	}
	for _, rec := range v.model.reasoningRecords.all() {
		if rec.anyOpen() {
			t.Fatal("focused Ctrl-O opened the inspected thought's text")
		}
	}
	for _, rec := range v.model.toolDisclosures.all() {
		if !v.model.lineOpenOf(rec) || rec.rows[0].outputExpanded {
			t.Fatal("focused Ctrl-O left the inspected chunk folded or opened its output")
		}
	}
	if got := disclosureStates(r.model); got != behind {
		t.Fatalf("inspected state leaked into the visible conversation: %q, was %q", got, behind)
	}
	if s := r.workspace().viewState(v.target); s.depth != depthExpanded {
		t.Fatal("the bulk state was not stored for the view")
	}
	r.model.completeToolDisclosure()
	later := r.model.appendToolCallStart(messages.ChatMessageToolCall{ID: "later", Name: "view_image"})
	behind = disclosureStates(r.model)
	v = waitInspector(t, r, 140)
	if rec := v.model.toolDisclosures.get(later.id); !v.model.lineOpenOf(rec) || rec.rows[0].outputExpanded {
		t.Fatal("a later projected chunk did not follow the view's expanded state")
	}
	r.handleEvent(ui.Event{Type: ui.KeyboardEvent, ID: "<C-o>"})
	v = waitInspector(t, r, 140)
	if v.model.depth != depthCollapsed {
		t.Fatal("second Ctrl-O did not collapse the inspected view")
	}
	for _, rec := range v.model.toolDisclosures.all() {
		if v.model.lineOpenOf(rec) || rec.rows[0].outputExpanded {
			t.Fatal("collapsing left the inspected chunk open or opened its output")
		}
	}
	if got := disclosureStates(r.model); got != behind {
		t.Fatalf("inspected state leaked into the source conversation: %q, was %q", got, behind)
	}
}

// The bulk state holds across the inspected view's reprojections: activity
// that arrives later follows it until the next press, and no press opens a
// thought.
func TestFocusedInspectorCtrlOStateHoldsForLaterActivity(t *testing.T) {
	withDisplayTTY(t)
	r := newTabTestREPL(t, testOpenMemoryStore(t, nil), "root")
	r.model.appendToolCallStart(messages.ChatMessageToolCall{ID: "earlier", Name: "bash"})
	r.inspect(tabViewTarget(r.visibleTab()))
	waitInspector(t, r, 140)
	r.workspace().inspector.focused = true
	r.handleEvent(ui.Event{Type: ui.KeyboardEvent, ID: "<C-o>"})
	v := waitInspector(t, r, 140)
	if s := r.workspace().viewState(v.target); s.depth != depthExpanded {
		t.Fatal("focused Ctrl-O did not record the state for the view")
	}
	r.model.completeToolDisclosure()
	r.model.appendLine("prose between the runs")
	r.model.appendThinking("later thought")
	r.model.appendToolCallStart(messages.ChatMessageToolCall{ID: "later", Name: "bash"})
	v = waitInspector(t, r, 140)
	if v.model.toolDisclosures.count() != 2 || v.model.depth != depthExpanded {
		t.Fatalf("later activity did not land in the expanded view: tools=%d depth=%v", v.model.toolDisclosures.count(), v.model.depth)
	}
	for _, rec := range v.model.toolDisclosures.all() {
		if !v.model.lineOpenOf(rec) {
			t.Fatal("a later chunk did not follow the view's expanded state")
		}
	}
	r.handleEvent(ui.Event{Type: ui.KeyboardEvent, ID: "<C-o>"})
	v = waitInspector(t, r, 140)
	if v.model.depth != depthCollapsed {
		t.Fatal("second Ctrl-O did not collapse the view")
	}
	for _, rec := range v.model.reasoningRecords.all() {
		if rec.anyOpen() {
			t.Fatal("collapsing opened an inspected thought's text")
		}
	}
}

// A focused inspector whose projection has not landed yet has no view to
// address, and the conversation behind it is not the fallback.
func TestFocusedInspectorWithoutProjectionIgnoresCtrlO(t *testing.T) {
	withDisplayTTY(t)
	r := newTabTestREPL(t, testOpenMemoryStore(t, nil), "root")
	r.model.appendThinking("thought behind the inspector")
	r.inspect(tabViewTarget(r.visibleTab()))
	waitInspector(t, r, 140)
	w := r.workspace()
	w.inspector.focused = true
	// Navigating retires the current projection until the next one lands.
	r.retireInspector(w)
	behind := disclosureStates(r.model)
	r.handleEvent(ui.Event{Type: ui.KeyboardEvent, ID: "<C-o>"})
	if got := disclosureStates(r.model); got != behind || r.model.depth != depthCollapsed {
		t.Fatalf("Ctrl-O on a projecting inspector toggled the conversation behind it: %q, was %q", got, behind)
	}
}

// disclosureStates summarizes a model's activity disclosures: each thought's
// and tool block's expansion, and every row's output state, in record order.
func disclosureStates(m *replModel) string {
	var states []string
	for id, rec := range m.reasoningRecords.all() {
		states = append(states, fmt.Sprintf("t%d:%v", id, m.lineOpenOf(rec)))
	}
	for id, rec := range m.toolDisclosures.all() {
		state := fmt.Sprintf("c%d:%v", id, m.lineOpenOf(rec))
		for _, row := range rec.rows {
			state += fmt.Sprintf("/%v", row.outputExpanded)
		}
		states = append(states, state)
	}
	slices.Sort(states)
	return strings.Join(states, " ")
}

// Folding every chunk re-lays the rows out without any new output, so a
// view scrolled up must not be told there is something new to follow.
func TestFocusedInspectorCtrlODoesNotReportNewOutput(t *testing.T) {
	withDisplayTTY(t)
	fixture, screen := affordanceTestREPL(t)
	t.Cleanup(func() { _ = fixture.work.close() })
	store := testOpenMemoryStore(t, nil)
	r := newTabTestREPL(t, store, "root")
	r.setupWidgets()
	screen.SetSize(140, 32)
	r.model.appendThinking(strings.Repeat("a long thought that opens below its row ", 12))
	for n := range 6 {
		r.model.appendToolCallStart(messages.ChatMessageToolCall{ID: fmt.Sprint("call-", n), Name: "bash"})
	}
	r.inspect(tabViewTarget(r.visibleTab()))
	// Each paint may start a projection at the painted geometry; the paint
	// that follows must see it landed, as the event loop's would.
	paint := func() *viewInstance {
		t.Helper()
		r.render()
		deadline := time.NewTimer(5 * time.Second)
		defer deadline.Stop()
		for {
			v := r.workspace().inspector.current
			if v != nil && !v.loading && v.model != nil {
				r.render()
				return v
			}
			select {
			case fn := <-r.uiTasks:
				fn()
			case <-deadline.C:
				t.Fatal("inspector projection did not land")
			}
		}
	}
	v := paint()
	s := r.workspace().viewState(v.target)
	s.follow, s.top = false, 0
	paint()
	if r.surface.body.OverlayBottom != nil {
		t.Fatal("fixture reported new output before the toggle")
	}
	r.workspace().inspector.focused = true
	r.handleEvent(ui.Event{Type: ui.KeyboardEvent, ID: "<C-o>"})
	v = paint()
	if v.model.depth != depthExpanded {
		t.Fatal("focused Ctrl-O did not expand the inspected view")
	}
	if r.surface.body.OverlayBottom != nil {
		t.Fatal("expanding every chunk was reported as new output")
	}
	r.handleEvent(ui.Event{Type: ui.KeyboardEvent, ID: "<C-o>"})
	v = paint()
	if v.model.depth != depthCollapsed {
		t.Fatal("second Ctrl-O did not fold the inspected view")
	}
	if r.surface.body.OverlayBottom != nil {
		t.Fatal("folding every chunk was reported as new output")
	}
}

// An inspected conversation is a projection of its source, and a click is
// followed by another one: the bounded thought tail has to be re-rendered
// with the expansion, or the row opens with nothing under it.
func TestInspectedConversationClickKeepsThoughtTailAcrossProjections(t *testing.T) {
	withDisplayTTY(t)
	fixture, screen := affordanceTestREPL(t)
	t.Cleanup(func() { _ = fixture.work.close() })
	store := testOpenMemoryStore(t, nil)
	r := newTabTestREPL(t, store, "root")
	r.setupWidgets()
	screen.SetSize(140, 32)
	saved := testAcquireSession(t, store, "child")
	testAddMessages(t, saved, []messages.ChatMessage{
		{Role: messages.MessageRoleUser, Content: "task"},
		{Role: messages.MessageRoleAssistant, Reasoning: "first I will consider the options\nthen choose the smallest change",
			ToolCalls: []messages.ChatMessageToolCall{{ID: "c1", Name: "read_file"}}},
		{Role: messages.MessageRoleTool, ToolCallID: "c1", ToolName: "read_file", Content: "package main\n"},
		{Role: messages.MessageRoleAssistant, Content: "here is the answer"},
	})
	r.inspect(viewTarget{session: sessions.ViewTarget{Name: "child"}})
	r.workspace().viewState(r.workspace().inspector.target).depth = depthExpanded
	v := waitInspector(t, r, 140)
	r.render()
	if len(v.model.disclosurePlacements[turnfmt.ActivityAll]) == 0 {
		t.Fatal("inspected conversation laid out no chunk header")
	}
	// With the chunk expanded, its thought is a closed row. A click on
	// that row shows the text, another hides it, and each choice survives a
	// re-projection.
	for _, open := range []bool{true, false} {
		var link *toolOutputLink
		for n := range v.model.toolOutputLinks {
			if v.model.toolOutputLinks[n].action == thoughtPartAction {
				link = &v.model.toolOutputLinks[n]
				break
			}
		}
		if link == nil {
			t.Fatal("re-projection lost the thought's row")
		}
		r.handleEvent(mouseEvent("<MouseLeft>", link.rect().Min))
		// Any refresh after the click re-projects the view from its source.
		r.workspace().inspector.refreshAt = time.Now().Add(-2 * time.Second)
		v = waitInspector(t, r, 140)
		r.render()
		for _, rec := range v.model.reasoningRecords.all() {
			if rec.anyOpen() != open {
				t.Fatalf("click did not set the inspected thought to open=%v: %#v", open, rec)
			}
		}
		rows := strings.Join(transcriptRowsText(v.model.visual.rows), "\n")
		if strings.Contains(rows, "consider the options") != open {
			t.Fatalf("re-projection lost the thought's state (open=%v): %s", open, rows)
		}
	}
}

func plainCells(row []ui.Cell) string {
	var b strings.Builder
	for _, c := range row {
		b.WriteRune(c.Rune)
	}
	return b.String()
}

func TestWorkspaceSwitchRetiresInspectorWithoutLosingDraft(t *testing.T) {
	store := testOpenMemoryStore(t, nil)
	r := newTabTestREPL(t, store, "first", "second")
	r.model.appendThinking("second thought")
	r.model.ed.SetText("root draft")
	r.inspect(tabViewTarget(r.visibleTab()))
	waitInspector(t, r, 140)
	w := r.workspace()
	target := w.inspector.target
	r.showTab(0)
	if w.inspector.current != nil || !w.inspector.open {
		t.Fatal("inactive workspace retained display or lost selection")
	}
	if r.childViews.entries["inspector:"+target.key()] == nil {
		t.Fatal("retired view missing from shared cache")
	}
	r.showTab(1)
	waitInspector(t, r, 140)
	if r.model.ed.Text() != "root draft" || r.workspace().inspector.target != target {
		t.Fatal("workspace did not restore")
	}
}

func TestInspectorAgentApprovalKeepsRootOwnership(t *testing.T) {
	store := testOpenMemoryStore(t, nil)
	r := newTabTestREPL(t, store, "root", "agent")
	root, child := r.tabs[0], r.tabs[1]
	child.parent, child.parentName, child.workspaceRoot = root, root.name, false
	r.showTab(0)
	root.model.ed.SetText("main draft")
	child.model.busy = true
	defer func() { child.model.busy = false }()
	r.inspect(tabViewTarget(child))
	waitInspector(t, r, 140)
	reply := make(chan []bool, 1)
	child.model.approval = &approvalState{calls: []messages.ChatMessageToolCall{{ID: "approve", Name: "bash"}}, reply: reply}
	target := r.workspace().inspector.target
	r.reviewAgentApproval(target)
	r.applyTabRequests()
	if r.model.modal == nil || !strings.Contains(r.model.modal.title, "agent") {
		t.Fatal("approval not addressed")
	}
	if body := plainStyledText(strings.Join(r.model.modal.body, "\n")); !strings.HasPrefix(body, "  ╭─ bash") {
		t.Fatalf("approval dialog does not show the call: %q", body)
	}
	for _, item := range r.model.modal.items {
		if item.value == "v" || item.value == "a" {
			t.Fatalf("single-call approval offers %q", item.label)
		}
	}
	r.model.modal.onSubmit("y")
	r.closeModal()
	r.applyTabRequests()
	select {
	case allowed := <-reply:
		if len(allowed) != 1 || !allowed[0] {
			t.Fatal("wrong approval")
		}
	default:
		t.Fatal("agent approval not delivered")
	}
	if r.workspace().inspector.target != target || r.model != root.model || root.model.ed.Text() != "main draft" {
		t.Fatal("approval redirected workspace")
	}
}

func TestInspectorMediaFramesAndResize(t *testing.T) {
	withDisplayTTY(t)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	r, screen := affordanceTestREPL(t)
	t.Cleanup(func() { _ = r.work.close() })
	tty := &imageTestTTY{window: tcell.WindowSize{Width: 140, Height: 40, PixelWidth: 1400, PixelHeight: 800}}
	r.images = termimg.NewManagerFor(screen, tty, termimg.ProtocolKitty)
	t.Cleanup(func() { r.images.Shutdown() })
	r.model.nativeImages = true
	store := testArtifactStore(t)
	r.model.artifactStore = store
	path := filepath.Join(t.TempDir(), "image.png")
	writeImageFixture(t, path, 24, 12)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	ref, err := store.Put(context.Background(), artifacts.Blob{Kind: artifacts.KindImage, MIMEType: "image/png", Name: "image.png", Data: data})
	if err != nil {
		t.Fatal(err)
	}
	call := messages.ChatMessageToolCall{ID: "image", Name: "view_image"}
	r.model.appendToolCallStart(call)
	r.model.currentToolDisclosure().rows[0].inspectionImages = turnui.InspectionTranscriptImages(messages.ChatMessage{Role: messages.MessageRoleTool, Parts: []messages.ContentPart{{Type: "image_artifact", Artifact: &ref}}}, r.model.artifactStore)
	r.model.setLineOpenOf(r.model.currentToolDisclosure(), true)
	r.model.refreshToolDisclosure(r.model.currentToolDisclosure())
	agent := childDisplayCopy(r.model)
	r.model.setLineOpenOf(r.model.currentToolDisclosure(), false)
	r.model.refreshToolDisclosure(r.model.currentToolDisclosure())
	watchTestAgent(r, agent)
	r.workspace().viewState(r.workspace().inspector.target).depth = depthExpanded
	waitInspector(t, r, 140)
	for _, width := range []int{140, 80, 120, 180} {
		screen.SetSize(width, 40)
		waitInspector(t, r, width)
		r.render()
		// The frame's right edge owns the last column; content stops before it.
		if r.chrome.inner.Max.X != width-1 {
			t.Fatal("inspector escapes pane")
		}
		if width < 120 && r.chrome.inner.Min.X != 1 {
			t.Fatal("narrow inspector did not fill width")
		}
		if r.chrome.inner.Dx() < 50 {
			t.Fatal("pane narrower than minimum")
		}
		if r.images.ActiveCount() != 1 {
			t.Fatalf("image not placed at width %d: %d", width, r.images.ActiveCount())
		}
		for _, p := range r.workspace().inspector.current.model.imagePlacements {
			if !image.Rect(p.X, p.Y, p.X+p.Cols, p.Y+p.Rows).In(r.chrome.inner) || !strings.HasPrefix(p.Key, "inspector:") {
				t.Fatalf("image outside inspector: %#v", p)
			}
		}
	}
	r.inspectorAction("maximize")
	waitInspector(t, r, 180)
	r.render()
	if r.chrome.inner.Min.X != 1 || !r.chrome.main.Empty() {
		t.Fatal("maximize left root transcript visible")
	}
	r.closeInspector()
	r.render()
	if r.images.ActiveCount() != 0 {
		t.Fatal("closing inspector left image displayed")
	}
}

func TestWorkspaceMainProjectionUsesSharedCache(t *testing.T) {
	store := testOpenMemoryStore(t, nil)
	r := newTabTestREPL(t, store, "first", "second")
	tab := r.visibleTab()
	tab.model.appendLine("retained root content")
	tab.model.ed.SetText("draft")
	tab.model.transcriptRows(80)
	r.showTab(0)
	r.work.wg.Wait()
	drainUITasks(r)
	if len(tab.model.visual.rows) != 0 || r.childViews.entries["main:"+tab.viewID()] == nil {
		t.Fatal("root projection escaped inactive cache budget")
	}
	r.showTab(1)
	if !tab.model.visual.valid || tab.model.ed.Text() != "draft" {
		t.Fatal("root view or draft not restored")
	}
}

func TestWorkspaceNestedAgentUnderLeasedParentIsReadOnly(t *testing.T) {
	store := testOpenMemoryStore(t, nil)
	ctx := context.Background()
	parent := testAcquireSession(t, store, "external-parent")
	defer parent.Close()
	child, err := store.Acquire(ctx, "child", sessions.AcquireOptions{Parent: "external-parent"})
	if err != nil {
		t.Fatal(err)
	}
	defer child.Close()
	leaf, err := store.Acquire(ctx, "leaf", sessions.AcquireOptions{Parent: "child"})
	if err != nil {
		t.Fatal(err)
	}
	defer leaf.Close()
	r := newTabTestREPL(t, store, "local")
	r.opener.Open = func(context.Context, string, appconfig.Settings, bool) (*engine.ConversationState, error) {
		t.Error("inspection started runtime")
		return nil, fmt.Errorf("unexpected runtime")
	}
	r.model.mu.Lock()
	r.requestOpenLocked("leaf")
	r.model.mu.Unlock()
	select {
	case result := <-r.openDone:
		r.finishOpen(result)
	case <-time.After(5 * time.Second):
		t.Fatal("open timed out")
	}
	if r.visibleTab().name != "external-parent" || r.state.Session != nil || r.workspace().inspector.target.session.Name != "leaf" {
		t.Fatal("nested ancestry did not select readonly root")
	}
	v := waitInspector(t, r, 140)
	if v.info.ParentID != child.(sessions.ViewIdentity).ViewID() {
		t.Fatal("nested parent identity missing")
	}
}

func TestEscapeDefersToApprovalAndSearchWhileInspecting(t *testing.T) {
	r := newTabTestREPL(t, testOpenMemoryStore(t, nil), "root")
	r.inspect(tabViewTarget(r.visibleTab()))
	waitInspector(t, r, 140)
	m := r.model
	approval := &approvalState{calls: []messages.ChatMessageToolCall{{ID: "1", Name: "bash"}}, reply: make(chan []bool, 1)}
	m.approval = approval
	m.renderInputForTerminal(6, 140)
	r.handleEvent(ui.Event{Type: ui.KeyboardEvent, ID: "<Escape>"})
	if !r.workspace().inspector.open {
		t.Fatal("escape closed the inspector instead of answering the approval")
	}
	select {
	case out := <-approval.reply:
		if len(out) != 1 || out[0] {
			t.Fatalf("escape did not deny the call: %v", out)
		}
	default:
		t.Fatal("escape left the approval pending")
	}
	m.hist.StartSearch()
	r.handleEvent(ui.Event{Type: ui.KeyboardEvent, ID: "<Escape>"})
	if !r.workspace().inspector.open || m.hist.Searching() {
		t.Fatal("escape closed the inspector instead of cancelling the search")
	}
	r.handleEvent(ui.Event{Type: ui.KeyboardEvent, ID: "<Escape>"})
	if r.workspace().inspector.open {
		t.Fatal("escape with nothing else pending did not close the inspector")
	}
}

func TestSavedConversationInspectorLinksNestedAgents(t *testing.T) {
	store := testOpenMemoryStore(t, nil)
	r := newTabTestREPL(t, store, "root")
	ctx := context.Background()
	child, err := store.Acquire(ctx, "child", sessions.AcquireOptions{Parent: "root"})
	if err != nil {
		t.Fatal(err)
	}
	call := agentCall("gcall", `{"label":"grandchild"}`)
	testAddMessages(t, child, []messages.ChatMessage{
		{Role: messages.MessageRoleUser, Content: "delegate"},
		{Role: messages.MessageRoleAssistant, ToolCalls: []messages.ChatMessageToolCall{call}},
		{Role: messages.MessageRoleTool, ToolCallID: call.ID, ToolName: call.Name, Content: "The grandchild answer."},
		{Role: messages.MessageRoleAssistant, Content: "Delegated."},
	})
	if err := child.Close(); err != nil {
		t.Fatal(err)
	}
	grand, err := store.Acquire(ctx, "grandchild", sessions.AcquireOptions{Parent: "child"})
	if err != nil {
		t.Fatal(err)
	}
	if err := engine.UpdateMetadata(ctx, grand, func(md *sessions.Metadata) { md.SpawnCallID = "gcall"; md.SpawnOutcome = sessions.ReportFinished }); err != nil {
		t.Fatal(err)
	}
	testAddMessages(t, grand, []messages.ChatMessage{{Role: messages.MessageRoleUser, Content: "deeper"}, {Role: messages.MessageRoleAssistant, Content: "The grandchild answer."}})
	if err := grand.Close(); err != nil {
		t.Fatal(err)
	}
	r.inspect(viewTarget{session: sessions.ViewTarget{Name: "child"}})
	v := waitInspector(t, r, 140)
	var row *toolDisclosureRow
	for _, record := range v.model.toolDisclosures.all() {
		for i := range record.rows {
			if record.rows[i].callID == "gcall" {
				row = &record.rows[i]
			}
		}
	}
	if row == nil || row.agent == nil || row.agent.session != "grandchild" || row.agent.viewID == "" {
		t.Fatalf("saved child view did not resolve its spawned agent: %+v", row)
	}
}

func TestReinspectingResolvedTargetKeepsSelection(t *testing.T) {
	store := testOpenMemoryStore(t, nil)
	r := newTabTestREPL(t, store, "root")
	saved := testAcquireSession(t, store, "saved")
	testAddMessages(t, saved, []messages.ChatMessage{{Role: messages.MessageRoleUser, Content: "q"}, {Role: messages.MessageRoleAssistant, Content: "a"}})
	if err := saved.Close(); err != nil {
		t.Fatal(err)
	}
	byName := viewTarget{session: sessions.ViewTarget{Name: "saved"}}
	r.inspect(byName)
	waitInspector(t, r, 140)
	i := &r.workspace().inspector
	if i.target.session.ID == "" || i.target.key() == byName.key() {
		t.Fatalf("target was not resolved to its identity: %+v", i.target)
	}
	s := r.workspace().viewState(i.target)
	s.follow, s.top = false, 7
	r.inspect(byName)
	if s.top != 7 || s.follow || len(i.history) != 1 || i.generation != 1 {
		t.Fatalf("re-click through the name key reset the open view: top=%d follow=%v history=%d generation=%d", s.top, s.follow, len(i.history), i.generation)
	}
}

func TestParentActionClearsSearchAndWaitsForFirstRead(t *testing.T) {
	r := newTabTestREPL(t, testOpenMemoryStore(t, nil), "root", "agent")
	child := r.tabs[1]
	r.showTab(0)
	call := messages.ChatMessageToolCall{ID: "c", Name: "bash"}
	child.model.appendToolCallStart(call)
	child.model.displayCatalog.setResult(call, messages.ChatMessage{Content: "out"})
	target := tabViewTarget(child)
	target.kind, target.item = conversationViewKind, ""
	r.inspect(target)
	waitInspector(t, r, 140)
	i := &r.workspace().inspector
	i.searching = true
	r.inspectorAction("parent")
	if !i.open || i.searching || i.target.kind != agentsViewKind {
		t.Fatalf("parent navigation left search open or did not return to Agents list: open=%v searching=%v kind=%v", i.open, i.searching, i.target.kind)
	}
	r.inspectorAction("parent")
	if i.open {
		t.Fatal("parent navigation from Agents list did not close inspector")
	}
	r.inspect(viewTarget{session: sessions.ViewTarget{Name: "someone-else"}})
	i.current = &viewInstance{target: i.target, loading: true}
	r.inspectorAction("parent")
	if !i.open {
		t.Fatal("parent click during the first read closed the inspector")
	}
}

func TestNewOutputBaselineIgnoresStaleModelWhileLoading(t *testing.T) {
	withDisplayTTY(t)
	r, screen := affordanceTestREPL(t)
	t.Cleanup(func() { _ = r.work.close() })
	screen.SetSize(140, 32)
	call := messages.ChatMessageToolCall{ID: "a", Name: "a"}
	r.model.appendToolCallStart(call)
	r.model.displayCatalog.setResult(call, messages.ChatMessage{Content: strings.Repeat("out\n", 100)})
	r.inspect(tabViewTarget(r.visibleTab()))
	v := waitInspector(t, r, 140)
	s := r.workspace().viewState(r.workspace().inspector.target)
	s.resetScroll()
	v.loading = true
	r.render()
	if s.lastRows != -1 || len(r.surface.body.OverlayBottom) != 0 {
		t.Fatalf("stale model seeded the new-output baseline: lastRows=%d", s.lastRows)
	}
	v.loading = false
	r.render()
	if s.lastRows < 0 || len(r.surface.body.OverlayBottom) != 0 {
		t.Fatalf("settled paint did not seed the baseline cleanly: lastRows=%d overlay=%d", s.lastRows, len(r.surface.body.OverlayBottom))
	}
}

// A Bash call's body formats the command as shell, preserving the original
// call in the inspection source rather than showing the JSON envelope.

// The tool body is two titled payloads under one gutter. Output wraps with
// continuation indentation; empty or pending output still shows its title.

func TestInspectorReportsASessionHeldElsewhere(t *testing.T) {
	store := testOpenMemoryStore(t, nil)
	r := newTabTestREPL(t, store, "root")
	held, err := store.Acquire(context.Background(), "held-agent", sessions.AcquireOptions{Parent: "root"})
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	if err := held.AddMessage(context.Background(), messages.ChatMessage{Role: messages.MessageRoleUser, Content: "task"}); err != nil {
		t.Fatal(err)
	}
	r.inspect(viewTarget{session: sessions.ViewTarget{Name: "held-agent"}})
	v := waitInspector(t, r, 140)
	if v.info == nil || !v.info.InUse || len(r.tabs) != 1 {
		t.Fatalf("inspecting a held session: info=%#v tabs=%d", v.info, len(r.tabs))
	}
	header := plainStyledText(r.inspectorHeader(80, 3, 0, 0).text)
	if !strings.Contains(header, "read-only") {
		t.Fatalf("header = %q, want the held-elsewhere status", header)
	}
	if err := held.Close(); err != nil {
		t.Fatal(err)
	}
	r.workspace().inspector.refreshAt = time.Time{}
	v = waitInspector(t, r, 140)
	if v.info == nil || v.info.InUse {
		t.Fatalf("view did not notice the released lease: %#v", v.info)
	}
	if header := plainStyledText(r.inspectorHeader(80, 3, 0, 0).text); strings.Contains(header, "read-only") {
		t.Fatalf("header = %q, still reports the released lease", header)
	}
}

func TestNewOutputBannerSurvivesReWrapOnResize(t *testing.T) {
	withDisplayTTY(t)
	r, screen := affordanceTestREPL(t)
	t.Cleanup(func() { _ = r.work.close() })
	screen.SetSize(140, 32)
	call := messages.ChatMessageToolCall{ID: "a", Name: "a"}
	r.model.appendToolCallStart(call)
	r.model.appendLine(strings.Repeat(strings.Repeat("wrap ", 24)+"\n", 40))
	r.inspect(tabViewTarget(r.visibleTab()))
	waitInspector(t, r, 140)
	r.render()
	s := r.workspace().viewState(r.workspace().inspector.target)
	s.follow, s.top = false, 0
	wide := len(r.surface.body.Rows)
	if s.lastRows != wide || len(r.surface.body.OverlayBottom) != 0 {
		t.Fatalf("baseline after the first paint: lastRows=%d rows=%d overlay=%d", s.lastRows, wide, len(r.surface.body.OverlayBottom))
	}

	// Fully seen: a resize re-wraps the same content and must not announce it.
	screen.SetSize(100, 32)
	r.render()
	narrow := len(r.surface.body.Rows)
	if narrow == wide {
		t.Fatalf("resize did not re-wrap the view: %d rows both times", wide)
	}
	if len(r.surface.body.OverlayBottom) != 0 || s.lastRows != narrow {
		t.Fatalf("re-wrap read as new output: lastRows=%d rows=%d overlay=%d", s.lastRows, narrow, len(r.surface.body.OverlayBottom))
	}

	// Unseen output stays unseen across a resize in either direction.
	s.lastRows = narrow - 10
	screen.SetSize(140, 32)
	r.render()
	if len(r.surface.body.OverlayBottom) == 0 || s.lastRows >= len(r.surface.body.Rows) {
		t.Fatalf("resize swallowed unseen output: lastRows=%d rows=%d", s.lastRows, len(r.surface.body.Rows))
	}
	screen.SetSize(100, 32)
	r.render()
	if len(r.surface.body.OverlayBottom) == 0 || s.lastRows >= len(r.surface.body.Rows) {
		t.Fatalf("second resize swallowed unseen output: lastRows=%d rows=%d", s.lastRows, len(r.surface.body.Rows))
	}
}

// watchTestAgent opens m as an agent's transcript without maximizing the pane,
// so media, disclosure, and theme tests retain their split-pane geometry.
func watchTestAgent(r *managedREPL, m *replModel) {
	root := r.visibleTab()
	child := &replTab{name: "fixture-agent", model: m, parent: root, parentName: root.name}
	r.tabs = append(r.tabs, child)
	r.inspect(tabViewTarget(child))
}
