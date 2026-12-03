package main

import (
	"context"
	"image"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/style"
	"github.com/alexschlessinger/pollytool/llm"
	"github.com/alexschlessinger/pollytool/messages"
	"github.com/alexschlessinger/pollytool/sessions"
	"github.com/alexschlessinger/pollytool/swarm"
)

func TestAgentActivityShowsOneLineWithoutOpeningChild(t *testing.T) {
	r, ids := agentsInspectorFixture(t)
	root := r.visibleTab()
	s := root.swarmSnapshot
	m := s.Members[ids[1]]
	e := s.Executions[m.Execution]
	e.Generation = 2
	now := time.Now()
	a := swarm.LiveActivity{Execution: e.ID, Generation: 2, Phase: "thinking", Since: now.Add(-6*time.Minute - 14*time.Second), RequestStarted: now.Add(-6*time.Minute - 14*time.Second), LastData: now.Add(-time.Second), RequestActive: true, Attempt: 1, StallTimeout: 30 * time.Minute, Deadline: 2 * time.Hour, StreamedBytes: 16000}
	root.swarmActivities = map[string]swarm.LiveActivity{m.ID: a}
	if status, warn := agentPanelLiveStatus(s, m, a, now); status != "thinking 6m" || warn {
		t.Fatal(status, warn)
	}
	r.openAgentsInspector()
	v := waitInspector(t, r, 160)
	if got := r.agentsInspectorEntries()[m.ID].status; got != "thinking 6m" {
		t.Fatalf("list status %q", got)
	}
	// Active tool calls show the short tool name instead of generic "toolcall".
	aTools := a
	aTools.Phase = "tools"
	aTools.Tools = []swarm.LiveToolActivity{{Call: messages.ChatMessageToolCall{Name: "read_file"}}}
	if status, _ := agentPanelLiveStatus(s, m, aTools, now); status != "read 6m" {
		t.Fatalf("tool status %q, want %q", status, "read 6m")
	}
	// List rows right-align their statuses to the pane width.
	width := r.inspectorGeometry(160).width
	for _, row := range v.model.paintTranscriptRows(width) {
		if style.CellsWidth(row) != width {
			t.Fatalf("list row not right-aligned to width %d: got %d (%q)", width, style.CellsWidth(row), plainCells(row))
		}
	}
	r.inspectorAction("agents-open:" + m.ID)
	waitInspector(t, r, 160)
	for _, width := range []int{15, 36, 80} {
		header := r.inspectorHeader(width, 40, 0, 0)
		checkInspectorHeaderGeometry(t, header, image.Rect(0, 0, width, header.rows))
		// Strictly 1 content row + 1 muted rule row.
		if header.rows != 2 {
			t.Fatalf("width %d: header rows=%d, want 2: %q", width, header.rows, plainStyledText(header.text))
		}
		text := plainStyledText(header.text)
		if strings.Contains(text, "saved") || strings.Contains(text, "timeout") {
			t.Fatalf("width %d: unexpected header noise: %q", width, text)
		}
		if width >= 36 && !strings.HasSuffix(headerTitle(header.text), "  thinking 6m") {
			t.Fatalf("width %d: header missing right-aligned status: %q", width, headerTitle(header.text))
		}
		if !headerButton(header.buttons, "stop").Empty() || !headerButton(header.buttons, "resume").Empty() {
			t.Fatal("read-only view offered execution controls")
		}
	}
	// Another attempt warns the clock in the 1-line header without adding rows.
	a.Attempt = 2
	root.swarmActivities[m.ID] = a
	for _, width := range []int{3, 10, 15, 36, 80} {
		header := r.inspectorHeader(width, 80, 0, 0)
		checkInspectorHeaderGeometry(t, header, image.Rect(0, 0, width, header.rows))
		if header.rows != 2 {
			t.Fatalf("width %d: warned header wrapped to %d rows: %q", width, header.rows, plainStyledText(header.text))
		}
		if width >= 36 && !strings.Contains(header.text, style.Styled("6m", "active", "")) {
			t.Fatalf("width %d: header clock not warned: %s", width, header.text)
		}
	}
	if status, warn := agentPanelLiveStatus(s, m, a, now); status != "thinking 6m" || !warn {
		t.Fatalf("panel status lost its warned clock: %q, warn %v", status, warn)
	}
	if sessionInUse(t, root.state.sessionStore, m.Name) {
		t.Fatal("activity display acquired child lease")
	}
}

func TestInspectorExecutionFailureAppearsInTranscriptNotHeader(t *testing.T) {
	r, ids := agentsInspectorFixture(t)
	s := r.visibleTab().swarmSnapshot
	m := s.Members[ids[1]]
	e := s.Executions[m.Execution]
	e.Status, e.Error = "failed", "provider rate limited"
	r.inspect(viewTarget{session: sessions.ViewTarget{ID: m.ID, Name: m.Name}})
	v := waitInspector(t, r, 120)
	header := r.inspectorHeader(80, 20, 0, 0)
	if header.rows != 2 || strings.Contains(plainStyledText(header.text), "rate limited") {
		t.Fatalf("error leaked into header: %q", plainStyledText(header.text))
	}
	if !strings.HasSuffix(headerTitle(header.text), "  failed") {
		t.Fatalf("header missing failed status: %q", headerTitle(header.text))
	}
	if text := inspectorText(v); !strings.Contains(text, "Error: provider rate limited") {
		t.Fatalf("failure reason missing from transcript: %q", text)
	}
	// Transitioning to paused replaces with a paused notice on next refresh.
	e.Status, e.Error = "paused", "iteration limit reached"
	r.workspace().inspector.refreshAt = time.Time{}
	v = waitInspector(t, r, 120)
	if text := inspectorText(v); !strings.Contains(text, "Paused: iteration limit reached") {
		t.Fatalf("paused reason missing from transcript: %q", text)
	}
}

func TestInspectorUserStopAndResume(t *testing.T) {
	var calls atomic.Int32
	started, resumed := make(chan struct{}), make(chan struct{})
	r := newSwarmTestREPL(t, integrationModel(func(ctx context.Context, _ *llm.CompletionRequest) messages.ChatMessage {
		if calls.Add(1) == 1 {
			close(started)
			<-ctx.Done()
		} else {
			close(resumed)
		}
		return spawnTestReply("done")
	}), nil)
	r.runTabCommand("/spawn --read-only inspect")
	runUITask(t, r)
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("agent did not start")
	}
	refreshPickerSwarm(t, r)
	s := r.visibleTab().swarmSnapshot
	var m *swarm.Member
	for _, member := range s.Members {
		m = member
	}
	if m == nil {
		t.Fatal("missing member")
	}
	target := viewTarget{session: sessions.ViewTarget{ID: m.ID, Name: m.Name}}
	r.inspect(target)
	waitInspector(t, r, 140)
	for _, action := range []string{"parent", "stop"} {
		header := r.inspectorHeader(80, 30, 0, 0)
		if button := headerButton(header.buttons, action); button.Empty() || button.Min.Y != 0 {
			t.Fatalf("swarm action %s missing from title row: %s", action, header.text)
		}
	}
	r.inspectorAction("stop")
	r.applyTabRequests()
	waitSwarmIdle(t, r.state.swarm)
	refreshPickerSwarm(t, r)
	header := r.inspectorHeader(80, 30, 0, 0)
	if headerButton(header.buttons, "resume").Empty() || !headerButton(header.buttons, "stop").Empty() || !strings.HasSuffix(headerTitle(header.text), "  stopped") {
		t.Fatalf("stopped controls: %s", plainStyledText(header.text))
	}
	r.inspectorAction("resume")
	r.applyTabRequests()
	select {
	case <-resumed:
	case <-time.After(5 * time.Second):
		t.Fatal("Resume did not run the child")
	}
	waitSwarmIdle(t, r.state.swarm)
	refreshPickerSwarm(t, r)
	header = r.inspectorHeader(80, 30, 0, 0)
	if strings.Contains(plainStyledText(header.text), "stopped") || !headerButton(header.buttons, "resume").Empty() {
		t.Fatalf("resumed controls: %s", plainStyledText(header.text))
	}
	if len(r.tabs) != 1 {
		t.Fatal("resuming created an inspection runtime")
	}
}

func TestAgentActivityFencesGenerationAndSettlement(t *testing.T) {
	r, ids := agentsInspectorFixture(t)
	s := r.visibleTab().swarmSnapshot
	m := s.Members[ids[1]]
	e := s.Executions[m.Execution]
	e.Generation = 2
	a := swarm.LiveActivity{Execution: e.ID, Generation: 1, Phase: "thinking", RequestActive: true}
	if got, _ := agentRowStatus(s, m, a, time.Now()); got != "" {
		t.Fatalf("stale generation: %s", got)
	}
	a.Generation = 2
	e.Status = "completed"
	if got, _ := agentRowStatus(s, m, a, time.Now()); got != "" {
		t.Fatalf("settled stream still live: %s", got)
	}
	m.Control = swarm.MemberControlStopped
	e.Status = "running"
	if got, _ := agentRowStatus(s, m, a, time.Now()); got != "Stopping · stopped by you" {
		t.Fatal(got)
	}
	if got, _ := agentPanelLiveStatus(s, m, a, time.Now()); got != "stopping" {
		t.Fatal(got)
	}
	e.Status = "paused"
	if got, _ := agentRowStatus(s, m, a, time.Now()); got != "Stopped by you" {
		t.Fatal(got)
	}
	if got, _ := agentPanelLiveStatus(s, m, a, time.Now()); got != "stopped" {
		t.Fatal(got)
	}
	e.Error = "context canceled"
	if reason := agentFailureReason(s, m); reason != "" {
		t.Fatalf("a stop by the user is not a failure: %q", reason)
	}
	m.Control = swarm.MemberControlEnabled
	if reason := agentFailureReason(s, m); reason != "reason: context canceled" {
		t.Fatalf("paused execution lost its error: %q", reason)
	}
}

func TestAgentActivityLineNamesAttemptsAndNearLimits(t *testing.T) {
	r, ids := agentsInspectorFixture(t)
	s := r.visibleTab().swarmSnapshot
	m := s.Members[ids[1]]
	e := s.Executions[m.Execution]
	e.Status = "running"
	now := time.Now()
	started := now.Add(-2 * time.Second)
	a := swarm.LiveActivity{Execution: e.ID, Generation: e.Generation, Phase: "requesting", Since: started, RequestStarted: started, RequestActive: true, Attempt: 1, StallTimeout: 30 * time.Minute, Deadline: 2 * time.Hour}
	for _, step := range []struct {
		apply       func()
		row, extras string
	}{
		{func() {}, "waiting    2s", ""},
		{func() { a.Attempt = 2 }, "waiting    2s", "attempt 2"},
		{func() {
			a.Since, a.RequestStarted = now.Add(-29*time.Minute-59*time.Second-400*time.Millisecond), now.Add(-29*time.Minute-59*time.Second-400*time.Millisecond)
		}, "waiting   29m", "attempt 2 · timeout in 1s"},
		{func() {
			a.Since, a.RequestStarted = now.Add(-29*time.Minute-10*time.Second), now.Add(-29*time.Minute-10*time.Second)
		}, "waiting   29m", "attempt 2 · timeout in 50s"},
		{func() { a.Phase, a.LastData = "thinking", now.Add(-time.Second) }, "thinking  29m", "attempt 2"},
		{func() { a.Attempt = 1 }, "thinking  29m", ""},
		{func() { a.RequestStarted = now.Add(-110 * time.Minute) }, "thinking  29m", "timeout in 10m00s"},
		{func() { a.StallTimeout, a.Deadline = 0, 0 }, "thinking  29m", ""},
		{func() { a.Phase, a.Since, a.RequestActive = "tools", now.Add(-12*time.Second), false }, "toolcall  12s", ""},
		{func() { a.Since = now.Add(-3 * time.Hour) }, "toolcall   3h", ""},
		{func() { e.Status = "waiting" }, "waiting    3h", ""},
	} {
		step.apply()
		row, warn := agentRowStatus(s, m, a, now)
		if extras := agentLiveExtras(a, now); row != step.row || extras != step.extras || warn != (extras != "") {
			t.Fatalf("row %q warn %v extras %q, want %q %q", row, warn, extras, step.row, step.extras)
		}
	}
}

func TestAgentActivityRowWarnsClockAndHoldsCountsUntilSettled(t *testing.T) {
	a := &agentActivity{label: "Builder", live: "waiting   29m", liveWarn: true, state: swarm.AgentPresentation{Lifecycle: swarm.LifecycleActive, Busy: true}, inputTokens: 1200, outputTokens: 300}
	line := agentActivityLine(a, 12)
	if plain := plainStyledText(line); plain != "  Builder       waiting   29m" {
		t.Fatalf("live row %q", plain)
	}
	if !strings.Contains(line, style.Styled("29m", "active", "")) {
		t.Fatalf("clock not warned: %s", line)
	}
	a.approval = true
	if line := agentActivityLine(a, 12); strings.Contains(line, style.Styled("29m", "active", "")) || !strings.Contains(line, "approval needed") {
		t.Fatalf("approval row colored a clock: %s", line)
	}
	a.approval, a.live, a.liveWarn = false, "", false
	a.state = localAgentState("done", false)
	if plain := plainStyledText(agentActivityLine(a, 12)); plain != "✓ Builder       done · 1.2k in / 300 out" {
		t.Fatalf("settled row %q", plain)
	}
}
