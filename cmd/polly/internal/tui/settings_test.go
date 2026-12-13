package tui

import (
	"context"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/appconfig"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/commands"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/engine"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func TestPreferenceShortcutsAreCompatibilityOnly(t *testing.T) {
	for _, name := range []string{"/effort", "/fast", "/keys", "/model"} {
		if _, ok := commands.DefaultReplCommands.Get(name); !ok {
			t.Fatalf("compatibility command %s no longer dispatches", name)
		}
		if slices.Contains(commands.DefaultReplCommands.CommandNames(), name) {
			t.Fatalf("compatibility command %s is advertised", name)
		}
		for _, markup := range []bool{false, true} {
			if help := strings.Join(commands.DefaultReplCommands.HelpLinesStyled(markup), "\n"); strings.Contains(help, name) {
				t.Fatalf("help advertises %s: %q", name, help)
			}
		}
	}
	openedKeys := false
	dispatchDefaultCommandForTest(t, "/keys", &commands.ReplCommandContext{Managed: &testManagedCommandUI{onOpenKeyManager: func() { openedKeys = true }}})
	if !openedKeys {
		t.Fatal("/keys no longer opens the setup form at the key override")
	}
	openedSetup := false
	dispatchDefaultCommandForTest(t, "/model", &commands.ReplCommandContext{Managed: &testManagedCommandUI{onOpenSetupForm: func() { openedSetup = true }}})
	if !openedSetup {
		t.Fatal("/model no longer routes through /setup")
	}
}

func TestSetupFormAndSetPersistTheSamePreferences(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	store := testOpenMemoryStore(t, nil)
	initial := appconfig.Settings{Model: "openai/gpt-5.4", Temperature: 0.7, MaxHistoryTokens: 32000, ThinkingEffort: "high"}
	setupREPL := newManagedREPL(&appconfig.Config{}, "setup-settings", 0, 0)
	setupREPL.state = &engine.ConversationState{Session: testAcquireSession(t, store, "setup-settings"), Settings: initial}
	text := newManagedREPL(&appconfig.Config{}, "text-settings", 0, 0)
	text.state = &engine.ConversationState{Session: testAcquireSession(t, store, "text-settings"), Settings: initial}

	budget := "64000"
	if err := setupREPL.applySetupSessionSettings("openrouter/openai/gpt-5.4", "example/turbo", "medium", 128000, &budget); err != nil {
		t.Fatal(err)
	}
	for _, command := range []string{"/set model openrouter/openai/gpt-5.4", "/set modelhost example/turbo", "/set maxcontext 64000", "/set effort medium"} {
		text.runCommand(command)
	}
	if !reflect.DeepEqual(setupREPL.state.Settings, text.state.Settings) {
		t.Fatalf("setup settings %+v differ from text settings %+v", setupREPL.state.Settings, text.state.Settings)
	}
	setupMeta, err := setupREPL.state.Session.GetMetadata(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	textMeta, err := text.state.Session.GetMetadata(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, spec := range appconfig.SettingSpecs {
		if spec.Parse != nil {
			var fromSetup, fromText appconfig.Settings
			spec.FromMeta(&fromSetup, setupMeta)
			spec.FromMeta(&fromText, textMeta)
			if !reflect.DeepEqual(fromSetup, fromText) {
				t.Fatalf("%s persisted differently: setup %+v, text %+v", spec.Key, fromSetup, fromText)
			}
		}
	}
	if got := strings.Join(transcriptTexts(text.model), "\n"); !strings.Contains(got, "saved to this session") {
		t.Fatalf("missing save scope: %q", got)
	}
}

func TestPreferenceChangesRejectInvalidValuesAndFailedSaves(t *testing.T) {
	for _, viaSetup := range []bool{false, true} {
		t.Run(map[bool]string{false: "set", true: "setup"}[viaSetup], func(t *testing.T) {
			store := testOpenMemoryStore(t, nil)
			r := newManagedREPL(&appconfig.Config{}, "settings-failure", 0, 0)
			initial := appconfig.Settings{Model: "openrouter/openai/gpt-5.4", ModelHost: "example/turbo", MaxHistoryTokens: 32000, ThinkingEffort: "high"}
			r.state = &engine.ConversationState{Session: testAcquireSession(t, store, "settings-failure"), Settings: initial}
			ctx := newManagedReplCommandContext(r)
			applied := 0
			ctx.Managed = &testManagedCommandUI{onSettingsApplied: func(bool) { applied++ }}
			var err error
			if viaSetup {
				// The valid draft model must not land if the host is invalid.
				err = r.applySetupSessionSettings("openai/gpt-5.4", "example/turbo", "high", 0, nil)
			} else {
				_, err = commands.ApplyAndPersistSetting(ctx, "modelhost", "invalid host")
			}
			if err == nil || !reflect.DeepEqual(r.state.Settings, initial) || applied != 0 {
				t.Fatalf("invalid change: err=%v settings=%+v applied=%d", err, r.state.Settings, applied)
			}
			if err := store.Close(); err != nil {
				t.Fatal(err)
			}
			if viaSetup {
				err = r.applySetupSessionSettings("openai/gpt-5.4", "", "high", 0, nil)
			} else {
				_, err = commands.ApplyAndPersistSetting(ctx, "model", "openai/gpt-5.4")
			}
			if err == nil || !strings.Contains(err.Error(), "settings unchanged: saving to this session failed") || !reflect.DeepEqual(r.state.Settings, initial) || applied != 0 {
				t.Fatalf("failed save: err=%v settings=%+v applied=%d", err, r.state.Settings, applied)
			}
			if got := strings.Join(transcriptTexts(r.model), "\n"); strings.Contains(got, "saved to this session") {
				t.Fatalf("failed save reported success: %q", got)
			}
		})
	}
}

func TestSetWithoutStorageDoesNotClaimASave(t *testing.T) {
	ctx := &commands.ReplCommandContext{Settings: &appconfig.Settings{}}
	got := strings.Join(dispatchDefaultCommandForTest(t, "/set temp 1.0", ctx), "\n")
	if ctx.Settings.Temperature != 1 || !strings.Contains(got, "applied for this run; no session to save") {
		t.Fatalf("unstored change scope: settings=%+v reply=%q", ctx.Settings, got)
	}
}
