package main

import (
	"context"
	"fmt"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/appconfig"
	"strings"
	"testing"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/turnfmt"
	"github.com/alexschlessinger/pollytool/llm"
	"github.com/alexschlessinger/pollytool/sessions"
	"github.com/urfave/cli/v3"
)

func TestAutomaticContextConfigAndPersistence(t *testing.T) {
	for _, tc := range []struct {
		args   []string
		auto   bool
		budget int
	}{
		{nil, true, 256000}, {[]string{"--maxcontext", "256000"}, false, 256000}, {[]string{"--maxcontext", "0"}, false, 0},
	} {
		tracker := appconfig.NewFlagTracker()
		cmd := &cli.Command{Flags: appconfig.HistoryConfigFlags(tracker), Metadata: tracker.Metadata(), Action: func(_ context.Context, c *cli.Command) error {
			s := appconfig.ParseConfig(c).Launch
			if s.AutoMaxContext != tc.auto || s.MaxHistoryTokens != tc.budget {
				t.Fatalf("%v: %+v", tc.args, s)
			}
			spec, _ := appconfig.SettingSpecFor("maxcontext")
			md := &sessions.Metadata{}
			spec.ToMeta(&s, md)
			restored := appconfig.Settings{}
			spec.FromMeta(&restored, md)
			if restored.AutoMaxContext != s.AutoMaxContext || restored.MaxHistoryTokens != s.MaxHistoryTokens {
				t.Fatalf("restore: %+v", restored)
			}
			return nil
		}}
		if err := cmd.Run(context.Background(), append([]string{"polly"}, tc.args...)); err != nil {
			t.Fatal(err)
		}
	}
	spec, _ := appconfig.SettingSpecFor("maxcontext")
	s := appconfig.Settings{AutoMaxContext: true}
	spec.FromMeta(&s, &sessions.Metadata{MaxHistoryTokens: 256000})
	if s.AutoMaxContext {
		t.Fatal("legacy numeric setting became automatic")
	}
	if err := spec.Parse(&s, "auto"); err != nil || !s.AutoMaxContext {
		t.Fatalf("auto: %+v %v", s, err)
	}
	if err := spec.Parse(&s, "0"); err != nil || s.AutoMaxContext || s.MaxHistoryTokens != 0 {
		t.Fatalf("unlimited: %+v %v", s, err)
	}
}

func TestAutomaticContextFollowsDetectedCapacity(t *testing.T) {
	settings := appconfig.Settings{Model: "openai/test", AutoMaxContext: true, MaxHistoryTokens: 256000, MaxTokens: 4096}
	capsFor := func(window int) llm.ModelCapabilities {
		if window == 0 {
			return llm.ModelCapabilities{}
		}
		return llm.ModelCapabilities{ContextTokens: &window}
	}
	for _, tc := range []struct{ window, want int }{{1000000, 995904}, {128000, 123904}, {0, 256000}} {
		if got := settings.RequestBudget(capsFor(tc.window)); got.Input != tc.want {
			t.Fatalf("window %d: %d, want %d", tc.window, got.Input, tc.want)
		}
	}
	settings.AutoMaxContext = false
	settings.MaxHistoryTokens = 64000
	if got := settings.RequestBudget(capsFor(2000)); got.Input != 1500 || got.Response != 500 {
		t.Fatalf("explicit: %+v", got)
	}
	settings.MaxHistoryTokens = 0
	if got := settings.RequestBudget(capsFor(2000)); got.Input != 0 {
		t.Fatalf("unlimited: %d", got.Input)
	}
}

func TestModelFormDetectedContextAndApply(t *testing.T) {
	for _, tc := range []struct {
		auto   bool
		budget int
	}{{true, 256000}, {false, 64000}, {false, 0}} {
		r, _ := newFormREPL(t)
		store := testOpenMemoryStore(t, nil)
		r.state.session = testAcquireSession(t, store, "form")
		r.state.settings.AutoMaxContext = tc.auto
		r.state.settings.MaxHistoryTokens = tc.budget
		r.openSetupForm()
		f := r.model.modal.modelForm
		f.provider = "openrouter"
		f.hasKey = true
		window, hostWindow := 1000000, 512000
		f.infos = map[string]llm.ModelInfo{"org/model": {ID: "org/model", Routed: true, ModelCapabilities: llm.ModelCapabilities{ContextTokens: &window}, Endpoints: []llm.ModelEndpointInfo{{ID: "host", ModelCapabilities: llm.ModelCapabilities{ContextTokens: &hostWindow}}}}}
		f.model.SetText("org/model:host")
		if got := f.modelContextWindow(); got != hostWindow {
			t.Fatalf("host context: %d", got)
		}
		for _, width := range []int{40, 76} {
			text := plainStyledText(f.text(20, width))
			want := tc.budget
			if tc.auto {
				want = hostWindow
			}
			shown := "0"
			if want > 0 {
				shown = turnfmt.HumanizeTokens(want)
			}
			if !strings.Contains(text, "Context   "+shown) {
				t.Fatalf("missing context: %q", text)
			}
			for _, row := range strings.Split(text, "\n") {
				if len([]rune(row)) > width {
					t.Fatalf("overflow: %q", row)
				}
			}
		}
		r.applyModelForm(f)
		want := tc.budget
		if tc.auto {
			want = hostWindow
		}
		md, err := r.state.session.GetMetadata(context.Background())
		if err != nil || md.MaxHistoryTokens != want || md.AutoMaxContext != tc.auto {
			t.Fatalf("apply: %+v %v", md, err)
		}
	}
}

func TestModelFormContextDraftPrecedenceAndPersistence(t *testing.T) {
	for _, tc := range []struct {
		input string
		auto  bool
		want  int
	}{
		{"2000000", false, 2000000}, {"0", false, 0}, {"auto", true, 1000000},
	} {
		r, _ := newFormREPL(t)
		store := testOpenMemoryStore(t, nil)
		r.state.session = testAcquireSession(t, store, "form")
		r.state.settings.AutoMaxContext = true
		r.state.settings.MaxHistoryTokens = appconfig.DefaultContextBudget
		r.openSetupForm()
		f := r.model.modal.modelForm
		f.syncContextLimit()
		if got := f.contextLimit.Text(); got != "256000" {
			t.Fatalf("fallback: %s", got)
		}
		window := 1000000
		f.infos = map[string]llm.ModelInfo{"current": {ID: "current", ModelCapabilities: llm.ModelCapabilities{ContextTokens: &window}}}
		f.syncContextLimit()
		if got := f.contextLimit.Text(); got != "1000000" {
			t.Fatalf("detection: %s", got)
		}
		r.focusModelForm(f, formFieldContext)
		formKey(r, "<C-u>")
		for _, ch := range tc.input {
			formKey(r, string(ch))
		}
		// A metadata refresh cannot overwrite the in-progress context draft.
		window = 128000
		f.text(20, 76)
		if got := f.contextLimit.Text(); got != tc.input {
			t.Fatalf("draft replaced: %s", got)
		}
		window = 1000000
		if !r.state.settings.AutoMaxContext || r.state.settings.MaxHistoryTokens != appconfig.DefaultContextBudget {
			t.Fatal("draft changed live settings")
		}
		formKey(r, "<Enter>")
		md, err := r.state.session.GetMetadata(context.Background())
		if err != nil || md.AutoMaxContext != tc.auto || md.MaxHistoryTokens != tc.want {
			t.Fatalf("saved: %+v %v", md, err)
		}
		r.openSetupForm()
		f = r.model.modal.modelForm
		f.infos = map[string]llm.ModelInfo{"current": {ID: "current", ModelCapabilities: llm.ModelCapabilities{ContextTokens: &window}}}
		f.syncContextLimit()
		if got := f.contextLimit.Text(); got != fmt.Sprint(tc.want) {
			t.Fatalf("reopened: %s", got)
		}
	}
}

func TestModelFormContextInvalidAndCancelLeaveSettings(t *testing.T) {
	r, mp := newFormREPL(t)
	f := r.model.modal.modelForm
	before := r.state.settings.Clone()
	r.focusModelForm(f, formFieldContext)
	formKey(r, "<C-u>")
	for _, ch := range "-1" {
		formKey(r, string(ch))
	}
	f.key.SetText("draft-key")
	f.keyChanged = true
	formKey(r, "<Enter>")
	if r.model.modal == nil || f.err == "" || r.state.settings.MaxHistoryTokens != before.MaxHistoryTokens || mp.APIKeySource("openai") != "environment" {
		t.Fatal("invalid context applied form")
	}
	formKey(r, "<Escape>")
	if r.state.settings.MaxHistoryTokens != before.MaxHistoryTokens || r.state.settings.AutoMaxContext != before.AutoMaxContext {
		t.Fatal("cancel applied context")
	}
}
