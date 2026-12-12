package llm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/alexschlessinger/pollytool/artifacts"
	"github.com/alexschlessinger/pollytool/llm/internal/imgproj"
	"github.com/alexschlessinger/pollytool/messages"
	"github.com/alexschlessinger/pollytool/tools"
)

func TestCapabilityProjectionPreservesHistoryAndIsIdempotent(t *testing.T) {
	ref := artifacts.RefForBlob(artifacts.Blob{Kind: artifacts.KindImage, MIMEType: "image/png", Data: []byte("unread bytes")})
	ref.ImageToken = "[image #2]"
	req := &CompletionRequest{Model: "test/text", Temperature: Float32Ptr(.7), ThinkingEffort: EffortLevel(LevelHigh), Tools: []tools.Tool{&tools.Func{Name: "lookup"}}, Messages: []messages.ChatMessage{
		{Role: messages.MessageRoleUser, Content: "view [image #1]", Parts: []messages.ContentPart{{Type: "image_base64", ImageData: "private-image-bytes", MimeType: "image/png", Reference: "[image #1]"}}},
		{Role: messages.MessageRoleAssistant, ToolCalls: []messages.ChatMessageToolCall{{ID: "call", Name: "lookup", Arguments: `{"q":"find"}`}}},
		{Role: messages.MessageRoleTool, ToolCallID: "call", ToolName: "lookup", Content: "found", Parts: []messages.ContentPart{{Type: "image_url", ImageURL: "https://private.example/image.png"}, {Type: "image_artifact", Artifact: &ref}}},
		{Role: messages.MessageRoleUser, Content: "compare [image #1] and [image #2]"},
	}}
	before := cloneMessages(req.Messages)
	caps := ModelCapabilities{InputModalities: []string{"text"}, Tools: truth(false), Reasoning: truth(false), Parameters: map[string]bool{"temperature": false}}
	out, notes, err := PrepareCapabilities(req, caps, false)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(out.Messages)
	for _, bad := range []string{"private-image-bytes", "https://private.example/image.png", "image_artifact", "tool_calls", "tool_call_id"} {
		if strings.Contains(string(raw), bad) {
			t.Fatalf("leaked %s: %s", bad, raw)
		}
	}
	if !strings.Contains(string(raw), "call (lookup)") || !strings.Contains(string(raw), "cannot view images") {
		t.Fatal("lost associated text")
	}
	if !reflect.DeepEqual(req.Messages, before) || req.Temperature == nil || !req.ThinkingEffort.IsEnabled() || len(req.Tools) != 1 {
		t.Fatal("mutated caller")
	}
	// Three notes, not four: the reasoning effort is dropped for a model that
	// cannot reason, and that one drops silently — every session carries an
	// effort, so it would be reported on every turn.
	if len(out.Tools) != 0 || out.Temperature != nil || out.ThinkingEffort.IsEnabled() || len(notes) != 3 || notes[0].Count != 3 {
		t.Fatalf("adaptation: %+v", notes)
	}
	for _, note := range notes {
		if note.Feature == "reasoning" {
			t.Fatalf("a model that cannot reason reported its dropped effort: %+v", note)
		}
	}
	again, notes, err := PrepareCapabilities(out, caps, false)
	if err != nil || len(notes) != 0 || !reflect.DeepEqual(again.Messages, out.Messages) {
		t.Fatal("not idempotent")
	}
	// Agent.Run tells projection that media was already replaced; the text
	// references left behind must not be resolved as images.
	projected, stats, err := projectCompletionRequest(context.Background(), again, nil, &runState{images: &imgproj.Cache{Omit: omitsImages(caps)}})
	if err != nil || stats.HydratedImages != 0 || len(projected) == 0 {
		t.Fatalf("text reference projection: %+v %v", stats, err)
	}
}

// A parameter the model drops is reported once for the agent, not on each
// request: every iteration and turn of a conversation prepares it again.
func TestAdaptationNoticesRepeatOnlyForAnotherModel(t *testing.T) {
	model := &metadataRecordingLLM{info: ModelInfo{ModelCapabilities: ModelCapabilities{Parameters: map[string]bool{"temperature": false}}}}
	agent := NewAgent(model, nil, AgentConfig{})
	defer agent.Close()
	var notes []string
	cb := &AgentCallbacks{OnAdaptation: func(n RequestAdaptation) { notes = append(notes, n.Message) }}
	run := func(name string) {
		t.Helper()
		req := &CompletionRequest{Model: name, Temperature: Float32Ptr(.7), Messages: messages.User("hi")}
		if _, err := agent.Run(context.Background(), req, cb); err != nil {
			t.Fatal(err)
		}
	}
	run("custom/a")
	run("custom/a")
	if len(notes) != 1 {
		t.Fatalf("a second turn repeated the notice: %q", notes)
	}
	run("custom/b")
	if len(notes) != 2 {
		t.Fatalf("another model's notice was swallowed: %q", notes)
	}
}

// A request's output limit is held to the model's own, and to the room the
// window keeps for the reply.
func TestCapabilitiesHoldTheOutputLimitToTheModels(t *testing.T) {
	limit := 16_384
	caps := ModelCapabilities{OutputTokens: &limit}
	for _, tc := range []struct{ asked, want int }{{64_000, 16_384}, {8_000, 8_000}, {0, 0}} {
		out, _, err := PrepareCapabilities(&CompletionRequest{Model: "custom/m", MaxTokens: tc.asked}, caps, false)
		if err != nil || out.MaxTokens != tc.want {
			t.Fatalf("max tokens %d = %d, %v; want %d", tc.asked, out.MaxTokens, err, tc.want)
		}
	}
	window := 32_768
	out, _, err := PrepareCapabilities(&CompletionRequest{Model: "custom/m", MaxTokens: 32_000, MaxContextTokens: 256_000}, ModelCapabilities{ContextTokens: &window}, false)
	if err != nil || out.MaxTokens != 8_192 || out.MaxContextTokens != 24_576 {
		t.Fatalf("on a 32k window: max tokens %d, budget %d, %v; want 8192 and 24576", out.MaxTokens, out.MaxContextTokens, err)
	}
	// A window that bounds input alone keeps no room for the reply.
	out, _, err = PrepareCapabilities(&CompletionRequest{Model: "gemini/m", MaxTokens: 32_000, MaxContextTokens: 256_000}, ModelCapabilities{ContextTokens: &window}, false)
	if err != nil || out.MaxTokens != 32_000 || out.MaxContextTokens != window {
		t.Fatalf("on an input window: max tokens %d, budget %d, %v; want 32000 and %d", out.MaxTokens, out.MaxContextTokens, err, window)
	}

	// Providers requiring explicit max_tokens fill zero MaxTokens from OutputTokens, clamped by windowFit.
	out64k := 64_000
	win200k := 200_000
	out, _, err = PrepareCapabilities(&CompletionRequest{Model: "anthropic/m", MaxTokens: 0, MaxContextTokens: 256_000}, ModelCapabilities{ContextTokens: &win200k, OutputTokens: &out64k}, false)
	if err != nil || out.MaxTokens != 50_000 || out.MaxContextTokens != 150_000 {
		t.Fatalf("anthropic 200k window: max tokens %d, budget %d, %v; want 50000 and 150000", out.MaxTokens, out.MaxContextTokens, err)
	}
	win1m := 1_000_000
	out, _, err = PrepareCapabilities(&CompletionRequest{Model: "anthropic/m", MaxTokens: 0, MaxContextTokens: 256_000}, ModelCapabilities{ContextTokens: &win1m, OutputTokens: &out64k}, false)
	if err != nil || out.MaxTokens != 64_000 || out.MaxContextTokens != 256_000 {
		t.Fatalf("anthropic 1M window: max tokens %d, budget %d, %v; want 64000 and 256000", out.MaxTokens, out.MaxContextTokens, err)
	}
	out, _, err = PrepareCapabilities(&CompletionRequest{Model: "anthropic/m", MaxTokens: 0, MaxContextTokens: 256_000}, ModelCapabilities{ContextTokens: &win200k}, false)
	if err != nil || out.MaxTokens != 0 {
		t.Fatalf("anthropic unknown OutputTokens: max tokens %d, %v; want 0", out.MaxTokens, err)
	}
}

func TestCapabilityContractsAndUnknowns(t *testing.T) {
	req := &CompletionRequest{Model: "custom/m", Temperature: Float32Ptr(.5), ThinkingEffort: EffortLevel(LevelHigh), ResponseSchema: &Schema{}}
	if _, _, err := PrepareCapabilities(req, ModelCapabilities{StructuredOutput: truth(false)}, false); err == nil {
		t.Fatal("schema downgraded")
	}
	if _, _, err := PrepareCapabilities(req, ModelCapabilities{Tools: truth(false)}, true); err == nil {
		t.Fatal("required tools downgraded")
	}
	out, notes, err := PrepareCapabilities(req, ModelCapabilities{}, false)
	if err != nil || len(notes) != 0 || out.Temperature == nil || !out.ThinkingEffort.IsEnabled() {
		t.Fatal("unknown changed request")
	}
	// Partial reasoning declarations must not become complete exclusions.
	out, _, _ = PrepareCapabilities(req, ModelCapabilities{ReasoningEfforts: []string{"low"}}, false)
	if !out.ThinkingEffort.IsEnabled() {
		t.Fatal("partial effort declaration enforced")
	}
	out, _, _ = PrepareCapabilities(req, ModelCapabilities{ReasoningEfforts: []string{"low"}, ReasoningEffortsComplete: true}, false)
	if out.ThinkingEffort.IsEnabled() {
		t.Fatal("complete effort declaration ignored")
	}
}

type metadataRecordingLLM struct {
	recordingSequentialLLM
	info ModelInfo
}

func (m *metadataRecordingLLM) GetModelInfo(context.Context, ModelTarget) (*ModelInfo, error) {
	return &m.info, nil
}

func TestTextOnlyAgentNeverHydratesImagesAndHonorsContextBudget(t *testing.T) {
	store := newTestArtifactStore()
	ref := putTestArtifact(t, store, artifacts.Blob{Kind: artifacts.KindImage, MIMEType: "image/png", Data: []byte("stored original")})
	ref.ImageToken = "[image #1]"
	model := &metadataRecordingLLM{info: ModelInfo{ModelCapabilities: ModelCapabilities{InputModalities: []string{"text"}, Tools: truth(false)}}}
	agent := NewAgent(model, nil, AgentConfig{ArtifactStore: store})
	defer agent.Close()
	history := []messages.ChatMessage{{Role: messages.MessageRoleUser, Content: "view [image #1]", Parts: []messages.ContentPart{imageArtifactPart(ref)}}}
	original := cloneMessages(history)
	var notes []RequestAdaptation
	result, err := agent.Run(context.Background(), &CompletionRequest{Model: "custom/m", Messages: history}, &AgentCallbacks{OnAdaptation: func(n RequestAdaptation) { notes = append(notes, n) }})
	if err != nil || len(model.requests) != 1 || result.Projection.HydratedImages != 0 {
		t.Fatalf("run: %+v %v", result, err)
	}
	if !reflect.DeepEqual(history, original) || len(store.blobs) != 1 {
		t.Fatal("original lost")
	}
	raw, _ := json.Marshal(model.requests)
	if strings.Contains(string(raw), "image_artifact") || strings.Contains(string(raw), "stored original") {
		t.Fatalf("media sent: %s", raw)
	}
	if len(notes) == 0 || notes[0].Feature != "images" {
		t.Fatalf("no notice: %+v", notes)
	}
	// Switching back to a vision-capable model restores media from the same history.
	model.info.InputModalities = nil
	vision, err := agent.Run(context.Background(), &CompletionRequest{Model: "custom/vision", Messages: history}, nil)
	if err != nil || vision.Projection.HydratedImages != 1 {
		t.Fatalf("vision switch: %+v %v", vision, err)
	}
	n := 2000
	model.info.ContextTokens = &n
	model.info.InputModalities = []string{"text"}
	_, err = agent.Run(context.Background(), &CompletionRequest{Messages: messages.User(strings.Repeat("x", 20000)), MaxContextTokens: 100000}, nil)
	var limit *ContextLimitError
	if !errors.As(err, &limit) || limit.Limit != 1500 {
		t.Fatalf("explicit context budget was not clamped to the model window: %v", err)
	}
}

func TestMultiPassWireHostRoutingAndTextOnlyAdaptation(t *testing.T) {
	for _, provider := range []string{"huggingface", "openrouter"} {
		t.Run(provider, func(t *testing.T) {
			var body map[string]any
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/chat/completions" {
					http.Error(w, "unexpected metadata lookup", 500)
					return
				}
				_ = json.NewDecoder(r.Body).Decode(&body)
				fmt.Fprint(w, `{"choices":[{"message":{"role":"assistant","content":"done"},"finish_reason":"stop"}]}`)
			}))
			defer server.Close()
			model := provider + "/org/m"
			host := "host/turbo"
			if provider == "huggingface" {
				model += ":cerebras"
				host = ""
			}
			streamMode := Buffered
			caps := ModelCapabilities{InputModalities: []string{"text"}, Tools: truth(false)}
			req := &CompletionRequest{Model: model, ModelHost: host, BaseURL: server.URL, APIKey: "fixture", StreamMode: streamMode, Capabilities: &caps, Messages: []messages.ChatMessage{{Role: messages.MessageRoleUser, Parts: []messages.ContentPart{{Type: "image_url", ImageURL: "https://secret/image"}}}}}
			agent := NewAgent(NewMultiPass(nil), nil, AgentConfig{})
			defer agent.Close()
			if _, err := agent.Run(context.Background(), req, nil); err != nil {
				t.Fatal(err)
			}
			raw, _ := json.Marshal(body)
			if strings.Contains(string(raw), "https://secret/image") || strings.Contains(string(raw), "image_url") {
				t.Fatalf("media leaked: %s", raw)
			}
			if provider == "huggingface" {
				if body["model"] != "org/m:cerebras" || body["provider"] != nil {
					t.Fatalf("HF route: %s", raw)
				}
			} else {
				route := body["provider"].(map[string]any)
				if route["allow_fallbacks"] != false || !reflect.DeepEqual(route["only"], []any{"host/turbo"}) || body["model"] != "org/m" {
					t.Fatalf("OR route: %s", raw)
				}
			}
		})
	}
}

func TestTextOnlyToolContinuationRetainsOriginalMedia(t *testing.T) {
	store := newTestArtifactStore()
	rich := &testRichTool{name: "render", output: tools.ToolOutput{Text: "rendered", Media: []tools.ToolMedia{{Data: []byte("image bytes"), MIMEType: "image/png", Name: "render.png"}}}}
	registry := tools.NewToolRegistry([]tools.Tool{rich})
	defer registry.Close()
	model := &metadataRecordingLLM{info: ModelInfo{ModelCapabilities: ModelCapabilities{InputModalities: []string{"text"}, Tools: truth(true)}}, recordingSequentialLLM: recordingSequentialLLM{responses: []messages.ChatMessage{{Role: messages.MessageRoleAssistant, StopReason: messages.StopReasonToolUse, ToolCalls: []messages.ChatMessageToolCall{{ID: "render", Name: "render", Arguments: `{}`}}}}}}
	agent := NewAgent(model, registry, AgentConfig{ArtifactStore: store})
	defer agent.Close()
	result, err := agent.Run(context.Background(), &CompletionRequest{Model: "custom/text", Messages: messages.User("render it")}, nil)
	if err != nil || len(model.requests) != 2 {
		t.Fatalf("continuation: %v", err)
	}
	for _, batch := range model.requests {
		for _, msg := range batch {
			for _, part := range msg.Parts {
				if imgproj.IsImagePart(part) || part.ImageURL != "" || part.ImageData != "" {
					t.Fatal("tool media reached text-only provider")
				}
			}
		}
	}
	found := false
	for _, msg := range result.AllMessages {
		for _, part := range msg.Parts {
			if imgproj.IsImagePart(part) {
				found = true
			}
		}
	}
	if !found || len(store.blobs) == 0 {
		t.Fatal("durable tool image was lost")
	}
}

// A sampling control the catalog rules out is dropped and reported; one the
// catalog lists goes through.
func TestCapabilitiesDropUnsupportedSampling(t *testing.T) {
	req := &CompletionRequest{Model: "test/m", Messages: messages.User("hi"),
		Sampling: Sampling{TopP: 0.9, TopK: 40, MinP: 0.05, PresencePenalty: 1}}
	caps := ModelCapabilities{Parameters: map[string]bool{"top_p": true, "presence_penalty": true}, ParametersComplete: true}
	out, notes, err := PrepareCapabilities(req, caps, false)
	if err != nil {
		t.Fatal(err)
	}
	if want := (Sampling{TopP: 0.9, PresencePenalty: 1}); out.Sampling != want {
		t.Fatalf("sampling = %+v, want %+v", out.Sampling, want)
	}
	if len(notes) != 2 || notes[0].Feature != "top_k" || notes[1].Feature != "min_p" {
		t.Fatalf("notes = %+v", notes)
	}
	if req.Sampling.TopK != 40 {
		t.Fatal("mutated caller")
	}
}

// A control the provider's API or the model would not take is cleared and
// reported in preparation, with or without a catalog entry for the model.
func TestPrepareReportsProviderSamplingRules(t *testing.T) {
	features := func(notes []RequestAdaptation) string {
		var names []string
		for _, note := range notes {
			names = append(names, note.Feature)
		}
		return strings.Join(names, ",")
	}
	all := Sampling{TopP: 0.9, TopK: 40, MinP: 0.05, PresencePenalty: 1}
	for _, tc := range []struct {
		model, baseURL string
		effort         ThinkingEffort
		caps           *ModelCapabilities
		want           string
		left           Sampling
	}{
		{model: "anthropic/claude-opus-4-7", want: "min_p,presence_penalty,top_p,top_k"},
		{model: "anthropic/claude-sonnet-4-5", effort: EffortLevel(LevelHigh), caps: &ModelCapabilities{}, want: "min_p,presence_penalty,top_k,top_p"},
		{model: "gemini/gemini-3-pro-preview", want: "min_p,presence_penalty", left: Sampling{TopP: 0.9, TopK: 40}},
		{model: "openai/gpt-5.5", effort: EffortLevel(LevelHigh), want: "top_k,min_p,presence_penalty,top_p"},
		{model: "openai/local", baseURL: "http://127.0.0.1:8080/v1", effort: EffortLevel(LevelHigh), left: all},
		{model: "codex/gpt-5.5", want: "top_p,top_k,min_p,presence_penalty"},
		{model: "ollama/qwen3", left: all},
	} {
		req := &CompletionRequest{Model: tc.model, BaseURL: tc.baseURL, Messages: messages.User("hi"), MaxTokens: 8192, ThinkingEffort: tc.effort, Sampling: all}
		out, notes, err := prepareWithCapabilities(req, tc.caps, false)
		if err != nil {
			t.Fatalf("%s: %v", tc.model, err)
		}
		if got := features(notes); got != tc.want || out.Sampling != tc.left {
			t.Fatalf("%s: notes %q, want %q; sampling %+v, want %+v", tc.model, got, tc.want, out.Sampling, tc.left)
		}
		if req.Sampling != all {
			t.Fatalf("%s: mutated caller", tc.model)
		}
	}
}
