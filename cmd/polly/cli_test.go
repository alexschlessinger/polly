package main

import (
	"context"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/tui"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/appconfig"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/engine"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/turnui"
	"github.com/alexschlessinger/pollytool/tools"
	"github.com/urfave/cli/v3"
)

func TestSelectConversationMode(t *testing.T) {
	cases := []struct {
		name      string
		config    *appconfig.Config
		stdinData bool
		want      turnui.ConversationMode
		wantErr   bool
	}{
		{"prompt set → oneshot", &appconfig.Config{PromptSet: true}, false, turnui.ConversationModeOneShot, false},
		{"stdin available → oneshot", &appconfig.Config{}, true, turnui.ConversationModeOneShot, false},
		{"no input, no constraints → repl", &appconfig.Config{}, false, turnui.ConversationModeREPL, false},
		{"files require prompt", &appconfig.Config{Files: []string{"x"}}, false, turnui.ConversationModeOneShot, true},
		{"schema requires prompt", &appconfig.Config{SchemaPath: "x.json"}, false, turnui.ConversationModeOneShot, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := selectConversationMode(tc.config, tc.stdinData)
			if tc.wantErr {
				if err == nil {
					t.Fatal("expected error, got nil")
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tc.want {
				t.Fatalf("got %v want %v", got, tc.want)
			}
		})
	}
}

func TestResolveConversationInputPipedStdin(t *testing.T) {
	cases := []struct {
		name       string
		config     *appconfig.Config
		stdin      string
		wantPrompt string
		wantPiped  string
	}{
		{"prompt and piped input", &appconfig.Config{PromptSet: true, Prompt: "explain this changeset"}, "diff --git a/x b/x\r\n+added\n", "explain this changeset", "diff --git a/x b/x\n+added"},
		{"piped input alone is the prompt", &appconfig.Config{}, "hello\n", "hello", ""},
		{"empty prompt takes piped input", &appconfig.Config{PromptSet: true}, "hello\n", "hello", ""},
		{"empty pipe attaches nothing", &appconfig.Config{PromptSet: true, Prompt: "hi"}, "", "hi", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var input conversationInput
			var err error
			withStdin(t, tc.stdin, func() { input, err = resolveConversationInput(tc.config) })
			if err != nil {
				t.Fatal(err)
			}
			if input.mode != turnui.ConversationModeOneShot || input.prompt != tc.wantPrompt {
				t.Fatalf("input = %+v, want one-shot prompt %q", input, tc.wantPrompt)
			}
			if tc.wantPiped == "" {
				if len(input.attached) != 0 {
					t.Fatalf("attached = %+v, want none", input.attached)
				}
				return
			}
			if len(input.attached) != 1 || input.attached[0].FileName != "stdin" || !strings.Contains(input.attached[0].Text, "\n"+tc.wantPiped+"\nEnd piped input.") {
				t.Fatalf("attached = %+v, want piped %q", input.attached, tc.wantPiped)
			}
			msg, err := engine.BuildMessageWithFiles(input.prompt, nil, input.attached...)
			if err != nil {
				t.Fatal(err)
			}
			if len(msg.Parts) != 2 || msg.Parts[0].Text != tc.wantPrompt || msg.Parts[1].FileName != "stdin" {
				t.Fatalf("message parts = %+v, want the prompt then the piped input", msg.Parts)
			}
			if display, _, _, _ := tui.HistoryUserSummary(msg); display != tc.wantPrompt+" [attached: stdin]" {
				t.Fatalf("resumed display = %q", display)
			}
		})
	}
}

func TestValidateREPLConfigRejectsBoth(t *testing.T) {
	err := validateREPLConfig(&appconfig.Config{Files: []string{"a"}, SchemaPath: "s.json"})
	if err == nil || !strings.Contains(err.Error(), "--file") || !strings.Contains(err.Error(), "--schema") {
		t.Fatalf("expected combined message, got %v", err)
	}
}

func TestPaneCommandSkipsFlagParsing(t *testing.T) {
	cmd := paneCommand()
	if !cmd.SkipFlagParsing {
		t.Fatal("paneCommand should set SkipFlagParsing")
	}
	err := cmd.Run(t.Context(), []string{"pane", "/tmp/sock", "-hyphen-token"})
	if err == nil {
		t.Fatal("expected error without a terminal")
	}
	if strings.Contains(err.Error(), "flag") {
		t.Fatalf("hyphen token was parsed as a flag: %v", err)
	}
}

func TestSpeedFlagSources(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	themeTestUnsetEnv(t, "POLLYTOOL_FAST")
	themeTestUnsetEnv(t, "POLLYTOOL_SPEED")
	registry := tools.NewToolRegistry(nil)
	defer registry.Close()
	check := func(wantTier string, wantGiven bool, flags ...string) {
		t.Helper()
		config, cmd := parseEnvTestConfig(t, append(flags, "positional prompt")...)
		if args := cmd.Args().Slice(); !slices.Equal(args, []string{"positional prompt"}) {
			t.Errorf("%q left positional args %q", flags, args)
		}
		req := engine.CreateCompletionRequest(config, &config.Launch, nil, registry, nil, nil)
		spec, _ := appconfig.SettingSpecFor("fast")
		if given := spec.FlagSet(cmd); req.ServiceTier != wantTier || given != wantGiven {
			t.Errorf("%q: tier=%q given=%v; want %q, %v", flags, req.ServiceTier, given, wantTier, wantGiven)
		}
	}
	check("", false)
	check("priority", true, "--speed", "fast")
	check("ultrafast", true, "--speed=ultrafast")
	check("", true, "--speed", "default")
	check("priority", true, "--fast")
	check("ultrafast", true, "--fast=ultrafast")
	for _, env := range []string{"1", "T", "true"} {
		t.Setenv("POLLYTOOL_FAST", env)
		check("priority", false)
	}
	for _, env := range []string{"0", "F", "false", ""} {
		t.Setenv("POLLYTOOL_FAST", env)
		check("", false)
	}
	t.Setenv("POLLYTOOL_FAST", "ultrafast")
	check("ultrafast", false)
	check("priority", true, "--fast")
	check("", true, "--fast=false")

	t.Setenv("POLLYTOOL_FAST", "invalid")
	check("priority", true, "--fast") // explicit arguments ignore invalid defaults
	check("ultrafast", true, "--speed", "ultrafast")
	for _, args := range [][]string{{"polly"}, {"polly", "--fast=invalid"}, {"polly", "--speed=invalid"}, {"polly", "--speed="}} {
		cmd := getCommand()
		cmd.Action = func(context.Context, *cli.Command) error { return nil }
		if err := cmd.Run(context.Background(), args); err == nil || !strings.Contains(err.Error(), "default, fast, or ultrafast") {
			t.Fatalf("%q: invalid tier not refused: %v", args, err)
		}
	}

	if err := appconfig.WriteUserConfig(filepath.Join(home, appconfig.UserConfigDirName, appconfig.UserConfigFileName), map[string]string{"POLLYTOOL_SPEED": "ultrafast"}); err != nil {
		t.Fatal(err)
	}
	check("ultrafast", false)
	t.Setenv("POLLYTOOL_SPEED", "default")
	check("", false)
	check("priority", true, "--fast")
	check("ultrafast", true, "--speed", "ultrafast")
}

func TestSpeedAndLegacyFlagsConflict(t *testing.T) {
	for _, flags := range [][]string{{"--fast", "--speed=ultrafast"}, {"--speed", "ultrafast", "--fast"}, {"--fast=false", "--speed=default"}} {
		cmd := getCommand()
		cmd.Action = func(context.Context, *cli.Command) error { return nil }
		if err := cmd.Run(context.Background(), append([]string{"polly"}, flags...)); err == nil || !strings.Contains(err.Error(), "--speed and --fast cannot be used together") {
			t.Fatalf("%q: expected conflicting flags error, got %v", flags, err)
		}
	}
}
