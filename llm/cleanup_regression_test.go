package llm

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/alexschlessinger/pollytool/artifacts"
	"github.com/alexschlessinger/pollytool/messages"
	"github.com/alexschlessinger/pollytool/tools"
)

type cleanupFuncLLM func(context.Context, *CompletionRequest, EventStreamProcessor) <-chan *messages.StreamEvent

func (f cleanupFuncLLM) ChatCompletionStream(ctx context.Context, req *CompletionRequest, processor EventStreamProcessor) <-chan *messages.StreamEvent {
	return f(ctx, req, processor)
}

func cleanupStreamMsg(ctx context.Context, processor EventStreamProcessor, msg messages.ChatMessage) <-chan *messages.StreamEvent {
	ch := make(chan messages.ChatMessage, 1)
	ch <- msg
	close(ch)
	return processor.ProcessMessagesToEvents(ctx, ch)
}

func cleanupStreamErr(ctx context.Context, processor EventStreamProcessor, err error) <-chan *messages.StreamEvent {
	return processor.ProcessMessagesToEvents(ctx, singleErrorMessage(err))
}

func TestOverflowOutputClampingDoesNotReAdmitStagedInput(t *testing.T) {
	calls := 0
	client := cleanupFuncLLM(func(ctx context.Context, req *CompletionRequest, processor EventStreamProcessor) <-chan *messages.StreamEvent {
		calls++
		if calls == 1 {
			// Input (3000) + MaxTokens (4096) > Window (4096), so cutting
			// MaxTokens alone suffices (output > 0, force == false).
			return cleanupStreamErr(ctx, processor, errors.New("This model's maximum context length is 4096 tokens. However, you requested 7096 tokens (3000 in the messages, 4096 in the completion)."))
		}
		return cleanupStreamMsg(ctx, processor, messages.ChatMessage{
			Role:       messages.MessageRoleAssistant,
			Content:    "recovered",
			StopReason: messages.StopReasonEndTurn,
		})
	})
	admits := 0
	agent := NewAgent(client, nil, AgentConfig{})
	defer agent.Close()
	resp, err := agent.Run(context.Background(), &CompletionRequest{
		Model:     "openai/gpt-4o",
		MaxTokens: 4096,
		Messages:  []messages.ChatMessage{{Role: messages.MessageRoleUser, Content: "hello"}},
	}, &AgentCallbacks{
		AdmitInput: func(context.Context) ([]messages.ChatMessage, error) {
			admits++
			if admits == 1 {
				return nil, nil
			}
			return []messages.ChatMessage{{Role: messages.MessageRoleUser, Content: "late peer message"}}, nil
		},
	})
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if resp.Message.Content != "recovered" {
		t.Fatalf("content = %q, want recovered", resp.Message.Content)
	}
	if admits != 1 {
		t.Fatalf("AdmitInput called %d times, want 1 (resend must not admit new input)", admits)
	}
}

func TestPrepareWithdrawsCompactionMarkerOnPostCompactionOverBudget(t *testing.T) {
	client := cleanupFuncLLM(func(ctx context.Context, req *CompletionRequest, processor EventStreamProcessor) <-chan *messages.StreamEvent {
		// Return a huge summary that leaves the compacted request over budget.
		return cleanupStreamMsg(ctx, processor, messages.ChatMessage{
			Role:       messages.MessageRoleAssistant,
			Content:    strings.Repeat("summary ", 2000),
			StopReason: messages.StopReasonEndTurn,
		})
	})
	agent := NewAgent(client, nil, AgentConfig{})
	defer agent.Close()

	var observed []messages.ChatMessage
	history := []messages.ChatMessage{
		{Role: messages.MessageRoleUser, Content: strings.Repeat("old ", 400)},
		{Role: messages.MessageRoleAssistant, Content: strings.Repeat("reply ", 400)},
		{Role: messages.MessageRoleUser, Content: "final"},
	}
	resp, err := agent.Run(context.Background(), &CompletionRequest{
		Model:            "openai/gpt-4o",
		MaxContextTokens: 600,
		Messages:         history,
	}, &AgentCallbacks{
		OnMessage: func(_ int, msg messages.ChatMessage) {
			observed = append(observed, msg)
		},
	})
	if err == nil {
		t.Fatal("expected over-budget error")
	}
	for _, msg := range observed {
		if _, ok := msg.Compaction(); ok {
			t.Fatalf("withdrawn compaction marker leaked to OnMessage: %+v", msg)
		}
	}
	for _, msg := range resp.AllMessages {
		if _, ok := msg.Compaction(); ok {
			t.Fatalf("withdrawn compaction marker leaked to AllMessages: %+v", msg)
		}
	}
}

func TestPrepareKeepsShrinkingCompactionMarkerOnPostCompactionOverBudget(t *testing.T) {
	client := cleanupFuncLLM(func(ctx context.Context, req *CompletionRequest, processor EventStreamProcessor) <-chan *messages.StreamEvent {
		// Shorter than the history it covers, but too long for the budget.
		return cleanupStreamMsg(ctx, processor, messages.ChatMessage{
			Role:       messages.MessageRoleAssistant,
			Content:    strings.Repeat("summary ", 400),
			StopReason: messages.StopReasonEndTurn,
		})
	})
	agent := NewAgent(client, nil, AgentConfig{})
	defer agent.Close()

	var observed int
	history := []messages.ChatMessage{
		{Role: messages.MessageRoleUser, Content: strings.Repeat("old ", 2000)},
		{Role: messages.MessageRoleAssistant, Content: strings.Repeat("reply ", 2000)},
		{Role: messages.MessageRoleUser, Content: "final"},
	}
	resp, err := agent.Run(context.Background(), &CompletionRequest{
		Model:            "openai/gpt-4o",
		MaxContextTokens: 600,
		Messages:         history,
	}, &AgentCallbacks{
		OnMessage: func(_ int, msg messages.ChatMessage) {
			if _, ok := msg.Compaction(); ok {
				observed++
			}
		},
	})
	if _, ok := errors.AsType[*ContextLimitError](err); !ok {
		t.Fatalf("Run error = %v, want ContextLimitError", err)
	}
	kept := 0
	for _, msg := range resp.AllMessages {
		if _, ok := msg.Compaction(); ok {
			kept++
		}
	}
	if kept != 1 || observed != 1 {
		t.Fatalf("shrinking compaction marker: %d in AllMessages, %d observed, want 1 and 1", kept, observed)
	}
}

func TestExecuteToolCallDoesNotMisattributeParentDeadlineToToolTimeout(t *testing.T) {
	reg := tools.NewToolRegistry([]tools.Tool{
		&tools.Func{
			Name: "waiter",
			Run: func(ctx context.Context, _ tools.Args) (string, error) {
				<-ctx.Done()
				return "", ctx.Err()
			},
		},
	})
	defer reg.Close()
	agent := NewAgent(nil, reg, AgentConfig{ToolTimeout: 0})
	defer agent.Close()

	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(10*time.Millisecond))
	defer cancel()
	tc := messages.ChatMessageToolCall{ID: "call-1", Name: "waiter", Arguments: "{}"}
	out, err := agent.executeToolCall(ctx, tc, map[string]any{}, agent.resolveTool("waiter"))
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want DeadlineExceeded", err)
	}
	if strings.Contains(out.Text, "timed out after 0s") {
		t.Fatalf("parent deadline misattributed to ToolTimeout=0: %q", out.Text)
	}
}

func TestPlanCompactionSkipsZeroSavingsClearPoint(t *testing.T) {
	agent := NewAgent(nil, nil, AgentConfig{})
	defer agent.Close()
	req := &CompletionRequest{
		Model:            "openai/gpt-4o",
		MaxContextTokens: 100,
	}
	// Tool result is shorter than clearedNote, so clearing saves <= 0 tokens.
	history := []messages.ChatMessage{
		{Role: messages.MessageRoleUser, Content: "start"},
		{Role: messages.MessageRoleAssistant, ToolCalls: []messages.ChatMessageToolCall{{ID: "t1", Name: "echo"}}},
		{Role: messages.MessageRoleTool, ToolCallID: "t1", ToolName: "echo", Content: "ok"},
		{Role: messages.MessageRoleAssistant, Content: strings.Repeat("word ", 60)},
		{Role: messages.MessageRoleUser, Content: "next"},
	}
	run := &agentRun{
		agent:         agent,
		state:         &runState{shape: newRequestShapeCache(history), images: &imageCache{}},
		msgs:          history,
		summaryFailed: true, // force fallback to clear-only path
	}
	plan := run.planCompaction(req, 95, false, true)
	if !plan.none() {
		t.Fatalf("expected empty plan when clearPoint saves <= 0 tokens, got %+v", plan)
	}
}

func TestSummarizeFallsBackToHalfCutsOnDenseTranscript(t *testing.T) {
	var lengths []int
	client := cleanupFuncLLM(func(ctx context.Context, req *CompletionRequest, processor EventStreamProcessor) <-chan *messages.StreamEvent {
		var size int
		for _, m := range req.Messages {
			size += len(m.Content)
		}
		lengths = append(lengths, size)
		if len(lengths) == 1 {
			return cleanupStreamErr(ctx, processor, errors.New("This model's maximum context length is 4096 tokens. However, your messages resulted in 5000 tokens."))
		}
		return cleanupStreamMsg(ctx, processor, messages.ChatMessage{
			Role:       messages.MessageRoleAssistant,
			Content:    "dense summary",
			StopReason: messages.StopReasonEndTurn,
		})
	})
	agent := NewAgent(client, nil, AgentConfig{})
	defer agent.Close()

	// len(cleared) is ~3600 bytes, well under limit*2 (budget=4096 -> limit~3584 -> limit*2~7168).
	// Previously cuts=[limit*4, limit*2] left zero shorter fallback attempts.
	history := []messages.ChatMessage{
		{Role: messages.MessageRoleUser, Content: strings.Repeat("中", 600)},
		{Role: messages.MessageRoleAssistant, Content: strings.Repeat("文", 600)},
	}
	req := &CompletionRequest{Model: "openai/gpt-4o", MaxContextTokens: 4096}
	summary, _, err := agent.summarize(context.Background(), req, req.Model, history, projectionTools{}, 256, nil)
	if err != nil {
		t.Fatalf("summarize failed on dense transcript: %v (attempts=%v)", err, lengths)
	}
	if summary != "dense summary" || len(lengths) < 2 || lengths[1] >= lengths[0] {
		t.Fatalf("summary=%q lengths=%v, want strictly shorter fallback attempt", summary, lengths)
	}
}

func TestSelectProjectedImagesAllowsDisambiguatedFilenameAndChecksBoundaries(t *testing.T) {
	id1 := "sha256:1111111111111111111111111111111111111111111111111111111111111111"
	id2 := "sha256:2222222222222222222222222222222222222222222222222222222222222222"
	img1 := messages.ContentPart{
		Type: "image", FileName: "image.png",
		Artifact: &artifacts.Ref{ID: id1, Kind: artifacts.KindImage, Name: "image.png", ImageToken: "[image " + id1 + "]"},
	}
	img2 := messages.ContentPart{
		Type: "image", FileName: "image.png",
		Artifact: &artifacts.Ref{ID: id2, Kind: artifacts.KindImage, Name: "image.png", ImageToken: "[image " + id2 + "]"},
	}
	base := []messages.ChatMessage{
		{Role: messages.MessageRoleUser, Parts: []messages.ContentPart{img1}},
		{Role: messages.MessageRoleAssistant, Content: "seen 1"},
		{Role: messages.MessageRoleUser, Parts: []messages.ContentPart{img2}},
		{Role: messages.MessageRoleAssistant, Content: "seen 2"},
	}

	// Disambiguated with stable token: must succeed and select img1 without failing on "image.png".
	sel, err := selectProjectedImages(append(append([]messages.ChatMessage(nil), base...), messages.ChatMessage{
		Role:    messages.MessageRoleUser,
		Content: "compare image.png [image " + id1 + "]",
	}))
	if err != nil {
		t.Fatalf("disambiguated filename prompt failed: %v", err)
	}
	if !sel.selected[[2]int{0, 0}] || sel.selected[[2]int{2, 0}] {
		t.Fatalf("unexpected selection for disambiguated prompt: %+v", sel)
	}

	// Substring inside another filename ("image.png.bak"): must not falsely match "image.png".
	sel, err = selectProjectedImages(append(append([]messages.ChatMessage(nil), base...), messages.ChatMessage{
		Role:    messages.MessageRoleUser,
		Content: "inspect image.png.bak please",
	}))
	if err != nil {
		t.Fatalf("unrelated filename suffix triggered ambiguity: %v", err)
	}
	if sel.selected[[2]int{0, 0}] || sel.selected[[2]int{2, 0}] {
		t.Fatalf("unrelated filename suffix selected stored images: %+v", sel)
	}
}

func TestContainsFilenameMentionBoundaries(t *testing.T) {
	for _, tc := range []struct {
		text string
		want bool
	}{
		{"check chart.png", true},
		{"check chart.png.", true},
		{"what's wrong in chart.png...", true},
		{"what's wrong in chart.png...)", true},
		{"chart.png...and why", true},
		{"check chart.png.. ", true},
		{"check `chart.png` and *chart.png*", true},
		{"see dir/chart.png", true},
		{"ignore new_chart.png, check chart.png...", true},
		{"check chart.png.bak", false},
		{"check chart.png..bak", false},
		{"check new_chart.png", false},
		{"check old-chart.png", false},
		{"check chart.png_v2", false},
		{"check _chart.png_", false}, // deliberately unmatched: '_' stays an identifier byte
	} {
		if got := containsFilenameMention(tc.text, "chart.png"); got != tc.want {
			t.Errorf("containsFilenameMention(%q, %q) = %v, want %v", tc.text, "chart.png", got, tc.want)
		}
	}
}

func TestBoundMessageDoesNotDuplicateMiddleOnManyTinyParts(t *testing.T) {
	store := newTestArtifactStore()
	parts := make([]messages.ContentPart, 200)
	for i := range parts {
		parts[i] = messages.ContentPart{Type: "text", Text: "x"}
	}
	// 200 1-byte parts = 200 ceiling tokens (> 180), while joined string is 399 bytes (~100 tokens)
	// and budgetBytes after receipt (~72 tokens) is (180-72)*4 = 432 >= 399.
	msg := messages.ChatMessage{Role: messages.MessageRoleUser, Parts: parts}
	bounded, err := BoundMessage(context.Background(), store, msg, 180, true)
	if err != nil {
		t.Fatalf("BoundMessage failed: %v", err)
	}
	text := messageText(bounded)
	if strings.Contains(text, "\n...\n") {
		t.Fatalf("BoundMessage inserted omission marker when joined text fit whole: %q", text)
	}
	if strings.Count(text, "x") != 200 {
		t.Fatalf("BoundMessage altered or duplicated content: got %d x's, want 200", strings.Count(text, "x"))
	}
}
