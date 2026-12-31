package llm

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/alexschlessinger/pollytool/llm/codex"
	"github.com/alexschlessinger/pollytool/llm/openai"
	"github.com/alexschlessinger/pollytool/messages"
	"github.com/alexschlessinger/pollytool/tools"
)

// testLogin is a sign-in the tests can switch off.
type testLogin struct {
	mu        sync.Mutex
	token     string
	signedOut bool
}

func (l *testLogin) Credential(context.Context) (Credential, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.signedOut {
		return Credential{}, ErrNotSignedIn
	}
	return Credential{AccessToken: l.token, AccountID: "acct_1"}, nil
}

func (l *testLogin) Refresh(context.Context, string) (Credential, error) {
	return l.Credential(context.Background())
}

func (l *testLogin) Account() (Account, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.signedOut {
		return Account{}, false
	}
	return Account{ID: "acct_1", Email: "user@example.com", Plan: "plus"}, true
}

type recordingTransport struct {
	mu       sync.Mutex
	requests []*http.Request
	bodies   []map[string]any
	respond  func(*http.Request) *http.Response
}

func (t *recordingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	var body map[string]any
	if req.Body != nil {
		defer req.Body.Close()
		_ = json.NewDecoder(req.Body).Decode(&body)
	}
	t.mu.Lock()
	t.requests = append(t.requests, req)
	t.bodies = append(t.bodies, body)
	t.mu.Unlock()
	return t.respond(req), nil
}

func sseResponse(events ...string) *http.Response {
	var b strings.Builder
	for _, event := range events {
		b.WriteString("data: " + event + "\n\n")
	}
	b.WriteString("data: [DONE]\n\n")
	return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(b.String()))}
}

func TestCodexConfiguration(t *testing.T) {
	spec := defaultProviders(providerDeps{})["codex"]
	if spec.defaultBaseURL != codex.DefaultBaseURL || !spec.nativeEndpoint || !spec.signIn || !spec.keylessCatalog || spec.keyless == nil || spec.metadata == nil {
		t.Fatal("bad provider configuration")
	}
	if ProviderRequiresKey("codex/m", "") || !ProviderRequiresLogin("codex/m") || ProviderRequiresLogin("openai/m") || ProviderRequiresLogin("m") {
		t.Fatal("bad credential rules")
	}
	m := NewMultiPass(nil)
	if envVar, missing := m.MissingAPIKey("codex/m", ""); missing || envVar != "" {
		t.Fatalf("MissingAPIKey = %q, %v", envVar, missing)
	}
	if !m.LoginRequired("codex/m") || m.LoginRequired("openai/m") || m.LoginRequired("m") {
		t.Fatal("LoginRequired without a sign-in")
	}
	if _, ok := m.Account("codex"); ok {
		t.Fatal("account without a sign-in")
	}
	_, err := routerCompletion(context.Background(), m, &CompletionRequest{Model: "codex/m"})
	if err == nil || !strings.Contains(err.Error(), "needs a sign-in") || !strings.Contains(err.Error(), ErrNotSignedIn.Error()) {
		t.Fatalf("request without a sign-in: %v", err)
	}

	login := &testLogin{token: "tok"}
	m = NewMultiPass(nil, WithLogin("Codex", login))
	if m.LoginRequired("codex/m") {
		t.Fatal("LoginRequired with a sign-in")
	}
	if acct, ok := m.Account("codex"); !ok || acct.ID != "acct_1" || acct.Plan != "plus" {
		t.Fatalf("account = %+v (%v)", acct, ok)
	}
	login.signedOut = true
	if !m.LoginRequired("codex/m") {
		t.Fatal("LoginRequired after signing out")
	}
	if _, ok := m.Account("codex"); ok {
		t.Fatal("account after signing out")
	}
}

func TestCodexRoundTripThroughTheRouter(t *testing.T) {
	item := `{"type":"reasoning","id":"rs_1","summary":[],"encrypted_content":"opaque"}`
	response := `{"id":"resp_1","status":"completed","output":[` + item + `,{"type":"message","id":"msg_1","status":"completed","content":[{"type":"output_text","text":"ok"}]}],"usage":{"input_tokens":3,"output_tokens":2}}`
	transport := &recordingTransport{respond: func(*http.Request) *http.Response {
		return sseResponse(
			`{"type":"response.output_item.done","output_index":0,"item":`+item+`}`,
			`{"type":"response.output_text.delta","output_index":1,"delta":"ok"}`,
			`{"type":"response.completed","response":`+response+`}`,
		)
	}}
	client := &http.Client{Transport: transport}
	login := &testLogin{token: "tok"}
	m := NewMultiPass(map[string]string{"openai": "key"}, WithLogin("codex", login), WithHTTPClient(client))
	req := &CompletionRequest{Model: "codex/gpt-5.5", BaseURL: "https://example.invalid/v1", StreamMode: Buffered, Capabilities: &ModelCapabilities{}, CacheSessionID: "sess", Messages: messages.User("why?")}
	first, err := routerCompletion(context.Background(), m, req)
	if err != nil {
		t.Fatal(err)
	}
	if first.Content != "ok" || first.GetInputTokens() != 3 || first.Metadata[openai.ResponsesReasoningModelKey] != "codex/acct_1/gpt-5.5" {
		t.Fatalf("reply = %+v", first)
	}
	sent := transport.requests[0]
	if sent.URL.String() != codex.DefaultBaseURL+"/responses" {
		t.Fatalf("a global base URL redirected the native endpoint: %s", sent.URL)
	}
	if sent.Header.Get("Authorization") != "Bearer tok" || sent.Header.Get("chatgpt-account-id") != "" || sent.Header.Get("originator") != "" || sent.Header.Get("session-id") != "" {
		t.Fatalf("headers = %v", sent.Header)
	}
	if body := transport.bodies[0]; body["model"] != "gpt-5.5" || body["store"] != false {
		t.Fatalf("body = %v", body)
	}
	if req.Model != "codex/gpt-5.5" || req.BaseURL != "https://example.invalid/v1" {
		t.Fatal("mutated caller request")
	}

	// The reply survives a session reload and replays only through codex.
	raw, _ := json.Marshal(first)
	var loaded messages.ChatMessage
	if err := json.Unmarshal(raw, &loaded); err != nil {
		t.Fatal(err)
	}
	history := append(messages.User("why?"), loaded)
	history = append(history, messages.User("and?")...)
	req.Messages = history
	if _, err := routerCompletion(context.Background(), m, req); err != nil {
		t.Fatal(err)
	}
	if !replaysReasoning(transport.bodies[1]) {
		t.Fatalf("codex did not replay its reasoning: %v", transport.bodies[1]["input"])
	}
	transport.respond = func(*http.Request) *http.Response {
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(response))}
	}
	req.Model, req.BaseURL = "openai/gpt-5.5", ""
	if _, err := routerCompletion(context.Background(), m, req); err != nil {
		t.Fatal(err)
	}
	if replaysReasoning(transport.bodies[2]) {
		t.Fatalf("api.openai.com replayed codex reasoning: %v", transport.bodies[2]["input"])
	}
}

func replaysReasoning(body map[string]any) bool {
	input, _ := body["input"].([]any)
	for _, entry := range input {
		if m, _ := entry.(map[string]any); m["type"] == "reasoning" && m["encrypted_content"] == "opaque" {
			return true
		}
	}
	return false
}

func TestCodexCatalogIsScopedByTheAccount(t *testing.T) {
	first := NewMultiPass(nil, WithLogin("codex", &testLogin{token: "tok-a"}))
	second := NewMultiPass(nil, WithLogin("codex", &testLogin{token: "tok-b"}))
	targetA, specA, err := first.metadataTarget(ModelTarget{Provider: "codex"})
	if err != nil || !specA.signIn || targetA.APIKey != "acct_1" || targetA.BaseURL != codex.DefaultBaseURL {
		t.Fatalf("target = %+v, err = %v", targetA, err)
	}
	targetB, _, err := second.metadataTarget(ModelTarget{Provider: "codex"})
	if err != nil || metadataKey(targetA, "") != metadataKey(targetB, "") {
		t.Fatalf("catalog scope follows the token, not the account: %v", err)
	}
	login := &testLogin{token: "tok", signedOut: true}
	if _, _, err := NewMultiPass(nil, WithLogin("codex", login)).metadataTarget(ModelTarget{Provider: "codex"}); !errors.Is(err, ErrModelMetadataUnknown) {
		t.Fatalf("signed out: %v", err)
	}
	if _, _, err := NewMultiPass(nil).metadataTarget(ModelTarget{Provider: "codex"}); !errors.Is(err, ErrModelMetadataUnknown) {
		t.Fatalf("no sign-in: %v", err)
	}
}
func TestSingleAccountCodexProtocol(t *testing.T) {
	// This is the on-disk format applications wrote before managed accounts.
	path := filepath.Join(t.TempDir(), "auth.json")
	if err := os.WriteFile(path, []byte(`{"version":1,"codex":{"account_id":"acct_1","access_token":"single"}}`), 0600); err != nil {
		t.Fatal(err)
	}
	store, err := OpenLoginStore("codex", path)
	if err != nil {
		t.Fatal(err)
	}
	const backend = "https://chatgpt.com/backend-api/codex"
	transport := &recordingTransport{respond: func(r *http.Request) *http.Response {
		if r.Method == http.MethodGet {
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"models":[{"id":"z"},{"slug":"a"},{"slug":"hidden","visibility":"hide"}]}`))}
		}
		return sseResponse(`{"type":"response.completed","response":{"id":"resp_1","status":"completed","output":[]}}`)
	}}
	client := WithHTTPClient(&http.Client{Transport: transport})
	m := NewMultiPass(nil, WithLogin("codex", store), client)
	other := NewMultiPass(nil, WithLogin("codex", &testLogin{token: "other"}), client)
	target := ModelTarget{Provider: "codex", BaseURL: "https://example.invalid/v1"}
	if m.modelMetadataIdentity(target) == other.modelMetadataIdentity(target) {
		t.Fatal("shared catalog cache across login protocols")
	}
	cat, err := m.ListModels(t.Context(), target, true)
	if err != nil || len(cat.Models) != 2 || cat.Models[0].ID != "a" || cat.Models[1].ID != "z" {
		t.Fatalf("single-account catalog = %+v, %v", cat, err)
	}
	catalog := transport.requests[0]
	if catalog.URL.String() != backend+"/models?client_version="+codex.ProtocolVersion || catalog.Header.Get("Accept") != "application/json" ||
		catalog.Header.Get("session-id") != "" || catalog.Header.Get("x-codex-routing-hint") != "" {
		t.Fatalf("catalog request = %s %v", catalog.URL, catalog.Header)
	}
	req := &CompletionRequest{Model: "codex/a", BaseURL: target.BaseURL, Capabilities: &ModelCapabilities{}, Fast: true, CacheSessionID: "sess",
		Tools: []tools.Tool{&tools.Func{Name: "read_file", Desc: "Read a file"}},
		Messages: []messages.ChatMessage{
			{Role: messages.MessageRoleUser, Content: "check"},
			{Role: messages.MessageRoleAssistant, StopReason: messages.StopReasonToolUse,
				ToolCalls: []messages.ChatMessageToolCall{{ID: "call_1", Name: "read_file", Arguments: "{}"}},
				Metadata: map[string]any{
					openai.ResponsesReasoningModelKey: "codex/store/acct_1/a",
					openai.ResponsesReasoningItemsKey: []map[string]any{{"id": "rs_1", "type": "reasoning", "encrypted_content": "opaque", "summary": []any{}}},
				}},
			{Role: messages.MessageRoleTool, ToolCallID: "call_1", Content: "done"},
		}}
	if scopeForRequest(m, req).accountID != "store/acct_1" || scopeForRequest(other, req).accountID != "acct_1" {
		t.Fatal("shared reasoning estimates across login protocols")
	}
	for _, router := range []*MultiPass{m, other} {
		if _, err := routerCompletion(t.Context(), router, req); err != nil {
			t.Fatal(err)
		}
	}
	sent := transport.requests[1]
	if sent.URL.String() != backend+"/responses" || sent.Header.Get("session-id") != "sess" ||
		sent.Header.Get("x-codex-routing-hint") != "model=a;tier=priority" || sent.Header.Get("Accept") != "text/event-stream" {
		t.Fatalf("completion request = %s %v", sent.URL, sent.Header)
	}
	for _, r := range transport.requests[:2] {
		if r.Header.Get("Authorization") != "Bearer single" || r.Header.Get("chatgpt-account-id") != "acct_1" || r.Header.Get("originator") != "polly" {
			t.Fatalf("single-account headers = %v", r.Header)
		}
	}
	if r := transport.requests[2]; r.URL.String() != codex.DefaultBaseURL+"/responses" || r.Header.Get("Authorization") != "Bearer other" || r.Header.Get("chatgpt-account-id") != "" {
		t.Fatalf("public request = %s %v", r.URL, r.Header)
	}
	for i, kind := range []string{"function", "namespace"} {
		body := transport.bodies[i+1]
		defs, _ := body["tools"].([]any)
		if len(defs) != 1 || defs[0].(map[string]any)["type"] != kind || replaysReasoning(body) != (i == 0) {
			t.Fatalf("%s tool and reasoning replay = %v", kind, body)
		}
		var call map[string]any
		for _, v := range body["input"].([]any) {
			if entry := v.(map[string]any); entry["type"] == "function_call" {
				call = entry
			}
		}
		if call == nil || (i == 0 && call["namespace"] != nil) || (i == 1 && call["namespace"] != "polly") {
			t.Fatalf("%s function call = %v", kind, call)
		}
	}
	if err := store.Clear(); err != nil || !m.LoginRequired("codex/a") {
		t.Fatalf("sign-out failed: %v", err)
	}
}

func TestLastCodexLoginOptionWins(t *testing.T) {
	accounts, err := OpenAccounts(AccountConfig{AppName: "test", DataDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	store, err := OpenLoginStore("codex", filepath.Join(t.TempDir(), "auth.json"))
	if err != nil {
		t.Fatal(err)
	}
	single, managed := WithLogin("Codex", store), WithAccounts(accounts, "one")
	m := NewMultiPass(nil, managed, single)
	if m.ForAccount("two") != m || m.providers["codex"].defaultBaseURL == codex.DefaultBaseURL {
		t.Fatal("stale managed registration could override the selected login store")
	}
	m = NewMultiPass(nil, single, managed)
	if m.ForAccount("two") == m || m.providers["codex"].defaultBaseURL != codex.DefaultBaseURL {
		t.Fatal("managed accounts did not supersede the login store")
	}
}

type changingAccountCache struct {
	switchLogin func()
	written     bool
}

func (c *changingAccountCache) GetModelCache(context.Context, string) ([]byte, error) {
	c.switchLogin()
	return nil, nil
}
func (c *changingAccountCache) PutModelCache(context.Context, string, []byte) error {
	c.written = true
	return nil
}

func TestSingleAccountCatalogScopeDuringLookup(t *testing.T) {
	path := filepath.Join(t.TempDir(), "auth.json")
	save := func(id string) {
		if err := os.WriteFile(path, []byte(`{"version":1,"codex":{"account_id":"`+id+`","access_token":"test"}}`), 0600); err != nil {
			t.Fatal(err)
		}
	}
	save("one")
	store, err := OpenLoginStore("codex", path)
	if err != nil {
		t.Fatal(err)
	}
	transport := &recordingTransport{respond: func(*http.Request) *http.Response {
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"models":[{"slug":"other"}]}`))}
	}}
	m := NewMultiPass(nil, WithLogin("codex", store), WithHTTPClient(&http.Client{Transport: transport}))
	cache := &changingAccountCache{switchLogin: func() { save("second") }}
	m.SetModelMetadataCache(cache)
	cat, err := m.ListModels(t.Context(), ModelTarget{Provider: "codex"}, true)
	if err == nil || len(cat.Models) != 0 || cache.written || len(transport.requests) != 0 {
		t.Errorf("account change cached models for a different account: err=%v written=%v requests=%d", err, cache.written, len(transport.requests))
	}
}

func TestSingleAccountMixedCaseScope(t *testing.T) {
	path := filepath.Join(t.TempDir(), "auth.json")
	if err := os.WriteFile(path, []byte(`{"version":1,"codex":{"account_id":"one","access_token":"test"}}`), 0600); err != nil {
		t.Fatal(err)
	}
	store, err := OpenLoginStore("Codex", path)
	if err != nil {
		t.Fatal(err)
	}
	for _, login := range []Login{store, &testLogin{token: "test"}} {
		m := NewMultiPass(nil, WithLogin("Codex", login))
		if got := scopeForRequest(m, &CompletionRequest{Model: "Codex/gpt-5.5"}).accountID; got == "" || got != codex.ReplayAccountID(login) {
			t.Errorf("mixed-case scope=%q", got)
		}
	}
}

func TestSingleAccountNeedsStorePath(t *testing.T) {
	for _, path := range []string{"", " \t "} {
		if _, err := OpenLoginStore("codex", path); err == nil {
			t.Error("accepted empty store path")
		}
	}
}
