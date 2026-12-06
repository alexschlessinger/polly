package main

import (
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/appconfig"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/host"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/alexschlessinger/pollytool/llm"
)

// savedDefaults reads the configuration file the setup wrote.
func savedDefaults(t *testing.T, home string) map[string]string {
	t.Helper()
	values, _, err := appconfig.ReadUserConfig(filepath.Join(home, appconfig.UserConfigDirName, appconfig.UserConfigFileName))
	if err != nil {
		t.Fatal(err)
	}
	return values
}

// flagSetupConfig parses args and builds a config + client with the given keys.
func flagSetupConfig(t *testing.T, keys map[string]string, args ...string) (*appconfig.Config, *llm.MultiPass) {
	t.Helper()
	config, _ := parseEnvTestConfig(t, args...)
	return config, llm.NewMultiPass(keys)
}

func expectDefaults(t *testing.T, got, want map[string]string) {
	t.Helper()
	for key, value := range want {
		if got[key] != value {
			t.Fatalf("%s = %q, want %q in %v", key, got[key], value, got)
		}
	}
}

func TestSetupFlagsComplete(t *testing.T) {
	t.Setenv("POLLYTOOL_MODEL", "openai/from-env")
	cases := []struct {
		args []string
		want bool
	}{
		{[]string{"--setup"}, false},
		{[]string{"--setup", "--model", "openai/gpt-5.4", "--effort", "low", "--theme", "default"}, false},
		{[]string{"--setup", "--effort", "low", "--theme", "default", "--nosandbox"}, false},
		{[]string{"--setup", "--model", "openai/gpt-5.4", "--effort", "low", "--theme", "default", "--nosandbox"}, true},
		{[]string{"--setup", "--model", "openai/gpt-5.4", "--effort", "low", "--theme", "default", "--sandbox", "workspace"}, true},
	}
	for _, c := range cases {
		_, cmd := parseEnvTestConfig(t, c.args...)
		if got := appconfig.SetupFlagsComplete(cmd); got != c.want {
			t.Fatalf("%v: complete = %v, want %v", c.args, got, c.want)
		}
	}
}

func TestSetupFromFlagsSavesDefaults(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	openai := map[string]string{"openai": "sk-1"}
	cfg, client := flagSetupConfig(t, openai, "--setup", "--model", "openai/gpt-5.4", "--effort", "low", "--theme", "default", "--sandbox", "workspace", "--baseurl", "http://localhost:8080/v1")
	var out strings.Builder
	if err := appconfig.SaveSetupFromFlags(cfg, client, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "defaults saved") {
		t.Fatalf("output: %q", out.String())
	}
	expectDefaults(t, savedDefaults(t, home), map[string]string{
		appconfig.EnvVarModel: "openai/gpt-5.4", appconfig.EnvVarEffort: "low", appconfig.EnvVarTheme: "default", appconfig.EnvVarSandbox: "workspace", appconfig.EnvVarBaseURL: "http://localhost:8080/v1",
	})
	// No sandbox saves no policy line.
	cfg, client = flagSetupConfig(t, openai, "--setup", "--model", "openai/gpt-5.4", "--effort", "low", "--theme", "default", "--nosandbox")
	if err := appconfig.SaveSetupFromFlags(cfg, client, &strings.Builder{}); err != nil {
		t.Fatal(err)
	}
	got := savedDefaults(t, home)
	if _, ok := got[appconfig.EnvVarSandbox]; ok {
		t.Fatalf("no-sandbox default left a sandbox line: %v", got)
	}
	if _, ok := got[appconfig.EnvVarNoSandbox]; ok {
		t.Fatalf("no-sandbox default wrote the former spelling: %v", got)
	}
}

func TestSetupFromFlagsRefusesAKeylessProvider(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	cfg, client := flagSetupConfig(t, map[string]string{}, "--setup", "--model", "anthropic/claude-sonnet-4-6", "--effort", "low", "--theme", "default", "--nosandbox")
	err := appconfig.SaveSetupFromFlags(cfg, client, &strings.Builder{})
	if err == nil || !strings.Contains(err.Error(), "POLLYTOOL_ANTHROPICKEY") {
		t.Fatalf("err = %v, want the missing-key refusal", err)
	}
	if _, err := os.Stat(filepath.Join(home, appconfig.UserConfigDirName, appconfig.UserConfigFileName)); err == nil {
		t.Fatal("a refused setup wrote the configuration file")
	}
}

func TestTextSetupSavesAnswersAndAppliesThem(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	client := llm.NewMultiPass(map[string]string{"openai": "sk-1"})
	config := &appconfig.Config{Launch: appconfig.Settings{Model: "openai/gpt-5.4", ModelHost: "", ThinkingEffort: "high"}, NoSandbox: true}
	// provider, model, endpoint kept, key, effort, theme kept, sandbox.
	in := strings.NewReader("anthropic\nclaude-sonnet-4-6\n\nsk-typed\nnope\nlow\n\nworkspace\n")
	var out strings.Builder
	if err := appconfig.RunTextSetup(t.Context(), config, client, in, &out); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	text := out.String()
	for _, want := range []string{"Provider (", "[openai]", "Key for anthropic", "Effort (", "defaults saved"} {
		if !strings.Contains(text, want) {
			t.Fatalf("missing %q in:\n%s", want, text)
		}
	}
	if strings.Count(text, "Effort (") != 2 {
		t.Fatalf("a bad effort should ask again:\n%s", text)
	}
	got := savedDefaults(t, home)
	expectDefaults(t, got, map[string]string{appconfig.EnvVarModel: "anthropic/claude-sonnet-4-6", appconfig.EnvVarEffort: "low", appconfig.EnvVarSandbox: "workspace", appconfig.EnvVarTheme: "default"})
	if _, ok := got[appconfig.EnvVarBaseURL]; ok {
		t.Fatalf("a kept empty endpoint wrote a line: %v", got)
	}
	if config.Launch.Model != "anthropic/claude-sonnet-4-6" || config.Launch.ThinkingEffort != "low" || config.NoSandbox || config.SandboxPreset != "workspace" {
		t.Fatalf("answers not applied to the launch: %+v", config)
	}
	if client.APIKeySource("anthropic") != "session" {
		t.Fatal("typed key not kept for the process")
	}
}

func TestTextSetupEndOfInputRecordsTheSkip(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	config := &appconfig.Config{Launch: appconfig.Settings{Model: "openai/gpt-5.4"}, NoSandbox: true}
	client := llm.NewMultiPass(map[string]string{"openai": "sk-1"})
	var out strings.Builder
	if err := appconfig.RunTextSetup(t.Context(), config, client, strings.NewReader("anthropic\n"), &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "Setup skipped") {
		t.Fatalf("output: %q", out.String())
	}
	raw, err := os.ReadFile(filepath.Join(home, appconfig.UserConfigDirName, appconfig.UserConfigFileName))
	if err != nil || string(raw) != appconfig.UserConfigHeader {
		t.Fatalf("skip should write a header-only file: %q %v", raw, err)
	}
	if config.Launch.Model != "openai/gpt-5.4" {
		t.Fatalf("a dismissed setup changed the launch: %+v", config)
	}
}

func TestTextSetupSignsInForACodexProvider(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	login := &fakeAccountLogin{signedOut: true}
	client := llm.NewMultiPass(nil, llm.WithLogin("codex", login))
	browser := newFakeBrowserLogin("localhost:1455")
	browser.finish(testAccount)
	flow, _ := fakeLoginFlow(browser, nil)
	useFakeLoginFlow(t, flow)
	var opened []string
	old := host.BrowserOpener
	host.BrowserOpener = func(u string) error { opened = append(opened, u); return nil }
	t.Cleanup(func() { host.BrowserOpener = old })
	config := &appconfig.Config{Launch: appconfig.Settings{Model: "openai/gpt-5.4", ThinkingEffort: "high"}, NoSandbox: true}
	// provider, model, endpoint kept, Enter once the browser came back,
	// effort kept, theme kept, sandbox.
	in := strings.NewReader("codex\ngpt-5.5\n\n\n\n\nnone\n")
	var out strings.Builder
	if err := appconfig.RunTextSetup(t.Context(), config, client, in, &out); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	text := out.String()
	for _, want := range []string{"Sign in to ChatGPT at:", browser.url, "Press Enter once the browser", "signed in to codex as user@example.com (plus plan)", "defaults saved"} {
		if !strings.Contains(text, want) {
			t.Fatalf("missing %q in:\n%s", want, text)
		}
	}
	if strings.Contains(text, "Key for") {
		t.Fatalf("a sign-in provider asked for a key:\n%s", text)
	}
	if len(opened) != 1 || opened[0] != browser.url {
		t.Fatalf("opened %v", opened)
	}
	expectDefaults(t, savedDefaults(t, home), map[string]string{appconfig.EnvVarModel: "codex/gpt-5.5", appconfig.EnvVarEffort: "high"})
	if config.Launch.Model != "codex/gpt-5.5" {
		t.Fatalf("answers not applied to the launch: %+v", config)
	}
}

func TestSetupFromFlagsRefusesASignedOutProvider(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	cfg, client := flagSetupConfig(t, map[string]string{}, "--setup", "--model", "codex/gpt-5.5", "--effort", "low", "--theme", "default", "--nosandbox")
	err := appconfig.SaveSetupFromFlags(cfg, client, &strings.Builder{})
	if err == nil || !strings.Contains(err.Error(), "polly --login codex") {
		t.Fatalf("err = %v, want the missing sign-in refusal", err)
	}
	if _, err := os.Stat(filepath.Join(home, appconfig.UserConfigDirName, appconfig.UserConfigFileName)); err == nil {
		t.Fatal("a refused setup wrote the configuration file")
	}
}
