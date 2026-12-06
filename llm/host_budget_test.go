package llm

import (
	"context"
	"io"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/alexschlessinger/pollytool/messages"
	"github.com/alexschlessinger/pollytool/tools"
)

func TestReadOnlyBuiltinNamesOmitsRestoreArtifact(t *testing.T) {
	store := newTestArtifactStore()
	reg := tools.NewToolRegistry(nil)
	defer reg.Close()

	agent := NewAgent(nil, reg, AgentConfig{
		ArtifactStore: store,
		Builtins:      readOnlyBuiltinNames(),
	})
	defer agent.Close()

	if _, ok := agent.ToolRegistry().Get(BuiltinRestoreArtifact); ok {
		t.Fatal("readOnlyBuiltinNames installed restore_artifact")
	}
	for _, want := range []string{BuiltinListArtifacts, BuiltinReadArtifact, BuiltinReadTranscript} {
		if _, ok := agent.ToolRegistry().Get(want); !ok {
			t.Fatalf("readOnlyBuiltinNames missing %s", want)
		}
	}
}

func TestEstimateContextFloorMatchesAgentProjection(t *testing.T) {
	store := newTestArtifactStore()
	reg := tools.NewToolRegistry([]tools.Tool{
		&tools.Func{Name: "alpha", Desc: "first tool", Run: func(context.Context, tools.Args) (string, error) { return "ok", nil }},
	})
	defer reg.Close()

	prompt := "You are a concise assistant."
	model := "openai/gpt-5.4"
	probe := messages.ChatMessage{Role: messages.MessageRoleUser, Content: "x"}

	for _, tc := range []struct {
		name          string
		builtins      []string
		withArtifacts bool
		disableTools  bool
	}{
		{name: "read-only builtins with artifacts", builtins: readOnlyBuiltinNames(), withArtifacts: true},
		{name: "no builtins with tools", builtins: []string{}, withArtifacts: false},
		{name: "disabled tools", builtins: []string{}, withArtifacts: false, disableTools: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			floor, err := EstimateContextFloor(ContextFloorOptions{
				Registry:      reg,
				Builtins:      tc.builtins,
				WithArtifacts: tc.withArtifacts,
				DisableTools:  tc.disableTools,
				Model:         model,
				SystemPrompt:  prompt,
			})
			if err != nil {
				t.Fatalf("EstimateContextFloor: %v", err)
			}

			cfg := AgentConfig{
				Builtins:     tc.builtins,
				DisableTools: tc.disableTools,
			}
			if tc.withArtifacts {
				cfg.ArtifactStore = store
			}
			agent := NewAgent(nil, reg, cfg)
			defer agent.Close()

			var actual int
			veto := context.Canceled
			_, _ = agent.Run(context.Background(), &CompletionRequest{
				Model: model,
				Messages: []messages.ChatMessage{
					{Role: messages.MessageRoleSystem, Content: prompt},
					probe,
				},
			}, &AgentCallbacks{
				BeforeFirstRequest: func(stats ProjectionStats) error {
					actual = stats.RequestEstimatedTokens - EstimateMessageTokens(probe)
					return veto
				},
			})
			if floor != actual {
				t.Fatalf("EstimateContextFloor = %d, want exact agent projection overhead %d", floor, actual)
			}
		})
	}
}

func TestBoundMessageStoresArtifactAndRespectsReadable(t *testing.T) {
	store := newTestArtifactStore()
	body := strings.Repeat("hello世界 ", 600)
	msg := messages.ChatMessage{Role: messages.MessageRoleUser, Content: body}

	// Under budget: returned unchanged.
	same, err := BoundMessage(context.Background(), store, msg, EstimateMessageTokens(msg)+10, true)
	if err != nil {
		t.Fatalf("BoundMessage under budget: %v", err)
	}
	if same.Content != body || len(same.Parts) != 0 {
		t.Fatal("under-budget message was modified")
	}

	for _, readable := range []bool{true, false} {
		bounded, err := BoundMessage(context.Background(), store, msg, 120, readable)
		if err != nil {
			t.Fatalf("BoundMessage(readable=%v): %v", readable, err)
		}
		if !utf8.ValidString(bounded.Content) {
			t.Fatalf("BoundMessage(readable=%v) produced invalid UTF-8", readable)
		}
		if got := EstimateMessageTokens(bounded); got > 120 {
			t.Fatalf("bounded tokens = %d, want <= 120", got)
		}
		if len(bounded.Parts) != 1 || bounded.Parts[0].Artifact == nil {
			t.Fatalf("expected artifact part, got %+v", bounded.Parts)
		}
		hasToolHint := strings.Contains(bounded.Content, BuiltinReadArtifact)
		if hasToolHint != readable {
			t.Fatalf("readable=%v: receipt has read_artifact hint = %v (%q)", readable, hasToolHint, bounded.Content)
		}
		rc, err := store.Open(context.Background(), bounded.Parts[0].Artifact.ID)
		if err != nil {
			t.Fatalf("open stored artifact: %v", err)
		}
		raw, _ := io.ReadAll(rc)
		_ = rc.Close()
		if string(raw) != body {
			t.Fatal("stored artifact bytes do not match original message")
		}
	}
}

func TestBoundMessageReplacesTextPartsAndRejectsTinyBudgets(t *testing.T) {
	t.Run("replaces original text parts while preserving non-text parts", func(t *testing.T) {
		store := newTestArtifactStore()
		big := strings.Repeat("multimodal-body ", 500)
		msg := messages.ChatMessage{
			Role: messages.MessageRoleUser,
			Parts: []messages.ContentPart{
				{Type: "text", Text: big},
				{Type: "image_base64", ImageData: "cG5n", MimeType: "image/png"},
			},
		}
		// Include image tokens (~256) + bounded text (~120).
		const limit = messages.EstimatedImageTokens + 140
		bounded, err := BoundMessage(context.Background(), store, msg, limit, true)
		if err != nil {
			t.Fatalf("BoundMessage(multimodal): %v", err)
		}
		if got := EstimateMessageTokens(bounded); got > limit {
			t.Fatalf("bounded multimodal tokens = %d, want <= %d", got, limit)
		}
		if bounded.Content != "" {
			t.Fatalf("multimodal bounded.Content = %q, want empty (text stored in text part)", bounded.Content)
		}
		var textParts, imageParts, artifactParts int
		for _, p := range bounded.Parts {
			switch p.Type {
			case "text":
				textParts++
				if strings.Contains(p.Text, strings.Repeat("multimodal-body ", 100)) {
					t.Fatal("original full text remained in text part")
				}
				if !strings.Contains(p.Text, BuiltinReadArtifact) {
					t.Fatalf("bounded text part missing receipt: %q", p.Text)
				}
			case "image_base64":
				imageParts++
			case "artifact":
				artifactParts++
				rc, err := store.Open(context.Background(), p.Artifact.ID)
				if err != nil {
					t.Fatalf("open stored artifact: %v", err)
				}
				raw, _ := io.ReadAll(rc)
				_ = rc.Close()
				if string(raw) != big {
					t.Fatal("stored artifact did not preserve full text part")
				}
			}
		}
		if textParts != 1 || imageParts != 1 || artifactParts != 1 {
			t.Fatalf("parts counts = text:%d image:%d artifact:%d, want 1/1/1", textParts, imageParts, artifactParts)
		}
	})

	t.Run("errors without storing when budget cannot fit receipt", func(t *testing.T) {
		store := newTestArtifactStore()
		msg := messages.ChatMessage{Role: messages.MessageRoleUser, Content: strings.Repeat("x", 1000)}
		got, err := BoundMessage(context.Background(), store, msg, 10, true)
		if err == nil {
			t.Fatalf("expected error for maxTokens=10, got bounded message (%d tokens): %q", EstimateMessageTokens(got), got.Content)
		}
		if len(store.blobs) != 0 {
			t.Fatalf("store received %d blobs despite budget error", len(store.blobs))
		}
	})
}

func TestDisableToolsFlattensPriorToolBlocksAfterCompaction(t *testing.T) {
	var sent []messages.ChatMessage
	client := ownershipLLM(func(_ context.Context, req *CompletionRequest) messages.ChatMessage {
		sent = append([]messages.ChatMessage(nil), req.Messages...)
		return messages.ChatMessage{Role: messages.MessageRoleAssistant, Content: "summary", StopReason: messages.StopReasonEndTurn}
	})

	agent := NewAgent(client, nil, AgentConfig{DisableTools: true})
	defer agent.Close()

	history := []messages.ChatMessage{
		{Role: messages.MessageRoleUser, Content: "check status"},
		{
			Role:       messages.MessageRoleAssistant,
			TextBlocks: []messages.AssistantText{{Phase: messages.PhaseCommentary, Text: "Checking now."}},
			ToolCalls:  []messages.ChatMessageToolCall{{ID: "c1", Name: "status", Arguments: `{"verbose":true}`}},
			StopReason: messages.StopReasonToolUse,
		},
		{Role: messages.MessageRoleTool, ToolCallID: "c1", ToolName: "status", Content: strings.Repeat("HUGE-CLEARED-PAYLOAD ", 200)},
		messages.Compaction{ClearThrough: "c1"}.Message(),
		{Role: messages.MessageRoleAssistant, Content: "all good"},
		{Role: messages.MessageRoleUser, Content: "relay this"},
	}

	if _, err := agent.Run(context.Background(), &CompletionRequest{Messages: history}, nil); err != nil {
		t.Fatalf("Run: %v", err)
	}

	var sawCalled, sawResult bool
	for _, msg := range sent {
		if len(msg.ToolCalls) > 0 || msg.Role == messages.MessageRoleTool {
			t.Fatalf("DisableTools request still contained raw tool block: %+v", msg)
		}
		text := msg.GetContent()
		if strings.Contains(text, "HUGE-CLEARED-PAYLOAD") {
			t.Fatal("cleared tool payload leaked through DisableTools flattening")
		}
		if msg.Role == messages.MessageRoleAssistant && strings.Contains(text, "Tool call c1 (status):") {
			sawCalled = true
			if !strings.Contains(text, "Checking now.") {
				t.Fatalf("commentary TextBlocks lost during flattening: %q", text)
			}
		}
		if msg.Role == messages.MessageRoleUser && strings.Contains(text, "Result of tool call c1 (status):") {
			sawResult = true
			if synthetic, _ := msg.Metadata[messages.MetadataKeyAgentSynthetic].(bool); !synthetic {
				t.Fatalf("flattened tool result missing synthetic metadata: %+v", msg.Metadata)
			}
		}
	}
	if !sawCalled || !sawResult {
		t.Fatalf("expected flattened call and result in sent messages (called=%v result=%v): %+v", sawCalled, sawResult, sent)
	}
	// Ensure caller history was not mutated.
	if len(history[1].ToolCalls) != 1 || history[2].Role != messages.MessageRoleTool || history[2].Metadata != nil {
		t.Fatal("caller history was mutated")
	}
	if !slices.Equal(readOnlyBuiltinNames(), []string{BuiltinListArtifacts, BuiltinReadArtifact, BuiltinReadTranscript}) {
		t.Fatalf("unexpected readOnlyBuiltinNames: %v", readOnlyBuiltinNames())
	}
}

func TestEstimateContextFloorMatchesPreviewAcrossBashSchemaChange(t *testing.T) {
	const model = "openai/gpt-5.4"
	const prompt = "You are a concise assistant."

	t.Run("root registry loading read_file after bash", func(t *testing.T) {
		reg := tools.NewToolRegistry(nil, tools.WithNativeToolsOptIn(), tools.WithUnsafeNoSandbox())
		defer reg.Close()
		if _, err := reg.LoadToolAuto("bash"); err != nil {
			t.Fatalf("LoadToolAuto(bash): %v", err)
		}

		beforeFloor, err := EstimateContextFloor(ContextFloorOptions{
			Registry:     reg,
			Builtins:     []string{},
			Model:        model,
			SystemPrompt: prompt,
		})
		if err != nil {
			t.Fatalf("EstimateContextFloor(before): %v", err)
		}

		var previewFloor int
		if _, err := reg.LoadToolAutoChecked(context.Background(), "read_file", func(preview *tools.ToolRegistry) error {
			var err error
			previewFloor, err = EstimateContextFloor(ContextFloorOptions{
				Registry:     preview,
				Builtins:     []string{},
				Model:        model,
				SystemPrompt: prompt,
			})
			return err
		}); err != nil {
			t.Fatalf("LoadToolAutoChecked(read_file): %v", err)
		}

		afterFloor, err := EstimateContextFloor(ContextFloorOptions{
			Registry:     reg,
			Builtins:     []string{},
			Model:        model,
			SystemPrompt: prompt,
		})
		if err != nil {
			t.Fatalf("EstimateContextFloor(after): %v", err)
		}
		if previewFloor <= beforeFloor {
			t.Fatalf("previewFloor = %d, want > beforeFloor %d", previewFloor, beforeFloor)
		}
		if previewFloor != afterFloor {
			t.Fatalf("previewFloor = %d, want exact post-commit afterFloor %d", previewFloor, afterFloor)
		}
	})

	t.Run("derived registry hiding read_file loading view_image", func(t *testing.T) {
		parent := tools.NewToolRegistry(nil, tools.WithNativeToolsOptIn(), tools.WithUnsafeNoSandbox())
		defer parent.Close()
		if _, err := parent.LoadToolAuto("bash"); err != nil {
			t.Fatalf("parent LoadToolAuto(bash): %v", err)
		}
		if _, err := parent.LoadToolAuto("read_file"); err != nil {
			t.Fatalf("parent LoadToolAuto(read_file): %v", err)
		}
		child := parent.Derive(tools.DenyTools("read_file"))
		defer child.Close()

		var previewFloor int
		if _, err := child.LoadToolAutoChecked(context.Background(), "view_image", func(preview *tools.ToolRegistry) error {
			var err error
			previewFloor, err = EstimateContextFloor(ContextFloorOptions{
				Registry:     preview,
				Builtins:     []string{},
				Model:        model,
				SystemPrompt: prompt,
			})
			return err
		}); err != nil {
			t.Fatalf("child LoadToolAutoChecked(view_image): %v", err)
		}

		afterFloor, err := EstimateContextFloor(ContextFloorOptions{
			Registry:     child,
			Builtins:     []string{},
			Model:        model,
			SystemPrompt: prompt,
		})
		if err != nil {
			t.Fatalf("EstimateContextFloor(child after): %v", err)
		}
		if previewFloor != afterFloor {
			t.Fatalf("previewFloor = %d, want exact post-commit child afterFloor %d", previewFloor, afterFloor)
		}
	})
}
