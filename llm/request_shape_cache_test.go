package llm

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"sort"
	"strings"
	"testing"

	"github.com/alexschlessinger/pollytool/artifacts"
	"github.com/alexschlessinger/pollytool/messages"
	"github.com/alexschlessinger/pollytool/schema"
	"github.com/alexschlessinger/pollytool/tools"
)

func TestRequestShapeCacheTracksMutableSchemas(t *testing.T) {
	enum := []string{"small", "large"}
	definition := schema.Tool("choose", "choose a size", schema.Params{
		"size": map[string]any{"type": "string", "enum": enum},
	})
	tool := testTool{name: "choose", schema: definition}
	req := &CompletionRequest{
		Model: "model", Temperature: Float32Ptr(0.2), Tools: []tools.Tool{tool},
		Messages:       messages.User("hello"),
		ResponseSchema: &Schema{Raw: map[string]any{"type": "object"}},
	}
	shape := newRequestShapeCache(req.Messages)
	key := func() string {
		t.Helper()
		shape.prepareTools(req.Tools)
		got, err := derivePromptCacheKey(req, req.Messages, shape)
		if err != nil {
			t.Fatal(err)
		}
		want, err := derivePromptCacheKey(req, req.Messages, nil)
		if err != nil || got != want {
			t.Fatalf("cached key %q != current uncached key %q: %v", got, want, err)
		}
		if got, want := estimateRequestToolSchemaTokens(req, shape), estimateToolSchemaTokens(req.Tools); got != want {
			t.Fatalf("cached tokens = %d, current tokens = %d", got, want)
		}
		return got
	}
	before := key()
	entry := shape.tools[0]
	if again := key(); again != before || shape.tools[0] != entry {
		t.Fatal("unchanged schema was not reused")
	}
	for _, change := range []struct {
		name  string
		apply func()
	}{
		{"nested slice", func() { enum[0] = strings.Repeat("changed", 100) }},
		{"nested map", func() {
			definition.Raw["properties"].(map[string]any)["size"].(map[string]any)["description"] = "new description"
		}},
		{"strict", func() { definition.Strict = !definition.Strict }},
		{"response schema", func() { req.ResponseSchema.Raw["description"] = "new response description" }},
		{"temperature pointer", func() { *req.Temperature = 0.8 }},
		{"sampling", func() { req.Sampling.TopK = 40 }},
		{"model", func() { req.Model = "other-model" }},
		{"tool addition", func() {
			req.Tools = append(req.Tools, testTool{name: "new", schema: schema.Tool("new", "new tool", nil)})
		}},
		{"tool removal", func() { req.Tools = req.Tools[:1] }},
	} {
		t.Run(change.name, func(t *testing.T) {
			change.apply()
			after := key()
			if after == before {
				t.Fatal("schema/request change reused stale prompt key")
			}
			before = after
		})
	}
}

func TestPromptCacheKeyPreservesCanonicalShape(t *testing.T) {
	req := &CompletionRequest{Model: "model", Tools: []tools.Tool{
		testTool{name: "first", schema: &schema.ToolSchema{Raw: map[string]any{"title": "same", "description": "z"}}},
		testTool{name: "second", schema: &schema.ToolSchema{Raw: map[string]any{"title": "same", "description": "a"}}},
	}}
	history := []messages.ChatMessage{{Role: messages.MessageRoleSystem, Content: "system"}}
	// This is the pre-cache canonical JSON, including equal-title ordering.
	canonical := `{"version":"polly-prompt-cache-v1","model":"model","system":["system"],"tools":[{"name":"same","strict":false,"schema":{"description":"a","title":"same"}},{"name":"same","strict":false,"schema":{"description":"z","title":"same"}}],"thinking_effort":"off"}`
	digest := sha256.Sum256([]byte(canonical))
	want := hex.EncodeToString(digest[:])
	got, err := derivePromptCacheKey(req, history, nil)
	if err != nil || got != want {
		t.Fatalf("prompt key = %q, want %q: %v", got, want, err)
	}
}

type changingSchemaJSON struct{ text *string }

func (v changingSchemaJSON) MarshalJSON() ([]byte, error) { return json.Marshal(*v.text) }

func TestRequestShapeCacheDoesNotFreezeCustomMarshaler(t *testing.T) {
	text := "first"
	req := &CompletionRequest{Tools: []tools.Tool{testTool{name: "custom", schema: &schema.ToolSchema{Raw: map[string]any{
		"title": "custom", "description": changingSchemaJSON{&text},
	}}}}}
	shape := newRequestShapeCache(nil)
	shape.prepareTools(req.Tools)
	first, err := derivePromptCacheKey(req, nil, shape)
	if err != nil {
		t.Fatal(err)
	}
	text = "changed"
	shape.prepareTools(req.Tools)
	second, err := derivePromptCacheKey(req, nil, shape)
	if err != nil || first == second {
		t.Fatalf("custom schema marshaler change was cached: %q %q %v", first, second, err)
	}
}

func TestAgentRefreshesPromptKeyAfterToolChanges(t *testing.T) {
	model := &promptCacheRecordingLLM{responses: []messages.ChatMessage{{
		Role: messages.MessageRoleAssistant, StopReason: messages.StopReasonToolUse,
		ToolCalls: []messages.ChatMessageToolCall{{ID: "change", Name: "load", Arguments: `{}`}},
	}}}
	registry := tools.NewToolRegistry(nil, tools.WithNativeTools())
	registry.Register(&tools.Func{Name: "load", Run: func(context.Context, tools.Args) (string, error) {
		registry.Register(&tools.Func{Name: "loaded", Desc: "new tool"})
		return "loaded", nil
	}})
	agent := NewAgent(model, registry, AgentConfig{MaxIterations: 2})
	defer agent.Close()
	if _, err := agent.Run(context.Background(), &CompletionRequest{Messages: messages.User("load a tool")}, nil); err != nil {
		t.Fatal(err)
	}
	if len(model.requests) != 2 || model.requests[0].PromptCacheKey == model.requests[1].PromptCacheKey {
		t.Fatal("tool loading reused the earlier prompt cache key")
	}
}

func TestAgentOwnsHistoryBeforeRequestCallbacks(t *testing.T) {
	model := &promptCacheRecordingLLM{}
	agent := NewAgent(model, nil, AgentConfig{MaxIterations: 1})
	req := &CompletionRequest{Messages: []messages.ChatMessage{
		{Role: messages.MessageRoleSystem, Parts: []messages.ContentPart{{Type: "text", Text: "original system"}}},
		{Role: messages.MessageRoleAssistant, ToolCalls: []messages.ChatMessageToolCall{{ID: "old", Name: "run", Arguments: `{"value":"original"}`}}},
		{Role: messages.MessageRoleTool, ToolCallID: "old", ToolName: "run", Content: "old result"},
		{Role: messages.MessageRoleUser, Content: "question"},
	}}
	_, err := agent.Run(context.Background(), req, &AgentCallbacks{BeforeFirstRequest: func(ProjectionStats) error {
		req.Messages[0].Parts[0].Text = "mutated caller system"
		req.Messages[1].ToolCalls[0].Arguments = `{"value":"mutated"}`
		return nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	if len(model.requests) != 1 {
		t.Fatalf("requests = %d, want 1", len(model.requests))
	}
	got := model.requests[0].Messages
	if got[0].GetContent() != "original system" || got[1].ToolCalls[0].Arguments != `{"value":"original"}` {
		t.Fatalf("caller mutation leaked into the owned request history: %#v", got)
	}
}

// Keep the pre-cache algorithm as the benchmark baseline. Its map-backed shape
// serializes schemas directly and does not pay for the new snapshot machinery.
func benchmarkUncachedPromptKey(req *CompletionRequest) (string, error) {
	type toolShape struct {
		Name   string         `json:"name"`
		Strict bool           `json:"strict"`
		Raw    map[string]any `json:"schema"`
	}
	shape := struct {
		Version        string      `json:"version"`
		Model          string      `json:"model"`
		System         []string    `json:"system"`
		Tools          []toolShape `json:"tools"`
		ThinkingEffort string      `json:"thinking_effort"`
	}{Version: promptCacheKeyVersion, Model: req.Model, ThinkingEffort: req.ThinkingEffort.String()}
	for _, msg := range req.Messages {
		if msg.Role == messages.MessageRoleSystem {
			shape.System = append(shape.System, msg.GetContent())
		}
	}
	for _, tool := range req.Tools {
		s := tool.GetSchema()
		shape.Tools = append(shape.Tools, toolShape{s.Title(), s.Strict, s.Raw})
	}
	sort.SliceStable(shape.Tools, func(i, j int) bool { return shape.Tools[i].Name < shape.Tools[j].Name })
	encoded, err := json.Marshal(shape)
	if err != nil {
		return "", err
	}
	digest := sha256.Sum256(encoded)
	return hex.EncodeToString(digest[:]), nil
}

func BenchmarkRequestShapeCache(b *testing.B) {
	for _, cached := range []bool{false, true} {
		b.Run(fmt.Sprintf("cached=%t", cached), func(b *testing.B) {
			req := &CompletionRequest{Messages: []messages.ChatMessage{{Role: messages.MessageRoleSystem, Content: strings.Repeat("instructions ", 10000)}}}
			for i := 0; i < 50; i++ {
				name := fmt.Sprintf("tool_%d", i)
				req.Tools = append(req.Tools, testTool{name: name, schema: schema.Tool(name, strings.Repeat("description ", 100), schema.Params{"value": schema.S("value")})})
			}
			var shape *requestShapeCache
			if cached {
				shape = newRequestShapeCache(req.Messages)
			}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				var err error
				if cached {
					shape.prepareTools(req.Tools)
					_, err = derivePromptCacheKey(req, req.Messages, shape)
				} else {
					estimateToolSchemaTokens(req.Tools)
					_, err = benchmarkUncachedPromptKey(req)
				}
				if err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

type mutableNativeTool struct {
	tools.NativeTool
	name   string
	schema *schema.ToolSchema
}

func (t *mutableNativeTool) GetName() string { return t.name }
func (t *mutableNativeTool) GetSchema() *schema.ToolSchema {
	return t.schema
}
func (t *mutableNativeTool) Execute(context.Context, map[string]any) (string, error) {
	return "", nil
}

func TestRequestShapeCacheFastPathsImmutableBuiltins(t *testing.T) {
	registry := tools.NewToolRegistry(nil, tools.WithNativeTools(), tools.WithUnsafeNoSandbox())
	defer registry.Close()
	for _, name := range []string{"bash", "list_dir", "write_file", "edit_file"} {
		if _, err := registry.LoadToolAuto(name); err != nil {
			t.Fatalf("load %s: %v", name, err)
		}
	}
	store := newTestArtifactStore()
	agent := NewAgent(nil, registry, AgentConfig{
		ArtifactStore: store,
		OpenArtifact:  func(context.Context, string) (artifacts.Ref, io.ReadCloser, error) { return artifacts.Ref{}, nil, nil },
	})
	defer agent.Close()

	// Verify agent-private builtin tools also return cached immutable schema pointers.
	for _, name := range BuiltinToolNames() {
		tool, ok := agent.ToolRegistry().Get(name)
		if !ok {
			t.Fatalf("missing agent builtin %s", name)
		}
		s1, s2 := tool.GetSchema(), tool.GetSchema()
		if s1 == nil || s1 != s2 {
			t.Fatalf("%s GetSchema() did not return cached singleton pointer", name)
		}
	}
	localAgent := NewAgent(nil, tools.NewToolRegistry(nil), AgentConfig{ArtifactStore: store})
	defer localAgent.Close()
	localRead, _ := localAgent.ToolRegistry().Get(BuiltinReadArtifact)
	sharedRead, _ := agent.ToolRegistry().Get(BuiltinReadArtifact)
	if localRead.GetSchema() == sharedRead.GetSchema() {
		t.Fatal("read_artifact local and shared schemas must remain distinct")
	}

	allBuiltins := agent.ToolRegistry().All()
	req := &CompletionRequest{
		Model:    "model",
		Tools:    allBuiltins,
		Messages: []messages.ChatMessage{{Role: messages.MessageRoleSystem, Content: "rules"}, {Role: messages.MessageRoleUser, Content: "hi"}},
	}
	shape := newRequestShapeCache(req.Messages)
	shape.prepareTools(req.Tools)
	firstKey, err := derivePromptCacheKey(req, req.Messages, shape)
	if err != nil {
		t.Fatal(err)
	}
	wantKey, err := derivePromptCacheKey(req, req.Messages, nil)
	if err != nil || firstKey != wantKey {
		t.Fatalf("key = %q, want %q: %v", firstKey, wantKey, err)
	}
	for i, entry := range shape.tools {
		if entry.immutableSchema == nil {
			t.Fatalf("builtin tool %s was not fast-pathed as immutable", req.Tools[i].GetName())
		}
	}

	// A second fresh requestShapeCache should share the same precomputed entries.
	other := newRequestShapeCache(req.Messages)
	other.prepareTools(req.Tools)
	for i := range shape.tools {
		if other.tools[i] != shape.tools[i] {
			t.Fatalf("fresh cache did not reuse shared entry for builtin %s", req.Tools[i].GetName())
		}
	}

	// Steady-state prepareTools + derivePromptCacheKey must not allocate for unchanged builtins.
	if allocs := testing.AllocsPerRun(100, func() {
		shape.prepareTools(req.Tools)
		if _, err := derivePromptCacheKey(req, req.Messages, shape); err != nil {
			t.Fatal(err)
		}
	}); allocs != 0 {
		t.Fatalf("steady-state builtin prepareTools+derivePromptCacheKey allocated %.1f allocs/run, want 0", allocs)
	}

	// Loading read_file changes bash's dynamic schema pointer and must invalidate the cache.
	if _, err := registry.LoadToolAuto("read_file"); err != nil {
		t.Fatalf("load read_file: %v", err)
	}
	req.Tools = agent.ToolRegistry().All()
	shape.prepareTools(req.Tools)
	afterKey, err := derivePromptCacheKey(req, req.Messages, shape)
	if err != nil {
		t.Fatal(err)
	}
	wantAfter, err := derivePromptCacheKey(req, req.Messages, nil)
	if err != nil || afterKey != wantAfter {
		t.Fatalf("updated key = %q, want %q: %v", afterKey, wantAfter, err)
	}
	if afterKey == firstKey {
		t.Fatal("loading read_file did not invalidate prompt cache key")
	}
}

func TestRequestShapeCacheDetectsMutableNativeTool(t *testing.T) {
	// Even a custom user tool embedding tools.NativeTool (GetType="native",
	// GetSource="builtin") must NOT skip structural change detection.
	enum := []string{"alpha", "beta"}
	rawSchema := schema.Tool("user_native", "v1", schema.Params{
		"mode": map[string]any{"type": "string", "enum": enum},
	}, "mode")
	custom := &mutableNativeTool{name: "user_native", schema: rawSchema}
	req := &CompletionRequest{
		Model:    "model",
		Tools:    []tools.Tool{custom},
		Messages: messages.User("go"),
	}
	shape := newRequestShapeCache(req.Messages)
	shape.prepareTools(req.Tools)
	if shape.tools[0].immutableSchema != nil {
		t.Fatal("custom tool embedding tools.NativeTool was misclassified as immutable builtin")
	}
	before, err := derivePromptCacheKey(req, req.Messages, shape)
	if err != nil {
		t.Fatal(err)
	}
	// Mutate Raw and nested slice in place while keeping the same *schema.ToolSchema pointer.
	enum[0] = "gamma"
	shape.prepareTools(req.Tools)
	afterSlice, err := derivePromptCacheKey(req, req.Messages, shape)
	if err != nil || afterSlice == before {
		t.Fatalf("in-place slice mutation missed: before=%q after=%q err=%v", before, afterSlice, err)
	}
	rawSchema.Raw["description"] = "v2"
	shape.prepareTools(req.Tools)
	afterMap, err := derivePromptCacheKey(req, req.Messages, shape)
	if err != nil || afterMap == afterSlice {
		t.Fatalf("in-place map mutation missed: before=%q after=%q err=%v", afterSlice, afterMap, err)
	}
	rawSchema.Strict = true
	shape.prepareTools(req.Tools)
	afterStrict, err := derivePromptCacheKey(req, req.Messages, shape)
	if err != nil || afterStrict == afterMap {
		t.Fatalf("in-place Strict mutation missed: before=%q after=%q err=%v", afterMap, afterStrict, err)
	}
	want, err := derivePromptCacheKey(req, req.Messages, nil)
	if err != nil || afterStrict != want {
		t.Fatalf("cached key = %q, want %q: %v", afterStrict, want, err)
	}
}

func TestSchemaMapEqualSemantics(t *testing.T) {
	if !schemaMapEqual(nil, nil) {
		t.Fatal("nil maps should be equal")
	}
	if schemaMapEqual(nil, map[string]any{}) || schemaMapEqual(map[string]any{}, nil) {
		t.Fatal("nil and empty maps must not be equal")
	}
	if schemaMapEqual(map[string]any{"a": nil}, map[string]any{"b": nil}) {
		t.Fatal("different keys with nil values must not be equal")
	}
	if schemaMapEqual(map[string]any{"a": []string(nil)}, map[string]any{"a": []string{}}) {
		t.Fatal("nil and empty []string must not be equal")
	}
	if schemaMapEqual(map[string]any{"a": []any(nil)}, map[string]any{"a": []any{}}) {
		t.Fatal("nil and empty []any must not be equal")
	}
	if schemaMapEqual(map[string]any{"a": []string{"x"}}, map[string]any{"a": []any{"x"}}) {
		t.Fatal("[]string and []any must not be equal")
	}
	if schemaMapEqual(map[string]any{"n": 1}, map[string]any{"n": float64(1)}) {
		t.Fatal("int and float64 must not be equal")
	}
	if schemaMapEqual(map[string]any{"n": math.NaN()}, map[string]any{"n": math.NaN()}) {
		t.Fatal("NaN must not equal NaN")
	}
	if !schemaMapEqual(map[string]any{"k": int64(42)}, map[string]any{"k": int64(42)}) {
		t.Fatal("fallback equal int64 failed")
	}
	if schemaMapEqual(map[string]any{"k": int64(42)}, map[string]any{"k": int64(43)}) {
		t.Fatal("fallback unequal int64 matched")
	}
}

func BenchmarkRequestShapeCacheBuiltins(b *testing.B) {
	registry := tools.NewToolRegistry(nil, tools.WithNativeTools(), tools.WithUnsafeNoSandbox())
	defer registry.Close()
	for _, name := range []string{"bash", "read_file", "list_dir", "write_file", "edit_file"} {
		if _, err := registry.LoadToolAuto(name); err != nil {
			b.Fatalf("load %s: %v", name, err)
		}
	}
	agent := NewAgent(nil, registry, AgentConfig{ArtifactStore: newTestArtifactStore()})
	defer agent.Close()
	req := &CompletionRequest{
		Model:    "openai/gpt-5",
		Tools:    agent.ToolRegistry().All(),
		Messages: []messages.ChatMessage{{Role: messages.MessageRoleSystem, Content: strings.Repeat("instructions ", 1000)}},
	}

	b.Run("steady", func(b *testing.B) {
		shape := newRequestShapeCache(req.Messages)
		shape.prepareTools(req.Tools)
		if _, err := derivePromptCacheKey(req, req.Messages, shape); err != nil {
			b.Fatal(err)
		}
		b.ReportAllocs()
		b.ResetTimer()
		for range b.N {
			shape.reseed(req.Messages)
			shape.prepareTools(req.Tools)
			if _, err := derivePromptCacheKey(req, req.Messages, shape); err != nil {
				b.Fatal(err)
			}
		}
	})

	b.Run("fresh_run", func(b *testing.B) {
		// Prime once so we measure steady-state fresh Agent.Run slices.
		warm := newRequestShapeCache(req.Messages)
		warm.prepareTools(req.Tools)
		b.ReportAllocs()
		b.ResetTimer()
		for range b.N {
			shape := newRequestShapeCache(req.Messages)
			shape.prepareTools(req.Tools)
		}
	})
}
