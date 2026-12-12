package tui

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/appconfig"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/engine"
	"reflect"
	"strings"
	"testing"

	"github.com/alexschlessinger/pollytool/llm"
	"github.com/alexschlessinger/pollytool/messages"
	"github.com/alexschlessinger/pollytool/sessions"
	"github.com/alexschlessinger/pollytool/tools"
	"github.com/alexschlessinger/pollytool/tools/sandbox"
)

func TestContextSnapshotTrendOrderingAndLimit(t *testing.T) {
	for _, count := range []int{1, 32, 40} {
		t.Run(fmt.Sprint(count), func(t *testing.T) {
			var history []messages.ChatMessage
			var want []engine.ContextTrendPoint
			for i := 0; i < count; i++ {
				compacted := i == count-32
				if compacted {
					history = append(history, messages.Compaction{Summary: "earlier work"}.Message())
				}
				// Deliberately not sorted. A new model can report a much larger
				// input count; neither the ordering nor the scale may change.
				input := 10_000 - i*73
				model := "first/model"
				if i >= 20 {
					input += 128_000
					model = "second/model"
				}
				reply := cacheMessage(input, 0, true)
				reply.SetTokenUsage(input, 900_000)
				reply.Metadata[messages.MetadataKeyRequestEstimateRoute] = model
				history = append(history, messages.ChatMessage{Role: messages.MessageRoleUser, Content: "continue"}, reply)
				want = append(want, engine.ContextTrendPoint{Tokens: input, Compacted: compacted})
			}
			want = want[max(0, len(want)-32):]
			state := &engine.ConversationState{Settings: appconfig.Settings{Model: "second/model", MaxHistoryTokens: 256_000}}
			snapshot, err := engine.CollectContextSnapshot(context.Background(), &appconfig.Config{SchemaPath: "schema.json"}, state, history)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(snapshot.Trend, want) {
				t.Fatalf("trend = %+v, want %+v", snapshot.Trend, want)
			}
			state.Settings.Model, state.Settings.MaxHistoryTokens = "third/model", 4_000
			switched, err := engine.CollectContextSnapshot(context.Background(), &appconfig.Config{SchemaPath: "schema.json"}, state, history)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(switched.Trend, want) {
				t.Fatalf("model switch changed absolute counts: %+v", switched.Trend)
			}
		})
	}
}

func TestContextSnapshotTrendMarksNextReportedRequest(t *testing.T) {
	summary := messages.Compaction{Summary: "earlier work"}.Message()
	clear := messages.Compaction{ClearThrough: "call"}.Message()
	for _, tc := range []struct {
		name              string
		markers           []messages.ChatMessage
		summaries, clears int
	}{
		{"summary", []messages.ChatMessage{summary}, 1, 0},
		{"clear", []messages.ChatMessage{clear}, 0, 1},
		{"consecutive", []messages.ChatMessage{summary, clear, summary}, 2, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			history := []messages.ChatMessage{cacheMessage(1_000, 0, true)}
			history = append(history, tc.markers...)
			unreported := messages.ChatMessage{Role: messages.MessageRoleAssistant, Content: "no provider count"}
			unreported.SetRequestEstimate(42_000)
			user := cacheMessage(2_000, 0, true)
			user.Role = messages.MessageRoleUser
			history = append(history,
				unreported, cacheMessage(0, 0, true), cacheMessage(-1, 0, true),
				cacheMessage(8_000, 0, true).UsageRecord(), user,
				messages.ChatMessage{Role: messages.MessageRoleTool, ToolCallID: "call", Content: "result"},
				cacheMessage(600, 0, true), cacheMessage(750, 0, true),
				clear, unreported,
			)
			snapshot, err := engine.CollectContextSnapshot(context.Background(), &appconfig.Config{SchemaPath: "schema.json"}, &engine.ConversationState{}, history)
			if err != nil {
				t.Fatal(err)
			}
			want := []engine.ContextTrendPoint{{Tokens: 1_000}, {Tokens: 600, Compacted: true}, {Tokens: 750}}
			if !reflect.DeepEqual(snapshot.Trend, want) {
				t.Fatalf("trend = %+v, want %+v", snapshot.Trend, want)
			}
			if snapshot.Summaries != tc.summaries || snapshot.Clears != tc.clears+1 {
				t.Fatalf("compactions = %d summaries, %d clears", snapshot.Summaries, snapshot.Clears)
			}
		})
	}
}

func TestContextSnapshotTrendDoesNotInventCounts(t *testing.T) {
	estimated := messages.ChatMessage{Role: messages.MessageRoleAssistant, Content: strings.Repeat("answer ", 100)}
	estimated.SetRequestEstimate(4_000)
	tool := cacheMessage(500, 0, true)
	tool.Role = messages.MessageRoleTool
	for _, history := range [][]messages.ChatMessage{
		nil,
		{estimated, cacheMessage(0, 0, false), cacheMessage(-1, 0, false), tool},
		{messages.Compaction{Summary: "earlier work"}.Message(), estimated},
		{cacheMessage(500, 0, true).UsageRecord()},
	} {
		snapshot, err := engine.CollectContextSnapshot(context.Background(), &appconfig.Config{SchemaPath: "schema.json"}, &engine.ConversationState{}, history)
		if err != nil {
			t.Fatal(err)
		}
		if len(snapshot.Trend) != 0 {
			t.Fatalf("invented trend points for history without reported assistant input: %+v", snapshot.Trend)
		}
	}
}

func TestContextSnapshotCacheAccounting(t *testing.T) {
	for _, tc := range []struct {
		name     string
		history  []messages.ChatMessage
		want     string
		fraction float64
	}{
		{"weighted", []messages.ChatMessage{cacheMessage(100, 0, true), cacheMessage(300, 300, true)}, "75% cache hit", 0.75},
		{"internal usage", []messages.ChatMessage{cacheMessage(100, 0, true), cacheMessage(300, 300, true).UsageRecord()}, "75% cache hit", 0.75},
		{"zero", []messages.ChatMessage{cacheMessage(100, 0, true)}, "0% cache hit", 0},
		{"full", []messages.ChatMessage{cacheMessage(100, 100, true)}, "100% cache hit", 1},
		{"missing", []messages.ChatMessage{cacheMessage(100, 100, true), cacheMessage(100, 0, false)}, "unknown", 0},
		{"empty", nil, "unknown", 0},
		{"invalid", []messages.ChatMessage{cacheMessage(100, 101, true)}, "unknown", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			snapshot, err := engine.CollectContextSnapshot(context.Background(), &appconfig.Config{SchemaPath: "schema.json"}, &engine.ConversationState{}, tc.history)
			if err != nil {
				t.Fatal(err)
			}
			if snapshot.Cache != tc.want {
				t.Fatalf("cache = %q, want %q", snapshot.Cache, tc.want)
			}
			if snapshot.CacheKnown != (tc.want != "unknown") || snapshot.CacheFraction != tc.fraction {
				t.Fatalf("cache meter = %v (known %t), want %v (%s)", snapshot.CacheFraction, snapshot.CacheKnown, tc.fraction, tc.want)
			}
		})
	}
}

func TestContextSnapshotRequestViewAndReadOnly(t *testing.T) {
	for _, tc := range []struct {
		name   string
		config *appconfig.Config
	}{
		{"nil config", nil},
		{"free text", &appconfig.Config{}},
		{"structured output", &appconfig.Config{SchemaPath: "schema.json"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			store := testOpenMemoryStore(t, nil)
			session := testAcquireSession(t, store, "context-snapshot")
			registry := tools.NewToolRegistry(nil, tools.WithSandboxFactory(sandbox.New, sandbox.Config{}))
			defer registry.Close()
			state := &engine.ConversationState{
				Session: session, ToolRegistry: registry, SkillCatalog: referenceTestCatalog(t),
				Settings: appconfig.Settings{SystemPrompt: "custom persona"}, DisplayContract: engine.RichTerminalDisplayContract,
				InstructionWarnings: []string{"not yet delivered"},
			}
			engine.RegisterSessionTitleTool(state)
			testAddMessages(t, session, []messages.ChatMessage{
				{Role: messages.MessageRoleSystem, Content: "custom persona", Parts: []messages.ContentPart{{Type: "text", Text: "extra system text"}}},
				{Role: messages.MessageRoleUser, Content: "old question"},
				cacheMessage(10_000, 5_000, true),
				messages.Compaction{Summary: "earlier work"}.Message(),
				{Role: messages.MessageRoleUser, Content: "continue"},
				{Role: messages.MessageRoleAssistant, ToolCalls: []messages.ChatMessageToolCall{{ID: "call", Name: "lookup", Arguments: `{}`}}},
				{Role: messages.MessageRoleTool, ToolCallID: "call", ToolName: "lookup", Content: strings.Repeat("old result ", 1_000)},
				messages.Compaction{ClearThrough: "call"}.Message(),
				cacheMessage(500, 250, true),
			})
			history := testSessionHistory(t, session)
			before, err := json.Marshal(history)
			if err != nil {
				t.Fatal(err)
			}
			metadata, err := session.GetMetadata(ctx)
			if err != nil {
				t.Fatal(err)
			}
			snapshot, err := engine.CollectContextSnapshot(ctx, tc.config, state, history)
			if err != nil {
				t.Fatal(err)
			}
			// Independently compose the custom persona, frontend/title guidance,
			// skills and sandbox in request order. Structured output omits only
			// the send-time contracts, not skills or the sandbox context.
			view := llm.RequestView(history, state.ViewTools())
			if tc.config == nil || tc.config.SchemaPath == "" {
				title, err := engine.SessionTitleGuidance(ctx, state)
				if err != nil || title == "" {
					t.Fatalf("title guidance = %q, err = %v", title, err)
				}
				view = engine.ApplyDisplayContract(view, engine.SendTimeContracts(state.DisplayContract)+"\n\n"+title)
			}
			view[0].Content = state.SkillCatalog.RuntimeSystemPrompt(view[0].Content)
			view, err = llm.WithSandboxContext(view, registry)
			if err != nil {
				t.Fatal(err)
			}
			wantRoles := []engine.ContextRoleUsage{{Role: "user"}, {Role: "assistant"}, {Role: "tool"}, {Role: "system"}}
			for i := range wantRoles {
				for _, msg := range view {
					if msg.Role == wantRoles[i].Role {
						wantRoles[i].Count++
						wantRoles[i].Tokens += llm.EstimateMessageTokens(msg)
					}
				}
			}
			if !reflect.DeepEqual(snapshot.Roles, wantRoles) {
				t.Fatalf("roles = %+v, want %+v", snapshot.Roles, wantRoles)
			}
			if snapshot.Roles[3].Tokens <= llm.EstimateMessageTokens(history[0]) || snapshot.Roles[2].Tokens >= llm.EstimateMessageTokens(history[6]) {
				t.Fatalf("generated guidance or tool clearing not reflected: %+v", snapshot.Roles)
			}
			storedTokens := 0
			for _, msg := range history {
				storedTokens += sessions.EstimateTokens(msg)
			}
			if snapshot.StoredMessages != len(history) || snapshot.StoredTokens != storedTokens || snapshot.Summaries != 1 || snapshot.Clears != 1 {
				t.Fatalf("stored accounting = %+v, want %d messages and %d tokens", snapshot, len(history), storedTokens)
			}
			details, err := engine.ContextStats(ctx, tc.config, state, history)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(details, snapshot.Details()) {
				t.Fatalf("legacy details = %v, snapshot details = %v", details, snapshot.Details())
			}
			after, err := json.Marshal(history)
			if err != nil {
				t.Fatal(err)
			}
			durable, err := json.Marshal(testSessionHistory(t, session))
			if err != nil {
				t.Fatal(err)
			}
			if string(after) != string(before) || string(durable) != string(before) {
				t.Fatal("inspector changed supplied or durable history")
			}
			afterMetadata, err := session.GetMetadata(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(afterMetadata, metadata) || !reflect.DeepEqual(state.InstructionWarnings, []string{"not yet delivered"}) {
				t.Fatal("inspector changed session metadata or consumed instruction warnings")
			}
		})
	}
}

func TestContextSnapshotDetailsPreservesText(t *testing.T) {
	snapshot := engine.ContextSnapshot{
		Roles:     []engine.ContextRoleUsage{{Role: "user", Count: 1, Tokens: 10}, {Role: "assistant", Count: 2, Tokens: 20}, {Role: "tool"}, {Role: "system", Count: 1, Tokens: 30}},
		Summaries: 1, Clears: 2, StoredMessages: 7, StoredTokens: 100, Cache: "75% cache hit",
		Trend: []engine.ContextTrendPoint{{Tokens: 123, Compacted: true}},
	}
	want := []string{
		"requests carry:",
		"user       1 · ~10 tokens",
		"assistant  2 · ~20 tokens",
		"tool       0 · ~0 tokens",
		"system     1 · ~30 tokens",
		"compactions: 1 summary · 2 clears",
		"transcript: 7 msgs · ~100 tokens stored",
		"",
		"session cache: 75% cache hit",
	}
	want = append(want, "")
	want = append(want, snapshot.Usage.Details()...)
	if got := snapshot.Details(); !reflect.DeepEqual(got, want) {
		t.Fatalf("details = %q, want %q", got, want)
	}
}
