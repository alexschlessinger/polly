package main

import (
	"bytes"
	"errors"
	"strings"
	"testing"
	"time"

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
	a := &lineActivity{
		started: time.Now().Add(-3 * time.Second),
		state:   turnStateThinking,
		model:   "openai/gpt-5.4",
		launches: []*lineAgentProgress{
			{memberID: "audit-1", label: "audit", active: true, liveDetail: "running read_file"},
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
	a.launches[0].active = false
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
	a := &lineActivity{started: time.Now(), state: turnStateWaiting}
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
	ui := newLineTurnUIWithCapabilities(&Config{Quiet: true}, nil, outputCapabilities{columns: 80})
	ui.writer, ui.errWriter = &out, &errBuf
	ui.stderrTTY = true
	ui.Start()
	ui.ShowThinking("private")
	ui.Stop()
	if errBuf.Len() != 0 {
		t.Fatalf("quiet one-shot emitted FX: %q", errBuf.String())
	}
}

func TestTurnAggregateThroughputExcludesToolsAndSumsParallelAgents(t *testing.T) {
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	agg := &turnAggregate{now: func() time.Time { return now }}

	// Parent streams 200 output tokens over 2s -> 100 tok/s.
	agg.parentGeneratingStart()
	now = now.Add(2 * time.Second)
	agg.setParent(1000, 200, 200, false, false, turnCost{usd: 0.02, known: true})
	agg.parentGeneratingPause()

	snap := agg.snapshot()
	if !snap.throughput.known || snap.throughput.tokensPerSec < 99 || snap.throughput.tokensPerSec > 101 {
		t.Fatalf("parent throughput = %+v, want ~100 tok/s", snap.throughput)
	}

	// 20s spent running tools must NOT depress active generation tok/s.
	now = now.Add(20 * time.Second)
	snap = agg.snapshot()
	if snap.throughput.tokensPerSec < 99 || snap.throughput.tokensPerSec > 101 {
		t.Fatalf("tool wait depressed tok/s: %+v", snap.throughput)
	}

	// Two parallel workers stream 300 tokens each over the same 2s window ->
	// total output = 800 over 4s active wall-clock = 200 tok/s.
	agg.memberBeginAttempt("w1")
	agg.memberBeginAttempt("w2")
	agg.memberStreamed("w1", strings.Repeat("a", 40))
	agg.memberStreamed("w2", strings.Repeat("b", 40))
	now = now.Add(2 * time.Second)
	agg.memberIteration("w1", 500, 300, turnCost{usd: 0.03, known: true})
	agg.memberIteration("w2", 600, 300, turnCost{usd: 0.04, known: true})

	// Compaction adds tokens and cost without skewing generation tok/s.
	agg.memberCompaction("w1", 400, 100, turnCost{usd: 0.01, known: true})
	agg.finish()

	snap = agg.snapshot()
	if snap.in != 2500 || snap.out != 900 {
		t.Fatalf("total tokens = %d in / %d out, want 2500 / 900", snap.in, snap.out)
	}
	if !snap.cost.known || snap.cost.usd < 0.099 || snap.cost.usd > 0.101 {
		t.Fatalf("total cost = %+v, want $0.10", snap.cost)
	}
	if !snap.throughput.known || snap.throughput.tokensPerSec < 199 || snap.throughput.tokensPerSec > 201 {
		t.Fatalf("aggregate throughput = %+v, want ~200 tok/s", snap.throughput)
	}
}

func TestTurnAggregateLiveMemberStreamingAndRetryPause(t *testing.T) {
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	agg := &turnAggregate{now: func() time.Time { return now }}
	agg.memberBeginAttempt("w1")
	agg.memberStreamed("w1", strings.Repeat("hello ", 40))
	agg.memberProgress("w1", llm.UsageUpdate{InputTokens: 800, OutputTokens: 60}, turnCost{usd: 0.01, known: true, estimated: true})
	now = now.Add(time.Second)

	snap := agg.snapshot()
	if snap.in != 800 || snap.out < 60 || !snap.cost.known || !snap.throughput.known {
		t.Fatalf("live member snapshot = %+v", snap)
	}
	agg.memberPauseGen("w1")
	before := snap.throughput.tokensPerSec
	now = now.Add(10 * time.Second)
	after := agg.snapshot().throughput.tokensPerSec
	if after != before {
		t.Fatalf("retry pause changed tok/s: %v -> %v", before, after)
	}
	if in, out := agg.memberTokens("w1"); in != 800 || out < 60 {
		t.Fatalf("memberTokens = %d/%d", in, out)
	}
}

func TestLineOneShotSplitCalmLineAndSettledTrailer(t *testing.T) {
	t.Run("split left/right anchors metadata and keeps dim settled trailer", func(t *testing.T) {
		t.Setenv("TERM", "xterm-256color")
		t.Setenv("NO_COLOR", "")
		ui := newLineTurnUIWithCapabilities(&Config{}, nil, outputCapabilities{columns: 100})
		var out, status bytes.Buffer
		ui.writer, ui.errWriter = &out, &status
		ui.stderrTTY = true
		ui.settledOutput = true
		ui.size = func(bool) (int, int) { return 100, 24 }
		ui.SetTurnModel("openai/gpt-5.4", "Fast")

		now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
		agg := &turnAggregate{now: func() time.Time { return now }}
		agg.parentGeneratingStart()
		now = now.Add(time.Second)
		agg.setParent(4000, 100, 100, false, false, turnCost{usd: 0.02, known: true})
		agg.parentGeneratingPause()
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
		ui.memberActivity(messages.ChatMessageToolCall{ID: "wf", Name: "workflow_run"}, "w-review", "review")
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
		ui.finishMember("w-review", "done")
		ui.ShowWriting()
		ui.toolMu.Lock()
		writingRows := ui.activityRowsLocked(false)
		ui.toolMu.Unlock()
		if len(writingRows) != 1 || !strings.Contains(writingRows[0], " writing  ") || !strings.HasSuffix(writingRows[0], "\x1b[2m1 tool · 1 agent · gpt-5.4 [Fast] ·    0s ·  100 tok/s ·  $0.02\x1b[0m") {
			t.Fatalf("writing row = %q", writingRows)
		}

		ui.AppendAssistantText("done")
		ui.FinishTextTurn()
		ui.CompleteTurn(turnCompletion{Reason: messages.StopReasonEndTurn, Elapsed: 2 * time.Second})
		ui.Stop()
		settled := settledActivityLines(status.String())
		for _, want := range []string{"gpt-5.4 [Fast]", "thought", "1 tool", "1 agent", "2.0s", "4.0k in / 100 out", "100 tok/s", "$0.02"} {
			if !strings.Contains(settled, want) {
				t.Fatalf("kept settled trailer missing %q: %q", want, settled)
			}
		}
	})

	t.Run("fixed slots keep right columns stationary across state and metric changes", func(t *testing.T) {
		render := func(state string, tools int, elapsed time.Duration, tp turnThroughput, cost turnCost, width int) string {
			left := []liveStatusField{{text: "⠋ " + state, drop: 0}}
			var right []liveStatusField
			if tools > 0 {
				right = append(right, liveStatusField{text: turnToolLabel(tools), drop: 1})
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
			render("waiting", 0, 0, turnThroughput{}, turnCost{usd: 0, known: true, estimated: true}, 90),
			render("thinking", 0, time.Second, turnThroughput{tokensPerSec: 84, known: true, estimated: true}, turnCost{usd: 0.004, known: true, estimated: true}, 90),
			render("running read_file", 1, 2*time.Second, turnThroughput{tokensPerSec: 102, known: true, estimated: false}, turnCost{usd: 0.01, known: true, estimated: false}, 90),
			render("running bash", 2, 10*time.Second, turnThroughput{tokensPerSec: 98, known: true, estimated: false}, turnCost{usd: 0.04, known: true, estimated: false}, 90),
			render("writing", 2, 65*time.Second, turnThroughput{tokensPerSec: 96, known: true, estimated: true}, turnCost{usd: 0.04, known: true, estimated: true}, 90),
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
		tightA := render("waiting", 0, time.Second, turnThroughput{tokensPerSec: 84, known: true}, turnCost{usd: 0.01, known: true}, 60)
		tightB := render("running read_file", 0, time.Second, turnThroughput{tokensPerSec: 84, known: true}, turnCost{usd: 0.01, known: true}, 60)
		if displayCol(tightA, "gpt-5.4") != displayCol(tightB, "gpt-5.4") {
			t.Fatalf("first field length shifted right side on tight width:\n%q\n%q", tightA, tightB)
		}
	})

	t.Run("waiting hold suppresses transient flashes and tok/s updates on 1s cadence", func(t *testing.T) {
		now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
		agg := &turnAggregate{now: func() time.Time { return now }}
		agg.parentGeneratingStart()
		now = now.Add(time.Second)
		agg.setParent(500, 100, 100, false, false, turnCost{usd: 0.004, known: true})

		a := &lineActivity{
			started:     now,
			state:       turnStateTool,
			toolName:    "read_file",
			waitingHold: 300 * time.Millisecond,
			agg:         agg,
		}
		// Initial tok/s appears immediately, then holds for 1s even if rate changes.
		if got := formatTokPerSec(a.liveThroughput(now)); got != "100 tok/s" {
			t.Fatalf("first tok/s = %q", got)
		}
		agg.setParent(500, 200, 200, false, false, turnCost{usd: 0.004, known: true})
		if got := formatTokPerSec(a.liveThroughput(now.Add(400 * time.Millisecond))); got != "100 tok/s" {
			t.Fatalf("tok/s changed within 1s window: %q", got)
		}
		if got := formatTokPerSec(a.liveThroughput(now.Add(time.Second))); got != "200 tok/s" {
			t.Fatalf("tok/s did not update after 1s: %q", got)
		}

		// Transitioning to waiting holds the prior label until waitingHold elapses.
		a.state = turnStateWaiting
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
	agg := &turnAggregate{now: func() time.Time { return now }}
	agg.parentGeneratingStart()
	now = now.Add(2 * time.Second)
	agg.setParent(20000, 400, 400, false, false, turnCost{usd: 0.12, known: true})
	agg.parentGeneratingPause()

	ui := newLineTurnUIWithCapabilities(&Config{}, nil, outputCapabilities{columns: 120})
	ui.writer, ui.errWriter = &bytes.Buffer{}, &bytes.Buffer{}
	ui.stderrTTY = true
	ui.SetTurnModel("openai/gpt-5.4", "Fast")
	ui.SetTurnAggregate(agg)
	ui.Start()
	t.Cleanup(ui.Stop)
	ui.ShowThinking("plan")

	checkWidth := func(cols int) string {
		t.Helper()
		ui.toolMu.Lock()
		ui.size = func(bool) (int, int) { return cols, 24 }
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
			ui := newLineTurnUIWithCapabilities(&Config{}, nil, outputCapabilities{columns: 100})
			var out, status bytes.Buffer
			ui.writer, ui.errWriter = &out, &status
			ui.stderrTTY = true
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

			var child *lineChildActivity
			if tc.memberStartsBefore {
				child = ui.memberActivity(messages.ChatMessageToolCall{}, "m-1", "audit logs")
				ui.AppendToolEnd(spawn, spawnResult, 2*time.Millisecond, nil)
			} else {
				ui.AppendToolEnd(spawn, spawnResult, 2*time.Millisecond, nil)
				child = ui.memberActivity(messages.ChatMessageToolCall{}, "m-1", "audit logs")
			}
			if child == nil {
				t.Fatal("expected child activity for spawned member")
			}

			// A transient tool error inside the worker must not flash a red
			// failure notice onto the parent's one-shot status line.
			childTool := messages.ChatMessageToolCall{ID: "c-bash", Name: "bash", Arguments: `{"command":"rg nope"}`}
			child.tools([]messages.ChatMessageToolCall{childTool})
			child.toolEnd(childTool, "exit status 1", 10*time.Millisecond, errors.New("exit status 1"))

			ui.toolMu.Lock()
			if got := len(ui.activity.launches); got != 1 {
				ui.toolMu.Unlock()
				t.Fatalf("launches = %d, want 1 (deduplicated)", got)
			}
			if !ui.activity.launches[0].active || ui.activity.launches[0].label != "audit logs" {
				launch := *ui.activity.launches[0]
				ui.toolMu.Unlock()
				t.Fatalf("launch while running = %+v", launch)
			}
			if ui.activity.notice != "" {
				notice := ui.activity.notice
				ui.toolMu.Unlock()
				t.Fatalf("transient child tool failure leaked into parent live notice: %q", notice)
			}
			ui.toolMu.Unlock()

			ui.finishMember("m-1", "done")
			ui.AppendAssistantText("all good")
			ui.FinishTextTurn()
			ui.CompleteTurn(turnCompletion{Reason: messages.StopReasonEndTurn, Elapsed: time.Second})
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
	a := &lineActivity{started: time.Now(), state: turnStateWaiting}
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
	ui := newLineTurnUIWithCapabilities(&Config{}, nil, outputCapabilities{columns: 100})
	var out, status bytes.Buffer
	ui.writer, ui.errWriter = &out, &status
	ui.Start()
	t.Cleanup(ui.Stop)

	early := messages.ChatMessageToolCall{ID: "s1", Name: "spawn_agent", Arguments: `{"label":"early"}`}
	late := messages.ChatMessageToolCall{ID: "s2", Name: "spawn_agent", Arguments: `{"label":"late"}`}
	ui.AppendToolStart([]messages.ChatMessageToolCall{early, late})
	ui.memberActivity(early, "m-1", "early")
	ui.finishMember("m-1", "failed")
	ui.AppendToolEnd(early, `{"member":"m-1"}`, time.Millisecond, nil)
	ui.AppendToolEnd(late, `{"member":"m-2"}`, time.Millisecond, nil)

	ui.toolMu.Lock()
	defer ui.toolMu.Unlock()
	launches := ui.activity.launches
	if len(launches) != 2 {
		t.Fatalf("launches = %d, want 2", len(launches))
	}
	if launches[0].active || launches[0].status != "failed" {
		t.Fatalf("settled worker: active=%v status=%q, want it left failed", launches[0].active, launches[0].status)
	}
	if !launches[1].active || launches[1].status != "running" || launches[1].memberID != "m-2" {
		t.Fatalf("launched worker: active=%v status=%q member=%q, want it running as m-2", launches[1].active, launches[1].status, launches[1].memberID)
	}
}
