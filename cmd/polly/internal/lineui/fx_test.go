package lineui

import (
	"bytes"
	"errors"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/appconfig"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/turnui"
	"strings"
	"testing"
	"time"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/turnfmt"
	"github.com/alexschlessinger/pollytool/llm"
	"github.com/alexschlessinger/pollytool/messages"
)

func TestLineTerminalFXEmitsAndClearsTitleProgressAndRexStatus(t *testing.T) {
	var buf bytes.Buffer
	env := mapGetenv(map[string]string{
		"TERM_PROGRAM": "ghostty",
		"REX_SESSION":  "sess-1",
	})
	fx := newLineTerminalFX(&buf, env)
	a := &LineActivity{
		Started: time.Now().Add(-3 * time.Second),
		State:   turnfmt.StateThinking,
		model:   "openai/gpt-5.4",
		Launches: []*LineAgentProgress{
			{memberID: "audit-1", Label: "audit", Active: true, liveDetail: "running read_file"},
		},
	}

	fx.sync(a, false, "")
	got := buf.String()
	for _, want := range []string{
		"\x1b[22;0t",
		"\x1b]0;polly · gpt-5.4 — thinking · 3s\x1b\\",
		"\x1b]9;4;3;0\x1b\\",
		"\x1b]7501;state=working:app=polly:",
		"id=worker/audit-1:",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("missing %q in %q", want, got)
		}
	}

	// Prompting switches root OSC 7501 to blocked/permission and updates title.
	buf.Reset()
	fx.sync(a, true, "Approve bash go test")
	got = buf.String()
	if !strings.Contains(got, "\x1b]0;polly · gpt-5.4 — approval needed\x1b\\") ||
		!strings.Contains(got, "state=blocked:kind=permission:app=polly:") {
		t.Fatalf("blocked prompt FX = %q", got)
	}
	if strings.Contains(got, "\x1b[22;0t") {
		t.Fatalf("title stack pushed twice: %q", got)
	}

	// Settling a worker emits a targeted OSC 7501 clear for that child.
	buf.Reset()
	a.Launches[0].Active = false
	fx.sync(a, false, "")
	if got := buf.String(); !strings.Contains(got, "\x1b]7501;state=clear:id=worker/audit-1\x1b\\") {
		t.Fatalf("settled worker not cleared: %q", got)
	}

	// Shutdown clears progress, OSC 7501, and pops the title stack idempotently.
	buf.Reset()
	fx.shutdown()
	got = buf.String()
	for _, want := range []string{"\x1b]9;4;0\x1b\\", "\x1b]7501;state=clear\x1b\\", "\x1b[23;0t"} {
		if !strings.Contains(got, want) {
			t.Fatalf("shutdown missing %q in %q", want, got)
		}
	}
	buf.Reset()
	fx.shutdown()
	if buf.Len() != 0 {
		t.Fatalf("second shutdown emitted %q", buf.String())
	}
}

func TestLineTerminalFXRespectsTerminalGatingAndQuiet(t *testing.T) {
	var buf bytes.Buffer
	fx := newLineTerminalFX(&buf, mapGetenv(map[string]string{"TERM_PROGRAM": "iTerm.app"}))
	a := &LineActivity{Started: time.Now(), State: turnfmt.StateWaiting}
	fx.sync(a, false, "")
	fx.shutdown()
	got := buf.String()
	if strings.Contains(got, "\x1b]9;4;") || strings.Contains(got, "\x1b]7501;") {
		t.Fatalf("unsupported OSC leaked on iTerm: %q", got)
	}
	if !strings.Contains(got, "\x1b[22;0t") || !strings.Contains(got, "\x1b[23;0t") {
		t.Fatalf("title stack missing: %q", got)
	}

	// Quiet one-shot runs must emit no FX at all.
	t.Setenv("TERM", "xterm-256color")
	t.Setenv("REX_SESSION", "sess-1")
	t.Setenv("TERM_PROGRAM", "ghostty")
	var out, errBuf bytes.Buffer
	ui := NewLineTurnUIWithCapabilities(&appconfig.Config{Quiet: true}, nil, turnui.OutputCapabilities{Columns: 80})
	ui.Writer, ui.ErrWriter = &out, &errBuf
	ui.StderrTTY = true
	ui.Start()
	ui.ShowThinking("private")
	ui.Stop()
	if errBuf.Len() != 0 {
		t.Fatalf("quiet one-shot emitted FX: %q", errBuf.String())
	}
}

func TestTurnAggregateThroughputExcludesToolsAndSumsParallelAgents(t *testing.T) {
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	agg := &turnfmt.Aggregate{Now: func() time.Time { return now }}

	// Parent streams 200 output tokens over 2s -> 100 tok/s.
	agg.ParentGeneratingStart()
	now = now.Add(2 * time.Second)
	agg.SetParent(1000, 200, 200, false, false, turnfmt.Cost{USD: 0.02, Known: true})
	agg.ParentGeneratingPause()

	snap := agg.Snapshot()
	if !snap.Throughput.Known || snap.Throughput.TokensPerSec < 99 || snap.Throughput.TokensPerSec > 101 {
		t.Fatalf("parent throughput = %+v, want ~100 tok/s", snap.Throughput)
	}

	// 20s spent running tools must NOT depress active generation tok/s.
	now = now.Add(20 * time.Second)
	snap = agg.Snapshot()
	if snap.Throughput.TokensPerSec < 99 || snap.Throughput.TokensPerSec > 101 {
		t.Fatalf("tool wait depressed tok/s: %+v", snap.Throughput)
	}

	// Two parallel workers stream 300 tokens each over the same 2s window ->
	// total output = 800 over 4s active wall-clock = 200 tok/s.
	agg.MemberBeginAttempt("w1")
	agg.MemberBeginAttempt("w2")
	agg.MemberStreamed("w1", strings.Repeat("a", 40))
	agg.MemberStreamed("w2", strings.Repeat("b", 40))
	now = now.Add(2 * time.Second)
	agg.MemberIteration("w1", 500, 300, turnfmt.Cost{USD: 0.03, Known: true})
	agg.MemberIteration("w2", 600, 300, turnfmt.Cost{USD: 0.04, Known: true})

	// Compaction adds tokens and cost without skewing generation tok/s.
	agg.MemberCompaction("w1", 400, 100, turnfmt.Cost{USD: 0.01, Known: true})
	agg.Finish()

	snap = agg.Snapshot()
	if snap.In != 2500 || snap.Out != 900 {
		t.Fatalf("total tokens = %d in / %d out, want 2500 / 900", snap.In, snap.Out)
	}
	if !snap.Cost.Known || snap.Cost.USD < 0.099 || snap.Cost.USD > 0.101 {
		t.Fatalf("total cost = %+v, want $0.10", snap.Cost)
	}
	if !snap.Throughput.Known || snap.Throughput.TokensPerSec < 199 || snap.Throughput.TokensPerSec > 201 {
		t.Fatalf("aggregate throughput = %+v, want ~200 tok/s", snap.Throughput)
	}
}

func TestTurnAggregateLiveMemberStreamingAndRetryPause(t *testing.T) {
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	agg := &turnfmt.Aggregate{Now: func() time.Time { return now }}
	agg.MemberBeginAttempt("w1")
	agg.MemberStreamed("w1", strings.Repeat("hello ", 40))
	agg.MemberProgress("w1", llm.UsageUpdate{InputTokens: 800, OutputTokens: 60}, turnfmt.Cost{USD: 0.01, Known: true, Estimated: true})
	now = now.Add(time.Second)

	snap := agg.Snapshot()
	if snap.In != 800 || snap.Out < 60 || !snap.Cost.Known || !snap.Throughput.Known {
		t.Fatalf("live member snapshot = %+v", snap)
	}
	agg.MemberPauseGen("w1")
	before := snap.Throughput.TokensPerSec
	now = now.Add(10 * time.Second)
	after := agg.Snapshot().Throughput.TokensPerSec
	if after != before {
		t.Fatalf("retry pause changed tok/s: %v -> %v", before, after)
	}
	if in, out := agg.MemberTokens("w1"); in != 800 || out < 60 {
		t.Fatalf("memberTokens = %d/%d", in, out)
	}
}

func TestLineOneShotSplitCalmLineAndSettledTrailer(t *testing.T) {
	t.Run("split left/right anchors metadata and keeps dim settled trailer", func(t *testing.T) {
		t.Setenv("TERM", "xterm-256color")
		t.Setenv("NO_COLOR", "")
		ui := NewLineTurnUIWithCapabilities(&appconfig.Config{}, nil, turnui.OutputCapabilities{Columns: 100})
		var out, status bytes.Buffer
		ui.Writer, ui.ErrWriter = &out, &status
		ui.StderrTTY = true
		ui.SettledOutput = true
		ui.Size = func(bool) (int, int) { return 100, 24 }
		ui.SetTurnModel("openai/gpt-5.4", "Fast")

		now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
		agg := &turnfmt.Aggregate{Now: func() time.Time { return now }}
		agg.ParentGeneratingStart()
		now = now.Add(time.Second)
		agg.SetParent(4000, 100, 100, false, false, turnfmt.Cost{USD: 0.02, Known: true})
		agg.ParentGeneratingPause()
		ui.SetTurnAggregate(agg)
		ui.Start()
		t.Cleanup(ui.Stop)

		ui.ShowThinking("plan")
		ui.toolMu.Lock()
		thinkRows := ui.activityRowsLocked(false)
		ui.toolMu.Unlock()
		if len(thinkRows) != 1 {
			t.Fatalf("live rows = %d (%q), want 1", len(thinkRows), thinkRows)
		}
		if w := lineOutputWidth(thinkRows[0]); w != 99 {
			t.Fatalf("split live row width = %d, want 99: %q", w, thinkRows[0])
		}
		const wantRight = "\x1b[2mgpt-5.4 [Fast] ·    0s ·  100 tok/s ·  $0.02\x1b[0m"
		if !strings.Contains(thinkRows[0], " thinking  ") || !strings.HasSuffix(thinkRows[0], wantRight) {
			t.Fatalf("think row = %q", thinkRows[0])
		}

		// Longer state label and added counts expand into the center gap while
		// keeping model, elapsed, tok/s, and cost pinned to the exact same columns.
		bashCall := messages.ChatMessageToolCall{ID: "t1", Name: "bash", Arguments: `{"command":"go test ./cmd/polly"}`}
		ui.AppendToolStart([]messages.ChatMessageToolCall{bashCall})
		ui.MemberActivity(messages.ChatMessageToolCall{ID: "wf", Name: "workflow_run"}, "w-review", "review")
		ui.toolMu.Lock()
		busyRows := ui.activityRowsLocked(false)
		ui.toolMu.Unlock()
		if len(busyRows) != 1 || lineOutputWidth(busyRows[0]) != 99 {
			t.Fatalf("busy rows = %q (width %d)", busyRows, lineOutputWidth(busyRows[0]))
		}
		if !strings.Contains(busyRows[0], " running bash  ") || !strings.Contains(busyRows[0], "1 tool · 1 agent running · gpt-5.4 [Fast]") || strings.Contains(busyRows[0], "go test") {
			t.Fatalf("busy row = %q", busyRows[0])
		}

		ui.AppendToolEnd(bashCall, "ok", time.Second, nil)
		ui.FinishMember("w-review", "done")
		ui.ShowWriting()
		ui.toolMu.Lock()
		writingRows := ui.activityRowsLocked(false)
		ui.toolMu.Unlock()
		if len(writingRows) != 1 || !strings.Contains(writingRows[0], " writing  ") || !strings.HasSuffix(writingRows[0], "\x1b[2m1 tool · 1 agent · gpt-5.4 [Fast] ·    0s ·  100 tok/s ·  $0.02\x1b[0m") {
			t.Fatalf("writing row = %q", writingRows)
		}

		ui.AppendAssistantText("done")
		ui.FinishTextTurn()
		ui.CompleteTurn(turnfmt.Completion{Reason: messages.StopReasonEndTurn, Elapsed: 2 * time.Second})
		ui.Stop()
		settled := settledActivityLines(status.String())
		for _, want := range []string{"gpt-5.4 [Fast]", "thought", "1 tool", "1 agent", "2.0s", "4.0k in / 100 out", "100 tok/s", "$0.02"} {
			if !strings.Contains(settled, want) {
				t.Fatalf("kept settled trailer missing %q: %q", want, settled)
			}
		}
	})

	t.Run("fixed slots keep right columns stationary across state and metric changes", func(t *testing.T) {
		render := func(state string, tools int, elapsed time.Duration, tp turnfmt.Throughput, cost turnfmt.Cost, width int) string {
			left := []liveStatusField{{text: "⠋ " + state, drop: 0}}
			var right []liveStatusField
			if tools > 0 {
				right = append(right, liveStatusField{text: turnfmt.ToolLabel(tools), drop: 1})
			}
			right = append(right,
				liveStatusField{text: "gpt-5.4", drop: 2},
				liveStatusField{text: formatLiveElapsed(elapsed), drop: 0},
				liveStatusField{text: formatLiveTokPerSec(tp, true), drop: 3},
				liveStatusField{text: formatLiveCost(cost), drop: 4},
			)
			return formatLiveStatusRow(left, right, width, false)
		}
		frames := []string{
			render("waiting", 0, 0, turnfmt.Throughput{}, turnfmt.Cost{USD: 0, Known: true, Estimated: true}, 90),
			render("thinking", 0, time.Second, turnfmt.Throughput{TokensPerSec: 84, Known: true, Estimated: true}, turnfmt.Cost{USD: 0.004, Known: true, Estimated: true}, 90),
			render("running read_file", 1, 2*time.Second, turnfmt.Throughput{TokensPerSec: 102, Known: true, Estimated: false}, turnfmt.Cost{USD: 0.01, Known: true, Estimated: false}, 90),
			render("running bash", 2, 10*time.Second, turnfmt.Throughput{TokensPerSec: 98, Known: true, Estimated: false}, turnfmt.Cost{USD: 0.04, Known: true, Estimated: false}, 90),
			render("writing", 2, 65*time.Second, turnfmt.Throughput{TokensPerSec: 96, Known: true, Estimated: true}, turnfmt.Cost{USD: 0.04, Known: true, Estimated: true}, 90),
		}
		displayCol := func(line, sub string) int {
			i := strings.Index(line, sub)
			if i < 0 {
				return -1
			}
			return lineOutputWidth(line[:i])
		}
		wantModelCol := displayCol(frames[0], "gpt-5.4")
		wantTokCol := displayCol(frames[0], "tok/s")
		if wantModelCol < 0 || wantTokCol < 0 {
			t.Fatalf("missing anchored columns in %q", frames[0])
		}
		for i, frame := range frames {
			if got := displayCol(frame, "gpt-5.4"); got != wantModelCol {
				t.Fatalf("frame %d moved model col from %d to %d:\n%s\n%s", i, wantModelCol, got, frames[0], frame)
			}
			if got := displayCol(frame, "tok/s"); got != wantTokCol {
				t.Fatalf("frame %d moved tok/s col from %d to %d:\n%s\n%s", i, wantTokCol, got, frames[0], frame)
			}
		}

		// Even on a tighter pane where left changes from 9 to 19 cols, right-side
		// field dropping depends on reserved left width so columns never jump.
		tightA := render("waiting", 0, time.Second, turnfmt.Throughput{TokensPerSec: 84, Known: true}, turnfmt.Cost{USD: 0.01, Known: true}, 60)
		tightB := render("running read_file", 0, time.Second, turnfmt.Throughput{TokensPerSec: 84, Known: true}, turnfmt.Cost{USD: 0.01, Known: true}, 60)
		if displayCol(tightA, "gpt-5.4") != displayCol(tightB, "gpt-5.4") {
			t.Fatalf("first field length shifted right side on tight width:\n%q\n%q", tightA, tightB)
		}
	})

	t.Run("waiting hold suppresses transient flashes and tok/s updates on 1s cadence", func(t *testing.T) {
		now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
		agg := &turnfmt.Aggregate{Now: func() time.Time { return now }}
		agg.ParentGeneratingStart()
		now = now.Add(time.Second)
		agg.SetParent(500, 100, 100, false, false, turnfmt.Cost{USD: 0.004, Known: true})

		a := &LineActivity{
			Started:     now,
			State:       turnfmt.StateTool,
			toolName:    "read_file",
			waitingHold: 300 * time.Millisecond,
			agg:         agg,
		}
		// Initial tok/s appears immediately, then holds for 1s even if rate changes.
		if got := turnfmt.FormatTokPerSec(a.liveThroughput(now)); got != "100 tok/s" {
			t.Fatalf("first tok/s = %q", got)
		}
		agg.SetParent(500, 200, 200, false, false, turnfmt.Cost{USD: 0.004, Known: true})
		if got := turnfmt.FormatTokPerSec(a.liveThroughput(now.Add(400 * time.Millisecond))); got != "100 tok/s" {
			t.Fatalf("tok/s changed within 1s window: %q", got)
		}
		if got := turnfmt.FormatTokPerSec(a.liveThroughput(now.Add(time.Second))); got != "200 tok/s" {
			t.Fatalf("tok/s did not update after 1s: %q", got)
		}

		// Transitioning to waiting holds the prior label until waitingHold elapses.
		a.State = turnfmt.StateWaiting
		a.toolName = ""
		a.heldLabel = "running read_file"
		a.heldUntil = now.Add(300 * time.Millisecond)
		if got := a.busyLabelAt(now.Add(150 * time.Millisecond)); got != "running read_file" {
			t.Fatalf("label during waiting hold = %q, want running read_file", got)
		}
		if got := a.busyLabelAt(now.Add(350 * time.Millisecond)); got != "waiting" {
			t.Fatalf("label after waiting hold = %q, want waiting", got)
		}
	})
}

func TestLineLiveRowDropsFieldsByPriority(t *testing.T) {
	t.Setenv("TERM", "xterm-256color")
	t.Setenv("NO_COLOR", "1")
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	agg := &turnfmt.Aggregate{Now: func() time.Time { return now }}
	agg.ParentGeneratingStart()
	now = now.Add(2 * time.Second)
	agg.SetParent(20000, 400, 400, false, false, turnfmt.Cost{USD: 0.12, Known: true})
	agg.ParentGeneratingPause()

	ui := NewLineTurnUIWithCapabilities(&appconfig.Config{}, nil, turnui.OutputCapabilities{Columns: 120})
	ui.Writer, ui.ErrWriter = &bytes.Buffer{}, &bytes.Buffer{}
	ui.StderrTTY = true
	ui.SetTurnModel("openai/gpt-5.4", "Fast")
	ui.SetTurnAggregate(agg)
	ui.Start()
	t.Cleanup(ui.Stop)
	ui.ShowThinking("plan")

	checkWidth := func(cols int) string {
		t.Helper()
		ui.toolMu.Lock()
		ui.Size = func(bool) (int, int) { return cols, 24 }
		rows := ui.activityRowsLocked(false)
		ui.toolMu.Unlock()
		if len(rows) != 1 {
			t.Fatalf("cols=%d rows=%q", cols, rows)
		}
		if w := lineOutputWidth(rows[0]); w > cols-1 {
			t.Fatalf("cols=%d row width %d overflowed: %q", cols, w, rows[0])
		}
		return rows[0]
	}

	wide := checkWidth(100)
	for _, want := range []string{"thinking", "gpt-5.4 [Fast]", "200 tok/s", "$0.12"} {
		if !strings.Contains(wide, want) {
			t.Fatalf("wide row missing %q: %q", want, wide)
		}
	}
	if strings.Contains(wide, "20.0k") {
		t.Fatalf("raw token count should not appear on live row: %q", wide)
	}
	narrow := checkWidth(28)
	if !strings.Contains(narrow, "thinking") || !strings.Contains(narrow, "s") {
		t.Fatalf("narrow row dropped protected fields: %q", narrow)
	}
	if strings.Contains(narrow, "$0.12") || strings.Contains(narrow, "tok/s") {
		t.Fatalf("narrow row kept low-priority fields: %q", narrow)
	}
}

func TestOneShotAsyncSpawnAgentDedupAndCleanSettlement(t *testing.T) {
	for _, tc := range []struct {
		name               string
		memberStartsBefore bool
	}{
		{"tool end before member start", false},
		{"member start before tool end", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("TERM", "xterm-256color")
			t.Setenv("NO_COLOR", "1")
			ui := NewLineTurnUIWithCapabilities(&appconfig.Config{}, nil, turnui.OutputCapabilities{Columns: 100})
			var out, status bytes.Buffer
			ui.Writer, ui.ErrWriter = &out, &status
			ui.StderrTTY = true
			ui.SetTurnModel("openai/gpt-5.4", "")
			ui.Start()
			t.Cleanup(ui.Stop)

			spawn := messages.ChatMessageToolCall{
				ID:        "call-1",
				Name:      "spawn_agent",
				Arguments: `{"task_name":"audit_logs","message":"check","read_only":true}`,
			}
			spawnResult := `{"task_name":"/root/audit_logs","member":"m-1"}`
			ui.AppendToolStart([]messages.ChatMessageToolCall{spawn})

			var child turnui.ChildActivity
			if tc.memberStartsBefore {
				child = ui.MemberActivity(messages.ChatMessageToolCall{}, "m-1", "audit logs")
				ui.AppendToolEnd(spawn, spawnResult, 2*time.Millisecond, nil)
			} else {
				ui.AppendToolEnd(spawn, spawnResult, 2*time.Millisecond, nil)
				child = ui.MemberActivity(messages.ChatMessageToolCall{}, "m-1", "audit logs")
			}
			if child == nil {
				t.Fatal("expected child activity for spawned member")
			}

			// A transient tool error inside the worker must not flash a red
			// failure notice onto the parent's one-shot status line.
			childTool := messages.ChatMessageToolCall{ID: "c-bash", Name: "bash", Arguments: `{"command":"rg nope"}`}
			child.Tools([]messages.ChatMessageToolCall{childTool})
			child.ToolEnd(childTool, "exit status 1", 10*time.Millisecond, errors.New("exit status 1"))

			ui.toolMu.Lock()
			if got := len(ui.Activity.Launches); got != 1 {
				ui.toolMu.Unlock()
				t.Fatalf("launches = %d, want 1 (deduplicated)", got)
			}
			if !ui.Activity.Launches[0].Active || ui.Activity.Launches[0].Label != "audit logs" {
				launch := *ui.Activity.Launches[0]
				ui.toolMu.Unlock()
				t.Fatalf("launch while running = %+v", launch)
			}
			if ui.Activity.notice != "" {
				notice := ui.Activity.notice
				ui.toolMu.Unlock()
				t.Fatalf("transient child tool failure leaked into parent live notice: %q", notice)
			}
			ui.toolMu.Unlock()

			ui.FinishMember("m-1", "done")
			ui.AppendAssistantText("all good")
			ui.FinishTextTurn()
			ui.CompleteTurn(turnfmt.Completion{Reason: messages.StopReasonEndTurn, Elapsed: time.Second})
			ui.Stop()

			settled := settledActivityLines(status.String())
			if !strings.Contains(settled, "1 agent") {
				t.Fatalf("settled trailer missing 1 agent: %q", settled)
			}
			if strings.Contains(settled, "failed") || strings.Contains(settled, "canceled") || strings.Contains(status.String(), "failed") || strings.Contains(status.String(), "canceled") {
				t.Fatalf("clean async agent run reported failure or cancellation:\nraw=%q\nsettled=%q", status.String(), settled)
			}
		})
	}
}

// GNU screen takes a title and has no title stack to give the old one back.
func TestLineTerminalFXLeavesTheTitleAloneUnderScreen(t *testing.T) {
	var buf bytes.Buffer
	fx := newLineTerminalFX(&buf, mapGetenv(map[string]string{"STY": "4242.pts-0.host", "REX_SESSION": "sess-1"}))
	a := &LineActivity{Started: time.Now(), State: turnfmt.StateWaiting}
	fx.sync(a, false, "")
	fx.shutdown()
	got := buf.String()
	if strings.Contains(got, "\x1b]0;") || strings.Contains(got, "\x1b[22;0t") || strings.Contains(got, "\x1b[23;0t") {
		t.Fatalf("a title was set under screen: %q", got)
	}
	if !strings.Contains(got, "\x1b]7501;") {
		t.Fatalf("the other signals should still go out: %q", got)
	}
}

// A worker that ends before its spawn_agent call reports back stays ended:
// the call's result names a member already settled.
func TestLineSpawnEndKeepsASettledWorkerSettled(t *testing.T) {
	ui := NewLineTurnUIWithCapabilities(&appconfig.Config{}, nil, turnui.OutputCapabilities{Columns: 100})
	var out, status bytes.Buffer
	ui.Writer, ui.ErrWriter = &out, &status
	ui.Start()
	t.Cleanup(ui.Stop)

	early := messages.ChatMessageToolCall{ID: "s1", Name: "spawn_agent", Arguments: `{"label":"early"}`}
	late := messages.ChatMessageToolCall{ID: "s2", Name: "spawn_agent", Arguments: `{"label":"late"}`}
	ui.AppendToolStart([]messages.ChatMessageToolCall{early, late})
	ui.MemberActivity(early, "m-1", "early")
	ui.FinishMember("m-1", "failed")
	ui.AppendToolEnd(early, `{"member":"m-1"}`, time.Millisecond, nil)
	ui.AppendToolEnd(late, `{"member":"m-2"}`, time.Millisecond, nil)

	ui.toolMu.Lock()
	defer ui.toolMu.Unlock()
	launches := ui.Activity.Launches
	if len(launches) != 2 {
		t.Fatalf("launches = %d, want 2", len(launches))
	}
	if launches[0].Active || launches[0].status != "failed" {
		t.Fatalf("settled worker: active=%v status=%q, want it left failed", launches[0].Active, launches[0].status)
	}
	if !launches[1].Active || launches[1].status != "running" || launches[1].memberID != "m-2" {
		t.Fatalf("launched worker: active=%v status=%q member=%q, want it running as m-2", launches[1].Active, launches[1].status, launches[1].memberID)
	}
}
