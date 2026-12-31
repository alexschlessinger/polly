package llm

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/alexschlessinger/pollytool/llm/openrouter"
	"github.com/alexschlessinger/pollytool/messages"
	"github.com/alexschlessinger/pollytool/skills"
)

// Verify at compile time that *skills.Catalog satisfies llm.SkillCatalog.
var _ SkillCatalog = (*skills.Catalog)(nil)

func TestTypedNilSkillsCatalogIsSafe(t *testing.T) {
	var nilCatalog *skills.Catalog
	req := &CompletionRequest{
		Messages: []messages.ChatMessage{{Role: messages.MessageRoleUser, Content: "hello"}},
		Skills:   nilCatalog,
	}
	if req.HasSkills() {
		t.Fatal("HasSkills() = true for typed nil *skills.Catalog, want false")
	}
	got := req.ResolvedMessages()
	if len(got) != 1 || got[0].Content != "hello" {
		t.Fatalf("ResolvedMessages() = %+v, want unchanged", got)
	}
}

func TestProviderEnumerationAndEnvVars(t *testing.T) {
	models := ModelProviders()
	wantModels := []string{"openai", "anthropic", "gemini", "ollama", "huggingface", "deepseek", "qwencloud", "openrouter", "codex"}
	if !reflect.DeepEqual(models, wantModels) {
		t.Fatalf("ModelProviders() = %v, want %v", models, wantModels)
	}
	if slices.Contains(models, "replay") {
		t.Fatalf("ModelProviders() leaked internal provider: %v", models)
	}
	// Mutating the returned slice must not affect subsequent calls.
	models[0] = "mutated"
	if got := ModelProviders(); got[0] != "openai" {
		t.Fatalf("ModelProviders() shared backing slice: %v", got)
	}

	embeds := EmbedProviders()
	wantEmbeds := []string{"openai", "gemini"}
	if !reflect.DeepEqual(embeds, wantEmbeds) {
		t.Fatalf("EmbedProviders() = %v, want %v", embeds, wantEmbeds)
	}

	envVars := APIKeyEnvVars()
	if len(envVars) != 8 {
		t.Fatalf("len(APIKeyEnvVars()) = %d, want 8 (%v)", len(envVars), envVars)
	}
	if _, ok := envVars["codex"]; ok {
		t.Fatal("APIKeyEnvVars() included sign-in provider codex")
	}
	if _, ok := envVars["replay"]; ok {
		t.Fatal("APIKeyEnvVars() included internal provider replay")
	}
	for provider, envVar := range envVars {
		if want := ProviderKeyEnvVar(provider); envVar != want {
			t.Errorf("APIKeyEnvVars()[%q] = %q, want %q", provider, envVar, want)
		}
	}
	envVars["openai"] = "MUTATED"
	if APIKeyEnvVars()["openai"] != "POLLYTOOL_OPENAIKEY" {
		t.Fatal("APIKeyEnvVars() shared backing map")
	}

	controlVars := ControlBackendAPIKeyEnvVars()
	wantControl := map[string]string{
		"anthropic":   "POLLYTOOL_ANTHROPICKEY",
		"openai":      "POLLYTOOL_OPENAIKEY",
		"openrouter":  "POLLYTOOL_OPENROUTERKEY",
		"deepseek":    "POLLYTOOL_DEEPSEEKKEY",
		"huggingface": "POLLYTOOL_HUGGINGFACEKEY",
	}
	if !reflect.DeepEqual(controlVars, wantControl) {
		t.Fatalf("ControlBackendAPIKeyEnvVars() = %v, want %v", controlVars, wantControl)
	}

	t.Setenv("POLLYTOOL_OPENAIKEY", "sk-openai")
	t.Setenv("POLLYTOOL_OPENROUTERKEY", "sk-openrouter")
	loaded := LoadAPIKeysFromEnv()
	if loaded["openai"] != "sk-openai" || loaded["openrouter"] != "sk-openrouter" {
		t.Fatalf("LoadAPIKeysFromEnv() = %v", loaded)
	}
	if _, ok := loaded["codex"]; ok {
		t.Fatal("LoadAPIKeysFromEnv() included sign-in provider codex")
	}
}

func TestProviderCapabilityPredicates(t *testing.T) {
	if !ProviderKeylessWithBaseURL("openai") || !ProviderKeylessWithBaseURL("ollama") {
		t.Fatal("expected openai and ollama to be keyless with base URL")
	}
	if ProviderKeylessWithBaseURL("anthropic") || ProviderKeylessWithBaseURL("codex") || ProviderKeylessWithBaseURL("unknown") {
		t.Fatal("unexpected ProviderKeylessWithBaseURL true")
	}
	if !ProviderSupportsHostRouting("openrouter") || ProviderSupportsHostRouting("openai") {
		t.Fatal("ProviderSupportsHostRouting mismatch")
	}
	if !ProviderSplitsHostSuffix("huggingface") || ProviderSplitsHostSuffix("openrouter") {
		t.Fatal("ProviderSplitsHostSuffix mismatch")
	}
	if !ProviderHasRoutedEndpoints("openrouter") || !ProviderHasRoutedEndpoints("huggingface") || ProviderHasRoutedEndpoints("anthropic") {
		t.Fatal("ProviderHasRoutedEndpoints mismatch")
	}
	if !ProviderLazyCatalogDetails("ollama") || ProviderLazyCatalogDetails("openai") {
		t.Fatal("ProviderLazyCatalogDetails mismatch")
	}
}

func TestLoginRegistry(t *testing.T) {
	if got := LoginProviders(); !reflect.DeepEqual(got, []string{"codex"}) {
		t.Fatalf("LoginProviders() = %v, want [codex]", got)
	}
	if got := LoginProviderLabel("codex"); got != "ChatGPT" {
		t.Fatalf("LoginProviderLabel(codex) = %q, want ChatGPT", got)
	}
	if got := LoginProviderLabel("custom"); got != "custom" {
		t.Fatalf("LoginProviderLabel(custom) = %q, want custom", got)
	}
	if _, err := OpenAccounts(AccountConfig{DataDir: t.TempDir()}); err == nil {
		t.Fatal("missing application accepted")
	}
	store, err := OpenAccounts(AccountConfig{AppName: "Registry test", DataDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	if list, err := store.List(); err != nil || len(list) != 0 {
		t.Fatalf("fresh accounts %v, %v", list, err)
	}
	browser, err := store.StartLogin(t.Context(), "", false)
	if err != nil {
		t.Fatalf("StartLogin() error = %v", err)
	}
	if browser.URL() == "" {
		t.Fatal("StartLogin() returned empty URL")
	}
	browser.Close()
	if _, err := browser.Wait(context.Background()); !errors.Is(err, ErrLoginClosed) {
		t.Fatalf("closed BrowserLogin.Wait() error = %v, want ErrLoginClosed", err)
	}
}

func TestProviderSpecHooksForReasoningAndPromptCache(t *testing.T) {
	// Replay keys are deduplicated across providers (openai and codex share one).
	keys := allReasoningReplayKeys()
	sorted := slices.Clone(keys)
	slices.Sort(sorted)
	if len(keys) != len(slices.Compact(sorted)) {
		t.Fatalf("duplicate keys in allReasoningReplayKeys(): %v", keys)
	}
	if !slices.Contains(keys, openrouter.MetadataKey) {
		t.Fatalf("allReasoningReplayKeys() missing %q: %v", openrouter.MetadataKey, keys)
	}

	// OpenRouter hooks drive prompt cache fingerprinting and message estimation via providerSpec.
	msg := messages.ChatMessage{
		Role:       messages.MessageRoleAssistant,
		Content:    "done",
		Reasoning:  strings.Repeat("display-only ", 200),
		StopReason: messages.StopReasonEndTurn,
		Metadata: map[string]any{
			openrouter.MetadataKey: map[string]any{
				"endpoint":          openrouter.Endpoint(""),
				"requested_model":   "anthropic/claude-sonnet-4",
				"provider":          "Anthropic",
				"reasoning_details": json.RawMessage(`[{"type":"reasoning.text","text":"short"}]`),
			},
		},
	}
	req1 := &CompletionRequest{
		Model:          "openrouter/anthropic/claude-sonnet-4",
		ThinkingEffort: EffortLevel(LevelHigh),
		Messages:       []messages.ChatMessage{msg},
	}
	// Changing only display text and upstream attribution must keep the cache key identical.
	msg2 := msg.Clone()
	msg2.Reasoning = "completely different display text"
	msg2.Metadata[openrouter.MetadataKey].(map[string]any)["provider"] = "Bedrock"
	req2 := &CompletionRequest{
		Model:          req1.Model,
		ThinkingEffort: req1.ThinkingEffort,
		Messages:       []messages.ChatMessage{msg2},
	}
	k1, err := derivePromptCacheKey(req1, req1.Messages, nil)
	if err != nil {
		t.Fatalf("derivePromptCacheKey(req1) error = %v", err)
	}
	k2, err := derivePromptCacheKey(req2, req2.Messages, nil)
	if err != nil {
		t.Fatalf("derivePromptCacheKey(req2) error = %v", err)
	}
	if k1 != k2 {
		t.Fatalf("cache keys diverged on non-replay fields: %s != %s", k1, k2)
	}

	// Changing the replayed details must change the cache key.
	msg3 := msg.Clone()
	msg3.Metadata[openrouter.MetadataKey].(map[string]any)["reasoning_details"] = json.RawMessage(`[{"type":"reasoning.text","text":"changed"}]`)
	req3 := &CompletionRequest{
		Model:          req1.Model,
		ThinkingEffort: req1.ThinkingEffort,
		Messages:       []messages.ChatMessage{msg3},
	}
	k3, err := derivePromptCacheKey(req3, req3.Messages, nil)
	if err != nil {
		t.Fatalf("derivePromptCacheKey(req3) error = %v", err)
	}
	if k1 == k3 {
		t.Fatal("cache key did not change when replayed reasoning_details changed")
	}

	// OpenRouter estimator charges replayed details, not display-only plain text.
	est := projectionScope{}.messageEstimator(req1)
	if est(msg) != est(msg2) {
		t.Fatalf("messageEstimator charged display-only reasoning: %d vs %d", est(msg), est(msg2))
	}
}

func TestSingleLoginRegistry(t *testing.T) {
	if _, err := OpenLoginStore("openai", filepath.Join(t.TempDir(), "auth.json")); err == nil {
		t.Fatal("OpenLoginStore(openai) succeeded, want error")
	}
	if _, err := OpenLoginStore("unknown", filepath.Join(t.TempDir(), "auth.json")); err == nil {
		t.Fatal("OpenLoginStore(unknown) succeeded, want error")
	}

	store, err := OpenLoginStore("codex", filepath.Join(t.TempDir(), "auth.json"))
	if err != nil {
		t.Fatalf("OpenLoginStore(codex) error = %v", err)
	}
	if _, ok := store.Account(); ok {
		t.Fatal("fresh store reported signed-in account")
	}
	browser, err := store.StartBrowserLogin()
	if err != nil {
		t.Fatalf("StartBrowserLogin() error = %v", err)
	}
	if browser.URL() == "" {
		t.Fatal("StartBrowserLogin() returned empty URL")
	}
	browser.Close()
	if _, err := browser.Wait(context.Background()); !errors.Is(err, ErrLoginClosed) {
		t.Fatalf("closed BrowserLogin.Wait() error = %v, want ErrLoginClosed", err)
	}
}
