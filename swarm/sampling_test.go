package swarm

import (
	"context"
	"sync"
	"testing"

	"github.com/alexschlessinger/pollytool/llm"
	"github.com/alexschlessinger/pollytool/messages"
)

// A member on the parent's model runs with the parent's sampling controls;
// one on another model gets none of them.
func TestMemberSamplingFollowsTheParentModelOnly(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	seen := map[string]llm.Sampling{}
	model := modelFunc(func(_ context.Context, req *llm.CompletionRequest) messages.ChatMessage {
		mu.Lock()
		seen[req.Model] = req.Sampling
		mu.Unlock()
		return answer("done")
	})
	r := runtimeTest(t, model, 1, 8)
	sampling := llm.Sampling{TopP: 0.9, TopK: 40, MinP: 0.05, PresencePenalty: 1}
	request := r.config.Request
	request.Model, request.Sampling = "test/parent", sampling
	r.UpdateDefaults(request, llm.AgentConfig{MaxIterations: 2}, nil)

	for _, member := range []string{"", "test/other"} {
		if _, err := r.Agent(context.Background(), "", AgentRequest{Label: "Test agent", Task: "inspect", ReadOnly: true, Model: member}); err != nil {
			t.Fatalf("member on %q: %v", member, err)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if seen["test/parent"] != sampling {
		t.Fatalf("member on the parent's model: sampling %+v, want %+v", seen["test/parent"], sampling)
	}
	if other, ok := seen["test/other"]; !ok || !other.IsZero() {
		t.Fatalf("member on another model: sampling %+v (requested %v), want none", other, ok)
	}
}
