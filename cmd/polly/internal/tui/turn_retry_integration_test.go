package tui

import (
	"bytes"
	"context"
	"fmt"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/appconfig"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/engine"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/lineui"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/turnui"
	"io"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/turnfmt"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/typewriter"
	"github.com/alexschlessinger/pollytool/llm"
	"github.com/alexschlessinger/pollytool/messages"
)

type turnRetryStream func() []*messages.StreamEvent

func (f turnRetryStream) ChatCompletionStream(context.Context, *llm.CompletionRequest, llm.EventStreamProcessor) <-chan *messages.StreamEvent {
	events := f()
	ch := make(chan *messages.StreamEvent, len(events))
	for _, event := range events {
		ch <- event
	}
	close(ch)
	return ch
}

func TestTurnRetryCallbacksDoNotReplayRawOrCustomOutput(t *testing.T) {
	for _, tc := range []struct {
		name   string
		stream bool
	}{
		{"raw stream", true},
		{"custom UI", true},
		{"redirected interactive", false},
		{"human terminal", true},
		{"human terminal", false},
		{"settled output", true},
		{"settled output", false},
		{"schema", false},
	} {
		t.Run(fmt.Sprintf("%s/stream=%v", tc.name, tc.stream), func(t *testing.T) {
			name := tc.name
			var out, status bytes.Buffer
			config := &appconfig.Config{Stream: tc.stream}
			line := &lineui.LineTurnUI{Config: config, Writer: &out, ErrWriter: &status}
			var ui turnui.TurnUI = line
			wantCalls := 1
			switch name {
			case "custom UI":
				ui = &collectingTurnUI{}
			case "redirected interactive":
				line.Interactive = true
			case "human terminal":
				line.Interactive, line.StdoutTTY = true, true
				wantCalls = 2
			case "settled output":
				line.SettledOutput = true
				wantCalls = 2
			case "schema":
				config.SchemaPath = "schema.json"
				wantCalls = 2
			}
			calls := 0
			model := turnRetryStream(func() []*messages.StreamEvent {
				calls++
				if calls == 1 {
					return []*messages.StreamEvent{
						{Type: messages.EventTypeContent, Content: "discarded partial"},
						{Type: messages.EventTypeUsage, InputTokens: 80, OutputTokens: 7, CostUSD: 3, CostReported: true},
						{Type: messages.EventTypeError, Error: io.ErrUnexpectedEOF},
					}
				}
				answer := messages.ChatMessage{Role: messages.MessageRoleAssistant, Content: "accepted", StopReason: messages.StopReasonEndTurn}
				answer.SetTokenUsage(90, 10)
				answer.SetReportedCost(4)
				return []*messages.StreamEvent{
					{Type: messages.EventTypeContent, Content: "accepted"},
					{Type: messages.EventTypeUsage, InputTokens: 90, OutputTokens: 10, CostUSD: 4, CostReported: true},
					{Type: messages.EventTypeComplete, Message: &answer},
				}
			})
			agent := llm.NewAgent(model, nil, llm.AgentConfig{})
			defer agent.Close()
			execution := &engine.TurnExecution{TurnUI: ui, Config: config, State: &engine.ConversationState{}, SettledOutput: line.SettledOutput}
			cb := execution.Callbacks()
			if (cb.OnAttemptAborted != nil) != (wantCalls == 2) {
				t.Fatalf("abort opt-in = %v, want %v", cb.OnAttemptAborted != nil, wantCalls == 2)
			}
			cb.BeforeFirstRequest = nil
			cb.OnRequestProjection = func(_ int, stats llm.ProjectionStats) { execution.Usage.Project(stats) }
			response, err := agent.Run(context.Background(), &llm.CompletionRequest{RetryPolicy: &llm.RetryPolicy{MaxRetries: 1, MaxElapsed: time.Second, InitialDelay: time.Microsecond, MaxDelay: time.Microsecond}}, cb)
			if calls != wantCalls || (err == nil) != (wantCalls == 2) {
				t.Fatalf("calls=%d err=%v want calls=%d", calls, err, wantCalls)
			}
			if (name == "raw stream" || name == "redirected interactive") && out.String() != "discarded partial" {
				t.Fatalf("stdout was rewritten/replayed: %q", out.String())
			}
			if name == "custom UI" && ui.(*collectingTurnUI).result() != "discarded partial" {
				t.Fatalf("custom output was replayed: %q", ui.(*collectingTurnUI).result())
			}
			if (name == "settled output" || name == "schema") && out.Len() != 0 {
				t.Fatalf("unsettled attempt reached buffered stdout: %q", out.String())
			}
			if wantCalls == 2 {
				if execution.Usage.TotalIn != 170 || execution.Usage.TotalOut != 17 || execution.Usage.Cost().USD != 7 {
					t.Fatalf("live failed usage lost or doubled: %+v", execution.Usage)
				}
				execution.RecordUsage(response)
				if execution.Usage.TotalIn != 170 || execution.Usage.TotalOut != 17 || execution.Usage.Cost().USD != 7 {
					t.Fatalf("settled failed usage lost or doubled: %+v", execution.Usage)
				}
				for _, message := range response.AllMessages {
					if strings.Contains(message.Content, "discarded") || message.IsUsageRecord() && len(message.ToolCalls) != 0 {
						t.Fatalf("failed text/actions entered accepted transcript: %+v", message)
					}
				}
			}
		})
	}
}

func TestTurnRetryMixedBillingRetainsFailedEstimate(t *testing.T) {
	calls := 0
	model := turnRetryStream(func() []*messages.StreamEvent {
		calls++
		if calls == 1 {
			return []*messages.StreamEvent{
				{Type: messages.EventTypeUsage, InputTokens: 80, OutputTokens: 7},
				{Type: messages.EventTypeError, Error: io.ErrUnexpectedEOF},
			}
		}
		answer := turnUsageTestMessage(90, 10, 4)
		answer.Content, answer.StopReason = "accepted", messages.StopReasonEndTurn
		return []*messages.StreamEvent{
			{Type: messages.EventTypeUsage, InputTokens: 90, OutputTokens: 10, CostUSD: 4, CostReported: true},
			{Type: messages.EventTypeComplete, Message: &answer},
		}
	})
	agent := llm.NewAgent(model, nil, llm.AgentConfig{})
	defer agent.Close()
	config := &appconfig.Config{}
	ui := &lineui.LineTurnUI{Config: config, Writer: io.Discard, ErrWriter: io.Discard, SettledOutput: true}
	state := &engine.ConversationState{}
	state.Spend.Add(turnfmt.Cost{USD: 2, Known: true})
	execution := &engine.TurnExecution{TurnUI: ui, Config: config, State: state, SettledOutput: true,
		Usage: turnfmt.Usage{Rates: turnfmt.Rates{Known: true, In: 1, Out: 2}}}
	cb := execution.Callbacks()
	cb.BeforeFirstRequest = nil
	cb.OnRequestProjection = func(_ int, stats llm.ProjectionStats) { execution.Usage.Project(stats) }
	response, err := agent.Run(context.Background(), &llm.CompletionRequest{RetryPolicy: &llm.RetryPolicy{
		MaxRetries: 1, MaxElapsed: time.Second, InitialDelay: time.Microsecond, MaxDelay: time.Microsecond,
	}}, cb)
	if err != nil || calls != 2 {
		t.Fatalf("calls=%d err=%v", calls, err)
	}
	want := turnfmt.Cost{USD: 98, Known: true, Estimated: true}
	if got := execution.Usage.Cost(); got != want {
		t.Fatalf("live cost = %+v, want %+v", got, want)
	}
	in, out, cost := execution.RecordUsage(response)
	if in != 90 || out != 17 || cost != want {
		t.Fatalf("settled usage = %d/%d %+v, want 90/17 %+v", in, out, cost, want)
	}
	if len(response.AllMessages) != 2 || !response.AllMessages[0].IsUsageRecord() || response.AllMessages[0].GetInputTokens() != 80 || response.AllMessages[1].GetInputTokens() != 90 {
		t.Fatalf("per-message usage changed: %+v", response.AllMessages)
	}
	if _, billed := response.AllMessages[0].GetReportedCost(); billed {
		t.Fatal("estimated cost was written into the failed attempt's provider billing")
	}
	if got := state.Spend.Total(); got != (turnfmt.Cost{USD: 100, Known: true, Estimated: true}) {
		t.Fatalf("live session total = %+v", got)
	}
	state.Spend.FinishTurn(cost, true)
	if got := state.Spend.Total(); got != (turnfmt.Cost{USD: 100, Known: true, Estimated: true}) {
		t.Fatalf("settled session total = %+v", got)
	}
}

func TestTUIRetryStaleObserversAndStreamOwnership(t *testing.T) {
	m := newReplModel()
	m.busy, m.turnID = true, 3
	ui := &gotuiTurnUI{model: m, config: &appconfig.Config{}, turnID: 3}
	ui.ModelAttemptStarted(0, 0)
	ui.AppendAssistantText("failed **markdown")
	m.renderPendingMarkdown()
	failedIndex := m.currentAssistant
	ui.ModelAttemptAborted(0, 0, io.ErrUnexpectedEOF)
	if m.currentAssistant != -1 || m.streamRaw.Len() != 0 || m.streamCodeCache != nil || m.streamShown != 0 || !reflect.DeepEqual(m.streamTypewriter, typewriter.Assistant{}) {
		t.Fatal("aborted stream retained typewriter, markdown or cache ownership")
	}
	ui.ModelAttemptStarted(0, 1)
	ui.AppendAssistantText("accepted")
	if m.currentAssistant == failedIndex || len(m.transcript[m.currentAssistant].images) != 0 || m.streamRaw.String() != "accepted" {
		t.Fatal("replacement stream reused failed entry/image ownership")
	}
	m.canceling = true
	ui.ModelRetry(llm.RetryEvent{Waiting: true, RetryCount: 1, NextRetryAt: time.Now().Add(time.Minute)})
	if m.busyLabel() != "canceling" {
		t.Fatalf("retry concealed cancellation: %q", m.busyLabel())
	}
	m.canceling, m.turnID = false, 4
	m.retry = turnfmt.RetryStatus{}
	count, raw := len(m.transcript), m.streamRaw.String()
	ui.ModelAttemptAborted(0, 1, io.ErrUnexpectedEOF)
	ui.ModelRetry(llm.RetryEvent{Waiting: true, RetryCount: 2, NextRetryAt: time.Now()})
	ui.ModelAttemptStarted(0, 2)
	if len(m.transcript) != count || m.streamRaw.String() != raw || m.retry.Waiting {
		t.Fatal("stale observers modified the new turn")
	}
}
