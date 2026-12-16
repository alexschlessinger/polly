package swarm

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/alexschlessinger/pollytool/llm"
)

// Run real member assignments through a loopback provider, so the first
// assignment can finish before the parent signs in to any ChatGPT account.
func TestMemberFollowupsPinFirstSelectedAccount(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodPost {
			http.NotFound(w, req)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintln(w, `{"choices":[{"message":{"role":"assistant","content":"done"},"finish_reason":"stop"}]}`)
	}))
	defer server.Close()
	r := runtimeTest(t, llm.NewMultiPass(map[string]string{"openai": "fixture"}), 1, 5)
	r.UpdateDefaults(llm.CompletionRequest{Model: "openai/fixture", BaseURL: server.URL, StreamMode: llm.Buffered}, llm.AgentConfig{MaxIterations: 4}, nil)
	ctx := t.Context()
	selectParent := func(id string) {
		t.Helper()
		md, err := r.config.Parent.GetMetadata(ctx)
		if err != nil {
			t.Fatal(err)
		}
		md.ChatGPTAccount = id
		if err := r.config.Parent.SetMetadata(ctx, md); err != nil {
			t.Fatal(err)
		}
	}
	assign := func(id, want string) string {
		t.Helper()
		req := AgentRequest{Session: id, Task: "continue"}
		if id == "" {
			req.Label = "Test agent"
			req.ReadOnly = true
		}
		result, err := r.Agent(ctx, "", req)
		if err != nil {
			t.Fatal(err)
		}
		state, err := r.State(ctx)
		if err != nil {
			t.Fatal(err)
		}
		md, err := r.config.Store.GetMetadata(ctx, state.Members[result.Session].Name)
		if err != nil {
			t.Fatal(err)
		}
		if md.ChatGPTAccount != want {
			t.Fatalf("member %s account %q, want %q", result.Session, md.ChatGPTAccount, want)
		}
		return result.Session
	}
	member := assign("", "")
	selectParent("one")
	assign(member, "one")
	selectParent("two")
	assign(member, "one")
	assign("", "two")
}
