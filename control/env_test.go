package control

import (
	"reflect"
	"slices"
	"testing"

	"github.com/alexschlessinger/pollytool/llm"
)

func TestControlProviderEnvDerivesFromLLMRegistry(t *testing.T) {
	want := llm.ControlBackendAPIKeyEnvVars()
	if !reflect.DeepEqual(ProviderKeyVars, want) {
		t.Fatalf("ProviderKeyVars = %v, want %v", ProviderKeyVars, want)
	}

	wantSupported := make([]string, 0, len(want))
	for name := range want {
		wantSupported = append(wantSupported, name)
	}
	slices.Sort(wantSupported)
	if got := SupportedProviders(); !reflect.DeepEqual(got, wantSupported) {
		t.Fatalf("SupportedProviders() = %v, want %v", got, wantSupported)
	}

	for provider, envVar := range want {
		if got := ProviderKeyVar(provider); got != envVar {
			t.Errorf("ProviderKeyVar(%q) = %q, want %q", provider, got, envVar)
		}
		if !IsProviderKeyVar(envVar) {
			t.Errorf("IsProviderKeyVar(%q) = false, want true", envVar)
		}
	}
	if ProviderKeyVar("gemini") != "" {
		t.Fatalf("ProviderKeyVar(gemini) = %q, want empty", ProviderKeyVar("gemini"))
	}
	if !KeylessWithBaseURL("openai") || !KeylessWithBaseURL("OPENAI") {
		t.Fatal("KeylessWithBaseURL(openai) = false, want true")
	}
	if KeylessWithBaseURL("anthropic") || KeylessWithBaseURL("ollama") {
		t.Fatal("unexpected KeylessWithBaseURL true")
	}
}
