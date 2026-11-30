package openai

import (
	"encoding/json"
	"testing"

	"github.com/alexschlessinger/pollytool/llm/internal/contract"
	"github.com/alexschlessinger/pollytool/messages"
)

func wireFields(t *testing.T, body any) map[string]any {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	return got
}

func TestChatCompletionSendsSetSamplingOnly(t *testing.T) {
	req := &contract.CompletionRequest{Model: "local", Messages: messages.User("hi"),
		Sampling: contract.Sampling{TopP: 0.95, TopK: 64, MinP: 0.05, PresencePenalty: 1.5}}
	got := wireFields(t, BuildChatCompletionRequest(req).Streaming(true))
	for key, want := range map[string]float64{"top_p": 0.95, "top_k": 64, "min_p": 0.05, "presence_penalty": 1.5} {
		if got[key] != want {
			t.Fatalf("%s = %v, want %v: %v", key, got[key], want, got)
		}
	}

	req.Sampling = contract.Sampling{TopK: 20}
	got = wireFields(t, BuildChatCompletionRequest(req))
	for _, key := range []string{"top_p", "min_p", "presence_penalty"} {
		if _, ok := got[key]; ok {
			t.Fatalf("%s sent while unset: %v", key, got)
		}
	}
}

func TestResponsesSendsOnlyTopP(t *testing.T) {
	req := &contract.CompletionRequest{Model: "gpt-5.5", Messages: messages.User("hi"),
		Sampling: contract.Sampling{TopP: 0.9, TopK: 64, MinP: 0.05, PresencePenalty: 1}}
	got := wireFields(t, BuildResponsesRequest(req))
	if got["top_p"] != 0.9 {
		t.Fatalf("top_p = %v, want 0.9", got["top_p"])
	}
	for _, key := range []string{"top_k", "min_p", "presence_penalty"} {
		if _, ok := got[key]; ok {
			t.Fatalf("Responses body carries %s: %v", key, got)
		}
	}
}

// A reasoning model answers top_p with "Unsupported parameter", so the
// native body drops it whenever it carries a reasoning block; a gateway's
// body keeps what it was given.
func TestResponsesOmitsTopPWhenReasoning(t *testing.T) {
	req := &contract.CompletionRequest{Model: "gpt-5.5", Messages: messages.User("hi"),
		ThinkingEffort: contract.EffortLevel(contract.LevelHigh), Sampling: contract.Sampling{TopP: 0.9, TopK: 64}}
	if got := wireFields(t, BuildResponsesRequest(req)); got["top_p"] != nil || got["reasoning"] == nil {
		t.Fatalf("native reasoning body: top_p %v, reasoning %v", got["top_p"], got["reasoning"])
	}
	if req.Sampling.TopP != 0.9 {
		t.Fatal("mutated caller")
	}
	if got := wireFields(t, BuildResponsesRequestWith(req, ReplayReasoningItems)); got["top_p"] != 0.9 {
		t.Fatalf("gateway body: top_p %v, want 0.9", got["top_p"])
	}

	notes := AdaptResponsesSampling(req)
	if len(notes) != 2 || notes[0].Feature != "top_k" || notes[1].Feature != "top_p" || !req.Sampling.IsZero() {
		t.Fatalf("notes = %+v, sampling %+v", notes, req.Sampling)
	}
	known := false
	plain := &contract.CompletionRequest{ThinkingEffort: contract.EffortLevel(contract.LevelHigh),
		Capabilities: &contract.ModelCapabilities{Reasoning: &known}, Sampling: contract.Sampling{TopP: 0.9}}
	if notes := AdaptResponsesSampling(plain); len(notes) != 0 || plain.Sampling.TopP != 0.9 {
		t.Fatalf("model known not to reason: notes %+v, top_p %v", notes, plain.Sampling.TopP)
	}
}
