package tui

import (
	"context"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/appconfig"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/engine"
	"strings"
	"testing"
	"time"

	"github.com/alexschlessinger/pollytool/llm"
	"github.com/alexschlessinger/pollytool/messages"
	"github.com/alexschlessinger/pollytool/swarm"
)

func TestContextSessionUsageCountsRecordedRequests(t *testing.T) {
	first := turnUsageTestMessage(60_000, 200)
	first.SetPromptCacheUsage(30_000, 0)
	tool := turnUsageTestMessage(999_999, 999_999)
	tool.Role = messages.MessageRoleTool // A delivered child result is not a parent request.
	history := []messages.ChatMessage{
		{Role: messages.MessageRoleUser, Content: "question"}, first, tool,
		turnUsageTestMessage(1_000, 100).UsageRecord(), // Compaction summary request.
		(messages.Compaction{Summary: "summary"}).Message(),
		turnUsageTestMessage(9_000, 50).UsageRecord(), // Discarded retry response.
		turnUsageTestMessage(24_000, 300),
	}
	snapshot, err := engine.CollectContextSnapshot(context.Background(), &appconfig.Config{SchemaPath: "schema.json"}, &engine.ConversationState{}, history)
	if err != nil {
		t.Fatal(err)
	}
	usage := snapshot.Usage.Parent
	if usage.Input.Tokens != 94_000 || usage.Output.Tokens != 650 || usage.Input.Missing || usage.Output.Missing {
		t.Fatalf("parent cumulative usage = %+v", usage)
	}
	if len(snapshot.Trend) != 2 || snapshot.Trend[1].Tokens != 24_000 {
		t.Fatalf("cumulative usage changed the parent context trend: %+v", snapshot.Trend)
	}
}

func TestContextSessionUsageCountsEveryExecutionOnce(t *testing.T) {
	usage := func(input, output int) swarm.Usage {
		return swarm.Usage{Samples: 2, InputTokens: &input, OutputTokens: &output}
	}
	state := &swarm.State{
		Members: map[string]*swarm.Member{"worker": {ID: "worker", Execution: "followup"}},
		Executions: map[string]*swarm.Execution{
			"first": {Member: "worker", Status: "completed", Usage: usage(10_000, 100),
				Result: &swarm.AgentResult{Usage: usage(10_000, 100)}},
			"followup": {Member: "worker", Status: "running", Generation: 3, Usage: usage(20_000, 200)},
			"failed":   {Member: "failed", Status: "failed", Usage: usage(3_000, 30)},
			"released": {Member: "released", Status: "completed", Usage: usage(4_000, 40)},
			"workflow": {Member: "workflow", Workflow: "report", Status: "completed", Usage: usage(5_000, 50)},
			"waiting":  {Member: "waiting", Status: "waiting", Usage: usage(6_000, 60)},
			"new":      {Member: "new", Status: "running"},
		},
	}
	var total engine.ContextSessionUsage
	total.AddExecutions(state)
	if got := total.Subagents; got.Input.Tokens != 48_000 || got.Output.Tokens != 480 || got.Input.Missing || got.Output.Missing {
		t.Fatalf("subagent usage = %+v", got)
	}
}

func TestContextSessionUsagePartialAndZero(t *testing.T) {
	for _, tc := range []struct {
		name    string
		history []messages.ChatMessage
		input   string
		output  string
		partial bool
	}{
		{name: "no requests", input: "0", output: "0"},
		{name: "reported zero", history: []messages.ChatMessage{turnUsageTestMessage(0, 0)}, input: "0", output: "0"},
		{name: "unknown", history: []messages.ChatMessage{{Role: messages.MessageRoleAssistant}}, input: "—", output: "—", partial: true},
		{name: "one missing count", history: []messages.ChatMessage{{Role: messages.MessageRoleAssistant, Metadata: map[string]any{messages.MetadataKeyInputTokens: 1200}}}, input: "1.2k", output: "—", partial: true},
		{name: "partial", history: []messages.ChatMessage{turnUsageTestMessage(1200, 30), {Role: messages.MessageRoleAssistant}}, input: "≥1.2k", output: "≥30", partial: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var usage engine.ContextSessionUsage
			for _, msg := range tc.history {
				usage.Parent.AddMessage(msg)
			}
			if usage.Parent.Input.Text() != tc.input || usage.Parent.Output.Text() != tc.output {
				t.Fatalf("usage = %+v, want %s / %s", usage, tc.input, tc.output)
			}
			if text := strings.Join(usage.Details(), "\n"); strings.Contains(text, "partial") != tc.partial {
				t.Fatalf("partial reporting = %q", text)
			}
		})
	}
	input, output := 4000, 40
	var usage engine.ContextSessionUsage
	usage.Parent.AddMessage(turnUsageTestMessage(1200, 30))
	usage.AddExecutions(&swarm.State{Executions: map[string]*swarm.Execution{
		"known":   {Usage: swarm.Usage{Samples: 1, InputTokens: &input, OutputTokens: &output}},
		"partial": {Usage: swarm.Usage{Samples: 2, OutputTokens: &output}},
	}})
	total := usage.Parent.Plus(usage.Subagents)
	if usage.Subagents.Input.Text() != "≥4.0k" || total.Input.Text() != "≥5.2k" || total.Output.Text() != "110" {
		t.Fatalf("partial execution did not propagate to total: %+v", usage)
	}
}

func TestContextSessionUsageLiveSwarmRefresh(t *testing.T) {
	r := newSwarmTestREPL(t, integrationModel(func(context.Context, *llm.CompletionRequest) messages.ChatMessage {
		msg := spawnTestReply("done")
		msg.SetTokenUsage(4000, 40)
		return msg
	}), nil)
	ctx := context.Background()
	launch := func() {
		t.Helper()
		if _, err := r.state.Swarm.Agent(ctx, "", swarm.AgentRequest{Task: "inspect", Label: "Reader", ReadOnly: true}); err != nil {
			t.Fatal(err)
		}
		waitSwarmIdle(t, r.state.Swarm)
	}
	launch()
	testAddMessages(t, r.state.Session, []messages.ChatMessage{turnUsageTestMessage(1200, 30)})
	r.OpenContextPopover()
	m := r.focusedPanelModal()
	d := m.context
	if got := d.snapshot.Usage.Subagents; got.Input.Tokens != 4000 || got.Output.Tokens != 40 {
		t.Fatalf("initial worker usage = %+v", got)
	}
	launch()
	now := time.Now()
	d.nextRead = now.Add(-time.Second)
	r.refreshContextPopover(now)
	select {
	case result := <-d.pending:
		d.pending <- result
	case <-time.After(5 * time.Second):
		t.Fatal("usage refresh did not finish")
	}
	r.refreshContextPopover(now.Add(10 * time.Millisecond))
	total := d.snapshot.Usage.Parent.Plus(d.snapshot.Usage.Subagents)
	if d.snapshot.Usage.Subagents.Input.Tokens != 8000 || total.Input.Tokens != 9200 || total.Output.Tokens != 110 || total.Input.Missing || total.Output.Missing {
		t.Fatalf("refreshed usage = %+v", d.snapshot.Usage)
	}
	text := strings.Join(m.details, "\n")
	for _, want := range []string{"Session usage", "↑ input", "↓ output", "Parent", "Subagents", "Total", "9.2k", "110"} {
		if !strings.Contains(text, want) {
			t.Fatalf("missing %q from report:\n%s", want, text)
		}
	}
	r.closePanels()

	// A failed coordination read must not hide the parent's context statistics
	// or present unavailable child usage as a complete zero.
	if err := r.state.Session.Close(); err != nil {
		t.Fatal(err)
	}
	snapshot, err := engine.CollectContextSnapshot(ctx, &appconfig.Config{SchemaPath: "schema.json"}, r.state, []messages.ChatMessage{turnUsageTestMessage(1200, 30)})
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.Usage.Err == nil || snapshot.Usage.Parent.Input.Text() != "1.2k" || snapshot.Usage.Subagents.Input.Text() != "—" || snapshot.Usage.Parent.Plus(snapshot.Usage.Subagents).Input.Text() != "≥1.2k" {
		t.Fatalf("unavailable worker usage = %+v", snapshot.Usage)
	}
	if text := strings.Join(snapshot.Details(), "\n"); !strings.Contains(text, "Subagent usage unavailable") {
		t.Fatalf("missing worker read error: %s", text)
	}
}
