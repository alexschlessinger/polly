package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/appconfig"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/backend"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/engine"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/lineui"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/tui"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/turnui"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/style"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/turnfmt"
	"github.com/alexschlessinger/pollytool/control"
	"github.com/alexschlessinger/pollytool/control/controltest"
	"github.com/alexschlessinger/pollytool/llm"
	"github.com/alexschlessinger/pollytool/messages"
	"github.com/urfave/cli/v3"
)

// recordingTurnUI keeps what a turn told its UI.
type recordingTurnUI struct {
	turnui.Base
	mu         sync.Mutex
	text       strings.Builder
	thinking   strings.Builder
	starts     []messages.ChatMessageToolCall
	ends       []string
	results    []messages.ChatMessage
	warnings   []string
	notices    []string
	in, out    int
	used       int
	completion *turnfmt.Completion
	retries    int
}

func (u *recordingTurnUI) ShowThinking(chunk string) {
	u.mu.Lock()
	u.thinking.WriteString(chunk)
	u.mu.Unlock()
}
func (u *recordingTurnUI) AppendAssistantText(content string) {
	u.mu.Lock()
	u.text.WriteString(content)
	u.mu.Unlock()
}
func (u *recordingTurnUI) AppendToolStart(calls []messages.ChatMessageToolCall) {
	u.mu.Lock()
	u.starts = append(u.starts, calls...)
	u.mu.Unlock()
}
func (u *recordingTurnUI) ApproveToolCalls(_ context.Context, _ string, calls []messages.ChatMessageToolCall) []bool {
	return turnui.ApproveAllToolCalls(calls)
}
func (u *recordingTurnUI) AppendToolEnd(call messages.ChatMessageToolCall, result string, _ time.Duration, err error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	outcome := "ok"
	if err != nil {
		outcome = "failed"
	}
	u.ends = append(u.ends, call.Name+":"+outcome+":"+result)
}
func (u *recordingTurnUI) AppendToolResult(_ messages.ChatMessageToolCall, result messages.ChatMessage) {
	u.mu.Lock()
	u.results = append(u.results, result)
	u.mu.Unlock()
}
func (u *recordingTurnUI) AppendToolMedia(messages.ChatMessageToolCall, []style.Image) {}
func (u *recordingTurnUI) AppendWarning(text string) {
	u.mu.Lock()
	u.warnings = append(u.warnings, text)
	u.mu.Unlock()
}
func (u *recordingTurnUI) AppendNotice(text string) {
	u.mu.Lock()
	u.notices = append(u.notices, text)
	u.mu.Unlock()
}
func (u *recordingTurnUI) RecordTurnTokens(in, out int, _ bool) {
	u.mu.Lock()
	u.in, u.out = in, out
	u.mu.Unlock()
}
func (u *recordingTurnUI) RecordContextUsage(used int, _ bool, _ turnfmt.BudgetDetails) {
	u.mu.Lock()
	u.used = used
	u.mu.Unlock()
}
func (u *recordingTurnUI) CompleteTurn(c turnfmt.Completion) {
	u.mu.Lock()
	u.completion = &c
	u.mu.Unlock()
}
func (u *recordingTurnUI) ModelRetry(llm.RetryEvent) {
	u.mu.Lock()
	u.retries++
	u.mu.Unlock()
}

// backendRig is a launch on a control daemon in the test's process.
type backendRig struct {
	srv     *controltest.Server
	config  *appconfig.Config
	backend *backend.RemoteBackend
	opener  *engine.ConversationOpener
}

func newBackendRig(t *testing.T, script controltest.Script) *backendRig {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", filepath.Join(dir, "home"))
	t.Setenv(control.RuntimeDirVar, filepath.Join(dir, "runtime"))
	t.Setenv("POLLYTOOL_OPENAIKEY", "test-key")
	work := filepath.Join(dir, "work")
	if err := os.MkdirAll(filepath.Join(work, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Chdir(work)
	srv := controltest.New(t, script)
	config := &appconfig.Config{Backend: appconfig.BackendConfig{URL: srv.URL()}, Launch: appconfig.Settings{Model: "openai/test-model", MaxIterations: 8, ToolTimeout: time.Minute}}
	b, err := backend.NewRemoteBackend(config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { b.Close() })
	return &backendRig{srv: srv, config: config, backend: b, opener: &engine.ConversationOpener{Config: config, SessionStore: b.Store(), Backend: b}}
}

func (rig *backendRig) open(t *testing.T, name string) *engine.ConversationState {
	t.Helper()
	state, err := rig.opener.Open(context.Background(), name, rig.config.Launch.Clone(), false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { state.Close() })
	return state
}

func newTestRemoteTurnView(state *engine.ConversationState, ui turnui.TurnUI, settled, schema bool) *backend.RemoteTurnView {
	cfg := backend.RemoteTurnViewConfig{Ui: ui, Settled: settled, Schema: schema}
	if state != nil {
		cfg.Settings = state.Settings.Clone()
		cfg.Session = state.Session
		cfg.ArtifactStore = state.ArtifactStore
		cfg.Budget = state
		if state.Remote != nil {
			cfg.Root = state.Remote.SessionID()
		}
	}
	return backend.NewRemoteTurnView(cfg)
}

func TestBackendTurnTellsTheUIWhatTheBackendDid(t *testing.T) {
	call := control.LineToolCall{ID: "call_1", Name: "bash", Arguments: `{"command":"echo hi"}`, DisplayID: "d1"}
	rig := newBackendRig(t, func(ctx context.Context, tt *controltest.Turn) control.Reply {
		tt.Text(control.TextReasoning, "thinking it over")
		tt.Text(control.TextAnswer, "\n\nlet me look")
		tt.EndText()
		iter := uint32(0)
		tt.Message(controltest.Assistant("let me look", call), &iter, &control.LineUsage{InputTokens: 900, OutputTokens: 20, TokensReported: true})
		tt.Tool(control.ToolEvent{ID: call.ID, Display: "d1", Name: "bash", Summary: "echo hi", State: "start", Of: 1})
		tt.Tool(control.ToolEvent{ID: call.ID, Name: "bash", State: "end", Of: 1, Ns: uint64(time.Millisecond)})
		tt.Message(controltest.ToolResult(call, "hi", true), nil, nil)
		tt.Notice(control.Notice{Kind: "note", Feature: "compaction", Text: "compacted 3 messages"})
		tt.Commit()
		tt.Text(control.TextAnswer, "all done")
		tt.EndText()
		iter = 1
		tt.Message(controltest.Assistant("all done"), &iter, &control.LineUsage{InputTokens: 1000, OutputTokens: 5, TokensReported: true})
		tt.Commit()
		return control.Reply{Stop: control.StopEndTurn, Usage: control.Spent{InputTokens: 1900, OutputTokens: 25}, ModelCalls: 2, ToolCalls: 1, Context: control.ContextSize{Used: 1000, Size: 200000}}
	})
	state := rig.open(t, "first-try")
	ui := &recordingTurnUI{}
	code, err := engine.RunRemoteTurn(context.Background(), rig.config, state, messages.ChatMessage{Role: "user", Content: "look around"}, nil, ui)
	if err != nil || code != 0 {
		t.Fatalf("turn = %d, %v", code, err)
	}
	if got := ui.text.String(); got != "let me lookall done" {
		t.Fatalf("answer text = %q (the newline after reasoning is trimmed)", got)
	}
	if ui.thinking.String() != "thinking it over" {
		t.Fatalf("thinking = %q", ui.thinking.String())
	}
	if len(ui.starts) != 1 || ui.starts[0].Arguments != `{"command":"echo hi"}` || ui.starts[0].DisplayID != "d1" {
		t.Fatalf("tool starts = %+v (the call's whole arguments come from its reply)", ui.starts)
	}
	if len(ui.ends) != 1 || ui.ends[0] != "bash:ok:hi" || len(ui.results) != 1 {
		t.Fatalf("tool ends = %v, results %d", ui.ends, len(ui.results))
	}
	if len(ui.notices) != 1 || ui.notices[0] != "compacted 3 messages" {
		t.Fatalf("notices = %v", ui.notices)
	}
	if ui.in != 1000 || ui.out != 25 || ui.used != 1000 {
		t.Fatalf("tokens = %d in, %d out, %d used", ui.in, ui.out, ui.used)
	}
	if ui.completion == nil || ui.completion.Reason != messages.StopReasonEndTurn || ui.completion.Err != nil {
		t.Fatalf("completion = %+v", ui.completion)
	}
	// The session was new: the prompt made it under the id drawn here and
	// the name the launch gave.
	prompts := rig.srv.Prompts()
	if len(prompts) != 1 || prompts[0].Model != "openai/test-model" || prompts[0].MaxIterations != 8 {
		t.Fatalf("prompts = %+v", prompts)
	}
	var content struct{ Role, Content string }
	_ = json.Unmarshal(prompts[0].Content, &content)
	if content.Role != "user" || content.Content != "look around" {
		t.Fatalf("prompt content = %s", prompts[0].Content)
	}
	sess := rig.srv.ByName("first-try")
	if sess == nil || sess.ID != state.Remote.SessionID() || state.Remote.Pending() {
		t.Fatalf("session made = %+v", sess)
	}
	// Its transcript reads back through the store.
	history, err := state.Session.GetHistory(context.Background())
	if err != nil || len(history) != 4 || history[2].ToolCallID != "call_1" {
		t.Fatalf("history = %d messages, %v", len(history), err)
	}
	// A second turn names the session by its id.
	if _, err := engine.RunRemoteTurn(context.Background(), rig.config, state, messages.ChatMessage{Role: "user", Content: "again"}, nil, &recordingTurnUI{}); err != nil {
		t.Fatal(err)
	}
	if p := rig.srv.Prompts(); len(p) != 2 || p[1].Session.ID != state.Remote.SessionID() {
		t.Fatalf("second prompt = %+v", p[1].Session)
	}
}

func TestBackendTurnCancelStopsItInTheBackend(t *testing.T) {
	started := make(chan struct{})
	rig := newBackendRig(t, func(ctx context.Context, tt *controltest.Turn) control.Reply {
		tt.Text(control.TextAnswer, "working")
		close(started)
		<-ctx.Done()
		return control.Reply{Stop: control.StopCancelled}
	})
	state := rig.open(t, "stoppable")
	ctx, cancel := context.WithCancelCause(context.Background())
	errInterrupt := errors.New("interrupted by the user")
	go func() {
		<-started
		cancel(errInterrupt)
	}()
	ui := &recordingTurnUI{}
	code, err := engine.RunRemoteTurn(ctx, rig.config, state, messages.ChatMessage{Role: "user", Content: "go"}, nil, ui)
	if code != 130 || !errors.Is(err, errInterrupt) {
		t.Fatalf("turn = %d, %v", code, err)
	}
	stops := rig.srv.Stops()
	if len(stops) == 0 || stops[0].Agent != state.Remote.SessionID() {
		t.Fatalf("stops = %+v", stops)
	}
	if ui.text.String() != "working" {
		t.Fatalf("text = %q", ui.text.String())
	}
}

func TestBackendTurnStoppedElsewhereExits130(t *testing.T) {
	rig := newBackendRig(t, func(ctx context.Context, tt *controltest.Turn) control.Reply {
		return control.Reply{Stop: control.StopCancelled}
	})
	state := rig.open(t, "elsewhere")
	code, err := engine.RunRemoteTurn(context.Background(), rig.config, state, messages.ChatMessage{Role: "user", Content: "go"}, nil, &recordingTurnUI{})
	if code != 130 || !errors.Is(err, backend.ErrStoppedElsewhere) {
		t.Fatalf("turn = %d, %v", code, err)
	}
}

// promptElsewhere asks a turn of session id as another launch would, on a
// connection of its own.
func (rig *backendRig) promptElsewhere(t *testing.T, id control.ID, text string) <-chan backend.PromptAnswer {
	t.Helper()
	other, err := backend.NewRemoteBackend(rig.config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { other.Close() })
	worker, err := other.WorkerFor(context.Background(), rig.config.Launch.Model)
	if err != nil {
		t.Fatal(err)
	}
	client, err := worker.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	content, err := json.Marshal(map[string]string{"role": "user", "content": text})
	if err != nil {
		t.Fatal(err)
	}
	answer := make(chan backend.PromptAnswer, 1)
	go func() {
		reply, err := client.Prompt(context.Background(), control.Prompt{
			Cwd:     worker.Boot.Start.Setup.Dir,
			Model:   rig.config.Launch.Model,
			Session: control.Session{ID: id},
			Content: content,
		})
		answer <- backend.PromptAnswer{Reply: reply, Err: err}
	}()
	return answer
}

func (u *recordingTurnUI) noticed(text string) bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	return slices.ContainsFunc(u.notices, func(n string) bool { return strings.Contains(n, text) })
}

// A stop is asked again on a connection reached again only of the turn that
// was interrupted here, and only while the root still runs it.
func TestRemoteFollowStopsAgainOnlyItsOwnRunningTurn(t *testing.T) {
	at := func(n uint64) *uint64 { return &n }
	running := func(from *uint64) *control.Row { return &control.Row{State: control.StateRunning, From: from} }
	for _, tc := range []struct {
		name            string
		interrupted     bool
		stopFrom, began *uint64
		row             *control.Row
		want            *uint64
	}{
		{name: "its own turn still runs", interrupted: true, began: at(4), row: running(at(4)), want: at(4)},
		{name: "a turn followed from elsewhere still runs", interrupted: true, stopFrom: at(7), row: running(at(7)), want: at(7)},
		{name: "not interrupted", began: at(4), row: running(at(4))},
		{name: "a later turn runs", interrupted: true, began: at(4), row: running(at(9))},
		{name: "a later turn runs where one was followed", interrupted: true, stopFrom: at(7), row: running(at(9))},
		{name: "the session rests", interrupted: true, began: at(4), row: &control.Row{State: control.StateIdle}},
		{name: "the running turn has not said where it begins", interrupted: true, began: at(4), row: running(nil)},
		{name: "no row", interrupted: true, began: at(4)},
		{name: "where the turn began is not known", interrupted: true, row: running(at(4))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &backend.RemoteFollow{View: &backend.RemoteTurnView{Interrupted: tc.interrupted}, StopFrom: tc.stopFrom, Began: tc.began, LastRow: tc.row}
			got := f.StopAgainFrom()
			if (got == nil) != (tc.want == nil) || (got != nil && *got != *tc.want) {
				t.Fatalf("stopAgainFrom() = %v, want %v", deref(got), deref(tc.want))
			}
		})
	}
}

func deref(n *uint64) any {
	if n == nil {
		return nil
	}
	return *n
}

// A turn cancelled here whose connection ends before the backend is done
// with it is stopped again once the launch is back, named by where its
// lines begin.
func TestBackendTurnStopsItsOwnTurnAgainByNameAfterReconnecting(t *testing.T) {
	var rig *backendRig
	started := make(chan struct{})
	rig = newBackendRig(t, func(ctx context.Context, tt *controltest.Turn) control.Reply {
		close(started)
		<-ctx.Done()
		// The connection ends as the stop is taken, and the turn is still
		// going when the launch reaches the backend again.
		rig.srv.DropConnections(false)
		for deadline := time.Now().Add(10 * time.Second); len(rig.srv.Stops()) < 2 && time.Now().Before(deadline); {
			time.Sleep(time.Millisecond)
		}
		return control.Reply{Stop: control.StopCancelled}
	})
	rig.srv.Add(&controltest.Session{
		Name:  "restop",
		Model: "openai/test-model",
		Lines: []json.RawMessage{json.RawMessage(`{"role":"user","content":"before"}`), json.RawMessage(`{"role":"assistant","content":"done before"}`)},
	})
	state := rig.open(t, "restop")
	ctx, cancel := context.WithCancelCause(context.Background())
	errInterrupt := errors.New("interrupted by the user")
	go func() {
		<-started
		cancel(errInterrupt)
	}()
	ui := &recordingTurnUI{}
	code, err := engine.RunRemoteTurn(ctx, rig.config, state, messages.ChatMessage{Role: "user", Content: "go"}, nil, ui)
	if code != 130 || !errors.Is(err, errInterrupt) {
		t.Fatalf("turn = %d, %v (notices %v)", code, err, ui.notices)
	}
	stops := rig.srv.Stops()
	if len(stops) != 2 || stops[0].From != nil || stops[1].From == nil || *stops[1].From != 2 {
		t.Fatalf("stops = %+v, want one naming no turn, then one naming the turn that began at line 2", stops)
	}
}

// A turn cancelled here whose connection ends before its end is heard is
// over by the time the launch is back: whatever turn the session runs next
// is not the launch's to stop.
func TestBackendTurnReconnectedAfterCancelLeavesALaterTurnAlone(t *testing.T) {
	for _, tc := range []struct {
		name string
		// laterFirst has the later turn running before the launch is back;
		// otherwise the launch finds the session at rest with no answer
		// kept, and the later turn begins after.
		laterFirst bool
	}{
		{name: "a later turn already runs", laterFirst: true},
		{name: "the session rests and its answer was not kept"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var rig *backendRig
			var turns atomic.Int32
			firstRunning := make(chan struct{})
			dropped := make(chan struct{})
			laterRunning := make(chan struct{})
			releaseLater := make(chan struct{})
			mayRejoin := make(chan struct{})
			rig = newBackendRig(t, func(ctx context.Context, tt *controltest.Turn) control.Reply {
				if turns.Add(1) == 1 {
					close(firstRunning)
					<-ctx.Done()
					// The connection ends before the launch hears that its
					// turn stopped.
					rig.srv.DropConnections(false)
					close(dropped)
					return control.Reply{Stop: control.StopCancelled}
				}
				close(laterRunning)
				select {
				case <-ctx.Done():
					return control.Reply{Stop: control.StopCancelled}
				case <-releaseLater:
					return control.Reply{Stop: control.StopEndTurn}
				}
			})
			rig.backend.RejoinFn = func(ctx context.Context, boot control.Bootstrap) (*control.Client, error) {
				select {
				case <-mayRejoin:
				case <-ctx.Done():
					return nil, ctx.Err()
				}
				return control.Rejoin(ctx, boot)
			}
			state := rig.open(t, "handed-on")
			id := state.Remote.SessionID()
			ctx, cancel := context.WithCancelCause(context.Background())
			ui := &recordingTurnUI{}
			returned := make(chan struct{})
			go func() {
				defer close(returned)
				_, _ = engine.RunRemoteTurn(ctx, rig.config, state, messages.ChatMessage{Role: "user", Content: "go"}, nil, ui)
			}()
			<-firstRunning
			cancel(errors.New("interrupted by the user"))
			<-dropped
			controltest.Wait(t, "the cancelled turn to end", func() bool { return !rig.srv.Running(id) })

			var later <-chan backend.PromptAnswer
			if tc.laterFirst {
				later = rig.promptElsewhere(t, id, "and then")
				<-laterRunning
			} else {
				// A backend that kept no answer of the turn: the session is
				// as it was left, at rest.
				kept := rig.srv.Get(id)
				rig.srv.Add(&controltest.Session{ID: id, Name: kept.Name, Model: kept.Model, Lines: kept.Lines})
			}
			close(mayRejoin)
			controltest.Wait(t, "the launch to reach the backend again", func() bool { return ui.noticed("reconnected") })
			if !tc.laterFirst {
				later = rig.promptElsewhere(t, id, "and then")
				<-laterRunning
			}

			// The launch's one stop was for its own turn. Any it asked again
			// would reach the later turn within a few milliseconds.
			for deadline := time.Now().Add(250 * time.Millisecond); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
				if stops := rig.srv.Stops(); len(stops) != 1 {
					t.Fatalf("stops = %+v, want only the one asked of the launch's own turn", stops)
				}
			}
			close(releaseLater)
			select {
			case a := <-later:
				if a.Err != nil || a.Reply.Stop != control.StopEndTurn {
					t.Fatalf("the later turn = %+v, %v, want it to end on its own", a.Reply, a.Err)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("the later turn never ended")
			}
			if stops := rig.srv.Stops(); len(stops) != 1 || stops[0].From != nil {
				t.Fatalf("stops = %+v, want only the one asked of the launch's own turn", stops)
			}
			select {
			case <-returned:
			case <-time.After(10 * time.Second):
				t.Fatal("the launch never returned")
			}
		})
	}
}

// rejoinAfter holds the launch's way back to the backend, once its connection
// has ended, until may is closed.
func (rig *backendRig) rejoinAfter(may <-chan struct{}) {
	rig.backend.RejoinFn = func(ctx context.Context, boot control.Bootstrap) (*control.Client, error) {
		select {
		case <-may:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		return control.Rejoin(ctx, boot)
	}
}

func (u *recordingTurnUI) said(text string) bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	return strings.Contains(u.text.String(), text)
}

// turnExit is what a turn run here returned.
type turnExit struct {
	code int
	err  error
}

// A launch back from a connection that ended follows only the turn it asked.
// One another launch asked since is not its own: it tells that turn's lines
// to nobody here, and that turn's answer is not the launch's.
func TestBackendTurnReconnectedFollowsOnlyItsOwnTurn(t *testing.T) {
	var rig *backendRig
	var turns atomic.Int32
	ownRunning := make(chan struct{})
	endOwn := make(chan struct{})
	laterRunning := make(chan struct{})
	endLater := make(chan struct{})
	mayRejoin := make(chan struct{})
	rig = newBackendRig(t, func(ctx context.Context, tt *controltest.Turn) control.Reply {
		if turns.Add(1) == 1 {
			close(ownRunning)
			<-endOwn
			// The launch is away: this is the store's to read once it is back.
			tt.Message(controltest.Assistant("kept while away"), nil, nil)
			tt.Commit()
			return control.Reply{Stop: control.StopEndTurn}
		}
		tt.Text(control.TextAnswer, "said to another launch")
		tt.EndText()
		tt.Message(controltest.Assistant("said to another launch"), nil, nil)
		tt.Commit()
		close(laterRunning)
		<-endLater
		return control.Reply{Stop: control.StopMaxIterations, ModelCalls: 9}
	})
	rig.rejoinAfter(mayRejoin)
	state := rig.open(t, "handed-on")
	id := state.Remote.SessionID()
	ui := &recordingTurnUI{}
	returned := make(chan turnExit, 1)
	go func() {
		code, err := engine.RunRemoteTurn(context.Background(), rig.config, state, messages.ChatMessage{Role: "user", Content: "go"}, nil, ui)
		returned <- turnExit{code, err}
	}()
	<-ownRunning
	rig.srv.DropConnections(false)
	close(endOwn)
	controltest.Wait(t, "the launch's own turn to end", func() bool { return !rig.srv.Running(id) })
	later := rig.promptElsewhere(t, id, "and then")
	<-laterRunning
	close(mayRejoin)

	// The later turn still runs when the launch is back, and is none of its
	// own: the launch's turn is over, with no answer left of it.
	var got turnExit
	select {
	case got = <-returned:
	case <-time.After(10 * time.Second):
		close(endLater)
		got = <-returned
		t.Fatalf("the launch followed the turn another launch asked, to its end: turn = %d, %v", got.code, got.err)
	}
	if got.code != 1 || got.err == nil || !strings.Contains(got.err.Error(), "not kept") {
		t.Fatalf("turn = %d, %v, want it to say its answer was not kept", got.code, got.err)
	}
	if ui.completion == nil || ui.completion.Err == nil {
		t.Fatalf("completion = %+v, want the UI told why the turn failed", ui.completion)
	}
	if text := ui.text.String(); text != "kept while away" {
		t.Fatalf("text = %q, want the lines of the launch's own turn and none of the later one's", text)
	}
	if stops := rig.srv.Stops(); len(stops) != 0 {
		t.Fatalf("stops = %+v, want none", stops)
	}
	close(endLater)
	select {
	case a := <-later:
		if a.Err != nil || a.Reply.Stop != control.StopMaxIterations {
			t.Fatalf("the later turn = %+v, %v, want it to end on its own", a.Reply, a.Err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the later turn never ended")
	}
}

// A launch back from a connection that ended, to a session at rest whose
// backend kept no answer of its turn, has nothing left to wait for: it tells
// what the turn kept and says that its answer was not.
func TestBackendTurnReconnectedToASessionAtRestSaysItsAnswerWasNotKept(t *testing.T) {
	var rig *backendRig
	running := make(chan struct{})
	end := make(chan struct{})
	mayRejoin := make(chan struct{})
	rig = newBackendRig(t, func(ctx context.Context, tt *controltest.Turn) control.Reply {
		close(running)
		<-end
		// The launch is away: this is the store's to read once it is back.
		tt.Message(controltest.Assistant("kept while away"), nil, nil)
		tt.Commit()
		return control.Reply{Stop: control.StopEndTurn}
	})
	rig.rejoinAfter(mayRejoin)
	state := rig.open(t, "unkept")
	id := state.Remote.SessionID()
	ui := &recordingTurnUI{}
	returned := make(chan turnExit, 1)
	go func() {
		code, err := engine.RunRemoteTurn(context.Background(), rig.config, state, messages.ChatMessage{Role: "user", Content: "go"}, nil, ui)
		returned <- turnExit{code, err}
	}()
	<-running
	rig.srv.DropConnections(false)
	close(end)
	controltest.Wait(t, "the turn to end", func() bool { return !rig.srv.Running(id) })
	// A backend that kept no answer of the turn: the session is as it was
	// left, at rest.
	kept := rig.srv.Get(id)
	rig.srv.Add(&controltest.Session{ID: id, Name: kept.Name, Model: kept.Model, Lines: kept.Lines})
	close(mayRejoin)

	var got turnExit
	select {
	case got = <-returned:
	case <-time.After(10 * time.Second):
		t.Fatal("the launch waits on a session at rest for an answer that was not kept")
	}
	if got.code != 1 || got.err == nil || !strings.Contains(got.err.Error(), "not kept") {
		t.Fatalf("turn = %d, %v, want it to say its answer was not kept", got.code, got.err)
	}
	if ui.completion == nil || ui.completion.Err == nil {
		t.Fatalf("completion = %+v, want the UI told why the turn failed", ui.completion)
	}
	if text := ui.text.String(); text != "kept while away" {
		t.Fatalf("text = %q, want what the turn kept while the launch was away", text)
	}
}

// A session opened as new is the backend's to make, on the first prompt it
// takes of it. Where that turn fails here though the backend made the
// session, the launch's next turn asks for the session by its id, and not as
// a new one again, which the backend refuses.
func TestBackendTurnLearnsItsNewSessionWasMadeThoughItsFirstTurnFailed(t *testing.T) {
	for _, tc := range []struct {
		name string
		// lost has the launch find no way back to the backend during the
		// turn, which goes on there. Otherwise it is back to a session at
		// rest whose answer the backend did not keep, and the store is there
		// to say at once that the session was made.
		lost bool
		// want is how the first turn fails here.
		want string
	}{
		{name: "its answer was not kept", want: "not kept"},
		{name: "the launch found no way back during the turn", lost: true, want: "lost the connection"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var rig *backendRig
			var turns atomic.Int32
			running := make(chan struct{})
			end := make(chan struct{})
			mayRejoin := make(chan struct{})
			rig = newBackendRig(t, func(ctx context.Context, tt *controltest.Turn) control.Reply {
				if turns.Add(1) > 1 {
					return controltest.Say("made after all")(ctx, tt)
				}
				close(running)
				<-end
				// The launch is away: this is the store's to read.
				tt.Message(controltest.Assistant("kept while away"), nil, nil)
				tt.Commit()
				return control.Reply{Stop: control.StopEndTurn}
			})
			if tc.lost {
				rig.backend.RejoinFn = func(context.Context, control.Bootstrap) (*control.Client, error) {
					return nil, errors.New("the backend is not there")
				}
			} else {
				rig.rejoinAfter(mayRejoin)
			}
			state := rig.open(t, "made-late")
			id := state.Remote.SessionID()
			returned := make(chan turnExit, 1)
			go func() {
				code, err := engine.RunRemoteTurn(context.Background(), rig.config, state, messages.ChatMessage{Role: "user", Content: "go"}, nil, &recordingTurnUI{})
				returned <- turnExit{code, err}
			}()
			<-running
			rig.srv.DropConnections(false)
			endFirst := func() {
				close(end)
				controltest.Wait(t, "the first turn to end", func() bool { return !rig.srv.Running(id) })
			}
			if !tc.lost {
				endFirst()
				// A backend that kept no answer of the turn: the session is as
				// it was left, at rest.
				kept := rig.srv.Get(id)
				rig.srv.Add(&controltest.Session{ID: id, Name: kept.Name, Model: kept.Model, Lines: kept.Lines})
				close(mayRejoin)
			}
			var first turnExit
			select {
			case first = <-returned:
			case <-time.After(10 * time.Second):
				t.Fatal("the first turn never returned")
			}
			if first.code != 1 || first.err == nil || !strings.Contains(first.err.Error(), tc.want) {
				t.Fatalf("first turn = %d, %v, want it to fail with %q", first.code, first.err, tc.want)
			}
			if tc.lost {
				endFirst()
			} else if history, err := state.Session.GetHistory(context.Background()); err != nil || len(history) != 2 {
				// The launch was back at the backend when the turn failed: it
				// knows the session from then, and reads what the turn kept.
				t.Errorf("history after the first turn = %d messages, %v, want the prompt and the line the turn kept", len(history), err)
			}

			ui := &recordingTurnUI{}
			code, err := engine.RunRemoteTurn(context.Background(), rig.config, state, messages.ChatMessage{Role: "user", Content: "again"}, nil, ui)
			if err != nil || code != 0 {
				t.Fatalf("next turn = %d, %v, want it to run in the session the backend made", code, err)
			}
			prompts := rig.srv.Prompts()
			if len(prompts) != 2 || prompts[1].Session.New || prompts[1].Session.ID != id {
				t.Fatalf("next prompt named its session %+v, want it by the id %s", prompts[len(prompts)-1].Session, id)
			}
			if state.Remote.Pending() || !ui.said("made after all") {
				t.Fatalf("pending %v, text = %q, want the session made and its next turn told", state.Remote.Pending(), ui.text.String())
			}
		})
	}
}

// A worker's row of a session at rest is as old as its own last turn of it.
// Where another worker has kept lines since, the launch's turn begins past
// the count that row gives: back from a connection that ended, the launch
// still knows the turn as its own, and tells none of the lines kept before
// the turn began.
func TestBackendTurnReconnectedKnowsItsOwnTurnPastAnOldCount(t *testing.T) {
	var rig *backendRig
	ui := &recordingTurnUI{}
	kept := make(chan struct{})
	rig = newBackendRig(t, func(ctx context.Context, tt *controltest.Turn) control.Reply {
		rig.srv.DropConnections(false)
		tt.Message(controltest.Assistant("kept while away"), nil, nil)
		tt.Commit()
		close(kept)
		for deadline := time.Now().Add(10 * time.Second); !ui.said("kept while away") && time.Now().Before(deadline); {
			time.Sleep(time.Millisecond)
		}
		return control.Reply{Stop: control.StopEndTurn}
	})
	rig.rejoinAfter(kept)
	old := uint64(2)
	rig.srv.Add(&controltest.Session{
		Name:  "handed-back",
		Model: "openai/test-model",
		RowAt: &old,
		Lines: []json.RawMessage{
			json.RawMessage(`{"role":"user","content":"first"}`),
			json.RawMessage(`{"role":"assistant","content":"said by this worker"}`),
			json.RawMessage(`{"role":"user","content":"second"}`),
			json.RawMessage(`{"role":"assistant","content":"said by another worker"}`),
		},
	})
	state := rig.open(t, "handed-back")
	code, err := engine.RunRemoteTurn(context.Background(), rig.config, state, messages.ChatMessage{Role: "user", Content: "go"}, nil, ui)
	if err != nil || code != 0 {
		t.Fatalf("turn = %d, %v, want the launch to follow its own turn to its end", code, err)
	}
	if text := ui.text.String(); text != "kept while away" {
		t.Fatalf("text = %q, want the lines of the launch's own turn and none kept before it", text)
	}
}

// rejoinRunningAfter holds an attach's way back to the worker that runs its
// session, once its connection has ended, until may is closed. The first join
// is the attach finding the turn, and is not held.
func (rig *backendRig) rejoinRunningAfter(may <-chan struct{}) {
	var found atomic.Bool
	rig.backend.JoinSessionFn = func(ctx context.Context, boot control.Bootstrap, id control.ID) (*control.Client, error) {
		if found.Swap(true) {
			select {
			case <-may:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		return control.JoinSession(ctx, boot, id)
	}
}

// An attach tells the turn it found running from where its lines begin, and
// ends with it, by its answer.
func TestBackendTurnAttachFollowsTheTurnItFoundToItsEnd(t *testing.T) {
	running := make(chan struct{})
	end := make(chan struct{})
	rig := newBackendRig(t, func(ctx context.Context, tt *controltest.Turn) control.Reply {
		tt.Message(controltest.Assistant("kept before the attach"), nil, nil)
		tt.Commit()
		close(running)
		<-end
		tt.Text(control.TextAnswer, "said to the attach")
		tt.EndText()
		tt.Message(controltest.Assistant("said to the attach"), nil, nil)
		tt.Commit()
		return control.Reply{Stop: control.StopEndTurn}
	})
	sess := rig.srv.Add(&controltest.Session{
		Name:  "followed",
		Model: "openai/test-model",
		Lines: []json.RawMessage{json.RawMessage(`{"role":"user","content":"before"}`), json.RawMessage(`{"role":"assistant","content":"done before"}`)},
	})
	rig.promptElsewhere(t, sess.ID, "go")
	<-running
	ui := &recordingTurnUI{}
	returned := make(chan error, 1)
	go func() {
		returned <- rig.backend.AttachSession(context.Background(), rig.config, "followed", ui)
	}()
	controltest.Wait(t, "the attach to tell the turn it found", func() bool { return ui.said("kept before the attach") })
	close(end)
	select {
	case err := <-returned:
		if err != nil {
			t.Fatalf("attach = %v, want the turn it found followed to its end", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the attach never heard the end of the turn it found")
	}
	if ui.completion == nil || ui.completion.Reason != messages.StopReasonEndTurn || ui.completion.Err != nil {
		t.Fatalf("completion = %+v, want the turn's own end", ui.completion)
	}
	if text := ui.text.String(); text != "kept before the attachsaid to the attach" {
		t.Fatalf("text = %q, want the turn's lines from where they begin and none kept before it", text)
	}
}

// An attach follows the turn it found running, and only that one. Back from
// a connection that ended, it finds the session running a turn another launch
// asked since: it tells that turn's lines to nobody here, and that turn's
// answer is not the attach's.
func TestBackendTurnAttachReconnectedFollowsOnlyTheTurnItFound(t *testing.T) {
	var rig *backendRig
	var turns atomic.Int32
	foundRunning := make(chan struct{})
	endFound := make(chan struct{})
	laterRunning := make(chan struct{})
	endLater := make(chan struct{})
	mayRejoin := make(chan struct{})
	rig = newBackendRig(t, func(ctx context.Context, tt *controltest.Turn) control.Reply {
		if turns.Add(1) == 1 {
			tt.Message(controltest.Assistant("kept before the attach"), nil, nil)
			tt.Commit()
			close(foundRunning)
			<-endFound
			// The attach is away: this is the store's to read once it is back.
			tt.Message(controltest.Assistant("kept while away"), nil, nil)
			tt.Commit()
			return control.Reply{Stop: control.StopEndTurn}
		}
		tt.Text(control.TextAnswer, "said to another launch")
		tt.EndText()
		tt.Message(controltest.Assistant("said to another launch"), nil, nil)
		tt.Commit()
		close(laterRunning)
		<-endLater
		return control.Reply{Stop: control.StopMaxIterations, ModelCalls: 9}
	})
	rig.rejoinRunningAfter(mayRejoin)
	sess := rig.srv.Add(&controltest.Session{
		Name:  "followed",
		Model: "openai/test-model",
		Lines: []json.RawMessage{json.RawMessage(`{"role":"user","content":"before"}`), json.RawMessage(`{"role":"assistant","content":"done before"}`)},
	})
	rig.promptElsewhere(t, sess.ID, "go")
	<-foundRunning
	ui := &recordingTurnUI{}
	returned := make(chan error, 1)
	go func() {
		returned <- rig.backend.AttachSession(context.Background(), rig.config, "followed", ui)
	}()
	controltest.Wait(t, "the attach to tell the turn it found", func() bool { return ui.said("kept before the attach") })
	rig.srv.DropConnections(false)
	close(endFound)
	controltest.Wait(t, "the turn the attach found to end", func() bool { return !rig.srv.Running(sess.ID) })
	later := rig.promptElsewhere(t, sess.ID, "and then")
	<-laterRunning
	close(mayRejoin)

	// The later turn still runs when the attach is back, and is not the one
	// it found: that one is over, with no answer left of it.
	var err error
	select {
	case err = <-returned:
	case <-time.After(10 * time.Second):
		close(endLater)
		t.Fatalf("the attach followed the turn another launch asked, to its end: attach = %v", <-returned)
	}
	if err == nil || !strings.Contains(err.Error(), "not kept") {
		t.Fatalf("attach = %v, want it to say the answer of the turn it found was not kept", err)
	}
	if ui.completion == nil || ui.completion.Err == nil {
		t.Fatalf("completion = %+v, want the UI told why the turn failed", ui.completion)
	}
	if text := ui.text.String(); text != "kept before the attachkept while away" {
		t.Fatalf("text = %q, want the lines of the turn the attach found and none of the later one's", text)
	}
	if stops := rig.srv.Stops(); len(stops) != 0 {
		t.Fatalf("stops = %+v, want none: an attach stops no turn", stops)
	}
	close(endLater)
	select {
	case a := <-later:
		if a.Err != nil || a.Reply.Stop != control.StopMaxIterations {
			t.Fatalf("the later turn = %+v, %v, want it to end on its own", a.Reply, a.Err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the later turn never ended")
	}
}

// A watch that asks for the root's answer comes after the turn was asked, so
// a root that does not run that turn says it is over. The answer the backend
// kept is the turn's only where the root rests from that turn.
func TestRemoteFollowTakesAnAnswerOnlyOfItsOwnTurn(t *testing.T) {
	at := func(n uint64) *uint64 { return &n }
	running := func(from *uint64) *control.Row { return &control.Row{State: control.StateRunning, From: from} }
	resting := func(from *uint64) *control.Row { return &control.Row{State: control.StateIdle, From: from} }
	reply := &control.Reply{Stop: control.StopEndTurn}
	refused := &control.Refusal{Kind: control.RefusedFailed, Text: "the model is gone"}
	for _, tc := range []struct {
		name                   string
		stopFrom, began, found *uint64
		watched                control.Watched
		// over is whether the turn is over; answered, whether by an answer.
		over, answered bool
	}{
		{name: "its own turn still runs", began: at(4), watched: control.Watched{Row: running(at(4))}},
		{name: "a turn followed from elsewhere still runs", stopFrom: at(7), watched: control.Watched{Row: running(at(7))}},
		{name: "the running turn has not said where it begins", began: at(4), watched: control.Watched{Row: running(nil)}},
		{name: "where the turn began is not known", watched: control.Watched{Row: running(at(9))}},
		{name: "a later turn runs", began: at(4), watched: control.Watched{Row: running(at(9))}, over: true},
		{name: "a later turn runs where one was followed", stopFrom: at(7), watched: control.Watched{Row: running(at(9))}, over: true},
		{name: "the turn an attach found still runs", found: at(7), watched: control.Watched{Row: running(at(7))}},
		{name: "a later turn runs where an attach found one", found: at(7), watched: control.Watched{Row: running(at(9))}, over: true},
		{name: "the session rests from the turn an attach found", found: at(7), watched: control.Watched{Row: resting(at(7)), Reply: reply}, over: true, answered: true},
		{name: "an earlier turn still runs", began: at(4), watched: control.Watched{Row: running(at(2))}, over: true},
		{name: "the session rests from its own turn", began: at(4), watched: control.Watched{Row: resting(at(4)), Reply: reply}, over: true, answered: true},
		{name: "its own turn was refused", began: at(4), watched: control.Watched{Row: resting(at(4)), Refused: refused}, over: true, answered: true},
		{name: "the resting row does not say where its turn began", began: at(4), watched: control.Watched{Row: resting(nil), Reply: reply}, over: true, answered: true},
		{name: "the session rests where the turn's start is not known", watched: control.Watched{Row: resting(at(9)), Reply: reply}, over: true, answered: true},
		{name: "the session rests from a later turn", began: at(4), watched: control.Watched{Row: resting(at(9)), Reply: reply}, over: true},
		{name: "the session rests from an earlier turn", began: at(4), watched: control.Watched{Row: resting(at(2)), Reply: reply}, over: true},
		{name: "the session rests and its answer was not kept", began: at(4), watched: control.Watched{Row: resting(at(4))}, over: true},
		{name: "the backend knows no turn of the session", began: at(4), watched: control.Watched{}, over: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			view := &backend.RemoteTurnView{}
			f := &backend.RemoteFollow{View: view, StopFrom: tc.stopFrom, Began: tc.began, Found: tc.found}
			f.Settle(tc.watched)
			if view.Ended != tc.over || (view.EndReply != nil || view.EndRefused != nil) != tc.answered {
				t.Fatalf("over %v with reply %v, refusal %v; want over %v, answered %v", view.Ended, view.EndReply, view.EndRefused, tc.over, tc.answered)
			}
			if !tc.over {
				return
			}
			_, err := view.EndAnswer()
			if kept := err == nil || view.EndRefused != nil; kept != tc.answered {
				t.Fatalf("endAnswer() = %v, want an answer: %v", err, tc.answered)
			}
		})
	}
}

// The end of a turn names the turn, by where its lines begin. The end of a
// later turn of the root ends the one followed here with no answer; the end
// of an earlier one, told late, says nothing of it.
func TestRemoteFollowTakesAnEndOnlyOfItsOwnTurn(t *testing.T) {
	at := func(n uint64) *uint64 { return &n }
	const root = control.ID("root")
	reply := &control.Reply{Stop: control.StopEndTurn}
	refused := &control.Refusal{Kind: control.RefusedFailed, Text: "the model is gone"}
	for _, tc := range []struct {
		name                   string
		stopFrom, began, found *uint64
		end                    control.End
		over, answered         bool
	}{
		{name: "its own turn", began: at(4), end: control.End{From: at(4), Reply: reply}, over: true, answered: true},
		{name: "a turn followed from elsewhere", stopFrom: at(7), end: control.End{From: at(7), Reply: reply}, over: true, answered: true},
		{name: "its own turn, refused before it kept a line", began: at(4), end: control.End{Refused: refused}, over: true, answered: true},
		{name: "where the turn began is not known", end: control.End{From: at(9), Reply: reply}, over: true, answered: true},
		{name: "a later turn", began: at(4), end: control.End{From: at(9), Reply: reply}, over: true},
		{name: "a later turn where one was followed", stopFrom: at(7), end: control.End{From: at(9), Reply: reply}, over: true},
		{name: "the turn an attach found", found: at(7), end: control.End{From: at(7), Reply: reply}, over: true, answered: true},
		{name: "a later turn where an attach found one", found: at(7), end: control.End{From: at(9), Reply: reply}, over: true},
		{name: "an earlier turn, told late", began: at(4), end: control.End{From: at(2), Reply: reply}},
		{name: "an earlier turn where one was followed", stopFrom: at(7), end: control.End{From: at(4), Reply: reply}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			view := &backend.RemoteTurnView{Root: root}
			f := &backend.RemoteFollow{Id: root, View: view, StopFrom: tc.stopFrom, Began: tc.began, Found: tc.found}
			f.Tell(control.Event{Agent: root, End: &tc.end})
			if view.Ended != tc.over || (view.EndReply != nil || view.EndRefused != nil) != tc.answered {
				t.Fatalf("over %v with reply %v, refusal %v; want over %v, answered %v", view.Ended, view.EndReply, view.EndRefused, tc.over, tc.answered)
			}
		})
	}
}

// A prompt answered as its connection ends has the turn's answer, whichever
// of the two the follower hears of first: the launch does not go back to the
// backend for an answer it was given, which a backend that is gone, or that
// kept none, cannot give it again.
func TestRemoteFollowKeepsTheAnswerOfAPromptWhoseConnectionEnded(t *testing.T) {
	rig := newBackendRig(t, controltest.Say("all done"))
	worker, err := rig.backend.WorkerFor(context.Background(), rig.config.Launch.Model)
	if err != nil {
		t.Fatal(err)
	}
	asked := 0
	for _, tc := range []struct {
		name string
		// late has the answer reach the follower only once it has heard of
		// the connection's end: one the connection read just before it ended
		// may still be on its way.
		late bool
		// rounds is how many turns are run: with the answer and the end both
		// there, which of them the follower hears of first is chance.
		rounds int
	}{
		{name: "both are there when the follower looks", rounds: 24},
		{name: "the end is heard of first", late: true, rounds: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for round := range tc.rounds {
				asked++
				name := fmt.Sprintf("answered-%d", asked)
				state := rig.open(t, name)
				client, err := worker.Conn(context.Background())
				if err != nil {
					t.Fatal(err)
				}
				ui := &recordingTurnUI{}
				view := newTestRemoteTurnView(state, ui, false, false)
				id := state.Remote.SessionID()
				follow := &backend.RemoteFollow{Worker: worker, Client: client, Id: id, View: view, Reach: func(context.Context) (*control.Client, error) {
					return nil, errors.New("the backend is gone")
				}}
				if err := follow.Watch(context.Background(), false); err != nil {
					t.Fatal(err)
				}
				answered := make(chan backend.PromptAnswer, 1)
				go func() {
					reply, err := client.Prompt(context.Background(), control.Prompt{
						Cwd:     worker.Boot.Start.Setup.Dir,
						Model:   rig.config.Launch.Model,
						Session: control.Session{New: true, NewID: id, NewName: name},
						Content: json.RawMessage(`{"role":"user","content":"go"}`),
					})
					answered <- backend.PromptAnswer{Reply: reply, Err: err}
				}()
				controltest.Wait(t, "the prompt's answer", func() bool { return len(answered) == 1 })
				replies := answered
				if tc.late {
					replies = make(chan backend.PromptAnswer, 1)
					// Nothing is left to wake the follower but the end: what the
					// connection brought before it is told then.
					select {
					case <-follow.Sub.Ready():
					default:
					}
				}
				rig.srv.DropConnections(false)
				<-client.Done()

				ran := make(chan backend.PromptAnswer, 1)
				go func() {
					reply, err := follow.Run(context.Background(), replies)
					ran <- backend.PromptAnswer{Reply: reply, Err: err}
				}()
				if tc.late {
					controltest.Wait(t, "the follower to hear of the end", func() bool { return ui.said("all done") })
					replies <- <-answered
				}
				var got backend.PromptAnswer
				select {
				case got = <-ran:
				case <-time.After(10 * time.Second):
					t.Fatalf("round %d: the follower never returned", round)
				}
				follow.Close()
				if got.Err != nil || got.Reply.Stop != control.StopEndTurn {
					t.Fatalf("round %d: run() = stop %q, %v, want the answer the prompt was given", round, got.Reply.Stop, got.Err)
				}
				if text := ui.text.String(); text != "all done" {
					t.Fatalf("round %d: text = %q, want what the connection brought before it ended", round, text)
				}
			}
		})
	}
}

func TestBackendTurnCatchesUpAfterItsConnectionEnds(t *testing.T) {
	var rig *backendRig
	rig = newBackendRig(t, func(ctx context.Context, tt *controltest.Turn) control.Reply {
		tt.Text(control.TextAnswer, "before the drop")
		tt.EndText()
		iter := uint32(0)
		tt.Message(controltest.Assistant("before the drop"), &iter, nil)
		tt.Commit()
		// The daemon drops the connection as one that fell behind, and the
		// turn goes on: what it keeps from here is read from the store.
		rig.srv.DropConnections(true)
		time.Sleep(100 * time.Millisecond)
		tt.Text(control.TextAnswer, "said after")
		tt.EndText()
		tt.Message(controltest.Assistant("said after"), nil, nil)
		tt.Commit()
		time.Sleep(200 * time.Millisecond)
		return control.Reply{Stop: control.StopEndTurn}
	})
	state := rig.open(t, "dropped")
	ui := &recordingTurnUI{}
	code, err := engine.RunRemoteTurn(context.Background(), rig.config, state, messages.ChatMessage{Role: "user", Content: "go"}, nil, ui)
	if err != nil || code != 0 {
		t.Fatalf("turn = %d, %v (notices %v)", code, err, ui.notices)
	}
	if !strings.Contains(ui.text.String(), "before the drop") || !strings.Contains(ui.text.String(), "said after") {
		t.Fatalf("text = %q", ui.text.String())
	}
	if len(ui.notices) == 0 || !strings.Contains(ui.notices[0], "fell behind") {
		t.Fatalf("notices = %v", ui.notices)
	}
}

func TestBackendTurnRefusedAsBusyNamesAttach(t *testing.T) {
	rig := newBackendRig(t, nil)
	rig.srv.Add(&controltest.Session{Name: "busy-one", Running: true})
	state := rig.open(t, "busy-one")
	_, err := engine.RunRemoteTurn(context.Background(), rig.config, state, messages.ChatMessage{Role: "user", Content: "go"}, nil, &recordingTurnUI{})
	if err == nil || !strings.Contains(err.Error(), "--attach busy-one") {
		t.Fatalf("busy prompt = %v", err)
	}
}

func TestBackendConfigFailsClosed(t *testing.T) {
	// Nothing of the user's own: no saved setup, no exported policy.
	t.Setenv("HOME", t.TempDir())
	for _, name := range []string{appconfig.EnvVarSandbox, appconfig.EnvVarBackend, appconfig.EnvVarWorkspace} {
		t.Setenv(name, "")
		os.Unsetenv(name)
	}
	parse := func(args ...string) error {
		cmd := getCommand()
		var got error
		cmd.Action = func(ctx context.Context, c *cli.Command) error {
			got = appconfig.ValidateBackendConfig(c, appconfig.ParseConfig(c))
			return nil
		}
		if err := cmd.Run(context.Background(), normalizeCommandArgs(append([]string{"polly"}, args...))); err != nil {
			return err
		}
		return got
	}
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"--backend", "unix:///tmp/x.sock", "--sandbox", "workspace"}, "polly's sandbox does not reach"},
		{[]string{"--backend", "unix:///tmp/x.sock", "--writepath", "/tmp"}, "polly's sandbox does not reach"},
		{[]string{"--backend", "unix:///tmp/x.sock", "--confirm"}, "--confirm"},
		{[]string{"--backend", "unix:///tmp/x.sock", "--topp", "0.9", "--topk", "40"}, "--topp, --topk"},
		{[]string{"--backend", "unix:///tmp/x.sock", "--minp", "0.05", "--presencepenalty", "1"}, "--minp, --presencepenalty"},
		{[]string{"--backend", "unix:///tmp/x.sock", "--delete", "x"}, "--delete"},
		{[]string{"--backend", "unix:///tmp/x.sock", "-m", "gemini/flash"}, "not served by the control backend"},
		{[]string{"--backend", "ssh://box/sock"}, "not supported"},
		{[]string{"--workspace", "ssh:box"}, "pass --backend"},
		{[]string{"--attach"}, "pass --backend"},
		{[]string{"--backend", "unix:///tmp/x.sock", "--attach", "--stop", "x"}, "one or the other"},
	} {
		err := parse(tc.args...)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%v: %v, want %q", tc.args, err, tc.want)
		}
	}
	for _, ok := range [][]string{
		{"--backend", "unix:///tmp/x.sock", "-m", "anthropic/claude-opus-5"},
		{"--backend", "unix:///tmp/x.sock", "--list"},
		{"--backend", "exec://sh", "--attach"},
		{"--backend", "unix:///tmp/x.sock", "--stop", "kept-one"},
	} {
		if err := parse(ok...); err != nil {
			t.Errorf("%v: %v", ok, err)
		}
	}
}

func TestBackendSessionRefusesInProcessCommands(t *testing.T) {
	rig := newBackendRig(t, nil)
	state := rig.open(t, "commands")
	var out bytes.Buffer
	ctx := tui.NewWriterReplCommandContext(nil, state, &out)
	for _, line := range []string{"/compact", "/sandbox", "/rename x", "/clear", "/spawn look"} {
		out.Reset()
		handled, _, err := tui.DefaultReplCommands.Dispatch(line, ctx)
		if !handled || err != nil || !strings.Contains(out.String(), "not available on a --backend session") {
			t.Fatalf("%s: handled %v, err %v, out %q", line, handled, err, out.String())
		}
	}
}

// The headless TUI paints on process-wide screen state, so it runs in a
// process of its own: this test runs itself again as that process.
const backendTUIChildVar = "POLLY_TEST_BACKEND_TUI_CHILD"

func TestBackendHeadlessTUIRunsATurnAndListsSessions(t *testing.T) {
	if os.Getenv(backendTUIChildVar) != "1" {
		cmd := exec.Command(os.Args[0], "-test.run=^TestBackendHeadlessTUIRunsATurnAndListsSessions$", "-test.count=1")
		cmd.Env = append(os.Environ(), backendTUIChildVar+"=1")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("the headless TUI run failed: %v\n%s", err, out)
		}
		return
	}
	rig := newBackendRig(t, controltest.Say("all is well here"))
	rig.srv.Add(&controltest.Session{Name: "older-one", Model: "openai/test-model", LastUsed: time.Now().Add(-time.Hour), Lines: []json.RawMessage{json.RawMessage(`{"role":"user","content":"long ago"}`)}})
	rig.opener.FollowRunning = true
	scriptPath := filepath.Join(t.TempDir(), "script.txt")
	if err := os.WriteFile(scriptPath, []byte(":ready 20\nhow is it\n:wait \"all is well here\" 20\n/compact\n:wait \"not available\" 10\n/sessions\n:wait \"older-one\" 10\n:key esc\n:quit\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	script, err := tui.LoadHeadlessRun(scriptPath, 100, 30, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	state := rig.open(t, "tui-one")
	opener := &engine.SessionOpener{Prepare: rig.opener.Prepare, Open: rig.opener.Open, NewName: func(ctx context.Context) (string, error) {
		return engine.GenerateSessionName(ctx, rig.backend.Store())
	}}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if err := tui.RunManagedREPL(ctx, rig.config, tui.OpenResult{Name: "tui-one", Store: rig.backend.Store(), State: state}, opener, script); err != nil {
		t.Fatal(err)
	}
	if len(rig.srv.Prompts()) != 1 {
		t.Fatalf("prompts = %d", len(rig.srv.Prompts()))
	}
}

func TestBackendTurnTellsLinesItMissedWhileAway(t *testing.T) {
	var rig *backendRig
	ui := &recordingTurnUI{}
	kept := make(chan struct{})
	rig = newBackendRig(t, func(ctx context.Context, tt *controltest.Turn) control.Reply {
		// The connection is gone before these are told: they are the
		// store's to read once the launch is back.
		rig.srv.DropConnections(false)
		iter := uint32(0)
		tt.Message(controltest.Assistant("kept while away"), &iter, nil)
		tt.Commit()
		close(kept)
		// The turn goes on until the launch has told what it missed.
		for deadline := time.Now().Add(10 * time.Second); !ui.said("kept while away") && time.Now().Before(deadline); {
			time.Sleep(time.Millisecond)
		}
		return control.Reply{Stop: control.StopEndTurn}
	})
	// The launch is back only once the line is kept. Back sooner, it would
	// be told the line as it is made, and a line told whole draws no text: a
	// backend streams a reply's text ahead of its line, which this script
	// does not.
	rig.rejoinAfter(kept)
	state := rig.open(t, "away")
	code, err := engine.RunRemoteTurn(context.Background(), rig.config, state, messages.ChatMessage{Role: "user", Content: "go"}, nil, ui)
	if err != nil || code != 0 {
		t.Fatalf("turn = %d, %v", code, err)
	}
	if !strings.Contains(ui.text.String(), "kept while away") {
		t.Fatalf("text = %q, notices %v", ui.text.String(), ui.notices)
	}
}

type hookTurnUI struct {
	recordingTurnUI
	onText func(string)
}

func (u *hookTurnUI) AppendAssistantText(content string) {
	u.recordingTurnUI.AppendAssistantText(content)
	if u.onText != nil {
		u.onText(content)
	}
}

func TestRemoteFollowRecoveryPreservesExactCommittedCount(t *testing.T) {
	rig := newBackendRig(t, nil)
	appendLine := func(sess *controltest.Session, line control.Line) {
		raw, err := json.Marshal(line)
		if err != nil {
			t.Fatal(err)
		}
		sess.Lines = append(sess.Lines, raw)
	}
	sess := rig.srv.Add(&controltest.Session{
		Name:  "recover-committed",
		Model: "openai/test-model",
		Lines: []json.RawMessage{json.RawMessage(`{"role":"user","content":"go"}`)},
	})
	appendLine(sess, controltest.Assistant("first "))
	appendLine(sess, controltest.Assistant("second "))

	state := rig.open(t, "recover-committed")
	worker, err := rig.backend.WorkerFor(context.Background(), rig.config.Launch.Model)
	if err != nil {
		t.Fatal(err)
	}
	client, err := worker.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	ui := &recordingTurnUI{}
	view := newTestRemoteTurnView(state, ui, false, false)
	view.Committed = 1 // user prompt already committed
	follow := &backend.RemoteFollow{
		Worker: worker,
		Client: client,
		Id:     sess.ID,
		View:   view,
		Reach:  func(ctx context.Context) (*control.Client, error) { return worker.Conn(ctx) },
	}
	defer follow.Close()

	if err := follow.RecoverBehind(context.Background()); err != nil {
		t.Fatalf("first recoverBehind: %v", err)
	}
	if view.Committed != 3 {
		t.Fatalf("committed after first recoverBehind = %d, want 3", view.Committed)
	}
	if got := ui.text.String(); got != "first second " {
		t.Fatalf("text after first recoverBehind = %q, want %q", got, "first second ")
	}

	// Subsequent recovery must fetch from line 3, not skip past double-counted lines.
	appendLine(sess, controltest.Assistant("third "))
	if err := follow.RecoverBehind(context.Background()); err != nil {
		t.Fatalf("second recoverBehind: %v", err)
	}
	if view.Committed != 4 {
		t.Fatalf("committed after second recoverBehind = %d, want 4", view.Committed)
	}
	if got := ui.text.String(); got != "first second third " {
		t.Fatalf("text after second recoverBehind = %q, want %q", got, "first second third ")
	}

	// rejoin must also preserve exact committed line count across consecutive rejoins.
	appendLine(sess, controltest.Assistant("fourth "))
	if err := follow.Rejoin(context.Background()); err != nil {
		t.Fatalf("first rejoin: %v", err)
	}
	if view.Committed != 5 {
		t.Fatalf("committed after first rejoin = %d, want 5", view.Committed)
	}
	appendLine(sess, controltest.Assistant("fifth"))
	if err := follow.Rejoin(context.Background()); err != nil {
		t.Fatalf("second rejoin: %v", err)
	}
	if view.Committed != 6 {
		t.Fatalf("committed after second rejoin = %d, want 6", view.Committed)
	}
	if got := ui.text.String(); got != "first second third fourth fifth" {
		t.Fatalf("text after second rejoin = %q, want %q", got, "first second third fourth fifth")
	}
}

func TestRemoteFollowRecoversSubscriptionOverflowWhenReplyWins(t *testing.T) {
	call := control.LineToolCall{ID: "call_1", Name: "bash", Arguments: `{"command":"echo ok"}`}
	rig := newBackendRig(t, func(ctx context.Context, tt *controltest.Turn) control.Reply {
		for range 9000 {
			tt.Text(control.TextAnswer, ".")
		}
		tt.EndText()
		iter := uint32(0)
		tt.Message(controltest.Assistant("before tool ", call), &iter, nil)
		tt.Message(controltest.ToolResult(call, "tool-out", true), nil, nil)
		iter = 1
		tt.Message(controltest.Assistant("final answer"), &iter, nil)
		tt.Commit()
		return control.Reply{Stop: control.StopEndTurn}
	})

	state := rig.open(t, "overflow-reply-wins")
	worker, err := rig.backend.WorkerFor(context.Background(), rig.config.Launch.Model)
	if err != nil {
		t.Fatal(err)
	}
	client, err := worker.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	ui := &recordingTurnUI{}
	view := newTestRemoteTurnView(state, ui, false, false)
	id := state.Remote.SessionID()
	follow := &backend.RemoteFollow{Worker: worker, Client: client, Id: id, View: view}
	if err := follow.Watch(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	defer follow.Close()

	replies := make(chan backend.PromptAnswer, 1)
	go func() {
		reply, err := client.Prompt(context.Background(), control.Prompt{
			Cwd:     worker.Boot.Start.Setup.Dir,
			Model:   rig.config.Launch.Model,
			Session: control.Session{New: true, NewID: id, NewName: "overflow-reply-wins"},
			Content: json.RawMessage(`{"role":"user","content":"go"}`),
		})
		replies <- backend.PromptAnswer{Reply: reply, Err: err}
	}()

	// Wait until both the subscription has overflowed AND the prompt reply is buffered.
	controltest.Wait(t, "subscription overflow and prompt reply", func() bool {
		return errors.Is(follow.Sub.Err(), control.ErrSubscriptionBehind) && len(replies) == 1
	})
	// Consume the single buffered Ready signal so case a := <-replies deterministically wins.
	select {
	case <-follow.Sub.Ready():
	default:
	}

	start := time.Now()
	reply, err := follow.Run(context.Background(), replies)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("follow.run() error = %v", err)
	}
	if reply.Stop != control.StopEndTurn {
		t.Fatalf("reply.Stop = %q, want %q", reply.Stop, control.StopEndTurn)
	}
	if elapsed >= time.Second {
		t.Fatalf("follow.run() stalled for %v on overflowed subscription after reply arrived", elapsed)
	}
	if got := ui.text.String(); !strings.Contains(got, "final answer") {
		t.Fatalf("recovered text = %q, want it to contain %q", got, "final answer")
	}
	if view.LastAnswer != "final answer" {
		t.Fatalf("view.lastAnswer = %q, want %q", view.LastAnswer, "final answer")
	}
	if len(ui.ends) != 1 || ui.ends[0] != "bash:ok:tool-out" {
		t.Fatalf("recovered tool ends = %v, want [bash:ok:tool-out]", ui.ends)
	}
	if want := uint64(rig.srv.Lines(id)); view.Committed != want {
		t.Fatalf("view.committed = %d, want exact server line count %d", view.Committed, want)
	}
	if len(ui.notices) == 0 || !strings.Contains(ui.notices[0], "fell behind") {
		t.Fatalf("notices = %v, want fell-behind notice", ui.notices)
	}
}

func TestRemoteFollowRecoversSubscriptionOverflowDuringInnerDrain(t *testing.T) {
	call := control.LineToolCall{ID: "call_inner", Name: "bash", Arguments: `{"command":"echo inner"}`}
	firstDeltaReceived := make(chan struct{})
	releaseInnerDrain := make(chan struct{})
	turnStarted := make(chan struct{})
	triggerFlood := make(chan struct{})

	rig := newBackendRig(t, func(ctx context.Context, tt *controltest.Turn) control.Reply {
		close(turnStarted)
		<-triggerFlood
		// Send one delta so follow.run's inner drain loop wakes and blocks in onText,
		// then flood past maxSubscriptionQueue while drain is paused.
		tt.Text(control.TextAnswer, "kick")
		<-firstDeltaReceived
		for range 9000 {
			tt.Text(control.TextAnswer, ".")
		}
		tt.EndText()
		iter := uint32(0)
		tt.Message(controltest.Assistant("inner tool ", call), &iter, nil)
		tt.Message(controltest.ToolResult(call, "inner-out", true), nil, nil)
		iter = 1
		tt.Message(controltest.Assistant("inner recovered answer"), &iter, nil)
		tt.Commit()
		return control.Reply{Stop: control.StopEndTurn}
	})

	state := rig.open(t, "overflow-inner-drain")
	worker, err := rig.backend.WorkerFor(context.Background(), rig.config.Launch.Model)
	if err != nil {
		t.Fatal(err)
	}
	client, err := worker.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	var once sync.Once
	ui := &hookTurnUI{
		onText: func(chunk string) {
			if chunk == "kick" {
				once.Do(func() {
					close(firstDeltaReceived)
					<-releaseInnerDrain
				})
			}
		},
	}
	view := newTestRemoteTurnView(state, ui, false, false)
	id := state.Remote.SessionID()
	follow := &backend.RemoteFollow{Worker: worker, Client: client, Id: id, View: view}
	if err := follow.Watch(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	defer follow.Close()

	promptDone := make(chan backend.PromptAnswer, 1)
	go func() {
		reply, err := client.Prompt(context.Background(), control.Prompt{
			Cwd:     worker.Boot.Start.Setup.Dir,
			Model:   rig.config.Launch.Model,
			Session: control.Session{New: true, NewID: id, NewName: "overflow-inner-drain"},
			Content: json.RawMessage(`{"role":"user","content":"go"}`),
		})
		promptDone <- backend.PromptAnswer{Reply: reply, Err: err}
	}()
	<-turnStarted

	// Pre-deliver the reply so follow.run enters the inner for !f.view.ended drain loop
	// before the subscription overflows.
	replies := make(chan backend.PromptAnswer, 1)
	replies <- backend.PromptAnswer{Reply: control.Reply{Stop: control.StopEndTurn}}

	type runResult struct {
		reply control.Reply
		err   error
	}
	runDone := make(chan runResult, 1)
	go func() {
		reply, err := follow.Run(context.Background(), replies)
		runDone <- runResult{reply, err}
	}()

	// Wait briefly until follow.run has consumed replies and entered the inner drain loop.
	controltest.Wait(t, "follow.run consumes replies", func() bool { return len(replies) == 0 })
	close(triggerFlood)

	// Wait until the turn finished committing and overflowed the subscription while
	// follow.run is paused inside the inner drain loop.
	<-promptDone
	controltest.Wait(t, "inner drain subscription overflow", func() bool {
		return errors.Is(follow.Sub.Err(), control.ErrSubscriptionBehind)
	})

	start := time.Now()
	close(releaseInnerDrain)

	var res runResult
	select {
	case res = <-runDone:
	case <-time.After(3 * time.Second):
		t.Fatal("follow.run did not complete after inner drain overflow")
	}
	elapsed := time.Since(start)
	if res.err != nil {
		t.Fatalf("follow.run() error = %v", res.err)
	}
	if elapsed >= time.Second {
		t.Fatalf("follow.run() stalled for %v during inner drain overflow recovery", elapsed)
	}
	if got := ui.text.String(); !strings.Contains(got, "inner recovered answer") {
		t.Fatalf("recovered text = %q, want %q", got, "inner recovered answer")
	}
	if len(ui.ends) != 1 || ui.ends[0] != "bash:ok:inner-out" {
		t.Fatalf("recovered tool ends = %v, want [bash:ok:inner-out]", ui.ends)
	}
}

// A child's text told twice counts once, as the root's does.
func TestRemoteChildrenCountReplayedDeltasOnce(t *testing.T) {
	c := backend.NewRemoteChildren()
	child := control.ID("child-1")
	for _, step := range []struct {
		delta control.Delta
		want  string
	}{
		{control.Delta{Kind: control.TextAnswer, At: 0, Text: "hello"}, "hello"},
		{control.Delta{Kind: control.TextAnswer, At: 3, Text: "lo wor"}, " wor"},
		{control.Delta{Kind: control.TextAnswer, At: 0, Text: "hel"}, ""},
		{control.Delta{Kind: control.TextReasoning, At: 0, Text: "hm"}, "hm"},
		{control.Delta{Last: true}, ""},
		{control.Delta{Kind: control.TextAnswer, At: 0, Text: "next"}, "next"},
	} {
		if got := c.Fresh(child, step.delta); got != step.want {
			t.Fatalf("fresh(%+v) = %q, want %q", step.delta, got, step.want)
		}
	}
}

type aggregateTurnUIRecorder struct {
	recordingTurnUI
	agg *turnfmt.Aggregate
}

func (u *aggregateTurnUIRecorder) SetTurnAggregate(agg *turnfmt.Aggregate) { u.agg = agg }

// An agent whose events this view never saw, as after attaching late or a
// dropped connection, is still in the turn's own record of what its agents
// used: the totals take it from there.
func TestBackendTurnTotalsCountAgentsItsEventsMissed(t *testing.T) {
	rig := newBackendRig(t, func(ctx context.Context, tt *controltest.Turn) control.Reply {
		tt.Text(control.TextAnswer, "done")
		tt.EndText()
		iter := uint32(0)
		tt.Message(controltest.Assistant("done"), &iter, &control.LineUsage{InputTokens: 1000, OutputTokens: 25, TokensReported: true})
		tt.Commit()
		return control.Reply{Stop: control.StopEndTurn, Usage: control.Spent{InputTokens: 1000, OutputTokens: 25}, ModelCalls: 1,
			Agents: control.AgentsSpent{Spawned: 1, InputTokens: 700, OutputTokens: 60}}
	})
	state := rig.open(t, "unseen-agent")
	ui := &aggregateTurnUIRecorder{}
	if code, err := engine.RunRemoteTurn(context.Background(), rig.config, state, messages.ChatMessage{Role: "user", Content: "delegate"}, nil, ui); err != nil || code != 0 {
		t.Fatalf("turn = %d, %v", code, err)
	}
	if ui.agg == nil {
		t.Fatal("the turn bound no aggregate")
	}
	if snap := ui.agg.Snapshot(); snap.In != 1700 || snap.Out != 85 {
		t.Fatalf("totals = %d in, %d out; want 1700 and 85 with the agent's 700 and 60", snap.In, snap.Out)
	}
}

// A sampling control is a flag the backend refuses, and a default it does
// not apply: neither the environment nor /set leaves a value in a backend
// session's settings that its turns would not carry.
func TestBackendSessionsCarryNoSampling(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	for _, name := range []string{appconfig.EnvVarSandbox, appconfig.EnvVarBackend, appconfig.EnvVarWorkspace} {
		t.Setenv(name, "")
		os.Unsetenv(name)
	}
	t.Setenv("POLLYTOOL_TOPP", "0.9")
	t.Setenv("POLLYTOOL_TOPK", "40")
	launch := func(args ...string) llm.Sampling {
		cmd := getCommand()
		var got llm.Sampling
		cmd.Action = func(ctx context.Context, c *cli.Command) error {
			config := appconfig.ParseConfig(c)
			if err := appconfig.ValidateBackendConfig(c, config); err != nil {
				return err
			}
			got = config.Launch.Sampling
			return nil
		}
		if err := cmd.Run(context.Background(), normalizeCommandArgs(append([]string{"polly"}, args...))); err != nil {
			t.Fatalf("%v: %v", args, err)
		}
		return got
	}
	if got, want := launch(), (llm.Sampling{TopP: 0.9, TopK: 40}); got != want {
		t.Fatalf("in-process launch: sampling %+v, want the defaults %+v", got, want)
	}
	if got := launch("--backend", "unix:///tmp/x.sock"); !got.IsZero() {
		t.Fatalf("backend launch: sampling %+v, want none", got)
	}

	remote := tui.NewWriterReplCommandContext(nil, &engine.ConversationState{Remote: &backend.RemoteSession{}}, io.Discard)
	for _, key := range []string{"topp", "topk", "minp", "presencepenalty"} {
		draft := appconfig.Settings{}
		if err := tui.ParseReplSetting(remote, &draft, key, "1"); err == nil || !strings.Contains(err.Error(), key+" is not supported with --backend") {
			t.Fatalf("/set %s 1 on a backend session = %v", key, err)
		}
		for _, clear := range []string{"default", "0"} {
			if err := tui.ParseReplSetting(remote, &draft, key, clear); err != nil {
				t.Fatalf("/set %s %s on a backend session: %v", key, clear, err)
			}
		}
		if err := tui.ParseReplSetting(tui.NewWriterReplCommandContext(nil, &engine.ConversationState{}, io.Discard), &draft, key, "1"); err != nil {
			t.Fatalf("/set %s 1 in process: %v", key, err)
		}
	}
}

type recordingToolEndUI struct {
	*lineui.LineTurnUI
	ended []struct {
		id  string
		err error
	}
	started []string
}

func (u *recordingToolEndUI) AppendToolStart(calls []messages.ChatMessageToolCall) {
	for _, c := range calls {
		u.started = append(u.started, c.ID)
	}
}

func (u *recordingToolEndUI) AppendToolEnd(call messages.ChatMessageToolCall, _ string, _ time.Duration, err error) {
	u.ended = append(u.ended, struct {
		id  string
		err error
	}{id: call.ID, err: err})
}

func TestRemoteTurnViewFinishMarksFailedAndCanceledUnfinishedToolsInOrder(t *testing.T) {
	rec := &recordingToolEndUI{LineTurnUI: &lineui.LineTurnUI{Config: &appconfig.Config{}, Writer: io.Discard, ErrWriter: io.Discard}}
	state := &engine.ConversationState{}
	v := newTestRemoteTurnView(state, rec, false, false)

	v.Tool(control.ToolEvent{State: "start", ID: "t1", Name: "bash"})
	v.Tool(control.ToolEvent{State: "start", ID: "t2", Name: "read_file"})
	v.Tool(control.ToolEvent{State: "end", ID: "t1", Failed: true})

	code, err := v.Finish(context.Background(), &appconfig.Config{}, nil, control.Reply{Stop: control.StopCancelled}, func(messages.StopReason, error) {}, "openai/gpt-5.4", time.Now())
	if code != 130 || err == nil {
		t.Fatalf("finish = (%d, %v), want (130, non-nil)", code, err)
	}
	if len(rec.ended) != 2 {
		t.Fatalf("ended = %+v, want 2 tool ends", rec.ended)
	}
	if rec.ended[0].id != "t1" || rec.ended[1].id != "t2" {
		t.Fatalf("ended order = [%s, %s], want [t1, t2]", rec.ended[0].id, rec.ended[1].id)
	}
	if rec.ended[0].err == nil || rec.ended[1].err == nil {
		t.Fatalf("unfinished failed/canceled tools got nil error: %+v", rec.ended)
	}
}

func TestRemoteTurnViewCatchUpLinksSpawnAgentChildren(t *testing.T) {
	rec := &recordingToolEndUI{LineTurnUI: &lineui.LineTurnUI{Config: &appconfig.Config{}, Writer: io.Discard, ErrWriter: io.Discard}}
	state := &engine.ConversationState{}
	v := newTestRemoteTurnView(state, rec, false, false)

	raw, err := json.Marshal(control.Line{
		Role:      messages.MessageRoleAssistant,
		ToolCalls: []control.LineToolCall{{ID: "call-spawn-1", Name: "spawn_agent", Arguments: `{"prompt":"work"}`}},
	})
	if err != nil {
		t.Fatal(err)
	}
	v.CatchUp(0, []json.RawMessage{raw})

	if v.ToolCalls != 1 || v.LastTool != "spawn_agent" {
		t.Fatalf("catchUp toolCalls=%d lastTool=%q, want 1 / spawn_agent", v.ToolCalls, v.LastTool)
	}
	if len(v.Children.Calls) != 1 || v.Children.Calls[0].ID != "call-spawn-1" {
		t.Fatalf("catchUp did not link spawn_agent call in v.children: %+v", v.Children.Calls)
	}
}

func TestRemoteFollowRejoinHonorsDetachCancel(t *testing.T) {
	rec := &recordingToolEndUI{LineTurnUI: &lineui.LineTurnUI{Config: &appconfig.Config{}, Writer: io.Discard, ErrWriter: io.Discard}}
	v := newTestRemoteTurnView(&engine.ConversationState{}, rec, false, false)
	ctx, cancel := context.WithCancel(context.Background())
	reached := make(chan struct{})
	f := &backend.RemoteFollow{
		Id:     "agent-detach",
		View:   v,
		Detach: true,
		Reach: func(rctx context.Context) (*control.Client, error) {
			select {
			case <-reached:
			default:
				close(reached)
			}
			<-rctx.Done()
			return nil, rctx.Err()
		},
	}

	errCh := make(chan error, 1)
	go func() {
		errCh <- f.Rejoin(ctx)
	}()
	<-reached
	cancel()
	select {
	case err := <-errCh:
		if !errors.Is(err, backend.ErrDetached) {
			t.Fatalf("rejoin after detach cancel = %v, want errDetached", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("rejoin blocked after detach cancel")
	}
}

func TestRemoteTurnViewUsesSettingsSnapshot(t *testing.T) {
	rec := &recordingToolEndUI{LineTurnUI: &lineui.LineTurnUI{Config: &appconfig.Config{}, Writer: io.Discard, ErrWriter: io.Discard}}
	state := &engine.ConversationState{Settings: appconfig.Settings{MaxHistoryTokens: 4096}}
	v := newTestRemoteTurnView(state, rec, false, false)

	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := range 100 {
			state.Settings.MaxHistoryTokens = 1000 + i
		}
	}()
	for range 100 {
		if b := v.BudgetDetails(); b.Input != 4096 {
			t.Fatalf("budget.Input = %d, want snapshot 4096", b.Input)
		}
	}
	<-done
}
