package tui

import (
	"slices"
	"strings"
	"testing"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/appconfig"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/style"
	"github.com/alexschlessinger/pollytool/messages"
	"github.com/alexschlessinger/pollytool/rex"
)

func TestTransientDialogsStayInTUIUnderWindowHost(t *testing.T) {
	themeTestRestoreDefault(t)
	t.Setenv("HOME", t.TempDir())
	t.Cleanup(func() { _ = saveDockedPanels(nil) })

	store := testOpenMemoryStore(t, nil)
	r := newTabTestREPL(t, store, "root", "beside")
	fake := hostPanes(t, r)
	r.panes.block = "block-of-polly"
	r.panes.listless = true // bypass PromptHost so all dialogs exercise TUI modal path
	saveTestSession(t, r, "saved")

	// 1. /setup and /keys stay on r.model.modal; theme preview & Esc restore work.
	beforeAccent, _ := style.Color("accent")
	r.model.mu.Lock()
	r.OpenSetupForm()
	r.model.mu.Unlock()
	if r.model.modal == nil || r.model.modal.modelForm == nil {
		t.Fatalf("/setup did not open in-TUI modal: %+v", r.model.modal)
	}
	r.model.mu.Lock()
	r.OpenKeyManager()
	r.model.mu.Unlock()
	if r.model.modal == nil || r.model.modal.modelForm == nil || r.model.modal.modelForm.focus != formFieldKey {
		t.Fatalf("/keys did not focus Key field in-TUI: %+v", r.model.modal)
	}
	r.model.mu.Lock()
	r.focusModelForm(r.model.modal.modelForm, formFieldTheme)
	r.model.mu.Unlock()
	ownKey(r, "<Right>")
	if got, _ := style.Color("accent"); got == beforeAccent {
		t.Fatal("cycling Theme in /setup modal did not preview")
	}
	ownKey(r, "<Escape>")
	if r.model.modal != nil {
		t.Fatal("Escape did not close /setup modal")
	}
	if got, _ := style.Color("accent"); got != beforeAccent {
		t.Fatalf("Escape left accent color %v, want %v", got, beforeAccent)
	}
	if fake.floated() != 0 || len(fake.docksOpened()) != 0 {
		t.Fatalf("/setup opened host windows: floats=%d docks=%d", fake.floated(), len(fake.docksOpened()))
	}

	// 2. /sessions stays in-TUI (including F2 title edit) and Alt-P does not dock it.
	r.model.mu.Lock()
	r.OpenSessionsPicker()
	r.model.mu.Unlock()
	if r.model.modal == nil || r.model.modal.sessions == nil {
		t.Fatalf("/sessions did not open in-TUI modal: %+v", r.model.modal)
	}
	ownKey(r, "<F2>")
	if r.model.modal == nil || !r.model.modal.inputMode || r.model.modal.title != "Edit title" {
		t.Fatalf("F2 did not open Edit title modal: %+v", r.model.modal)
	}
	r.model.modal.input.SetText("Renamed Root")
	ownKey(r, "<Enter>")
	if r.model.modal == nil || r.model.modal.sessions == nil {
		t.Fatalf("Edit title Enter did not return to Sessions modal: %+v", r.model.modal)
	}
	ownKey(r, "<M-p>")
	savedVal, _ := appconfig.UserConfigValue(envVarPanes)
	if savedVal != "" || len(fake.docksOpened()) != 0 || r.panes.modalPanelCount() != 0 {
		t.Fatalf("Alt-P on /sessions docked unexpectedly: saved=%q docks=%d panels=%d", savedVal, len(fake.docksOpened()), r.panes.modalPanelCount())
	}
	ownKey(r, "<Escape>")
	if r.model.modal != nil {
		t.Fatal("Escape did not close /sessions modal")
	}

	// 3. /theme, /help, and /login all stay in-TUI with zero host floats.
	r.model.mu.Lock()
	r.openThemePicker()
	r.model.mu.Unlock()
	if r.model.modal == nil || r.model.modal.title != "Theme · UI + launch default" {
		t.Fatalf("/theme did not open in-TUI modal: %+v", r.model.modal)
	}
	ownKey(r, "<Escape>")
	if r.model.modal != nil {
		t.Fatal("Escape did not close /theme modal")
	}

	r.model.mu.Lock()
	r.runCommand("/help")
	r.model.mu.Unlock()
	if r.model.modal == nil {
		t.Fatal("/help did not open command picker modal")
	}
	ownKey(r, "<End>")
	ownKey(r, "<Enter>")
	if r.model.modal == nil || r.model.modal.helpLines == nil {
		t.Fatalf("choosing help page did not open help modal: %+v", r.model.modal)
	}
	ownKey(r, "<Escape>")
	if r.model.modal != nil {
		t.Fatal("Escape did not close help modal")
	}

	browser := newFakeBrowserLogin("localhost:1455")
	flow, _ := fakeLoginFlow(browser, nil)
	useFakeLoginFlow(t, flow)
	r.openURL = func(string) error { return nil }
	r.model.mu.Lock()
	r.OpenLogin("codex", false)
	r.model.mu.Unlock()
	if r.model.modal == nil || r.model.modal.login == nil {
		t.Fatalf("/login did not open in-TUI modal: %+v", r.model.modal)
	}
	ownKey(r, "<Escape>")
	if r.model.modal != nil {
		t.Fatal("Escape did not close /login modal")
	}
	if fake.floated() != 0 || len(fake.docksOpened()) != 0 {
		t.Fatalf("transient dialogs opened host windows: floats=%d docks=%d", fake.floated(), len(fake.docksOpened()))
	}

	// 4. Opening /help while a hosted Todo side panel is open does not disturb
	// the Todo panel, and switching workspaces leaves the modal scoped to its
	// tab while keeping the Todo side panel open.
	plan, todos := progressFixture()
	r.model.setPlanProgress(plan, todos)
	r.model.mu.Lock()
	r.OpenTodoPanel()
	r.model.mu.Unlock()
	todo, _ := floatScreen(t, r, floatChecklist, 44, 10)
	beforeSpot := todo.spot

	r.model.mu.Lock()
	r.runCommand("/help")
	r.model.mu.Unlock()
	if r.model.modal == nil {
		t.Fatal("/help did not open modal beside Todo panel")
	}
	if got := r.panes.floatWindows(); len(got) != 1 || got[0] != todo || todo.spot != beforeSpot {
		t.Fatalf("modal disturbed right-column floatWindows: %v spot=%v vs %v", got, todo.spot, beforeSpot)
	}
	r.showTab(1 - r.visibleTabIndex())
	paintFloats(r)
	if r.model.modal != nil {
		t.Fatal("tab switch carried session-scoped modal to another tab")
	}
	if r.panes.floatOf(floatChecklist) == nil {
		t.Fatal("tab switch unexpectedly closed Todo side panel")
	}
}

// A dismissed dialog saves its draft and runs its cancel hook once.
func TestDiscardDialogRunsItsCancelHook(t *testing.T) {
	r := newManagedREPL(&appconfig.Config{}, "ctx", 0, 0)
	var drafts []string
	cancelled := 0
	m := &replModal{inputMode: true, onDraft: func(text string) { drafts = append(drafts, text) }, onCancel: func() { cancelled++ }}
	m.input.SetText("half typed")
	r.model.mu.Lock()
	r.openModal(m)
	r.model.mu.Unlock()
	ownKey(r, "<Escape>")
	if r.model.modal != nil || cancelled != 1 || !slices.Equal(drafts, []string{"half typed"}) {
		t.Fatalf("open=%v cancelled=%d drafts=%q", r.model.modal != nil, cancelled, drafts)
	}
}

func TestReviewAgentApprovalFromDetachedViewBringsPollyForward(t *testing.T) {
	store := testOpenMemoryStore(t, nil)
	r := newTabTestREPL(t, store, "root", "agent")
	fake := hostPanes(t, r)
	r.panes.block = "block-of-polly"
	root, child := r.tabs[0], r.tabs[1]
	child.parent, child.parentName, child.workspaceRoot = root, root.name, false
	r.showTab(0)
	child.model.busy = true
	defer func() { child.model.busy = false }()

	target := tabViewTarget(child)
	reply := make(chan []bool, 1)
	child.model.approval = &approvalState{
		calls: []messages.ChatMessageToolCall{
			{ID: "call-1", Name: "bash", Arguments: `{"command":"echo hi"}`},
			{ID: "call-2", Name: "bash", Arguments: `{"command":"echo bye"}`},
		},
		reply: reply,
	}

	r.viewDetached = true
	r.reviewAgentApproval(target)
	r.applyTabRequests()

	if fake.floated() != 0 {
		t.Fatalf("agent approval opened %d host floats, want 0", fake.floated())
	}
	if r.model.modal == nil || !strings.Contains(r.model.modal.title, "Approval · agent · bash") {
		t.Fatalf("agent approval did not open in-TUI modal: %+v", r.model.modal)
	}
	if focused := fake.waitFocused(t, 1); focused[0] != "block-of-polly" {
		t.Fatalf("detached view approval did not bring polly forward: %v", focused)
	}

	// Approve both calls in the batch via the in-TUI modal.
	ownKey(r, "<Down>")
	ownKey(r, "<Enter>")
	for r.applyTabRequests() {
	}
	if r.model.modal == nil || !strings.Contains(r.model.modal.title, "Approval · agent · bash") {
		t.Fatalf("second approval call did not open in-TUI modal: %+v", r.model.modal)
	}
	ownKey(r, "<Down>")
	ownKey(r, "<Enter>")
	for r.applyTabRequests() {
	}

	select {
	case allowed := <-reply:
		if len(allowed) != 2 || !allowed[0] || !allowed[1] {
			t.Fatalf("unexpected approval answers: %v", allowed)
		}
	default:
		t.Fatal("agent approval answers were not delivered")
	}
	if r.model.modal != nil {
		t.Fatalf("approval modal remained open after batch completed: %+v", r.model.modal)
	}
}

func TestGonePanelEvictedOnFocusAndReopensCleanly(t *testing.T) {
	r, fake, _ := paneTestREPL(t)
	r.panes.block = "block-of-polly"
	plan, todos := progressFixture()
	r.model.setPlanProgress(plan, todos)

	r.model.mu.Lock()
	r.OpenTodoPanel()
	r.model.mu.Unlock()
	todo, _ := floatScreen(t, r, floatChecklist, 44, 10)
	view, _ := openTestPane(t, r, fake)
	floatsBefore := fake.floated()

	// Simulate Rex reporting 404 session_not_found when focusing the stale Todo block.
	fake.setFocusErr(todo.blockID, &rex.APIError{
		Method:  "target.resolve",
		Status:  404,
		Code:    "session_not_found",
		Message: "no open block has ID " + todo.blockID,
	})
	ownKey(r, "<Tab>")
	pumpUI(t, r, func() bool { return r.panes.floatOf(floatChecklist) == nil })

	if !slices.Contains(r.panes.traceLines(), "todo: gone_evict") {
		t.Fatalf("expected todo: gone_evict in trace, got %v", r.panes.traceLines())
	}
	if strings.Contains(notices(r), "did not move the keys") {
		t.Fatalf("unexpected focus failure notice after gone_evict:\n%s", notices(r))
	}
	fake.mu.Lock()
	closedTodo := slices.Contains(fake.closed, todo.blockID)
	fake.mu.Unlock()
	if closedTodo {
		t.Fatalf("evictGonePanel sent Close RPC for already-gone block %s", todo.blockID)
	}

	// Clearing the host error lets OpenTodoPanel open a fresh hosted window.
	fake.setFocusErr(todo.blockID, nil)
	r.model.mu.Lock()
	r.OpenTodoPanel()
	r.model.mu.Unlock()
	_, reopenedScreen := floatScreen(t, r, floatChecklist, 44, 10)
	if fake.floated() != floatsBefore+1 {
		t.Fatalf("reopening Todo did not ask host for a new window: got %d floats, want %d", fake.floated(), floatsBefore+1)
	}
	if text := screenText(t, reopenedScreen); !strings.Contains(text, "TODO") {
		t.Fatalf("reopened Todo did not render:\n%s", text)
	}

	// IsGone on floatView closes both the view panel and the workspace inspector.
	fake.setFocusErr(view.blockID, &rex.APIError{
		Method:  "target.resolve",
		Status:  404,
		Code:    "session_not_found",
		Message: "no open block has ID " + view.blockID,
	})
	r.focusPanel(view)
	pumpUI(t, r, func() bool { return r.panes.panelOf(floatView) == nil })
	r.render()
	if r.workspace().inspector.open || r.viewDetached {
		t.Fatalf("gone view panel left inspector open=%v detached=%v", r.workspace().inspector.open, r.viewDetached)
	}
	if !slices.Contains(r.panes.traceLines(), "agents: gone_evict") {
		t.Fatalf("expected agents: gone_evict in trace, got %v", r.panes.traceLines())
	}
}
