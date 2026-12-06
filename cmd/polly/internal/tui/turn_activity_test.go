package tui

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/appconfig"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/engine"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/turnui"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/style"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/turnfmt"
	"github.com/alexschlessinger/pollytool/llm"
	"github.com/alexschlessinger/pollytool/messages"
)

func TestTurnCompletionParity(t *testing.T) {
	for _, tc := range []struct {
		name       string
		completion turnfmt.Completion
		want       turnfmt.Outcome
	}{
		{"done", turnfmt.Completion{}, turnfmt.OutcomeDone},
		{"tokens", turnfmt.Completion{Reason: messages.StopReasonMaxTokens}, turnfmt.OutcomeIncomplete},
		{"iterations", turnfmt.Completion{Err: llm.ErrMaxIterations}, turnfmt.OutcomeIncomplete},
		{"saved iterations", turnfmt.Completion{Err: &turnui.TurnProgressSavedError{Cause: llm.ErrMaxIterations}, ProgressSaved: true}, turnfmt.OutcomeIncomplete},
		{"cancel", turnfmt.Completion{Err: context.Canceled}, turnfmt.OutcomeCanceled},
		{"cancel wins", turnfmt.Completion{Reason: messages.StopReasonMaxTokens, Err: errors.Join(context.Canceled, io.ErrClosedPipe)}, turnfmt.OutcomeCanceled},
		{"save failure", turnfmt.Completion{Reason: messages.StopReasonMaxTokens, Err: errors.New("save failed")}, turnfmt.OutcomeFailed},
		{"iteration and save failure", turnfmt.Completion{Err: errors.Join(llm.ErrMaxIterations, errors.New("save failed"))}, turnfmt.OutcomeFailed},
		{"output failure", turnfmt.Completion{Reason: messages.StopReasonMaxTokens, Err: io.ErrClosedPipe}, turnfmt.OutcomeFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			line, _, _ := activityTestUI(t, false, &appconfig.Config{})
			r := newManagedREPL(&appconfig.Config{}, "ctx", 0, 0)
			r.model.beginTurn("question")
			r.model.turnID = 9
			tui := &gotuiTurnUI{repl: r, model: r.model, config: r.config, turnID: r.model.turnID}
			completion := tc.completion
			completion.Elapsed = 7 * time.Second
			for _, ui := range []turnui.TurnUI{line, tui} {
				ui.AppendAssistantText("partial answer")
				ui.CompleteTurn(completion)
				ui.CompleteTurn(turnfmt.Completion{Err: errors.New("late failure"), Elapsed: time.Hour})
			}
			r.endTurn(completion.Err)
			if line.Activity.Outcome != tc.want || r.model.lastOutcome != tc.want {
				t.Fatalf("line=%v TUI=%v want=%v", line.Activity.Outcome, r.model.lastOutcome, tc.want)
			}
			if line.Activity.Elapsed != 7*time.Second || r.model.lastElapsed != 7*time.Second {
				t.Fatal("elapsed changed after completion")
			}
			r.model.beginTurn("new question")
			tui.CompleteTurn(turnfmt.Completion{Err: errors.New("stale generation")})
			if r.model.completion != nil {
				t.Fatal("late completion entered a newer turn")
			}
		})
	}
}

func TestHydratedCapsKeepIncompleteOutcome(t *testing.T) {
	for _, reason := range []messages.StopReason{messages.StopReasonMaxTokens, messages.StopReasonMaxIterations} {
		m := newManagedREPL(&appconfig.Config{}, "ctx", 0, 0).model
		history := []messages.ChatMessage{{Role: messages.MessageRoleUser, Content: "question"}, {Role: messages.MessageRoleAssistant, Content: "partial", StopReason: reason}}
		if reason == messages.StopReasonMaxIterations {
			history[1].StopReason = messages.StopReasonToolUse
			history = append(history, engine.InterruptedTurnMarker(llm.ErrMaxIterations))
		}
		m.hydrateHistory(history, "ctx")
		if got := shown(m, 100); !strings.Contains(got, "incomplete") || strings.Contains(got, "✓") {
			t.Fatalf("restored cap was called done: %q", got)
		}
	}
}

type failingTurnWriter struct{}

func (failingTurnWriter) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }

func TestOutputFailureOverridesTokenCapAfterFlush(t *testing.T) {
	for _, rich := range []bool{false, true} {
		t.Run(fmt.Sprint(rich), func(t *testing.T) {
			message := messages.ChatMessage{Role: messages.MessageRoleAssistant, Content: "answer", StopReason: messages.StopReasonMaxTokens}
			state, _ := newInterruptedTurnState(t, &scriptedStreamLLM{responses: []messages.ChatMessage{message}}, nil)
			state.Settings.SystemPrompt = "fixture"
			config := &appconfig.Config{}
			ui := newLineTurnUI(config, nil)
			var status bytes.Buffer
			ui.Writer, ui.ErrWriter = failingTurnWriter{}, &status
			if rich {
				ui.Capabilities.Surface = turnui.OutputSurfaceLineANSI
			}
			code, err := engine.ExecuteTurnWithUserMessage(context.Background(), config, state, messages.ChatMessage{Role: messages.MessageRoleUser, Content: "hi"}, nil, nil, ui, false)
			if code != 1 || !errors.Is(err, io.ErrClosedPipe) || ui.Activity.Outcome != turnfmt.OutcomeFailed {
				t.Fatalf("write failure classified as cap: code=%d err=%v outcome=%v", code, err, ui.Activity.Outcome)
			}
			if status.Len() != 0 {
				t.Fatalf("unexpected one-shot trailer: %s", status.String())
			}
		})
	}
}

func TestStderrWriteFailureKeepsDeliveredAnswerExitZero(t *testing.T) {
	for _, rich := range []bool{false, true} {
		t.Run(fmt.Sprint(rich), func(t *testing.T) {
			message := messages.ChatMessage{Role: messages.MessageRoleAssistant, Content: "answer", StopReason: messages.StopReasonEndTurn}
			state, _ := newInterruptedTurnState(t, &scriptedStreamLLM{responses: []messages.ChatMessage{message}}, nil)
			state.Settings.SystemPrompt = "fixture"
			config := &appconfig.Config{}
			ui := newLineTurnUI(config, nil)
			var answer bytes.Buffer
			ui.Writer, ui.ErrWriter = &answer, failingTurnWriter{}
			if rich {
				ui.Capabilities.Surface = turnui.OutputSurfaceLineANSI
			}
			code, err := engine.ExecuteTurnWithUserMessage(context.Background(), config, state, messages.ChatMessage{Role: messages.MessageRoleUser, Content: "hi"}, nil, nil, ui, false)
			if code != 0 || err != nil || ui.Activity.Outcome != turnfmt.OutcomeDone {
				t.Fatalf("stderr chrome failure changed the outcome: code=%d err=%v outcome=%v", code, err, ui.Activity.Outcome)
			}
			if !strings.Contains(answer.String(), "answer") {
				t.Fatalf("answer not delivered: %q", answer.String())
			}
		})
	}
}

func TestActivityRawAnswerBytesAcrossQuietModes(t *testing.T) {
	for _, interrupted := range []bool{false, true} {
		for _, config := range []*appconfig.Config{{}, {Quiet: true}} {
			line, out, _ := activityTestUI(t, true, config)
			line.ShowThinking("preview")
			line.AppendAssistantText("before")
			line.AppendWarning("notice")
			line.AppendAssistantText(" continued")
			call := messages.ChatMessageToolCall{ID: "read", Name: "read_file", Arguments: `{"path":"a.go"}`}
			line.AppendToolStart([]messages.ChatMessageToolCall{call})
			line.AppendToolEnd(call, "result", time.Second, nil)
			line.AppendToolMedia(call, []style.Image{{Alt: "receipt", Inspection: true}})
			line.AppendAssistantText("after")
			completion := turnfmt.Completion{}
			want := "before continued\nafter\n"
			if interrupted {
				completion.Err = context.Canceled
				want = strings.TrimSuffix(want, "\n")
			} else {
				line.FinishTextTurn()
			}
			line.CompleteTurn(completion)
			line.Stop()
			if out.String() != want {
				t.Fatalf("quiet=%v interrupted=%v stdout=%q want=%q", config.Quiet, interrupted, out.String(), want)
			}
		}
	}
}

func TestTurnActivityScopeParity(t *testing.T) {
	withDisplayTTY(t)
	line, _, _ := activityTestUI(t, false, &appconfig.Config{})
	r := newManagedREPL(&appconfig.Config{}, "ctx", 0, 0)
	r.model.beginTurn("question")
	tui := &gotuiTurnUI{repl: r, model: r.model, config: r.config}
	read := messages.ChatMessageToolCall{ID: "shared", Name: "read_file", Arguments: `{"path":"a.go"}`}
	spawn := messages.ChatMessageToolCall{ID: "agent", Name: "spawn_agent", Arguments: `{"label":"review"}`}
	for _, ui := range []turnui.TurnUI{line, tui} {
		ui.ShowThinking("reasoning")
		ui.AppendToolStart([]messages.ChatMessageToolCall{read, spawn})
		ui.AppendToolEnd(read, "one\ntwo", time.Second, nil)
		ui.AppendToolMedia(read, []style.Image{{Alt: "parent", Inspection: true}})
	}
	child := &engine.ChildTurnUI{Parent: line, Activity: line.ChildActivity(spawn)}
	child.ShowThinking("private")
	child.AppendToolStart([]messages.ChatMessageToolCall{read})
	child.AppendToolMedia(read, []style.Image{{Alt: "child", Inspection: true}})
	child.RecordTurnTokens(900, 300, false)
	child.RecordTurnTokens(5000, 5000, true) // live estimates stay off launch rows
	child.RecordTurnTokens(900, 300, false)
	child.AppendToolEnd(read, "child result", time.Second, nil)
	child.CompleteTurn(turnfmt.Completion{Err: context.Canceled})
	for _, ui := range []turnui.TurnUI{line, tui} {
		ui.AppendToolEnd(spawn, "", time.Second, context.Canceled)
		ui.RecordTurnTokens(100, 30, false)
		ui.RecordTurnCost(0.0125, true)
		ui.CompleteTurn(turnfmt.Completion{Elapsed: time.Second})
	}
	r.endTurn(nil)
	dock := r.model.settledDock
	a, b := line.Activity.Summary(), r.model.activitySummaryFor(dock)
	if a.Tools != b.Tools || a.Images != b.Images || a.Agents != b.Agents || a.In != b.In || a.Out != b.Out || a.Cost != b.Cost || a.Reasoned != b.Reasoned {
		t.Fatalf("parent summaries differ: line=%+v TUI=%+v", a, b)
	}
	if a.Tools != 1 || a.Images != 1 || a.Agents.Canceled != 1 || a.In != 100 || a.Out != 30 || a.Cost != (turnfmt.Cost{USD: 0.0125, Known: true, Estimated: true}) {
		t.Fatalf("wrong parent accounting: %+v", a)
	}
	if launch := line.Activity.Launches[0]; launch.In != 900 || launch.Out != 300 || launch.Tools != 1 || launch.Images != 1 {
		t.Fatalf("wrong attributed work: %+v", launch)
	}
}

func TestTurnUsageLastWriterWins(t *testing.T) {
	u := turnfmt.Usage{}
	u.Project(llm.ProjectionStats{CountedTokens: 900, Budget: 2000})
	if u.Used != 900 || u.Budget.Input != 2000 {
		t.Fatalf("projection did not set used/limit: %+v", u)
	}
	u.Record(0, 10)
	if u.Used != 900 || u.PeakIn != 0 || u.TotalOut != 10 {
		t.Fatalf("unreported input must keep the projection value: %+v", u)
	}
	u.Record(1000, 30)
	if u.Used != 1000 {
		t.Fatalf("measured input must overwrite the projection: %+v", u)
	}
	u.Record(1200, 20)
	if u.Used != 1200 || u.PeakIn != 1200 || u.TotalOut != 60 {
		t.Fatalf("peak/total must accumulate across iterations: %+v", u)
	}
	u.Project(llm.ProjectionStats{CountedTokens: 400, Budget: 2000})
	if u.Used != 400 || u.Budget.Input != 2000 {
		t.Fatalf("later projection did not take over: %+v", u)
	}
}

func TestTurnUsageProjectsTheCountedSize(t *testing.T) {
	var u turnfmt.Usage
	u.Project(llm.ProjectionStats{RequestEstimatedTokens: 300_000, CountedTokens: 180_000, Budget: 180_800})
	if u.Used != 180_000 || u.LiveIn != 180_000 || u.Budget.Input != 180_800 || u.LiveInReported {
		t.Fatalf("counted projection = %+v", u)
	}
}
