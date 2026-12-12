package main

import (
	"context"
	"fmt"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/appconfig"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/engine"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alexschlessinger/pollytool/llm"
)

func TestRequestBudgetWithoutAWindow(t *testing.T) {
	settings := appconfig.Settings{Model: "anthropic/claude-haiku-4-5", MaxHistoryTokens: 256_000, MaxTokens: 4_096}
	// Without a discovered window the configured budget stands.
	if got := settings.RequestBudget(llm.ModelCapabilities{}); got.Input != 256_000 || got.Response != 4_096 {
		t.Fatalf("budget = %+v", got)
	}
	// An unlimited budget opts out of clamping entirely.
	settings.MaxHistoryTokens = 0
	if got := settings.RequestBudget(llm.ModelCapabilities{}); got.Input != 0 {
		t.Fatalf("unlimited budget was clamped to %d", got.Input)
	}
}

func TestContextWindowForUndiscoverableProviders(t *testing.T) {
	store := testOpenMemoryStore(t, nil)
	session := testAcquireSession(t, store, "window-negative")
	state := &engine.ConversationState{Session: session}
	ctx := context.Background()

	// A custom client without metadata keeps the limit unknown.
	if window := state.ContextWindowFor(ctx, "ollama/llama3"); window != 0 {
		t.Fatalf("window = %d, want 0", window)
	}
}

func TestOpenPrefetchesModelMetadata(t *testing.T) {
	t.Chdir(t.TempDir())
	var calls atomic.Int32
	requested := make(chan struct{}, 4)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		requested <- struct{}{}
		fmt.Fprint(w, `{"id":"m"}`)
	}))
	defer server.Close()
	ctx := context.Background()
	opener := &engine.ConversationOpener{
		Config:       &appconfig.Config{NoSkills: true, NoSandbox: true, BaseURL: server.URL},
		LlmClient:    llm.NewMultiPass(map[string]string{"openai": "key"}),
		SessionStore: testOpenMemoryStore(t, nil),
		Cmd:          getCommand(),
	}
	state, err := opener.Open(ctx, "prefetch", appconfig.Settings{Model: "openai/m"}, false)
	if err != nil {
		t.Fatal(err)
	}
	defer state.Close()
	select {
	case <-requested:
	case <-time.After(5 * time.Second):
		t.Fatal("open did not prefetch the model's metadata")
	}
	// The turn's lookup joins the prefetch or reads what it cached.
	state.ContextWindowFor(ctx, state.Settings.Model)
	if n := calls.Load(); n != 1 {
		t.Fatalf("metadata fetched %d times, want 1", n)
	}
}
