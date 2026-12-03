package bench

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/alexschlessinger/pollytool/llm/internal/contract"
	"github.com/alexschlessinger/pollytool/messages"
	"github.com/alexschlessinger/pollytool/schema"
	"github.com/alexschlessinger/pollytool/tools"
)

type stubTool string

func (s stubTool) GetSchema() *schema.ToolSchema {
	return schema.Tool(string(s), string(s), schema.Params{})
}
func (s stubTool) Execute(context.Context, map[string]any) (string, error) { return "", nil }
func (s stubTool) GetName() string                                         { return string(s) }
func (s stubTool) GetType() string                                         { return "native" }
func (s stubTool) GetSource() string                                       { return "bench" }

func makeTools(names ...string) []tools.Tool {
	out := make([]tools.Tool, len(names))
	for i, n := range names {
		out[i] = stubTool(n)
	}
	return out
}

func collectStream(ctx context.Context, p Provider, req *contract.CompletionRequest) (messages.ChatMessage, error) {
	ch := p.ChatCompletionStream(ctx, req, messages.NewStreamProcessor())
	var final messages.ChatMessage
	var gotComplete bool
	for ev := range ch {
		if ev.Type == messages.EventTypeError {
			return messages.ChatMessage{}, ev.Error
		}
		if ev.Type == messages.EventTypeComplete && ev.Message != nil {
			final = *ev.Message
			gotComplete = true
		}
	}
	if !gotComplete {
		return messages.ChatMessage{}, errors.New("stream ended without complete event")
	}
	return final, nil
}

func TestListModels(t *testing.T) {
	name := "unit-list-models"
	ctrl := Install(name, Config{ContextTokens: 32000, OutputTokens: 4000})
	defer Uninstall(name)

	if ctrl.Speed() != 1 {
		t.Fatalf("default speed = %d, want 1", ctrl.Speed())
	}

	cat, err := ListModels(context.Background(), nil, contract.ModelTarget{Model: name})
	if err != nil {
		t.Fatalf("ListModels(%q) error: %v", name, err)
	}
	if len(cat.Models) != 1 || cat.Models[0].ID != name {
		t.Fatalf("unexpected catalog: %+v", cat.Models)
	}
	if cat.Models[0].ContextTokens == nil || *cat.Models[0].ContextTokens != 32000 {
		t.Fatalf("ContextTokens = %v, want 32000", cat.Models[0].ContextTokens)
	}
	if cat.Models[0].Tools == nil || !*cat.Models[0].Tools {
		t.Fatalf("expected Tools=true")
	}

	if _, err := ListModels(context.Background(), nil, contract.ModelTarget{Model: "missing-model"}); !errors.Is(err, contract.ErrModelMetadataUnknown) {
		t.Fatalf("ListModels(missing) err = %v, want ErrModelMetadataUnknown", err)
	}

	allCat, err := ListModels(context.Background(), nil, contract.ModelTarget{})
	if err != nil {
		t.Fatalf("ListModels(all) error: %v", err)
	}
	found := false
	for _, m := range allCat.Models {
		if m.ID == name {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("ListModels(all) did not include %q", name)
	}
}

func TestParentChildCompactionAndDelivery(t *testing.T) {
	name := "unit-scenarios"
	ctrl := Install(name, Config{Seed: 1, Headless: true, Speed: 16})
	defer Uninstall(name)
	p := NewProvider()
	ctx := context.Background()

	parentTools := makeTools(
		"read_file",
		"edit_file",
		"write_file",
		"list_dir",
		"bash",
		"update_todos",
		"set_session_title",
		"spawn_agent",
		"wait_agent",
	)

	// Turn 1 (archetype 0): round 0 tool calls including set_session_title.
	msg, err := collectStream(ctx, p, &contract.CompletionRequest{
		Model:    name,
		Tools:    parentTools,
		Messages: []messages.ChatMessage{{Role: messages.MessageRoleUser, Content: "Optimize frame diff"}},
	})
	if err != nil {
		t.Fatalf("parent round 0 error: %v", err)
	}
	if msg.StopReason != messages.StopReasonToolUse || len(msg.ToolCalls) < 3 {
		t.Fatalf("unexpected round 0 result: stop=%v calls=%d", msg.StopReason, len(msg.ToolCalls))
	}
	hasTitle := false
	for _, tc := range msg.ToolCalls {
		if tc.Name == "set_session_title" {
			hasTitle = true
		}
	}
	if !hasTitle {
		t.Fatalf("expected set_session_title on turn 1 round 0, got %+v", msg.ToolCalls)
	}

	// Child request (no spawn_agent in tools): round 0 + round 1.
	childTools := makeTools("read_file", "bash", "list_dir")
	childRound0, err := collectStream(ctx, p, &contract.CompletionRequest{
		Model:    name,
		Tools:    childTools,
		Messages: []messages.ChatMessage{{Role: messages.MessageRoleUser, Content: "Inspect cache"}},
	})
	if err != nil {
		t.Fatalf("child round 0 error: %v", err)
	}
	if childRound0.StopReason != messages.StopReasonToolUse || len(childRound0.ToolCalls) != 2 {
		t.Fatalf("unexpected child round 0: stop=%v calls=%d", childRound0.StopReason, len(childRound0.ToolCalls))
	}

	childRound1, err := collectStream(ctx, p, &contract.CompletionRequest{
		Model: name,
		Tools: childTools,
		Messages: []messages.ChatMessage{
			{Role: messages.MessageRoleUser, Content: "Inspect cache"},
			childRound0,
			{Role: messages.MessageRoleTool, ToolCallID: childRound0.ToolCalls[0].ID, Content: "ok"},
		},
	})
	if err != nil {
		t.Fatalf("child round 1 error: %v", err)
	}
	if childRound1.StopReason != messages.StopReasonEndTurn || !strings.Contains(childRound1.Content, "Worker Audit Findings") {
		t.Fatalf("unexpected child round 1: stop=%v content=%q", childRound1.StopReason, childRound1.Content)
	}

	// Synthetic swarm delivery continuation.
	deliveryMsg := messages.ChatMessage{
		Role:     messages.MessageRoleUser,
		Content:  "Worker reported findings.",
		Metadata: map[string]any{messages.MetadataKeyAgentSynthetic: true},
	}
	deliveryReply, err := collectStream(ctx, p, &contract.CompletionRequest{
		Model:    name,
		Tools:    parentTools,
		Messages: []messages.ChatMessage{{Role: messages.MessageRoleUser, Content: "Delegate"}, deliveryMsg},
	})
	if err != nil {
		t.Fatalf("synthetic delivery error: %v", err)
	}
	if deliveryReply.StopReason != messages.StopReasonEndTurn {
		t.Fatalf("expected EndTurn for delivery reply, got %v", deliveryReply.StopReason)
	}

	// Compaction summary request (no tools, <transcript> prompt).
	compactReply, err := collectStream(ctx, p, &contract.CompletionRequest{
		Model: name,
		Messages: []messages.ChatMessage{
			{Role: messages.MessageRoleSystem, Content: "You compact a conversation into a concise summary."},
			{Role: messages.MessageRoleUser, Content: "<transcript>\nuser: hi\n</transcript>\nSummarize the conversation above."},
		},
	})
	if err != nil {
		t.Fatalf("compaction error: %v", err)
	}
	if compactReply.StopReason != messages.StopReasonEndTurn || !strings.Contains(compactReply.Content, "Compacted Benchmark Context") {
		t.Fatalf("unexpected compaction reply: %+v", compactReply)
	}

	// In-place compaction request (non-empty tools + internal compaction instruction).
	inPlaceReply, err := collectStream(ctx, p, &contract.CompletionRequest{
		Model: name,
		Tools: parentTools,
		Messages: []messages.ChatMessage{
			{Role: messages.MessageRoleUser, Content: "Earlier prompt"},
			{Role: messages.MessageRoleUser, Content: "This is an internal compaction instruction, not a user request."},
		},
	})
	if err != nil {
		t.Fatalf("in-place compaction error: %v", err)
	}
	if inPlaceReply.StopReason != messages.StopReasonEndTurn || !strings.Contains(inPlaceReply.Content, "Compacted Benchmark Context") {
		t.Fatalf("unexpected in-place compaction reply: %+v", inPlaceReply)
	}

	snap := ctrl.Snapshot()
	if snap.ChildTurns != 1 || snap.Compactions != 2 || snap.ParentTurns < 1 {
		t.Fatalf("unexpected stats snapshot: %+v", snap)
	}
}

func TestPauseAndCancel(t *testing.T) {
	name := "unit-pause-cancel"
	ctrl := Install(name, Config{Headless: false, Speed: 1})
	defer Uninstall(name)
	ctrl.SetPaused(true)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := collectStream(ctx, NewProvider(), &contract.CompletionRequest{
			Model:    name,
			Tools:    makeTools("spawn_agent"),
			Messages: []messages.ChatMessage{{Role: messages.MessageRoleUser, Content: "Paused turn"}},
		})
		done <- err
	}()

	select {
	case err := <-done:
		t.Fatalf("expected stream to block while paused, got %v", err)
	case <-time.After(25 * time.Millisecond):
	}

	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("expected error after cancel while paused")
		}
	case <-time.After(time.Second):
		t.Fatal("stream did not unblock on cancel")
	}
}
