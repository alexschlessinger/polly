package tui

import (
	"context"
	"errors"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/engine"
	"image"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/headlessscreen"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/style"
	"github.com/alexschlessinger/pollytool/llm"
	"github.com/alexschlessinger/pollytool/messages"
	ui "github.com/metaspartan/gotui/v5"
)

// fakePopupPanes extends fakePanes with panes.PopupHost (tmux 3.2–3.7).
type fakePopupPanes struct {
	*fakePanes
	popMu        sync.Mutex
	popups       []fakePopupCall
	popupErr     error
	popupWait    chan struct{}
	popupStarted chan struct{}
}

type fakePopupCall struct {
	argv  []string
	label string
	spot  [4]float64
}

func (f *fakePopupPanes) Popup(ctx context.Context, argv []string, label string, spot [4]float64) error {
	f.popMu.Lock()
	f.popups = append(f.popups, fakePopupCall{argv: slices.Clone(argv), label: label, spot: spot})
	err := f.popupErr
	wait := f.popupWait
	started := f.popupStarted
	f.popMu.Unlock()
	if started != nil {
		select {
		case started <- struct{}{}:
		default:
		}
	}
	if err != nil {
		return err
	}
	if wait != nil {
		select {
		case <-wait:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

func (f *fakePopupPanes) popupCalls() []fakePopupCall {
	f.popMu.Lock()
	defer f.popMu.Unlock()
	return slices.Clone(f.popups)
}

func dialogMouse(r *managedREPL, p *satellitePane, id string, x, y int) {
	r.handlePaneEvent(paneEvent{pane: p, ev: mouseEvent(id, image.Pt(x, y))})
	paintFloats(r)
}

func TestSetupFormFloatsFocusedWithFullBleedHitsPasteThemeAndApply(t *testing.T) {
	themeTestRestoreDefault(t)
	t.Setenv("HOME", t.TempDir())
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"gpt-5-nano"},{"id":"gpt-5-pro"}]}`))
	}))
	defer server.Close()

	store := testOpenMemoryStore(t, nil)
	r := newTabTestREPL(t, store, "root")
	fake := hostPanes(t, r)
	r.panes.block = "block-of-polly"
	mp := llm.NewMultiPass(map[string]string{"openai": "env-key"})
	a := llm.NewAgent(mp, nil, llm.AgentConfig{})
	t.Cleanup(func() { a.Close() })
	r.state.Agent = a
	r.state.Settings.Model = "openai/gpt-5-nano"
	r.config.BaseURL = server.URL

	// /setup opens centered with focus=true, never touches r.model.modal.
	r.model.mu.Lock()
	r.openSetupForm()
	r.model.mu.Unlock()
	if r.model.modal != nil {
		t.Fatal("Setup opened over polly's own screen")
	}
	p, screen := floatScreen(t, r, floatSetup, 92, 14)
	if got := fake.getFloatFocus(); len(got) != 1 || !got[0] {
		t.Fatalf("Setup Float focus = %v, want [true]", got)
	}
	if spot := fake.getFloats()[0]; spot[0] < floatInset || spot[0]+spot[2] > 1-floatInset || spot[0] > 0.35 {
		t.Fatalf("Setup was not centered: %v", spot)
	}
	f := p.panel.modal.modelForm
	if p.panel.modal.bounds != image.Rect(0, 0, 92, 14) {
		t.Fatalf("Setup bounds = %v, want full-bleed 92x14", p.panel.modal.bounds)
	}
	if text := screenText(t, screen); !strings.Contains(text, "Setup") || !strings.Contains(text, "Provider") {
		t.Fatalf("Setup did not render in floating window:\n%s", text)
	}

	// Async catalog lands cleanly on hosted modelForm (modalActive guard).
	pumpUI(t, r, func() bool {
		r.model.mu.Lock()
		defer r.model.mu.Unlock()
		return len(f.infos) == 2
	})

	// Re-running /keys focuses existing Setup window on the Key field without
	// opening a second floating window.
	r.model.mu.Lock()
	r.openKeyManager()
	r.model.mu.Unlock()
	if fake.floated() != 1 || f.focus != formFieldKey {
		t.Fatalf("/keys opened %d floats, focus=%d, want 1 float on key field", fake.floated(), f.focus)
	}
	if focused := fake.waitFocused(t, 1); focused[0] != p.blockID {
		t.Fatalf("/keys focused %q, want %q", focused[0], p.blockID)
	}

	// Bracketed paste into Key field suppresses intermediate repaints and does
	// not submit on pasted Enter/Tab.
	if r.handlePaneEvent(paneEvent{pane: p, ev: ui.Event{Type: ui.KeyboardEvent, ID: pasteStartID}}) {
		t.Fatal("pasteStart should suppress repaint while pasting")
	}
	for _, id := range []string{"s", "k", "-", "<Enter>", "1"} {
		if r.handlePaneEvent(paneEvent{pane: p, ev: ui.Event{Type: ui.KeyboardEvent, ID: id}}) {
			t.Fatalf("pasting %q should suppress repaint", id)
		}
	}
	if !r.handlePaneEvent(paneEvent{pane: p, ev: ui.Event{Type: ui.KeyboardEvent, ID: pasteEndID}}) {
		t.Fatal("pasteEnd should request repaint")
	}
	if r.panes.floatOf(floatSetup) != p || f.key.Text() != "sk-1" {
		t.Fatalf("after paste: open=%v key=%q", r.panes.floatOf(floatSetup) != nil, f.key.Text())
	}

	// Mouse click on Model row focuses it via 1:1 full-bleed hit coordinates;
	// Tab completes from the asynchronously fetched catalog.
	paintFloats(r)
	var modelHit formHit
	for _, hit := range f.hits {
		if hit.kind == hitField && hit.n == formFieldModel {
			modelHit = hit
			break
		}
	}
	if modelHit.rect.Empty() {
		t.Fatal("no hit target recorded for Model row")
	}
	dialogMouse(r, p, "<MouseLeft>", modelHit.rect.Min.X+2, modelHit.rect.Min.Y)
	if f.focus != formFieldModel {
		t.Fatalf("clicking Model row focused field %d", f.focus)
	}
	// Leaving the edited Key field re-fetches the catalog under the new key.
	pumpUI(t, r, func() bool {
		r.model.mu.Lock()
		defer r.model.mu.Unlock()
		return len(f.infos) == 2
	})
	f.model.SetText("gpt-5-p")
	floatKey(r, p, "<Tab>")
	if f.model.Text() != "gpt-5-pro" {
		t.Fatalf("Tab completion gave %q, want gpt-5-pro", f.model.Text())
	}

	// Cycling Theme previews live; Escape restores the original theme, closes
	// the floating window, and returns focus to polly.
	beforeAccent, _ := style.Color("accent")
	r.focusModelForm(f, formFieldTheme)
	floatKey(r, p, "<Right>")
	if got, _ := style.Color("accent"); got == beforeAccent {
		t.Fatal("cycling Theme in hosted Setup did not preview")
	}
	floatKey(r, p, "<Escape>")
	if r.panes.floatOf(floatSetup) != nil {
		t.Fatal("Escape did not close Setup window")
	}
	if got, _ := style.Color("accent"); got != beforeAccent {
		t.Fatalf("Escape left accent color %v, want %v", got, beforeAccent)
	}
	if focused := fake.waitFocused(t, 2); focused[1] != "block-of-polly" {
		t.Fatalf("Escape focused %q, want block-of-polly", focused[1])
	}

	// Host closing the window (e.lost) restores previewed theme and does NOT
	// steal focus back to polly.
	r.model.mu.Lock()
	r.openSetupForm()
	r.model.mu.Unlock()
	p2, _ := floatScreen(t, r, floatSetup, 92, 14)
	r.focusModelForm(p2.panel.modal.modelForm, formFieldTheme)
	floatKey(r, p2, "<Right>")
	if got, _ := style.Color("accent"); got == beforeAccent {
		t.Fatal("second Theme preview did not apply")
	}
	r.handlePaneEvent(paneEvent{pane: p2, lost: true})
	if got, _ := style.Color("accent"); r.panes.floatOf(floatSetup) != nil || got != beforeAccent {
		t.Fatalf("e.lost left open=%v accent=%v", r.panes.floatOf(floatSetup) != nil, got)
	}
	if len(fake.focuses()) != 2 {
		t.Fatalf("e.lost called Focus unexpectedly: %v", fake.focuses())
	}

	// Enter applies changes, closes Setup, and returns focus to polly.
	r.model.mu.Lock()
	r.openSetupForm()
	r.model.mu.Unlock()
	p3, _ := floatScreen(t, r, floatSetup, 92, 14)
	p3.panel.modal.modelForm.model.SetText("gpt-5-pro")
	floatKey(r, p3, "<Enter>")
	if r.panes.floatOf(floatSetup) != nil || r.state.Settings.Model != "openai/gpt-5-pro" {
		t.Fatalf("Enter left open=%v model=%q", r.panes.floatOf(floatSetup) != nil, r.state.Settings.Model)
	}
	if focused := fake.waitFocused(t, 3); focused[2] != "block-of-polly" {
		t.Fatalf("Enter apply focused %q, want block-of-polly", focused[2])
	}
}

func TestDialogFallbackPopupHostAndStartupPromotion(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	// Float failure falls back to r.model.modal (never ownWindow) without
	// losing the modelForm state.
	store := testOpenMemoryStore(t, nil)
	r := newTabTestREPL(t, store, "root")
	fake := hostPanes(t, r)
	fake.setErr(errors.New("no floating panes"))
	r.model.mu.Lock()
	r.openSetupForm()
	built := r.panes.floatOf(floatSetup).panel.modal
	r.model.mu.Unlock()
	pumpUI(t, r, func() bool { return r.panes.floatless && r.model.modal != nil })
	if r.model.modal != built || r.panes.floatOf(floatSetup) != nil {
		t.Fatalf("Float failure did not fall back to r.model.modal: modal=%v floats=%d", r.model.modal == built, len(r.panes.floats))
	}

	// PopupHost (tmux 3.2–3.7) takes over when floatless is true.
	rPop := newTabTestREPL(t, testOpenMemoryStore(t, nil), "root")
	popHost := &fakePopupPanes{
		fakePanes:    &fakePanes{},
		popupWait:    make(chan struct{}),
		popupStarted: make(chan struct{}, 2),
	}
	t.Cleanup(func() { close(popHost.popupWait) })
	rPop.panes.opener = popHost
	rPop.panes.block = "tmux:/tmp/s:%0"
	rPop.panes.floatless = true
	rPop.panes.events = make(chan paneEvent, 32)
	rPop.model.mu.Lock()
	rPop.openSetupForm()
	rPop.model.mu.Unlock()
	if rPop.model.modal != nil {
		t.Fatal("PopupHost fell back to r.model.modal")
	}
	p := rPop.panes.floatOf(floatSetup)
	if p == nil || !p.popup {
		t.Fatalf("Setup did not open via PopupHost: %+v", p)
	}
	<-popHost.popupStarted
	if len(popHost.popupCalls()) != 1 {
		t.Fatalf("expected 1 Popup call, got %d", len(popHost.popupCalls()))
	}
	screen, err := headlessscreen.New(88, 14)
	if err != nil {
		t.Fatal(err)
	}
	rPop.attachPane(p.token, screen, nil)
	paintFloats(rPop)
	if !strings.Contains(screenText(t, screen), "Setup") {
		t.Fatalf("PopupHost screen did not render Setup:\n%s", screenText(t, screen))
	}
	// Closing a popup returns cleanly without invoking Focus(block).
	floatKey(rPop, p, "<Escape>")
	if rPop.panes.floatOf(floatSetup) != nil || len(popHost.focuses()) != 0 {
		t.Fatalf("Popup Escape left open=%v focuses=%v", rPop.panes.floatOf(floatSetup) != nil, popHost.focuses())
	}

	// Pre-connect PopupHost failure marks popupless and falls back to r.model.modal.
	popHost.popMu.Lock()
	popHost.popupErr = errors.New("unknown command: display-popup")
	popHost.popMu.Unlock()
	rPop.model.mu.Lock()
	rPop.openSetupForm()
	rPop.model.mu.Unlock()
	pumpUI(t, rPop, func() bool { return rPop.panes.popupless && rPop.model.modal != nil })
	if rPop.model.modal.modelForm == nil || rPop.panes.floatOf(floatSetup) != nil {
		t.Fatal("Popup failure did not fall back to r.model.modal")
	}

	// Async installPaneHost promotes an untouched startup modelForm, but leaves
	// one the user already interacted with in place.
	rStart := newTabTestREPL(t, testOpenMemoryStore(t, nil), "root")
	rStart.panes.events = make(chan paneEvent, 32)
	rStart.model.mu.Lock()
	rStart.openSetupForm()
	startupModal := rStart.model.modal
	startupModal.modelForm.startupPending = true
	rStart.model.mu.Unlock()
	lateFake := &fakePanes{}
	rStart.installPaneHost(lateFake, "block-late", false)
	if rStart.model.modal != nil {
		t.Fatal("untouched startup form was not promoted into floating dialog")
	}
	if p := rStart.panes.floatOf(floatSetup); p == nil || p.panel.modal != startupModal {
		t.Fatal("promoted Setup did not preserve the original modelForm")
	}

	rTouched := newTabTestREPL(t, testOpenMemoryStore(t, nil), "root")
	rTouched.panes.events = make(chan paneEvent, 32)
	rTouched.model.mu.Lock()
	rTouched.openSetupForm()
	rTouched.model.modal.modelForm.startupPending = true
	rTouched.handleModalEvent(ui.Event{Type: ui.KeyboardEvent, ID: "<Down>"})
	rTouched.model.mu.Unlock()
	rTouched.installPaneHost(&fakePanes{}, "block-late", false)
	if rTouched.model.modal == nil || rTouched.panes.floatOf(floatSetup) != nil {
		t.Fatal("interacted startup form was unexpectedly moved into a floating dialog")
	}
}

func TestSessionsHostedRenameFocusDisciplineAndDockableSidebar(t *testing.T) {
	t.Cleanup(func() { _ = saveDockedPanels(nil) })
	store := testOpenMemoryStore(t, nil)
	r := newTabTestREPL(t, store, "root", "beside")
	fake := hostPanes(t, r)
	r.panes.block = "block-of-polly"
	r.panes.listless = true // simulate host without PromptHost (e.g. tmux/Zellij or Rex without polly_ask)
	saveTestSession(t, r, "saved")

	// Opens centered with focus=true.
	r.model.mu.Lock()
	r.openSessionsPicker()
	r.model.mu.Unlock()
	if r.model.modal != nil {
		t.Fatal("Sessions opened over polly's own screen")
	}
	p, screen := floatScreen(t, r, floatSessions, 76, 16)
	if got := fake.getFloatFocus(); len(got) != 1 || !got[0] {
		t.Fatalf("Sessions Float focus = %v, want [true]", got)
	}
	if text := screenText(t, screen); !strings.Contains(text, "Sessions") || !strings.Contains(text, "saved") {
		t.Fatalf("Sessions did not render:\n%s", text)
	}

	// F2 swaps to "Edit title" in-place in the SAME satellitePane (no second
	// Float call), and Enter saves and swaps back in-place.
	floatKey(r, p, "<F2>")
	if r.panes.floatOf(floatSessions) != p || !p.panel.modal.inputMode || p.panel.modal.title != "Edit title" || fake.floated() != 1 {
		t.Fatalf("F2 did not swap in-place: pane=%v modal=%q floats=%d", r.panes.floatOf(floatSessions) == p, p.panel.modal.title, fake.floated())
	}
	p.panel.modal.input.SetText("Renamed Root")
	floatKey(r, p, "<Enter>")
	if r.panes.floatOf(floatSessions) != p || p.panel.modal.sessions == nil || fake.floated() != 1 {
		t.Fatalf("Edit title Enter did not swap back in-place: floats=%d", fake.floated())
	}
	if !strings.Contains(screenText(t, screen), "Renamed Root") {
		t.Fatalf("refreshed Sessions does not show new title:\n%s", screenText(t, screen))
	}

	// F2 -> Esc also returns to Sessions in-place without closing/reopening.
	floatKey(r, p, "<F2>")
	floatKey(r, p, "<Escape>")
	if r.panes.floatOf(floatSessions) != p || p.panel.modal.sessions == nil || fake.floated() != 1 {
		t.Fatalf("F2 -> Esc did not swap back in-place: floats=%d", fake.floated())
	}

	// Picking a saved session launches PlaceTab and closes floating Sessions
	// WITHOUT calling Focus(block-of-polly) (no tab-focus race).
	for _, ch := range "saved" {
		floatKey(r, p, string(ch))
	}
	floatKey(r, p, "<Enter>")
	pumpUI(t, r, func() bool { return len(fake.getPlaces()) == 1 })
	if r.panes.floatOf(floatSessions) != nil || len(fake.focuses()) != 0 {
		t.Fatalf("PlaceTab pick left open=%v focuses=%v", r.panes.floatOf(floatSessions) != nil, fake.focuses())
	}

	// Picking an already-open in-process tab switches to it and DOES return
	// focus to polly.
	r.model.mu.Lock()
	r.openSessionsPicker()
	r.model.mu.Unlock()
	p2, _ := floatScreen(t, r, floatSessions, 76, 16)
	for _, ch := range "beside" {
		floatKey(r, p2, string(ch))
	}
	floatKey(r, p2, "<Enter>")
	if r.panes.floatOf(floatSessions) != nil || r.showTabRequest == 0 {
		t.Fatalf("in-process pick left open=%v showTabRequest=%d", r.panes.floatOf(floatSessions) != nil, r.showTabRequest)
	}
	if focused := fake.waitFocused(t, 1); focused[0] != "block-of-polly" {
		t.Fatalf("in-process pick focused %q, want block-of-polly", focused[0])
	}
	r.applyTabRequests()

	// Alt-P docks Sessions as a persistent sidebar and saves "sessions" to
	// POLLYTOOL_PANES.
	r.model.mu.Lock()
	r.openSessionsPicker()
	r.model.mu.Unlock()
	p3, _ := floatScreen(t, r, floatSessions, 76, 16)
	floatKey(r, p3, "<M-p>")
	docked, dockedScreen := floatScreen(t, r, floatSessions, 52, 24)
	if !docked.docked || len(fake.docksOpened()) != 1 || !loadDockedPanels()[floatSessions] {
		t.Fatalf("Alt-P did not dock Sessions: docked=%v docks=%d saved=%v", docked.docked, len(fake.docksOpened()), loadDockedPanels())
	}
	if focused := fake.waitFocused(t, 2); focused[1] != docked.blockID {
		t.Fatalf("docked Sessions did not take focus on attach: %v", focused)
	}
	// While docked, switching to an in-process session keeps the sidebar open
	// and focuses polly's pane.
	for _, ch := range "Renamed" {
		floatKey(r, docked, string(ch))
	}
	floatKey(r, docked, "<Enter>")
	r.applyTabRequests()
	paintFloats(r)
	if r.panes.floatOf(floatSessions) != docked || !docked.docked {
		t.Fatal("docked Sessions sidebar closed when switching sessions")
	}
	if docked.panel.modal.input.Text() != "" {
		t.Fatalf("docked Sessions did not clear filter after pick: %q", docked.panel.modal.input.Text())
	}
	if focused := fake.waitFocused(t, 3); focused[2] != "block-of-polly" {
		t.Fatalf("docked Sessions pick focused %q, want block-of-polly", focused[2])
	}
	// Re-running /sessions while docked focuses the sidebar even if PromptHost
	// is enabled.
	r.panes.listless = false
	r.model.mu.Lock()
	r.openSessionsPicker()
	r.model.mu.Unlock()
	if fake.listed() != 0 {
		t.Fatalf("/sessions with docked sidebar called PromptHost %d times", fake.listed())
	}
	if focused := fake.waitFocused(t, 4); focused[3] != docked.blockID {
		t.Fatalf("/sessions with docked sidebar focused %q, want %q", focused[3], docked.blockID)
	}

	// Tab inside docked Sessions returns focus to polly without closing.
	floatKey(r, docked, "<Tab>")
	if r.panes.floatOf(floatSessions) != docked {
		t.Fatal("Tab closed docked Sessions sidebar")
	}
	if focused := fake.waitFocused(t, 5); focused[4] != "block-of-polly" {
		t.Fatalf("Tab in docked Sessions focused %q, want block-of-polly", focused[4])
	}

	// First Esc clears a filter in a docked sidebar; second Esc closes it.
	for _, ch := range "saved" {
		floatKey(r, docked, string(ch))
	}
	floatKey(r, docked, "<Escape>")
	if r.panes.floatOf(floatSessions) != docked || docked.panel.modal.input.Text() != "" {
		t.Fatalf("first Esc in docked Sessions with filter left open=%v filter=%q", r.panes.floatOf(floatSessions) != nil, docked.panel.modal.input.Text())
	}
	// Alt-P undocks back to centered floating dialog and clears POLLYTOOL_PANES.
	_ = screenText(t, dockedScreen)
	floatKey(r, docked, "<M-p>")
	undocked, _ := floatScreen(t, r, floatSessions, 76, 16)
	if undocked.docked || loadDockedPanels()[floatSessions] {
		t.Fatalf("Alt-P undock left docked=%v saved=%v", undocked.docked, loadDockedPanels())
	}
	// e.lost during in-place Edit title closes without reopening Sessions.
	floatKey(r, undocked, "<F2>")
	r.handlePaneEvent(paneEvent{pane: undocked, lost: true})
	if r.panes.floatOf(floatSessions) != nil {
		t.Fatal("e.lost during F2 Edit title reopened Sessions")
	}
}

func TestOwnScreenDockableSessionsSidebar(t *testing.T) {
	withDisplayTTY(t)
	t.Cleanup(func() { _ = saveDockedPanels(nil) })
	r, screen := chromeTestREPL(t)
	screen.SetSize(160, 40)
	r.panes.docks = loadDockedPanels()
	store := testOpenMemoryStore(t, nil)
	r.state = &engine.ConversationState{SessionStore: store, Session: testAcquireSession(t, store, "alpha")}
	r.tabs[0].state = r.state
	r.tabs[0].name = "alpha"
	saveTestSession(t, r, "beta")

	// Initially opens as centered in-TUI modal.
	r.model.mu.Lock()
	r.openSessionsPicker()
	r.model.mu.Unlock()
	if r.model.modal == nil || r.model.modal.sessions == nil {
		t.Fatal("Sessions did not open as in-TUI modal on plain terminal")
	}
	// Alt-P docks it as an own-screen persistent sidebar.
	ownKey(r, "<M-p>")
	r.render()
	sidebar := r.panes.floatOf(floatSessions)
	if sidebar == nil || !sidebar.own || !sidebar.docked || r.model.modal != nil || !loadDockedPanels()[floatSessions] {
		t.Fatalf("Alt-P did not dock Sessions on own screen: sidebar=%+v modal=%v saved=%v", sidebar, r.model.modal != nil, loadDockedPanels())
	}
	if r.focusedOwnWindow() != sidebar {
		t.Fatal("docked own-screen Sessions did not receive focus")
	}
	// Tab yields focus back to composer while keeping sidebar open.
	ownKey(r, "<Tab>")
	if r.focusedOwnWindow() != nil || r.panes.floatOf(floatSessions) != sidebar {
		t.Fatal("Tab did not return focus to composer while keeping sidebar open")
	}
	// Re-running /sessions focuses it again; Alt-P undocks back to modal.
	r.model.mu.Lock()
	r.openSessionsPicker()
	r.model.mu.Unlock()
	if r.focusedOwnWindow() != sidebar {
		t.Fatal("/sessions did not refocus own-screen docked sidebar")
	}
	ownKey(r, "<M-p>")
	if r.panes.floatOf(floatSessions) != nil || r.model.modal == nil || loadDockedPanels()[floatSessions] {
		t.Fatal("Alt-P did not undock own-screen Sessions back to modal")
	}
}

func TestThemeHelpLoginAndAskOwnHostedDialogs(t *testing.T) {
	themeTestRestoreDefault(t)
	t.Setenv("HOME", t.TempDir())
	store := testOpenMemoryStore(t, nil)
	r := newTabTestREPL(t, store, "root", "beside")
	fake := hostPanes(t, r)
	r.panes.block = "block-of-polly"
	r.panes.listless = true

	// 1. /theme opens centered, previews live, clicks respect m.bodyRows, and
	// Esc restores the previous theme.
	beforeAccent, _ := style.Color("accent")
	r.model.mu.Lock()
	r.openThemePicker()
	r.model.mu.Unlock()
	tp, tScreen := floatScreen(t, r, floatTheme, 64, 18)
	if tp.panel.modal.listBounds.Min.Y != 1+tp.panel.modal.bodyRows {
		t.Fatalf("Theme listBounds = %v, want Min.Y=%d", tp.panel.modal.listBounds, 1+tp.panel.modal.bodyRows)
	}
	floatKey(r, tp, "<Down>")
	if got, _ := style.Color("accent"); got == beforeAccent {
		t.Fatalf("Down in hosted Theme did not preview live:\n%s", screenText(t, tScreen))
	}
	floatKey(r, tp, "<Escape>")
	if got, _ := style.Color("accent"); r.panes.floatOf(floatTheme) != nil || got != beforeAccent {
		t.Fatalf("Theme Escape left open=%v accent=%v", r.panes.floatOf(floatTheme) != nil, got)
	}
	if focused := fake.waitFocused(t, 1); focused[0] != "block-of-polly" {
		t.Fatalf("Theme Escape focused %q", focused[0])
	}

	// 2. Chained askOwn (/help -> Keys and the full help -> floatHelp) does not
	// race Focus(block-of-polly) when opening the next floating dialog.
	r.model.mu.Lock()
	r.runCommand("/help")
	r.model.mu.Unlock()
	ap, _ := floatScreen(t, r, floatAsk, 76, 18)
	floatKey(r, ap, "<End>")
	floatKey(r, ap, "<Enter>")
	if r.panes.floatOf(floatAsk) != nil || r.panes.floatOf(floatHelp) == nil {
		t.Fatalf("choosing help page left ask=%v help=%v", r.panes.floatOf(floatAsk) != nil, r.panes.floatOf(floatHelp) != nil)
	}
	if len(fake.focuses()) != 1 {
		t.Fatalf("chained dialog raced Focus(block-of-polly): %v", fake.focuses())
	}
	hp, hScreen := floatScreen(t, r, floatHelp, 92, 24)
	if !strings.Contains(screenText(t, hScreen), "/sessions") {
		t.Fatalf("hosted Help did not render:\n%s", screenText(t, hScreen))
	}
	floatKey(r, hp, "<Down>")
	floatKey(r, hp, "<Escape>")
	if r.panes.floatOf(floatHelp) != nil {
		t.Fatal("Help Escape did not close window")
	}
	if focused := fake.waitFocused(t, 2); focused[1] != "block-of-polly" {
		t.Fatalf("Help Escape focused %q", focused[1])
	}

	// 3. /login opens centered, handles async completion, button clicks without
	// border offset, and closes + returns focus on sign-in.
	browser := newFakeBrowserLogin("localhost:1455")
	flow, _ := fakeLoginFlow(browser, nil)
	useFakeLoginFlow(t, flow)
	r.openURL = func(string) error { return nil }
	r.model.mu.Lock()
	r.openLogin("codex", false)
	r.model.mu.Unlock()
	lp, lScreen := floatScreen(t, r, floatLogin, 90, 16)
	if !strings.Contains(screenText(t, lScreen), "Sign in to") {
		t.Fatalf("hosted Login did not render:\n%s", screenText(t, lScreen))
	}
	// Click "Cancel" button at hosted (0, 1) origin (no border offset).
	ld := lp.panel.modal.login
	cancelSpan := ld.buttonsX[len(ld.buttonsX)-1]
	dialogMouse(r, lp, "<MouseLeft>", cancelSpan[0]+1, ld.buttonsY+1)
	if r.panes.floatOf(floatLogin) != nil {
		t.Fatal("clicking hosted Login Cancel button did not dismiss dialog")
	}
	if focused := fake.waitFocused(t, 3); focused[2] != "block-of-polly" {
		t.Fatalf("Login cancel focused %q", focused[2])
	}

	// Async OAuth completion closes hosted Login and returns focus.
	browser2 := newFakeBrowserLogin("localhost:1455")
	flow2, _ := fakeLoginFlow(browser2, nil)
	useFakeLoginFlow(t, flow2)
	r.model.mu.Lock()
	r.openLogin("codex", false)
	r.model.mu.Unlock()
	floatScreen(t, r, floatLogin, 90, 16)
	browser2.finish(testAccount)
	pumpUI(t, r, func() bool { return r.panes.floatOf(floatLogin) == nil })
	if !strings.Contains(notices(r), "signed in to codex") {
		t.Fatalf("Login completion did not post notice:\n%s", notices(r))
	}
	if focused := fake.waitFocused(t, 4); focused[3] != "block-of-polly" {
		t.Fatalf("Login completion focused %q", focused[3])
	}

	// 4. Switching tabs dismisses session-scoped askOwn cleanly (without mutex
	// panic) and never disturbs right-column side panels.
	plan := progressFixture()
	r.model.setPlanProgress(plan, plan.Todos)
	r.model.mu.Lock()
	r.openTodoPanel()
	r.model.mu.Unlock()
	todo, _ := floatScreen(t, r, floatChecklist, 44, 10)
	beforeTodoSpot := todo.spot

	r.model.mu.Lock()
	r.runCommand("/help")
	r.model.mu.Unlock()
	floatScreen(t, r, floatAsk, 76, 18)
	// Right-column side panel stack must be completely unaffected by centered dialogs.
	if got := r.panes.floatWindows(); len(got) != 1 || got[0] != todo || todo.spot != beforeTodoSpot {
		t.Fatalf("centered dialog disturbed right-column floatWindows: %v spot=%v vs %v", got, todo.spot, beforeTodoSpot)
	}
	// Switch tabs: session-scoped floatAsk is dismissed cleanly.
	r.showWorkspace(2 - r.visibleTabIndex())
	paintFloats(r)
	if r.panes.floatOf(floatAsk) != nil {
		t.Fatal("tab switch did not dismiss session-scoped floatAsk")
	}
	if r.panes.floatOf(floatChecklist) == nil {
		t.Fatal("tab switch unexpectedly closed TODO side panel")
	}
}

// A dialog in a window of the host's is a dialog open: nothing else may ask
// over it. A docked Sessions sidebar stays beside the session and is not one.
func TestHostedDialogCountsAsOpenForAsks(t *testing.T) {
	r := &managedREPL{model: &replModel{}}
	if r.dialogBusy() {
		t.Fatal("no dialog is open")
	}
	hosted := &satellitePane{panel: &floatPanel{kind: floatSetup, modal: &replModal{}, dialog: true}}
	r.panes.floats = []*satellitePane{hosted}
	if !r.dialogBusy() {
		t.Fatal("a hosted dialog did not count as open")
	}
	hosted.panel.kind, hosted.docked = floatSessions, true
	if r.dialogBusy() {
		t.Fatal("a docked Sessions sidebar counted as an open dialog")
	}
}

// A dialog with nowhere left to show is cancelled, not dropped, so whoever
// waits on it hears; one standing in for another inside its window is not.
func TestDiscardDialogRunsItsCancelHook(t *testing.T) {
	var drafts []string
	cancelled := 0
	m := &replModal{inputMode: true, onDraft: func(text string) { drafts = append(drafts, text) }, onCancel: func() { cancelled++ }}
	m.input.SetText("half typed")
	discardDialog(m)
	if cancelled != 1 || !slices.Equal(drafts, []string{"half typed"}) {
		t.Fatalf("cancelled %d times with drafts %q", cancelled, drafts)
	}
	inner := &replModal{keepHostOnClose: true, onCancel: func() { cancelled++ }}
	discardDialog(inner)
	if cancelled != 1 {
		t.Fatal("a sub-dialog's cancel hook ran with no window to return to")
	}
}

func TestReviewAgentApprovalOpensInHostedDialogAndFallsBack(t *testing.T) {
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

	// Simulate triggering approval review from a detached host view pane.
	r.viewDetached = true
	r.reviewAgentApproval(target)
	r.applyTabRequests()

	if r.model.modal != nil {
		t.Fatal("agent approval opened over polly's own screen instead of hosted dialog")
	}
	p, screen := floatScreen(t, r, floatApproval, 88, 16)
	if p.own || !p.panel.dialog || !p.want.center {
		t.Fatalf("hosted approval pane flags wrong: own=%v dialog=%v center=%v", p.own, p.panel.dialog, p.want.center)
	}
	if labels := fake.getFloatLabels(); len(labels) != 1 || labels[0] != "polly approval" {
		t.Fatalf("approval float labels = %v, want [polly approval]", labels)
	}
	if focus := fake.getFloatFocus(); len(focus) != 1 || !focus[0] {
		t.Fatalf("approval float focus = %v, want [true]", focus)
	}
	if len(fake.focuses()) != 0 {
		t.Fatalf("hosted approval called comeForward/Focus unexpectedly: %v", fake.focuses())
	}
	if text := screenText(t, screen); !strings.Contains(text, "Approval · agent · bash") || !strings.Contains(text, "Allow this call") {
		t.Fatalf("hosted approval did not render expected content:\n%s", text)
	}

	// Approve the first call: second call opens in a fresh hosted dialog.
	floatKey(r, p, "<Down>")
	floatKey(r, p, "<Enter>")
	for r.applyTabRequests() {
	}
	p2, screen2 := floatScreen(t, r, floatApproval, 88, 16)
	if p2 == p || !strings.Contains(screenText(t, screen2), "echo bye") {
		t.Fatalf("second approval call did not open in hosted dialog:\n%s", screenText(t, screen2))
	}
	floatKey(r, p2, "<Down>")
	floatKey(r, p2, "<Enter>")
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

	// When floating windows are unavailable, reviewAgentApproval falls back to
	// r.openModal and calls comeForward for the detached view.
	r.panes.floatless = true
	reply2 := make(chan []bool, 1)
	child.model.approval = &approvalState{
		calls: []messages.ChatMessageToolCall{{ID: "call-3", Name: "bash"}},
		reply: reply2,
	}
	beforeFocus := len(fake.focuses())
	r.reviewAgentApproval(target)
	r.applyTabRequests()
	if r.model.modal == nil || !strings.Contains(r.model.modal.title, "Approval · agent · bash") {
		t.Fatalf("floatless approval did not fall back to own modal: %v", r.model.modal)
	}
	if focused := fake.waitFocused(t, beforeFocus+1); focused[len(focused)-1] != "block-of-polly" {
		t.Fatalf("fallback approval did not bring polly forward: %v", focused)
	}
}
