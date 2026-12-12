package tui

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/appconfig"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/backend"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/engine"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/host"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/lineui"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/headlessscreen"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/style"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/termimg"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/turnfmt"
	"github.com/alexschlessinger/pollytool/control"
	"github.com/alexschlessinger/pollytool/messages"
	"github.com/alexschlessinger/pollytool/sessions"
	"github.com/alexschlessinger/pollytool/tools"
	"github.com/alexschlessinger/pollytool/tools/sandbox"
	tcell "github.com/gdamore/tcell/v3"
	"github.com/gdamore/tcell/v3/vt"
	ui "github.com/metaspartan/gotui/v5"
)

func TestPausedTabActivityCountsAsSettled(t *testing.T) {
	if tabActivityBusy("paused") {
		t.Fatal("tabActivityBusy(\"paused\") = true, want false")
	}
	r := newManagedREPL(&appconfig.Config{}, "root", 0, 0)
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
	got := backend.Style1Line(wide)
	if !utf8.ValidString(got) {
		t.Fatalf("style1Line produced invalid UTF-8: %q", got)
	}

	// Short remote agent ID (<8 chars) with empty label must not panic.
	root := &replTab{
		remoteAgents: &remoteAgentRoster{
			Rows: map[control.ID]control.Row{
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
	gotName, err := engine.CheckAndPromptForMissingContext(context.Background(), store, longName)
	if err != nil {
		t.Fatalf("checkAndPromptForMissingContext: %v", err)
	}
	if gotName != longName {
		t.Fatalf("got %q, want %q", gotName, longName)
	}
}

func TestModalEmptyListSelectionNeverGoesNegative(t *testing.T) {
	r := newManagedREPL(&appconfig.Config{}, "ctx", 0, 0)
	m := &replModal{
		title: "Picker",
		items: []replModalItem{{label: "alpha", value: "alpha"}},
	}
	// Filter out all items so filteredItems() is empty.
	m.input.SetText("zzz")
	m.visible = 5
	r.openModal(m)

	r.handleModalEvent(ui.Event{Type: ui.KeyboardEvent, ID: "<Down>"})
	if m.selected < 0 || m.top < 0 {
		t.Fatalf("after <Down> on empty filter: selected=%d top=%d", m.selected, m.top)
	}
	r.handleModalEvent(ui.Event{Type: ui.MouseEvent, ID: "<MouseWheelDown>", Payload: ui.Mouse{X: 1, Y: 1}})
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
	r.handleModalEvent(ui.Event{Type: ui.KeyboardEvent, ID: "<F2>"})
	m.selected = -1
	r.openModal(m)
	r.handleModalEvent(ui.Event{Type: ui.KeyboardEvent, ID: "<Enter>"})
}

func TestClearDisplayClearsReferenceAndImagePlacements(t *testing.T) {
	r := newManagedREPL(&appconfig.Config{}, "ctx", 0, 0)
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
	r := newManagedREPL(&appconfig.Config{}, "ctx", 0, 0)
	tab := r.visibleTab()
	tab.model.busy = true

	r.runOrQueueCommandOn(tab, "/title New Title")
	if len(tab.model.queue) != 1 || tab.model.queue[0].text != "/title New Title" {
		t.Fatalf("expected busy command queued, got %#v", tab.model.queue)
	}
}

func TestApplyModelFormRefusesWhileBusy(t *testing.T) {
	r := newManagedREPL(&appconfig.Config{}, "ctx", 0, 0)
	r.model.busy = true
	f := &modelForm{}

	r.applyModelForm(f)
	if !strings.Contains(f.err, "active turns") {
		t.Fatalf("expected busy error on modelForm, got %q", f.err)
	}
}

func TestParkedSandboxTryDialogReceivesTrialCompletion(t *testing.T) {
	profileTestHome(t)
	r := sandboxCommandREPL(t, &appconfig.Config{})
	try, err := engine.NewSandboxTry(r.state, "make")
	if err != nil {
		t.Fatal(err)
	}
	started := make(chan struct{})
	release := make(chan struct{})
	try.Run = func(_ context.Context, _ string, _ sandbox.Config) (tools.TrialResult, error) {
		close(started)
		<-release
		return tools.TrialResult{Output: "built"}, nil
	}

	r.model.mu.Lock()
	d := r.openSandboxProposal(r.model, try, make(chan engine.SandboxReview, 1))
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
	if len(try.Trials) != 1 {
		t.Fatalf("len(try.trials) = %d, want 1", len(try.Trials))
	}
}

func TestRemoteFollowClientAccessorsSafeUnderConcurrency(t *testing.T) {
	f := &backend.RemoteFollow{Id: "agent-1"}
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for range 200 {
			_ = f.CurrentClient()
		}
	}()
	go func() {
		defer wg.Done()
		for range 200 {
			_ = f.ReplaceClient(nil)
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

func TestPollManagedEventsExitsOnEventError(t *testing.T) {
	term := vt.NewMockTerm(vt.MockOptSize{X: 80, Y: 24}, vt.MockOptColors(256))
	screen, err := tcell.NewTerminfoScreenFromTty(term, tcell.OptTerm("xterm-256color"))
	if err != nil {
		_ = term.Close()
		t.Fatalf("NewTerminfoScreenFromTty: %v", err)
	}
	if err := screen.Init(); err != nil {
		_ = term.Close()
		t.Fatalf("init screen: %v", err)
	}
	defer screen.Fini()

	done := make(chan struct{})
	defer close(done)
	ch := pollManagedEvents(screen, done)
	screen.EventQ() <- tcell.NewEventError(errors.New("eof"))

	closed := make(chan struct{})
	go func() {
		for range ch {
		}
		close(closed)
	}()
	select {
	case <-closed:
	case <-time.After(2 * time.Second):
		t.Fatal("pollManagedEvents did not exit on EventError")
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
	if res.State != nil {
		_ = res.State.Close()
	}
}

func TestHasStdinDataHandlesClosedStdin(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	_ = w.Close()
	_ = r.Close()
	prev := os.Stdin
	os.Stdin = r
	defer func() { os.Stdin = prev }()

	if host.HasStdinData() {
		t.Fatal("host.HasStdinData() = true on closed stdin, want false")
	}
}

func TestRefreshWorkspaceChangesPreservesReportAfterCancel(t *testing.T) {
	store := testOpenMemoryStore(t, nil)
	session := testAcquireSession(t, store, "ws-cancel")
	ready := make(chan struct{})
	close(ready)
	state := &engine.ConversationState{
		Session:       session,
		ArtifactStore: session.ArtifactStore(),
		WorkspaceChanges: &engine.WorkspaceChangeState{
			Ready:  ready,
			Reason: "baseline unavailable",
		},
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	for i := range 25 {
		report := state.RefreshWorkspaceChanges(ctx)
		if report == nil || report.Reason != "baseline unavailable" {
			t.Fatalf("iteration %d: refreshWorkspaceChanges(canceled) = %+v, want non-nil report", i, report)
		}
	}
}

func TestWriteUserConfigRejectsNewlines(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config")
	if err := appconfig.WriteUserConfig(path, map[string]string{"POLLYTOOL_MODEL": "openai/gpt-5.4\nPOLLYTOOL_THEME=evil"}); err == nil {
		t.Fatal("expected error for config value containing newline")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("rejected write should not create file: err=%v", err)
	}
}

func TestFallbackLineReaderSerializesCanceledReads(t *testing.T) {
	pr, pw := io.Pipe()
	defer pr.Close()
	defer pw.Close()

	lr := lineui.NewFallbackLineReader(bufio.NewReader(pr))

	ctx1, cancel1 := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := lr.Read(ctx1)
		done <- err
	}()
	time.Sleep(15 * time.Millisecond)
	cancel1()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("first read err = %v, want context.Canceled", err)
	}

	// Second read reuses the pending reader goroutine without racing *bufio.Reader.
	go func() {
		_, _ = io.WriteString(pw, "next command\n")
	}()
	line, err := lr.Read(context.Background())
	if err != nil {
		t.Fatalf("second read err = %v", err)
	}
	if line != "next command" {
		t.Fatalf("second read = %q, want %q", line, "next command")
	}
}

func TestLineChildActivityIgnoresLateEventsAfterComplete(t *testing.T) {
	var errBuf bytes.Buffer
	ui := &lineui.LineTurnUI{
		Config:      &appconfig.Config{},
		Interactive: true,
		Writer:      io.Discard,
		ErrWriter:   &errBuf,
		Activity: &lineui.LineActivity{
			Started: time.Now(),
		},
	}
	launch := &lineui.LineAgentProgress{Label: "worker", Active: true}
	ui.Activity.Launches = []*lineui.LineAgentProgress{launch}
	child := &lineui.LineChildActivity{
		Ui:     ui,
		Scope:  "child-1",
		Prefix: "worker: ",
		Label:  "worker",
		Launch: launch,
	}

	child.Complete(turnfmt.Completion{})
	child.Tools([]messages.ChatMessageToolCall{{ID: "c1", Name: "bash"}})
	child.ToolEnd(messages.ChatMessageToolCall{ID: "c1", Name: "bash"}, "ok", time.Millisecond, nil)
	child.Media([]style.Image{{Path: "x.png"}})

	if len(ui.Activity.Active) != 0 {
		t.Fatalf("late tools added active items after complete: %+v", ui.Activity.Active)
	}
	if launch.Images != 0 {
		t.Fatalf("late media incremented images to %d after complete", launch.Images)
	}
}

type panickingSandboxReviewer struct{ *lineui.LineTurnUI }

func (panickingSandboxReviewer) ReviewSandboxProposal(context.Context, *engine.SandboxTry) engine.SandboxReview {
	panic("boom")
}

func TestSandboxInitProposalReleasesLockOnPanic(t *testing.T) {
	home, _ := profileTestHome(t)
	if err := os.MkdirAll(filepath.Join(home, ".cache", "tool"), 0o700); err != nil {
		t.Fatal(err)
	}
	r := sandboxCommandREPL(t, &appconfig.Config{})
	engine.StartSandboxInit(r.state)
	si := r.state.SandboxInit
	ctx := engine.WithParentTurnUI(context.Background(), panickingSandboxReviewer{&lineui.LineTurnUI{Config: &appconfig.Config{}}})

	var recovered any
	func() {
		defer func() { recovered = recover() }()
		_, _ = si.RunPropose(ctx, tools.Args{
			"command": "true",
			"items":   []any{map[string]any{"item": "write ~/.cache/tool", "reason": "test"}},
		})
	}()
	if recovered != "boom" {
		t.Fatalf("expected panic %q, got %v", "boom", recovered)
	}
	if !si.OpenProposal() {
		t.Fatal("proposing lock stayed wedged after ReviewSandboxProposal panic")
	}
	si.CloseProposal(false)
}
