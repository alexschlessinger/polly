package main

import (
	"context"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/headlessscreen"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/termimg"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/turnfmt"
	"github.com/alexschlessinger/pollytool/control"
	"github.com/alexschlessinger/pollytool/sessions"
	"github.com/alexschlessinger/pollytool/tools"
	"github.com/alexschlessinger/pollytool/tools/sandbox"
	tcell "github.com/gdamore/tcell/v3"
	ui "github.com/metaspartan/gotui/v5"
)

func TestPausedTabActivityCountsAsSettled(t *testing.T) {
	if tabActivityBusy("paused") {
		t.Fatal("tabActivityBusy(\"paused\") = true, want false")
	}
	r := newManagedREPL(&Config{}, "root", 0, 0)
	root := r.visibleTab()
	childModel := newReplModel()
	childModel.unseenOutcome = turnfmt.OutcomePaused
	child := &replTab{name: "child-1", model: childModel, parent: root}
	r.tabs = append(r.tabs, child)

	running, approvals, _, finished := r.agentCountsFor(root)
	if running != 0 || approvals != 0 || finished != 1 {
		t.Fatalf("agentCountsFor paused child = (running=%d approvals=%d finished=%d), want (0, 0, 1)", running, approvals, finished)
	}
}

func TestUTF8SafeTruncationAndShortRemoteAgentID(t *testing.T) {
	// Multi-byte UTF-8 exceeding 80 bytes must stay valid UTF-8 after style1Line.
	wide := strings.Repeat("é", 60)
	got := style1Line(wide)
	if !utf8.ValidString(got) {
		t.Fatalf("style1Line produced invalid UTF-8: %q", got)
	}

	// Short remote agent ID (<8 chars) with empty label must not panic.
	root := &replTab{
		remoteAgents: &remoteAgentRoster{
			rows: map[control.ID]control.Row{
				"abc": {ID: "abc", State: control.StateDone},
			},
		},
	}
	entries := remoteAgentEntries(root)
	if entries["abc"].label != "agent abc" {
		t.Fatalf("short ID label = %q, want %q", entries["abc"].label, "agent abc")
	}

	// Multi-byte context name >20 runes must create cleanly without invalid UTF-8.
	store := testOpenMemoryStore(t, nil)
	longName := strings.Repeat("界", 25)
	gotName, err := checkAndPromptForMissingContext(context.Background(), store, longName)
	if err != nil {
		t.Fatalf("checkAndPromptForMissingContext: %v", err)
	}
	if gotName != longName {
		t.Fatalf("got %q, want %q", gotName, longName)
	}
}

func TestModalEmptyListSelectionNeverGoesNegative(t *testing.T) {
	r := newManagedREPL(&Config{}, "ctx", 0, 0)
	m := &replModal{
		title: "Picker",
		items: []replModalItem{{label: "alpha", value: "alpha"}},
	}
	// Filter out all items so filteredItems() is empty.
	m.input.SetText("zzz")
	m.visible = 5
	r.openModal(m)

	r.handleModalEventFor(m, ui.Event{Type: ui.KeyboardEvent, ID: "<Down>"}, false)
	if m.selected < 0 || m.top < 0 {
		t.Fatalf("after <Down> on empty filter: selected=%d top=%d", m.selected, m.top)
	}
	r.handleModalEventFor(m, ui.Event{Type: ui.MouseEvent, ID: "<MouseWheelDown>", Payload: ui.Mouse{X: 1, Y: 1}}, false)
	if m.selected < 0 || m.top < 0 {
		t.Fatalf("after <MouseWheelDown> on empty filter: selected=%d top=%d", m.selected, m.top)
	}

	// Even if selected were somehow negative before items reappear, Enter/F2/toggle must clamp safely.
	m.input.Clear()
	m.selected = -1
	m.onEditTitle = func(string) {}
	if m.toggle(true) {
		t.Fatal("toggle on leaf item should return false")
	}
	r.handleModalEventFor(m, ui.Event{Type: ui.KeyboardEvent, ID: "<F2>"}, false)
	m.selected = -1
	r.openModal(m)
	r.handleModalEventFor(m, ui.Event{Type: ui.KeyboardEvent, ID: "<Enter>"}, false)
}

func TestClearDisplayClearsReferenceAndImagePlacements(t *testing.T) {
	r := newManagedREPL(&Config{}, "ctx", 0, 0)
	m := r.model
	m.appendLine("hello")
	m.referenceFilePlacements = []referenceFilePlacement{{index: 0, y: 1, width: 10}}
	m.imagePlacements = []termimg.Placement{{X: 0, Y: 0, Cols: 4, Rows: 2}}

	m.clearDisplay()
	if len(m.referenceFilePlacements) != 0 || len(m.imagePlacements) != 0 {
		t.Fatalf("clearDisplay left stale placements: refs=%d imgs=%d", len(m.referenceFilePlacements), len(m.imagePlacements))
	}

	// Out-of-bounds reference placement must not panic.
	m.referenceFilePlacements = []referenceFilePlacement{{index: 99, y: 2, width: 10}}
	if r.openReferenceFilesAt(1, 2) {
		t.Fatal("openReferenceFilesAt with out-of-range index should return false")
	}
}

func TestRunOrQueueCommandOnQueuesWhenBusy(t *testing.T) {
	r := newManagedREPL(&Config{}, "ctx", 0, 0)
	tab := r.visibleTab()
	tab.model.busy = true

	r.runOrQueueCommandOn(tab, "/title New Title")
	if len(tab.model.queue) != 1 || tab.model.queue[0].text != "/title New Title" {
		t.Fatalf("expected busy command queued, got %#v", tab.model.queue)
	}
}

func TestApplyModelFormRefusesWhileBusy(t *testing.T) {
	r := newManagedREPL(&Config{}, "ctx", 0, 0)
	r.model.busy = true
	f := &modelForm{}

	r.applyModelForm(f)
	if !strings.Contains(f.err, "active turns") {
		t.Fatalf("expected busy error on modelForm, got %q", f.err)
	}
}

func TestParkedSandboxTryDialogReceivesTrialCompletion(t *testing.T) {
	profileTestHome(t)
	r := sandboxCommandREPL(t, &Config{})
	try, err := newSandboxTry(r.state, "make")
	if err != nil {
		t.Fatal(err)
	}
	started := make(chan struct{})
	release := make(chan struct{})
	try.run = func(_ context.Context, _ string, _ sandbox.Config) (tools.TrialResult, error) {
		close(started)
		<-release
		return tools.TrialResult{Output: "built"}, nil
	}

	r.model.mu.Lock()
	d := r.openSandboxProposal(r.model, try, make(chan sandboxReview, 1))
	r.runSandboxTrial(d)
	r.model.mu.Unlock()
	<-started

	// Park the running sandbox try dialog under another modal before the trial finishes.
	r.model.mu.Lock()
	r.openModal(&replModal{title: "Help"})
	parked := r.model.pendingModal
	r.model.mu.Unlock()
	if parked != d.modal {
		t.Fatal("expected sandboxTry modal parked in pendingModal")
	}

	close(release)
	runUITask(t, r)

	r.model.mu.Lock()
	running := d.running
	r.model.mu.Unlock()
	if running {
		t.Fatal("d.running stayed true after parked trial completion")
	}
	if len(try.trials) != 1 {
		t.Fatalf("len(try.trials) = %d, want 1", len(try.trials))
	}
}

func TestRemoteFollowClientAccessorsSafeUnderConcurrency(t *testing.T) {
	f := &remoteFollow{id: "agent-1"}
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for range 200 {
			_ = f.currentClient()
		}
	}()
	go func() {
		defer wg.Done()
		for range 200 {
			_ = f.replaceClient(nil)
		}
	}()
	wg.Wait()
}

func TestPollManagedEventsExitsWhenDoneClosed(t *testing.T) {
	screen, err := headlessscreen.New(80, 24)
	if err != nil {
		t.Fatalf("init headless screen: %v", err)
	}
	defer screen.Fini()

	done := make(chan struct{})
	ch := pollManagedEvents(screen, done)
	// Post a key event while nobody reads from ch, then close done so
	// pollManagedEvents exits cleanly without blocking forever.
	screen.EventQ() <- tcell.NewEventKey(tcell.KeyRune, "a", tcell.ModNone)
	close(done)
	for range ch {
	}
}

func TestBeginWorkspaceTargetOpeningSentinelUsesID(t *testing.T) {
	store := testOpenMemoryStore(t, nil)
	r := newTabTestREPL(t, store, "root")
	r.runCtx = context.Background()
	target := sessions.ViewTarget{ID: "nonexistent-id"}
	if !r.beginWorkspaceTarget(target) {
		t.Fatal("beginWorkspaceTarget returned false")
	}
	if r.opening == "" {
		t.Fatal("r.opening was empty for ID-only target")
	}
	res := <-r.openDone
	r.opening = ""
	if res.state != nil {
		_ = res.state.Close()
	}
}
