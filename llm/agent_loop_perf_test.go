package llm

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/alexschlessinger/pollytool/artifacts"
	"github.com/alexschlessinger/pollytool/llm/anthropic"
	"github.com/alexschlessinger/pollytool/llm/codex"
	"github.com/alexschlessinger/pollytool/llm/gemini"
	"github.com/alexschlessinger/pollytool/llm/openai"
	"github.com/alexschlessinger/pollytool/llm/openrouter"
	"github.com/alexschlessinger/pollytool/messages"
	"github.com/alexschlessinger/pollytool/tools"
	"github.com/alexschlessinger/pollytool/tools/sandbox"
)

func TestCommitRequestSnapshotIsolationAndLifecycle(t *testing.T) {
	t.Run("callback mutation does not corrupt agent state", func(t *testing.T) {
		model := &promptCacheRecordingLLM{responses: []messages.ChatMessage{
			{
				Role: messages.MessageRoleAssistant, StopReason: messages.StopReasonToolUse,
				Content:   "step 1",
				ToolCalls: []messages.ChatMessageToolCall{{ID: "c1", Name: "work", Arguments: `{"a":1}`}},
				Metadata:  map[string]any{"nested": map[string]any{"k": "v1"}},
			},
			{
				Role: messages.MessageRoleAssistant, StopReason: messages.StopReasonToolUse,
				Content:   "step 2",
				ToolCalls: []messages.ChatMessageToolCall{{ID: "c2", Name: "work", Arguments: `{"a":2}`}},
				Metadata:  map[string]any{"nested": map[string]any{"k": "v2"}},
			},
			{Role: messages.MessageRoleAssistant, Content: "done", StopReason: messages.StopReasonEndTurn},
		}}
		registry := tools.NewToolRegistry([]tools.Tool{&tools.Func{
			Name: "work",
			Run:  func(context.Context, tools.Args) (string, error) { return "ok", nil },
		}})
		defer registry.Close()
		agent := NewAgent(model, registry, AgentConfig{MaxIterations: 5})
		defer agent.Close()

		admittedOnce := false
		resp, err := agent.Run(context.Background(), &CompletionRequest{Messages: messages.User("start")}, &AgentCallbacks{
			AdmitInput: func(context.Context) ([]messages.ChatMessage, error) {
				if admittedOnce {
					return nil, nil
				}
				admittedOnce = true
				return messages.User("peer input"), nil
			},
			Checkpoint: func(_ context.Context, cp AgentCheckpoint) error {
				if !cp.Request {
					return nil
				}
				// Mutate every field and append past the slice to test cap clipping.
				for i := range cp.Generated {
					cp.Generated[i].Content = "corrupted"
					if cp.Generated[i].Metadata != nil {
						cp.Generated[i].Metadata["tampered"] = true
						if nested, ok := cp.Generated[i].Metadata["nested"].(map[string]any); ok {
							nested["k"] = "corrupted"
						}
					}
					if len(cp.Generated[i].ToolCalls) > 0 {
						cp.Generated[i].ToolCalls[0].Arguments = "corrupted"
					}
				}
				_ = append(cp.Generated, messages.ChatMessage{Role: messages.MessageRoleUser, Content: "overflow"})
				return nil
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		if len(resp.AllMessages) != 6 {
			t.Fatalf("generated len = %d, want 6", len(resp.AllMessages))
		}
		if resp.AllMessages[0].Content != "peer input" {
			t.Fatalf("admitted message corrupted: %+v", resp.AllMessages[0])
		}
		if resp.AllMessages[1].Content != "step 1" || resp.AllMessages[1].ToolCalls[0].Arguments != `{"a":1}` {
			t.Fatalf("assistant message corrupted: %+v", resp.AllMessages[1])
		}
		if got := resp.AllMessages[1].Metadata["nested"].(map[string]any)["k"]; got != "v1" {
			t.Fatalf("nested metadata corrupted: %v", got)
		}
		if _, leaked := resp.AllMessages[1].Metadata["tampered"]; leaked {
			t.Fatalf("checkpoint metadata mutation leaked into AllMessages: %+v", resp.AllMessages[1].Metadata)
		}
		// Final model request must also carry clean history.
		lastReq := model.requests[len(model.requests)-1]
		for _, m := range lastReq.Messages {
			if m.Content == "corrupted" || m.Content == "overflow" {
				t.Fatalf("checkpoint mutation leaked into model request: %+v", m)
			}
		}
	})

	t.Run("retained checkpoint slices stay immutable across iterations", func(t *testing.T) {
		model := &promptCacheRecordingLLM{responses: []messages.ChatMessage{
			{Role: messages.MessageRoleAssistant, StopReason: messages.StopReasonToolUse, Content: "a1", ToolCalls: []messages.ChatMessageToolCall{{ID: "c1", Name: "work", Arguments: `{}`}}},
			{Role: messages.MessageRoleAssistant, StopReason: messages.StopReasonToolUse, Content: "a2", ToolCalls: []messages.ChatMessageToolCall{{ID: "c2", Name: "work", Arguments: `{}`}}},
			{Role: messages.MessageRoleAssistant, Content: "done", StopReason: messages.StopReasonEndTurn},
		}}
		registry := tools.NewToolRegistry([]tools.Tool{&tools.Func{
			Name: "work",
			Run:  func(context.Context, tools.Args) (string, error) { return "res", nil },
		}})
		defer registry.Close()
		agent := NewAgent(model, registry, AgentConfig{MaxIterations: 5})
		defer agent.Close()

		var retained [][]messages.ChatMessage
		var wantLens []int
		var wantLast []string
		step := 0
		_, err := agent.Run(context.Background(), &CompletionRequest{Messages: messages.User("go")}, &AgentCallbacks{
			AdmitInput: func(context.Context) ([]messages.ChatMessage, error) {
				step++
				return messages.User(fmt.Sprintf("admit-%d", step)), nil
			},
			Checkpoint: func(_ context.Context, cp AgentCheckpoint) error {
				if !cp.Request {
					return nil
				}
				// Retain the raw slice header without cloning.
				retained = append(retained, cp.Generated)
				wantLens = append(wantLens, len(cp.Generated))
				wantLast = append(wantLast, cp.Generated[len(cp.Generated)-1].Content)
				if cap(cp.Generated) != len(cp.Generated) {
					t.Errorf("checkpoint slice cap=%d != len=%d", cap(cp.Generated), len(cp.Generated))
				}
				return nil
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		if len(retained) != 3 {
			t.Fatalf("retained checkpoints = %d, want 3", len(retained))
		}
		for i, snap := range retained {
			if len(snap) != wantLens[i] || snap[len(snap)-1].Content != wantLast[i] {
				t.Fatalf("retained checkpoint %d changed: len=%d want=%d last=%q want=%q", i, len(snap), wantLens[i], snap[len(snap)-1].Content, wantLast[i])
			}
		}
	})

	t.Run("failed checkpoint admission rolls back snapshots cleanly", func(t *testing.T) {
		agent := NewAgent(&sequentialLLM{}, nil, AgentConfig{MaxIterations: 2})
		defer agent.Close()
		r := agent.newRun(&CompletionRequest{Messages: messages.User("hi")}, nil)
		r.append(messages.ChatMessage{Role: messages.MessageRoleAssistant, Content: "prior"})

		var rejected []messages.ChatMessage
		wantErr := errors.New("checkpoint failed")
		r.cb = &AgentCallbacks{
			Checkpoint: func(_ context.Context, cp AgentCheckpoint) error {
				rejected = cp.Generated
				return wantErr
			},
		}
		err := r.commitRequest(context.Background(), &CompletionRequest{}, messages.User("staged"), 1)
		if !errors.Is(err, wantErr) {
			t.Fatalf("err = %v, want %v", err, wantErr)
		}
		if len(r.generated) != 1 || len(r.generatedSnapshots) != 1 {
			t.Fatalf("failed admission leaked: generated=%d snapshots=%d", len(r.generated), len(r.generatedSnapshots))
		}
		// A later append + commit must not clobber the rejected slice retained by the callback.
		r.append(messages.ChatMessage{Role: messages.MessageRoleAssistant, Content: "next"})
		r.cb.Checkpoint = func(_ context.Context, cp AgentCheckpoint) error {
			if len(cp.Generated) != 2 || cp.Generated[1].Content != "next" {
				t.Fatalf("unexpected recovery checkpoint: %+v", cp.Generated)
			}
			return nil
		}
		if err := r.commitRequest(context.Background(), &CompletionRequest{}, nil, 2); err != nil {
			t.Fatal(err)
		}
		if len(rejected) != 2 || rejected[1].Content != "staged" {
			t.Fatalf("retained rejected checkpoint slice was clobbered: %+v", rejected)
		}
	})

	t.Run("withdraw and denial stripping stay consistent", func(t *testing.T) {
		agent := NewAgent(&sequentialLLM{}, nil, AgentConfig{MaxIterations: 2})
		defer agent.Close()
		var lastCP []messages.ChatMessage
		r := agent.newRun(&CompletionRequest{Messages: messages.User("hi")}, &AgentCallbacks{
			Checkpoint: func(_ context.Context, cp AgentCheckpoint) error {
				// Simulate swarm's StripDeniedExchanges read over checkpoint.Generated.
				_ = StripDeniedExchanges(cp.Generated)
				lastCP = cp.Generated
				return nil
			},
		})
		r.append(
			messages.ChatMessage{Role: messages.MessageRoleAssistant, StopReason: messages.StopReasonToolUse, ToolCalls: []messages.ChatMessageToolCall{{ID: "d1", Name: "bash", Arguments: `{}`}}},
			messages.ChatMessage{Role: messages.MessageRoleTool, ToolCallID: "d1", ToolName: "bash", Content: ToolDeniedContent},
		)
		if err := r.commitRequest(context.Background(), &CompletionRequest{}, nil, 1); err != nil {
			t.Fatal(err)
		}
		// Append a compaction marker and withdraw it before the next commit.
		r.append(messages.Compaction{Summary: "withdrawn"}.Message())
		r.withdraw()
		// Also verify withdraw after a snapshot already covered the tail.
		r.append(messages.ChatMessage{Role: messages.MessageRoleAssistant, Content: "temp"})
		if err := r.commitRequest(context.Background(), &CompletionRequest{}, nil, 2); err != nil {
			t.Fatal(err)
		}
		priorCP := lastCP
		r.withdraw()
		r.append(messages.ChatMessage{Role: messages.MessageRoleAssistant, Content: "replacement"})
		if err := r.commitRequest(context.Background(), &CompletionRequest{}, nil, 3); err != nil {
			t.Fatal(err)
		}
		if len(priorCP) != 3 || priorCP[2].Content != "temp" {
			t.Fatalf("withdraw clobbered retained prior checkpoint: %+v", priorCP)
		}
		if len(lastCP) != 3 || lastCP[2].Content != "replacement" {
			t.Fatalf("post-withdraw checkpoint = %+v", lastCP)
		}
		if stripped := StripDeniedExchanges(lastCP); len(stripped) != 2 || stripped[1].Content != "replacement" {
			t.Fatalf("StripDeniedExchanges after snapshots = %+v", stripped)
		}
	})

	t.Run("stampMaxIterations preserves earlier checkpoint snapshots", func(t *testing.T) {
		model := &sequentialLLM{responses: []messages.ChatMessage{
			{Role: messages.MessageRoleAssistant, StopReason: messages.StopReasonToolUse, ToolCalls: []messages.ChatMessageToolCall{{ID: "c1", Name: "work", Arguments: `{}`}}},
			{Role: messages.MessageRoleAssistant, StopReason: messages.StopReasonToolUse, ToolCalls: []messages.ChatMessageToolCall{{ID: "c2", Name: "work", Arguments: `{}`}}},
		}}
		registry := tools.NewToolRegistry([]tools.Tool{&tools.Func{
			Name: "work",
			Run:  func(context.Context, tools.Args) (string, error) { return "ok", nil },
		}})
		defer registry.Close()
		agent := NewAgent(model, registry, AgentConfig{MaxIterations: 2})
		defer agent.Close()

		var reqCP, finalCP []messages.ChatMessage
		resp, err := agent.Run(context.Background(), &CompletionRequest{Messages: messages.User("go")}, &AgentCallbacks{
			Checkpoint: func(_ context.Context, cp AgentCheckpoint) error {
				if cp.Final {
					finalCP = cp.Generated
				} else {
					reqCP = cp.Generated
				}
				return nil
			},
		})
		if !errors.Is(err, ErrMaxIterations) {
			t.Fatalf("err = %v, want ErrMaxIterations", err)
		}
		if len(reqCP) != 2 || reqCP[0].StopReason != messages.StopReasonToolUse {
			t.Fatalf("earlier request checkpoint was mutated: %+v", reqCP)
		}
		if len(finalCP) != 4 || finalCP[2].StopReason != messages.StopReasonMaxIterations {
			t.Fatalf("final checkpoint missing max_iterations stamp: %+v", finalCP)
		}
		if resp.AllMessages[2].StopReason != messages.StopReasonMaxIterations {
			t.Fatalf("AllMessages missing max_iterations stamp: %+v", resp.AllMessages)
		}
	})
}

func TestCommitRequestAllocatesO1PerIteration(t *testing.T) {
	measure := func(prefixPairs int) float64 {
		agent := NewAgent(&sequentialLLM{}, nil, AgentConfig{MaxIterations: prefixPairs + 10})
		defer agent.Close()
		req := &CompletionRequest{
			Model:          "openai/gpt-5",
			PromptCacheKey: "fixed",
			Messages:       messages.User("start"),
		}
		r := agent.newRun(req, &AgentCallbacks{
			Checkpoint: func(context.Context, AgentCheckpoint) error { return nil },
		})
		for i := range prefixPairs {
			r.append(
				messages.ChatMessage{
					Role:       messages.MessageRoleAssistant,
					StopReason: messages.StopReasonToolUse,
					ToolCalls:  []messages.ChatMessageToolCall{{ID: fmt.Sprintf("c%d", i), Name: "noop", Arguments: `{}`}},
					Metadata:   map[string]any{messages.MetadataKeyInputTokens: 100 + i, messages.MetadataKeyOutputTokens: 10},
				},
				messages.ChatMessage{
					Role:       messages.MessageRoleTool,
					ToolCallID: fmt.Sprintf("c%d", i),
					ToolName:   "noop",
					Content:    "ok",
					Metadata:   map[string]any{messages.MetadataKeyToolSucceeded: true},
				},
			)
		}
		if err := r.commitRequest(context.Background(), req, nil, prefixPairs); err != nil {
			t.Fatal(err)
		}
		base := len(r.generated)
		// Pre-grow snapshots by 2 so we measure per-call cloning cost directly without geometric resize noise.
		r.generatedSnapshots = append(make([]messages.ChatMessage, 0, base+2), r.generatedSnapshots...)
		assistantMsg := messages.ChatMessage{
			Role:       messages.MessageRoleAssistant,
			StopReason: messages.StopReasonToolUse,
			ToolCalls:  []messages.ChatMessageToolCall{{ID: "new", Name: "noop", Arguments: `{}`}},
			Metadata:   map[string]any{messages.MetadataKeyDisplayID: "d-a", messages.MetadataKeyInputTokens: 500},
		}
		toolMsg := messages.ChatMessage{
			Role:       messages.MessageRoleTool,
			ToolCallID: "new",
			ToolName:   "noop",
			Content:    "ok",
			Metadata:   map[string]any{messages.MetadataKeyDisplayID: "d-t", messages.MetadataKeyToolSucceeded: true},
		}
		r.generated = append(make([]messages.ChatMessage, 0, base+2), r.generated...)
		return testing.AllocsPerRun(50, func() {
			r.generated = append(r.generated[:base], assistantMsg, toolMsg)
			r.generatedSnapshots = r.generatedSnapshots[:base]
			if err := r.commitRequest(context.Background(), req, nil, prefixPairs+1); err != nil {
				t.Fatal(err)
			}
		})
	}
	small := measure(10)
	large := measure(400)
	if small != large {
		t.Fatalf("commitRequest allocations grew with history depth: prefix=10 -> %.1f allocs, prefix=400 -> %.1f allocs", small, large)
	}
	if large > 20 {
		t.Fatalf("commitRequest allocated %.1f allocs for 2 new messages, want O(1) <= 20", large)
	}
}

func TestBuildInPlaceContextMatchesExportedComposition(t *testing.T) {
	registry := contextRegistry(sandbox.Config{AllowNetwork: true})
	defer registry.Close()
	for _, tc := range []struct {
		name     string
		history  []messages.ChatMessage
		admitted []messages.ChatMessage
	}{
		{
			name: "plain system prompt",
			history: []messages.ChatMessage{
				{Role: messages.MessageRoleSystem, Content: "persona"},
				{Role: messages.MessageRoleUser, Content: "hello"},
			},
			admitted: messages.User("peer"),
		},
		{
			name: "multimodal system parts",
			history: []messages.ChatMessage{
				{Role: messages.MessageRoleSystem, Content: "persona", Parts: []messages.ContentPart{{Type: "text", Text: "extra"}}},
				{Role: messages.MessageRoleUser, Content: "hello"},
			},
		},
		{
			name: "no system message",
			history: []messages.ChatMessage{
				{Role: messages.MessageRoleUser, Content: "hello"},
			},
			admitted: messages.User("peer"),
		},
		{
			name:     "empty history",
			history:  nil,
			admitted: messages.User("peer"),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			agent := NewAgent(nil, registry, AgentConfig{})
			defer agent.Close()
			req := &CompletionRequest{
				Model:    "openai/gpt-5",
				Messages: cloneMessages(tc.history),
			}
			r := agent.newRun(req, nil)
			beforeMsgs := cloneMessages(r.msgs)
			built, _, err := r.build(context.Background(), tc.admitted)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(r.msgs, beforeMsgs) {
				t.Fatalf("build mutated r.msgs: got %+v, want %+v", r.msgs, beforeMsgs)
			}
			want := append(RequestView(tc.history, agent.ToolRegistry().All()), tc.admitted...)
			want = WithModelContext(want, req.Model)
			want, err = WithSandboxContext(want, agent.ToolRegistry())
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(built.Messages, want) {
				t.Fatalf("built.Messages = %+v, want %+v", built.Messages, want)
			}
		})
	}
}

func TestProjectCompletionRequestDoesNotMutateCallerSlice(t *testing.T) {
	store := newTestArtifactStore()
	textRef := putTestArtifact(t, store, artifacts.Blob{Kind: artifacts.KindText, MIMEType: "text/plain", Data: []byte("body")})
	imgRef := putTestArtifact(t, store, artifacts.Blob{Kind: artifacts.KindImage, MIMEType: "image/png", Reference: "[image #1]", Data: []byte("png")})

	for _, tc := range []struct {
		name    string
		history []messages.ChatMessage
	}{
		{
			name: "text only no internal",
			history: []messages.ChatMessage{
				{Role: messages.MessageRoleSystem, Content: "rules"},
				{Role: messages.MessageRoleUser, Content: "hello"},
			},
		},
		{
			name: "artifact part stripped",
			history: []messages.ChatMessage{
				{Role: messages.MessageRoleUser, Content: "inspect"},
				{Role: messages.MessageRoleTool, ToolCallID: "c1", ToolName: "read_file", Content: "preview", Parts: []messages.ContentPart{{Type: "artifact", Artifact: &textRef}}},
			},
		},
		{
			name: "image hydrated and promoted",
			history: []messages.ChatMessage{
				{Role: messages.MessageRoleUser, Content: "look", Parts: []messages.ContentPart{imageArtifactPart(imgRef)}},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			original := cloneMessages(tc.history)
			req := &CompletionRequest{Model: "openai/gpt-5", Messages: tc.history}
			projected, _, err := projectCompletionRequest(context.Background(), req, store, nil)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(tc.history, original) {
				t.Fatalf("projectCompletionRequest mutated caller history: got %+v, want %+v", tc.history, original)
			}
			if tc.name == "artifact part stripped" && len(projected[1].Parts) != 0 {
				t.Fatalf("artifact part was not stripped: %+v", projected[1].Parts)
			}
			if tc.name == "image hydrated and promoted" && (len(projected[0].Parts) != 2 || projected[0].Parts[1].Type != "image_base64") {
				t.Fatalf("image was not hydrated: %+v", projected[0])
			}
		})
	}

	// Verify missing stable image reference error still fires on the zero-image fast path.
	_, _, err := projectCompletionRequest(context.Background(), &CompletionRequest{
		Model:    "openai/gpt-5",
		Messages: messages.User("inspect [image #42]"),
	}, store, nil)
	if err == nil || !strings.Contains(err.Error(), "[image #42]") {
		t.Fatalf("missing image reference err = %v, want error naming [image #42]", err)
	}
}

func BenchmarkCommitRequest(b *testing.B) {
	for _, depth := range []int{20, 200, 800} {
		b.Run(fmt.Sprintf("depth=%d", depth), func(b *testing.B) {
			agent := NewAgent(&sequentialLLM{}, nil, AgentConfig{MaxIterations: depth + 10})
			defer agent.Close()
			req := &CompletionRequest{
				Model:          "openai/gpt-5",
				PromptCacheKey: "fixed",
				Messages:       messages.User("start"),
			}
			r := agent.newRun(req, &AgentCallbacks{
				Checkpoint: func(context.Context, AgentCheckpoint) error { return nil },
			})
			for i := range depth / 2 {
				r.append(
					messages.ChatMessage{
						Role:       messages.MessageRoleAssistant,
						StopReason: messages.StopReasonToolUse,
						ToolCalls:  []messages.ChatMessageToolCall{{ID: fmt.Sprintf("c%d", i), Name: "noop", Arguments: `{}`}},
						Metadata:   map[string]any{messages.MetadataKeyInputTokens: 100 + i, messages.MetadataKeyOutputTokens: 10},
					},
					messages.ChatMessage{
						Role:       messages.MessageRoleTool,
						ToolCallID: fmt.Sprintf("c%d", i),
						ToolName:   "noop",
						Content:    "ok",
						Metadata:   map[string]any{messages.MetadataKeyToolSucceeded: true},
					},
				)
			}
			if err := r.commitRequest(context.Background(), req, nil, depth/2); err != nil {
				b.Fatal(err)
			}
			base := len(r.generated)
			r.generated = append(make([]messages.ChatMessage, 0, base+2), r.generated...)
			r.generatedSnapshots = append(make([]messages.ChatMessage, 0, base+2), r.generatedSnapshots...)
			assistantMsg := messages.ChatMessage{
				Role:       messages.MessageRoleAssistant,
				StopReason: messages.StopReasonToolUse,
				ToolCalls:  []messages.ChatMessageToolCall{{ID: "next", Name: "noop", Arguments: `{}`}},
				Metadata:   map[string]any{messages.MetadataKeyDisplayID: "d-a", messages.MetadataKeyInputTokens: 500},
			}
			toolMsg := messages.ChatMessage{
				Role:       messages.MessageRoleTool,
				ToolCallID: "next",
				ToolName:   "noop",
				Content:    "ok",
				Metadata:   map[string]any{messages.MetadataKeyDisplayID: "d-t", messages.MetadataKeyToolSucceeded: true},
			}
			ctx := context.Background()
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				r.generated = append(r.generated[:base], assistantMsg, toolMsg)
				r.generatedSnapshots = r.generatedSnapshots[:base]
				if err := r.commitRequest(ctx, req, nil, depth/2+1); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func BenchmarkAgentRunBuild(b *testing.B) {
	registry := tools.NewToolRegistry(nil, tools.WithNativeTools(), tools.WithUnsafeNoSandbox())
	defer registry.Close()
	for _, name := range []string{"bash", "read_file", "list_dir", "write_file", "edit_file"} {
		if _, err := registry.LoadToolAuto(name); err != nil {
			b.Fatalf("load %s: %v", name, err)
		}
	}
	for _, depth := range []int{20, 200, 800} {
		b.Run(fmt.Sprintf("depth=%d", depth), func(b *testing.B) {
			history := make([]messages.ChatMessage, 0, depth+2)
			history = append(history,
				messages.ChatMessage{Role: messages.MessageRoleSystem, Content: "system instructions"},
				messages.ChatMessage{Role: messages.MessageRoleUser, Content: "do work"},
			)
			for i := range depth / 2 {
				history = append(history,
					messages.ChatMessage{
						Role:       messages.MessageRoleAssistant,
						StopReason: messages.StopReasonToolUse,
						ToolCalls:  []messages.ChatMessageToolCall{{ID: fmt.Sprintf("c%d", i), Name: "read_file", Arguments: `{"path":"a.go"}`}},
					},
					messages.ChatMessage{
						Role:       messages.MessageRoleTool,
						ToolCallID: fmt.Sprintf("c%d", i),
						ToolName:   "read_file",
						Content:    "ok",
					},
				)
			}
			agent := NewAgent(&sequentialLLM{}, registry, AgentConfig{ArtifactStore: newTestArtifactStore()})
			defer agent.Close()
			r := agent.newRun(&CompletionRequest{Model: "openai/gpt-5", Messages: history}, nil)
			ctx := context.Background()
			// Warm one call so steady-state cache paths are exercised.
			if _, _, err := r.build(ctx, nil); err != nil {
				b.Fatal(err)
			}
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				if _, _, err := r.build(ctx, nil); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func TestContextViewCompactedBoundsAndPrefixCache(t *testing.T) {
	p := builtinProjectionTools(true)
	history := make([]messages.ChatMessage, 0, 1200)
	history = append(history, messages.ChatMessage{Role: messages.MessageRoleSystem, Content: "rules"})
	for i := range 500 {
		id := fmt.Sprintf("old-%d", i)
		history = append(history,
			messages.ChatMessage{Role: messages.MessageRoleUser, Content: fmt.Sprintf("old user %d", i)},
			messages.ChatMessage{
				Role:       messages.MessageRoleAssistant,
				StopReason: messages.StopReasonToolUse,
				ToolCalls:  []messages.ChatMessageToolCall{{ID: id, Name: "read_file", Arguments: `{}`}},
			},
			messages.ChatMessage{Role: messages.MessageRoleTool, ToolCallID: id, ToolName: "read_file", Content: "old body"},
			messages.ChatMessage{Role: messages.MessageRoleInternal, Metadata: map[string]any{messages.MetadataKeyUsageOnly: true}},
		)
	}
	history = append(history,
		(messages.Compaction{ClearThrough: "old-400"}).Message(),
		(messages.Compaction{Summary: "compacted summary"}).Message(),
		messages.ChatMessage{Role: messages.MessageRoleUser, Content: "new question"},
		messages.ChatMessage{
			Role:       messages.MessageRoleAssistant,
			StopReason: messages.StopReasonToolUse,
			ToolCalls:  []messages.ChatMessageToolCall{{ID: "new-1", Name: "read_file", Arguments: `{}`}},
		},
		messages.ChatMessage{Role: messages.MessageRoleTool, ToolCallID: "new-1", ToolName: "read_file", Content: "new body"},
		(messages.Compaction{ClearThrough: "new-1"}).Message(),
		messages.ChatMessage{Role: messages.MessageRoleAssistant, Content: "new answer"},
	)

	var cache summaryPrefixCache
	first := contextViewWithCache(history, p, 2, &cache)
	if !cache.valid {
		t.Fatal("expected summaryPrefixCache to populate after compacted view")
	}
	if cap(first) > 32 {
		t.Fatalf("compacted contextView over-allocated capacity: cap=%d len=%d (history=%d)", cap(first), len(first), len(history))
	}
	uncached := contextViewWithExtra(history, p, 2)
	if !reflect.DeepEqual(first, uncached) {
		t.Fatalf("cached view diverged from uncached view:\ngot:  %+v\nwant: %+v", first, uncached)
	}
	second := contextViewWithCache(history, p, 2, &cache)
	if !reflect.DeepEqual(second, uncached) {
		t.Fatalf("warm cached view diverged from uncached view:\ngot:  %+v\nwant: %+v", second, uncached)
	}
}

func TestAgentImmutableHistoryPreservesCallerAndMatchesDefault(t *testing.T) {
	makeHistory := func() []messages.ChatMessage {
		return []messages.ChatMessage{
			{Role: messages.MessageRoleSystem, Content: "rules", Metadata: map[string]any{"k": "v"}},
			{Role: messages.MessageRoleUser, Content: "earlier"},
			(messages.Compaction{Summary: "prior summary"}).Message(),
			{Role: messages.MessageRoleUser, Content: "latest", Metadata: map[string]any{"nested": map[string]any{"x": 1}}},
		}
	}
	runWith := func(immutable bool) ([]messages.ChatMessage, []messages.ChatMessage) {
		model := &promptCacheRecordingLLM{responses: []messages.ChatMessage{
			{
				Role:       messages.MessageRoleAssistant,
				StopReason: messages.StopReasonToolUse,
				ToolCalls:  []messages.ChatMessageToolCall{{ID: "c1", Name: "work", Arguments: `{}`}},
			},
			{Role: messages.MessageRoleAssistant, Content: "done", StopReason: messages.StopReasonEndTurn},
		}}
		registry := tools.NewToolRegistry([]tools.Tool{&tools.Func{
			Name: "work",
			Run:  func(context.Context, tools.Args) (string, error) { return "ok", nil },
		}})
		defer registry.Close()
		agent := NewAgent(model, registry, AgentConfig{MaxIterations: 4})
		defer agent.Close()

		history := makeHistory()
		original := cloneMessages(history)
		_, err := agent.Run(context.Background(), &CompletionRequest{
			Model:            "openai/gpt-5",
			Messages:         history,
			ImmutableHistory: immutable,
		}, nil)
		if err != nil {
			t.Fatalf("immutable=%v Run: %v", immutable, err)
		}
		if !reflect.DeepEqual(history, original) {
			t.Fatalf("immutable=%v mutated caller history:\ngot:  %+v\nwant: %+v", immutable, history, original)
		}
		if len(model.requests) != 2 {
			t.Fatalf("immutable=%v requests = %d, want 2", immutable, len(model.requests))
		}
		return model.requests[0].Messages, model.requests[1].Messages
	}

	stripRunIDs := func(msgs []messages.ChatMessage) []messages.ChatMessage {
		out := cloneMessages(msgs)
		for i := range out {
			delete(out[i].Metadata, messages.MetadataKeyDisplayID)
			delete(out[i].Metadata, "tool_ms")
			for j := range out[i].ToolCalls {
				out[i].ToolCalls[j].DisplayID = ""
			}
		}
		return out
	}

	def0, def1 := runWith(false)
	imm0, imm1 := runWith(true)
	if !reflect.DeepEqual(stripRunIDs(imm0), stripRunIDs(def0)) || !reflect.DeepEqual(stripRunIDs(imm1), stripRunIDs(def1)) {
		t.Fatalf("ImmutableHistory requests diverged from default:\nreq0 got=%+v want=%+v\nreq1 got=%+v want=%+v", imm0, def0, imm1, def1)
	}
}

func TestPrepareCapabilitiesCopyOnWriteTextOnly(t *testing.T) {
	yes := true
	caps := ModelCapabilities{
		Chat:            &yes,
		Tools:           &yes,
		InputModalities: []string{"text"},
	}
	history := make([]messages.ChatMessage, 64)
	for i := range history {
		history[i] = messages.ChatMessage{
			Role:     messages.MessageRoleUser,
			Content:  fmt.Sprintf("msg %d", i),
			Metadata: map[string]any{"k": i},
		}
	}
	req := &CompletionRequest{Model: "deepseek/deepseek-chat", Messages: history}
	prepared, notes, err := PrepareCapabilities(req, caps, false)
	if err != nil {
		t.Fatalf("PrepareCapabilities: %v", err)
	}
	if len(notes) != 0 {
		t.Fatalf("unexpected notes: %+v", notes)
	}
	if &prepared.Messages[0] != &history[0] {
		t.Fatalf("text-only model with zero images cloned req.Messages unnecessarily")
	}

	// With an image present, only the slice and rewritten message are cloned; caller is untouched.
	withImg := cloneMessages(history)
	withImg[10].Parts = []messages.ContentPart{{Type: "image_base64", ImageData: "AAAA", MimeType: "image/png", FileName: "pic.png"}}
	orig := cloneMessages(withImg)
	reqImg := &CompletionRequest{Model: "deepseek/deepseek-chat", Messages: withImg}
	preparedImg, notesImg, err := PrepareCapabilities(reqImg, caps, false)
	if err != nil {
		t.Fatalf("PrepareCapabilities(image): %v", err)
	}
	if len(notesImg) != 1 || notesImg[0].Feature != "images" {
		t.Fatalf("notes = %+v, want 1 image omission note", notesImg)
	}
	if !reflect.DeepEqual(withImg, orig) {
		t.Fatal("PrepareCapabilities mutated caller history")
	}
	if preparedImg.Messages[10].Parts[0].Type != "text" {
		t.Fatalf("rewritten part = %+v, want text omission", preparedImg.Messages[10].Parts[0])
	}
}

func TestReasoningByteEstimatorsMatchReplayZeroAlloc(t *testing.T) {
	// OpenAI Responses (both in-process []map[string]any and JSON-reloaded []any)
	rawItems := []map[string]any{
		{
			"id":                "rs_1",
			"type":              "reasoning",
			"encrypted_content": strings.Repeat("E", 256),
			"summary": []map[string]any{
				{"type": "summary_text", "text": "step one"},
				{"text": "default type"},
				{"type": "summary_text", "text": ""},
			},
		},
		{"id": "rs_empty", "type": "reasoning"}, // skipped: no encrypted_content
	}
	oaiMsg := messages.ChatMessage{
		Role: messages.MessageRoleAssistant,
		Metadata: map[string]any{
			openai.ResponsesReasoningModelKey: "gpt-5.4",
			openai.ResponsesReasoningItemsKey: rawItems,
		},
	}
	// JSON round-trip to exercise []any shape too.
	encoded, _ := json.Marshal(oaiMsg)
	var oaiReloaded messages.ChatMessage
	if err := json.Unmarshal(encoded, &oaiReloaded); err != nil {
		t.Fatal(err)
	}
	wantOpenAI := func(msg messages.ChatMessage, model string) int {
		n := 0
		for _, item := range openai.ReplayReasoningItems(msg, model) {
			n += len(item.ID) + len(item.EncryptedContent) + 64
			if item.Summary != nil {
				for _, part := range *item.Summary {
					n += len(part.Type) + len(part.Text) + 24
				}
			}
		}
		return n
	}
	for name, msg := range map[string]messages.ChatMessage{"live": oaiMsg, "reloaded": oaiReloaded} {
		got, want := openai.ReplayReasoningBytes(msg, "gpt-5.4"), wantOpenAI(msg, "gpt-5.4")
		if got != want || got == 0 {
			t.Fatalf("openai %s ReplayReasoningBytes = %d, want %d", name, got, want)
		}
		if mismatch := openai.ReplayReasoningBytes(msg, "gpt-5.3"); mismatch != 0 {
			t.Fatalf("openai %s model mismatch = %d, want 0", name, mismatch)
		}
		if allocs := testing.AllocsPerRun(20, func() { _ = openai.ReplayReasoningBytes(msg, "gpt-5.4") }); allocs != 0 {
			t.Fatalf("openai %s ReplayReasoningBytes allocs = %v, want 0", name, allocs)
		}
	}

	// Codex scoped replay
	codexMsg := messages.ChatMessage{
		Role: messages.MessageRoleAssistant,
		Metadata: map[string]any{
			openai.ResponsesReasoningModelKey: "codex/gpt-5.4",
			openai.ResponsesReasoningItemsKey: rawItems,
		},
	}
	if got, want := codex.ReplayReasoningBytes(codexMsg, "gpt-5.4"), wantOpenAI(codexMsg, "codex/gpt-5.4"); got != want || got == 0 {
		t.Fatalf("codex ReplayReasoningBytes = %d, want %d", got, want)
	}

	// Anthropic thinking blocks
	anthMsg := messages.ChatMessage{
		Role: messages.MessageRoleAssistant,
		Metadata: map[string]any{
			anthropic.ThinkingBlocksKey: []map[string]any{
				{"type": "thinking", "thinking": "deep thought", "signature": "sig_abc123"},
				{"type": "redacted_thinking", "data": "opaque_blob"},
				{"type": "thinking", "thinking": "unsigned"},
			},
		},
	}
	wantAnth := 0
	for _, b := range anthropic.ReplayThinkingBlocks(anthMsg) {
		wantAnth += len(b.ThinkingText()) + len(b.Signature) + len(b.Data) + 48
	}
	if got := anthropic.ReplayThinkingBytes(anthMsg); got != wantAnth || got == 0 {
		t.Fatalf("anthropic ReplayThinkingBytes = %d, want %d", got, wantAnth)
	}
	if allocs := testing.AllocsPerRun(20, func() { _ = anthropic.ReplayThinkingBytes(anthMsg) }); allocs != 0 {
		t.Fatalf("anthropic ReplayThinkingBytes allocs = %v, want 0", allocs)
	}

	// Gemini thought signatures (canonical, non-canonical pad bits, invalid, CRLF)
	sig := base64.StdEncoding.EncodeToString([]byte("thought-signature-payload"))
	gemMsg := messages.ChatMessage{
		Role: messages.MessageRoleAssistant,
		ToolCalls: []messages.ChatMessageToolCall{
			{ID: "c1", Name: "work"},
			{ID: "c2", Name: "work"},
			{ID: "c3", Name: "work"},
		},
		Metadata: map[string]any{
			gemini.ThoughtSignaturesKey: map[string]string{
				"c1": sig,
				"c2": "not!!!base64",
				"c3": "AB==", // valid StdEncoding with non-zero pad bits -> canonicalizes to AA==
			},
		},
	}
	wantGem := 0
	for _, call := range gemMsg.ToolCalls {
		if raw := gemini.ReplayThoughtSignature(gemMsg, call.ID); len(raw) > 0 {
			wantGem += base64.StdEncoding.EncodedLen(len(raw)) + 24
		}
	}
	if got := gemini.ReplayThoughtSignatureBytes(gemMsg); got != wantGem || got == 0 {
		t.Fatalf("gemini ReplayThoughtSignatureBytes = %d, want %d", got, wantGem)
	}
	gemClean := messages.ChatMessage{
		Role:      messages.MessageRoleAssistant,
		ToolCalls: []messages.ChatMessageToolCall{{ID: "c1", Name: "work"}},
		Metadata:  map[string]any{gemini.ThoughtSignaturesKey: map[string]string{"c1": sig}},
	}
	if allocs := testing.AllocsPerRun(20, func() { _ = gemini.ReplayThoughtSignatureBytes(gemClean) }); allocs != 0 {
		t.Fatalf("gemini ReplayThoughtSignatureBytes allocs = %v, want 0", allocs)
	}

	// OpenRouter compact json.RawMessage
	orDetails := json.RawMessage(`[{"type":"reasoning.encrypted","data":"abc123"}]`)
	orMsg := messages.ChatMessage{
		Role:       messages.MessageRoleAssistant,
		StopReason: messages.StopReasonToolUse,
		Metadata: map[string]any{
			openrouter.MetadataKey: map[string]any{
				"endpoint":          "https://openrouter.ai/api/v1",
				"requested_model":   "m",
				"reasoning_details": orDetails,
			},
		},
	}
	if got := openrouter.ReplayByteLen(orMsg, "https://openrouter.ai/api/v1", "m"); got != len(orDetails) {
		t.Fatalf("openrouter ReplayByteLen = %d, want %d", got, len(orDetails))
	}
	if allocs := testing.AllocsPerRun(20, func() { _ = openrouter.ReplayByteLen(orMsg, "https://openrouter.ai/api/v1", "m") }); allocs != 0 {
		t.Fatalf("openrouter ReplayByteLen allocs = %v, want 0", allocs)
	}
}

func TestAgentCrossTurnReplayCacheReuse(t *testing.T) {
	model := &promptCacheRecordingLLM{responses: []messages.ChatMessage{
		{Role: messages.MessageRoleAssistant, StopReason: messages.StopReasonToolUse, Content: "step 1", ToolCalls: []messages.ChatMessageToolCall{{ID: "c1", Name: "work", Arguments: `{"a":1}`}}},
		{Role: messages.MessageRoleAssistant, Content: "done 1", StopReason: messages.StopReasonEndTurn},
		{Role: messages.MessageRoleAssistant, Content: "done 2", StopReason: messages.StopReasonEndTurn},
	}}
	registry := tools.NewToolRegistry([]tools.Tool{&tools.Func{
		Name: "work",
		Run:  func(context.Context, tools.Args) (string, error) { return "result", nil },
	}})
	defer registry.Close()
	agent := NewAgent(model, registry, AgentConfig{MaxIterations: 6})
	defer agent.Close()

	base := []messages.ChatMessage{
		{Role: messages.MessageRoleSystem, Content: "system rules"},
		{Role: messages.MessageRoleUser, Content: "start"},
	}
	resp1, err := agent.Run(context.Background(), &CompletionRequest{
		Model: "openai/gpt-5.4", Messages: base, ImmutableHistory: true,
	}, nil)
	if err != nil {
		t.Fatalf("turn 1 Run: %v", err)
	}
	if len(model.requests) != 2 {
		t.Fatalf("turn 1 requests = %d, want 2", len(model.requests))
	}
	turn2Hist := append(append([]messages.ChatMessage(nil), base...), resp1.AllMessages...)
	turn2Hist = append(turn2Hist, messages.ChatMessage{Role: messages.MessageRoleUser, Content: "next"})
	if _, err := agent.Run(context.Background(), &CompletionRequest{
		Model: "openai/gpt-5.4", Messages: turn2Hist, ImmutableHistory: true,
	}, nil); err != nil {
		t.Fatalf("turn 2 Run: %v", err)
	}
	if len(model.requests) != 3 {
		t.Fatalf("total requests = %d, want 3", len(model.requests))
	}
	if model.requests[0].Replay == nil || model.requests[0].Replay != model.requests[2].Replay {
		t.Fatalf("expected cross-turn ReplayCache reuse: turn1=%p turn2=%p", model.requests[0].Replay, model.requests[2].Replay)
	}
}
