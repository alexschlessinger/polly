package llm

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/alexschlessinger/pollytool/llm/codex"
	"github.com/alexschlessinger/pollytool/llm/openai"
	"github.com/alexschlessinger/pollytool/messages"
	"github.com/alexschlessinger/pollytool/tools"
)

// Populate the same private file that the simulated OAuth issuer exercises
// in llm/codex. No credentials or network calls are required.
func accountsForTurn(t *testing.T) *Accounts {
	t.Helper()
	dir := t.TempDir()
	a, err := OpenAccounts(AccountConfig{AppName: "Test", DataDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	l, err := a.StartLogin(t.Context(), "", false)
	if err != nil {
		t.Fatal(err)
	}
	l.Close()
	files, _ := filepath.Glob(filepath.Join(dir, "chatgpt-*.json"))
	data := `{"Version":1,"App":"Test","Host":"urn:uuid:test","Default":"one","Registrations":[
 {"ID":"one","ClientID":"app-a","Subject":"a","access_token":"first","ExpiresAt":"2100-01-01T00:00:00Z","scope":"chatgpt.tokens.use.direct"},
 {"ID":"two","ClientID":"app-b","Subject":"b","access_token":"second","ExpiresAt":"2100-01-01T00:00:00Z","scope":"chatgpt.tokens.use.direct"}
 ]}`
	if err := os.WriteFile(files[0], []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	return a
}

type planTransport func(*http.Request) (*http.Response, error)

func (f planTransport) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestChatGPTCodingTurnPinsAccountAcrossToolAndRetry(t *testing.T) {
	a := accountsForTurn(t)
	var posts, executed atomic.Int32
	transport := planTransport(func(req *http.Request) (*http.Response, error) {
		token := strings.TrimPrefix(req.Header.Get("Authorization"), "Bearer ")
		if req.URL.Host != "api.openai.com" || req.Header.Get("chatgpt-account-id") != "" {
			t.Errorf("unexpected request %v", req.URL)
		}
		if req.URL.Path == "/v1/models" {
			body := fmt.Sprintf(`{"models":[{"visibility":"list","slug":"%s","display_name":"Authorized"}]}`, token)
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{}}, nil
		}
		if req.URL.Path != "/v1/responses" {
			return nil, fmt.Errorf("unexpected request %s", req.URL)
		}
		data, _ := io.ReadAll(req.Body)
		body := string(data)
		n := posts.Add(1)
		if !strings.Contains(body, `"store":false`) || !strings.Contains(body, `"stream":true`) {
			t.Error("expected stateless streaming")
		}
		if n <= 3 && token != "first" || n == 4 && token != "second" {
			t.Errorf("wrong account on attempt %d", n)
		}
		switch n {
		case 1:
			return &http.Response{StatusCode: 503, Body: io.NopCloser(strings.NewReader(`{"error":{"message":"busy"}}`)), Header: http.Header{}}, nil
		case 2:
			if !strings.Contains(body, `"type":"namespace"`) || !strings.Contains(body, `"name":"echo"`) {
				t.Error("missing namespaced tool")
			}
			call := `{"type":"function_call","namespace":"polly","id":"fc_1","call_id":"call_1","name":"echo","arguments":"{}","status":"completed"}`
			reasoning := `{"type":"reasoning","id":"rs_1","summary":[],"encrypted_content":"private-reasoning"}`
			return sseResponse(`{"type":"response.output_item.done","output_index":0,"item":`+reasoning+`}`,
				`{"type":"response.output_item.done","output_index":1,"item":`+call+`}`,
				`{"type":"response.completed","response":{"id":"r1","status":"completed","output":[`+reasoning+","+call+`]}}`), nil
		case 3, 4:
			if !strings.Contains(body, `"namespace":"polly"`) || !strings.Contains(body, `"type":"function_call_output"`) || !strings.Contains(body, "tool-result") {
				t.Errorf("missing tool result on attempt %d", n)
			}
			if strings.Contains(body, "private-reasoning") != (n == 3) {
				t.Errorf("wrong reasoning scope on attempt %d", n)
			}
		}
		return sseResponse(`{"type":"response.output_text.delta","output_index":0,"delta":"done"}`, `{"type":"response.completed","response":{"id":"r2","status":"completed","output":[{"type":"message","id":"msg","status":"completed","content":[{"type":"output_text","text":"done"}]}]}}`), nil
	})
	router := NewMultiPass(map[string]string{"openai": "never-use-this"}, WithAccounts(a, "one"), WithHTTPClient(&http.Client{Transport: transport}))
	target := ModelTarget{Provider: "codex"}
	for _, tc := range []struct {
		router *MultiPass
		model  string
	}{{router, "first"}, {router.ForAccount("two"), "second"}, {router, "first"}} {
		cat, err := tc.router.ListModels(t.Context(), target, false)
		if err != nil || len(cat.Models) != 1 || cat.Models[0].ID != tc.model {
			t.Fatalf("catalog %v %v", cat, err)
		}
	}
	var agent *Agent
	registry := tools.NewToolRegistry([]tools.Tool{&tools.Func{Name: "echo", Run: func(ctx context.Context, args tools.Args) (string, error) {
		executed.Add(1)
		agent.SelectAccount("two")
		return "tool-result", a.SetDefault(ctx, "two")
	}}})
	defer registry.Close()
	agent = NewAgent(router, registry, AgentConfig{})
	defer agent.Close()
	req := &CompletionRequest{Model: "codex/first", Messages: messages.User("call echo"), RetryPolicy: fastRetryPolicy(2), Capabilities: &ModelCapabilities{}}
	result, err := agent.Run(t.Context(), req, nil)
	if err != nil || result.Message == nil || result.Message.Content != "done" || executed.Load() != 1 || posts.Load() != 3 {
		t.Fatalf("coding turn posts=%d tools=%d err=%v", posts.Load(), executed.Load(), err)
	}
	req.Messages = append(req.Messages, result.AllMessages...)
	req.Messages = append(req.Messages, messages.User("continue")...)
	if _, err := agent.Run(t.Context(), req, nil); err != nil || posts.Load() != 4 {
		t.Fatalf("next turn: %v", err)
	}
	if err := a.SignOut(t.Context(), "two"); err != nil {
		t.Fatal(err)
	}
	if _, err := agent.Run(t.Context(), req, nil); err == nil || posts.Load() != 4 {
		t.Fatalf("used fallback for signed out account: %v", err)
	}
}

func TestChatGPTProjectionPinsReplayAndCalibrationToRun(t *testing.T) {
	router := NewMultiPass(nil, WithAccounts(accountsForTurn(t), "one"))
	agent := NewAgent(router, nil, AgentConfig{DisableTools: true})
	defer agent.Close()
	msg := reply("thought", 0)
	msg.Metadata = map[string]any{
		openai.ResponsesReasoningModelKey: "codex/one/gpt-5.5",
		openai.ResponsesReasoningItemsKey: []map[string]any{{"id": "rs_1", "encrypted_content": strings.Repeat("encrypted", 8_000)}},
	}
	req := &CompletionRequest{Model: "codex/gpt-5.5", Capabilities: &ModelCapabilities{}, Messages: append(messages.User("think"), msg)}
	first := agent.newRun(req, nil)
	agent.SelectAccount("two")
	second := agent.newRun(req, nil)
	estimate := func(run *agentRun) int {
		t.Helper()
		prepared, _, err := run.build(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		view, err := run.state.scope.projectedCompactionView(&prepared, prepared.Messages)
		if err != nil {
			t.Fatal(err)
		}
		if view.total != run.lastProjection.EstimatedTokens {
			t.Fatalf("compaction counted %d, projection counted %d", view.total, run.lastProjection.EstimatedTokens)
		}
		return view.total
	}
	want := responsesReasoningTokens(codex.ReplayReasoningBytes(msg, "one/gpt-5.5"))
	if got := estimate(first) - estimate(second); got != want || want == 0 {
		t.Fatalf("estimated %d reasoning tokens, replay costs %d", got, want)
	}
	msg.SetTokenUsage(400, 20)
	msg.SetRequestEstimate(300)
	msg.Metadata[messages.MetadataKeyRequestEstimateRoute] = first.state.scope.requestEstimateRoute(req)
	history := []messages.ChatMessage{msg}
	if _, ok := first.countTokens(history, req, 350); !ok {
		t.Fatal("lost the current account's measured input")
	}
	if _, ok := second.countTokens(history, req, 350); ok {
		t.Fatal("reused another account's measured input")
	}
	first.learnOverflow(&ContextOverflowError{Input: 10_000}, req)
	estimate(first)
	estimate(second)
	if !first.lastProjection.Learned || second.lastProjection.Learned {
		t.Fatal("learned the context limit on the wrong account")
	}
}

func TestChatGPTCompactionKeepsRunAccount(t *testing.T) {
	var calls atomic.Int32
	transport := planTransport(func(req *http.Request) (*http.Response, error) {
		if req.Header.Get("Authorization") != "Bearer first" {
			t.Error("compaction switched accounts with a running conversation")
		}
		if req.URL.Path != "/v1/responses" {
			return nil, fmt.Errorf("unexpected request %s", req.URL)
		}
		calls.Add(1)
		return sseResponse(`{"type":"response.output_text.delta","output_index":0,"delta":"summary"}`, `{"type":"response.completed","response":{"id":"r1","status":"completed","output":[{"type":"message","id":"msg","status":"completed","content":[{"type":"output_text","text":"summary"}]}]}}`), nil
	})
	router := NewMultiPass(nil, WithAccounts(accountsForTurn(t), "one"), WithHTTPClient(&http.Client{Transport: transport}))
	agent := NewAgent(router, nil, AgentConfig{DisableTools: true})
	defer agent.Close()
	req := &CompletionRequest{Model: "codex/first", Messages: append(messages.User("hello"), reply("world", 0)), Capabilities: &ModelCapabilities{}}
	run := agent.newRun(req, nil)
	agent.SelectAccount("two")
	summary, _, err := run.summarize(t.Context(), req, req.Model, req.Messages, projectionTools{}, 256, nil)
	if err != nil || summary != "summary" || calls.Load() != 1 {
		t.Fatalf("summary=%q calls=%d err=%v", summary, calls.Load(), err)
	}
}
