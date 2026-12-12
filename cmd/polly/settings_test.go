package main

import (
	"context"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/appconfig"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/engine"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/alexschlessinger/pollytool/llm"
	"github.com/alexschlessinger/pollytool/sessions"
	"github.com/urfave/cli/v3"
)

// TestSettingSpecGateMembership pins the copy gates and the derived key
// lists. The memberships are load-bearing: flagging a row or making it
// settable changes what reaches persisted session metadata.
func TestSettingSpecGateMembership(t *testing.T) {
	pin := func(name string, got, want []string) {
		t.Helper()
		if !slices.Equal(got, want) {
			t.Errorf("%s = %v, want %v", name, got, want)
		}
	}
	pin("appconfig.ReplSettingKeys", appconfig.ReplSettingKeys,
		[]string{"model", "modelhost", "temp", "topp", "topk", "minp", "presencepenalty", "maxtokens", "maxcontext", "compactmodel", "effort", "speed", "tooltimeout", "system", "skilldir"})
	pin("appconfig.ReplLaunchOnlyKeys", appconfig.ReplLaunchOnlyKeys, []string{"system", "skilldir"})
	pin("appconfig.ReplSettableKeys", appconfig.ReplSettableKeys,
		[]string{"model", "modelhost", "temp", "topp", "topk", "minp", "presencepenalty", "maxtokens", "maxcontext", "compactmodel", "effort", "speed", "tooltimeout"})
	pin("flagged rows", appconfig.SettingKeysWhere(func(s appconfig.SettingSpec) bool { return s.Flagged() }),
		[]string{"model", "modelhost", "temp", "topp", "topk", "minp", "presencepenalty", "maxtokens", "maxcontext", "compactmodel", "effort", "speed", "tooltimeout", "system", "skilldir", "maxiterations"})
	pin("postReplSet hooks", appconfig.SettingKeysWhere(func(s appconfig.SettingSpec) bool { return s.PostReplSet != nil }),
		[]string{"compactmodel", "tooltimeout"})
	pin("setWords completions", appconfig.SettingKeysWhere(func(s appconfig.SettingSpec) bool { return s.SetWords != nil }),
		[]string{"effort"})
	pin("setWordsFor completions", appconfig.SettingKeysWhere(func(s appconfig.SettingSpec) bool { return s.SetWordsFor != nil }),
		[]string{"effort", "speed"})

	for _, spec := range appconfig.SettingSpecs {
		if spec.Flagged() {
			if spec.FromMeta == nil || spec.ToMeta == nil {
				t.Errorf("flagged setting %q must carry fromMeta and toMeta", spec.Key)
			}
		} else {
			if spec.FromMeta != nil || spec.ToMeta != nil || spec.Parse != nil {
				t.Errorf("derived setting %q must be show-only", spec.Key)
			}
		}
		if spec.Parse != nil && spec.ToMeta == nil {
			t.Errorf("setting %q joins a copy gate without a toMeta", spec.Key)
		}
		if spec.Parse != nil && spec.Show == nil {
			t.Errorf("settable setting %q must also be gettable", spec.Key)
		}
	}
}

// TestSettingSpecMetadataRoundTrip catches a mispointed, duplicated, or
// cross-row-swapped settings/metadata accessor pair. Each row's closures run in
// isolation against a fresh Metadata, and the field pairing below is an
// independent statement of which config and metadata field every row owns —
// so a row whose closures touch the wrong field, an extra field, or another
// row's field fails here even when the union over all rows still copies
// every value (which the call sites' per-flag gating does not guarantee).
func TestSettingSpecMetadataRoundTrip(t *testing.T) {
	src := &appconfig.Settings{MaxIterations: 17}
	src.Model = "anthropic/claude-test"
	src.ModelHost = "example/turbo"
	src.Temperature = 0.42
	src.Sampling = llm.Sampling{TopP: 0.95, TopK: 40, MinP: 0.05, PresencePenalty: 1.5}
	src.MaxTokens = 1234
	src.MaxHistoryTokens = 5678
	src.ThinkingEffort = "high"
	src.ServiceTier = llm.ServiceTierUltrafast
	src.CompactModel = "openai/gpt-5.5-mini"
	src.SystemPrompt = "be terse"
	src.ToolTimeout = 45 * time.Second
	src.SkillDirs = []string{"/a", "/b"}

	owns := map[string]struct {
		cfg  func(*appconfig.Settings) any
		meta func(*sessions.Metadata) any
	}{
		"model":           {func(c *appconfig.Settings) any { return c.Model }, func(m *sessions.Metadata) any { return m.Model }},
		"modelhost":       {func(c *appconfig.Settings) any { return c.ModelHost }, func(m *sessions.Metadata) any { return m.ModelHost }},
		"temp":            {func(c *appconfig.Settings) any { return c.Temperature }, func(m *sessions.Metadata) any { return m.Temperature }},
		"topp":            {func(c *appconfig.Settings) any { return c.Sampling.TopP }, func(m *sessions.Metadata) any { return m.TopP }},
		"topk":            {func(c *appconfig.Settings) any { return c.Sampling.TopK }, func(m *sessions.Metadata) any { return m.TopK }},
		"minp":            {func(c *appconfig.Settings) any { return c.Sampling.MinP }, func(m *sessions.Metadata) any { return m.MinP }},
		"presencepenalty": {func(c *appconfig.Settings) any { return c.Sampling.PresencePenalty }, func(m *sessions.Metadata) any { return m.PresencePenalty }},
		"maxtokens":       {func(c *appconfig.Settings) any { return c.MaxTokens }, func(m *sessions.Metadata) any { return m.MaxTokens }},
		"maxcontext":      {func(c *appconfig.Settings) any { return c.MaxHistoryTokens }, func(m *sessions.Metadata) any { return m.MaxHistoryTokens }},
		"effort":          {func(c *appconfig.Settings) any { return c.ThinkingEffort }, func(m *sessions.Metadata) any { return m.ThinkingEffort }},
		"speed":           {func(c *appconfig.Settings) any { return c.ServiceTier }, func(m *sessions.Metadata) any { return m.ServiceTier }},
		"compactmodel":    {func(c *appconfig.Settings) any { return c.CompactModel }, func(m *sessions.Metadata) any { return m.CompactModel }},
		"system":          {func(c *appconfig.Settings) any { return c.SystemPrompt }, func(m *sessions.Metadata) any { return m.SystemPrompt }},
		"tooltimeout":     {func(c *appconfig.Settings) any { return c.ToolTimeout }, func(m *sessions.Metadata) any { return m.ToolTimeout }},
		"skilldir":        {func(c *appconfig.Settings) any { return c.SkillDirs }, func(m *sessions.Metadata) any { return m.SkillDirs }},
		"maxiterations":   {func(c *appconfig.Settings) any { return c.MaxIterations }, func(m *sessions.Metadata) any { return m.MaxIterations }},
	}

	nonZeroFields := func(v reflect.Value) int {
		count := 0
		for i := 0; i < v.NumField(); i++ {
			f := v.Field(i)
			if !reflect.DeepEqual(f.Interface(), reflect.Zero(f.Type()).Interface()) {
				count++
			}
		}
		return count
	}

	for _, spec := range appconfig.SettingSpecs {
		if spec.ToMeta == nil {
			continue
		}
		own, ok := owns[spec.Key]
		if !ok {
			t.Errorf("row %q has metadata closures but no field pairing in this test — add one", spec.Key)
			continue
		}
		md := &sessions.Metadata{}
		spec.ToMeta(src, md)
		if !reflect.DeepEqual(own.meta(md), own.cfg(src)) {
			t.Errorf("row %q toMeta did not write its own metadata field: md has %v, want %v", spec.Key, own.meta(md), own.cfg(src))
		}
		if n := nonZeroFields(reflect.ValueOf(md).Elem()); n != 1 {
			t.Errorf("row %q toMeta touched %d metadata fields, want exactly 1", spec.Key, n)
		}
		dst := &appconfig.Settings{}
		spec.FromMeta(dst, md)
		if !reflect.DeepEqual(own.cfg(dst), own.cfg(src)) {
			t.Errorf("row %q fromMeta did not restore its own settings field: got %v, want %v", spec.Key, own.cfg(dst), own.cfg(src))
		}
	}
}

// TestSettingSpecFlagsExist catches a flagged row whose key names no CLI
// flag (a renamed flag leaving a stale row behind).
func TestSettingSpecFlagsExist(t *testing.T) {
	flags, _ := appconfig.DefineFlagsWithGroups(nil)
	names := map[string]bool{}
	for _, f := range flags {
		for _, n := range f.Names() {
			names[n] = true
		}
	}
	for _, spec := range appconfig.SettingSpecs {
		if spec.Flagged() && !names[spec.Key] {
			t.Errorf("flagged setting %q has no CLI flag of that name", spec.Key)
		}
	}
}

func TestCompactModelSetting(t *testing.T) {
	spec, ok := appconfig.SettingSpecFor("compactmodel")
	if !ok {
		t.Fatal("compactmodel is not a setting")
	}
	s := &appconfig.Settings{Model: "anthropic/claude-opus-5"}
	if err := spec.Parse(s, "openai/gpt-5.5-mini"); err != nil || s.CompactModel != "openai/gpt-5.5-mini" || s.AgentConfig().CompactionModel != "openai/gpt-5.5-mini" {
		t.Fatalf("parse = %v, setting %q", err, s.CompactModel)
	}
	if err := spec.Parse(s, "auto"); err != nil || s.CompactModel != "" || spec.Show(appconfig.SettingContext{}, s) != "auto (the session model)" {
		t.Fatalf("auto = %v, setting %q shown as %q", err, s.CompactModel, spec.Show(appconfig.SettingContext{}, s))
	}
	if err := spec.Parse(s, "no-provider"); err == nil {
		t.Fatal("a model without a provider was accepted")
	}
}

func TestCompactModelSettingRefusesAModelWithoutAccess(t *testing.T) {
	agent := llm.NewAgent(llm.NewMultiPass(map[string]string{}), nil, llm.AgentConfig{})
	defer agent.Close()
	env := appconfig.SettingContext{Config: &appconfig.Config{}, Session: (&engine.ConversationState{Agent: agent}).SettingSession()}
	if err := appconfig.ValidateCompactModelAccess(env, nil, "openai/gpt-5.5-mini"); err == nil || !strings.Contains(err.Error(), "no API key") {
		t.Fatalf("validate = %v, want a missing-key refusal", err)
	}
	if err := appconfig.ValidateCompactModelAccess(env, nil, "auto"); err != nil {
		t.Fatalf("auto = %v", err)
	}
}

func TestSamplingSettingParse(t *testing.T) {
	spec := func(key string) appconfig.SettingSpec {
		for _, s := range appconfig.SettingSpecs {
			if s.Key == key {
				return s
			}
		}
		t.Fatalf("no %q row", key)
		return appconfig.SettingSpec{}
	}
	s := &appconfig.Settings{}
	for key, value := range map[string]string{"topp": "0.9", "topk": "40", "minp": "0.05", "presencepenalty": "-1.5"} {
		if err := spec(key).Parse(s, value); err != nil {
			t.Fatalf("/set %s %s: %v", key, value, err)
		}
		if got := spec(key).Show(appconfig.SettingContext{}, s); got != value {
			t.Fatalf("%s shows %q, want %q", key, got, value)
		}
	}
	if want := (llm.Sampling{TopP: 0.9, TopK: 40, MinP: 0.05, PresencePenalty: -1.5}); s.Sampling != want {
		t.Fatalf("sampling = %+v, want %+v", s.Sampling, want)
	}
	for key, value := range map[string]string{"topp": "1.5", "topk": "2.5", "minp": "-0.1", "presencepenalty": "3", "topk ": "x"} {
		if err := spec(strings.TrimSpace(key)).Parse(s, value); err == nil {
			t.Fatalf("/set %s %s accepted", key, value)
		}
	}
	if err := spec("topk").Parse(s, "default"); err != nil || s.Sampling.TopK != 0 || spec("topk").Show(appconfig.SettingContext{}, s) != "default" {
		t.Fatalf("/set topk default: err %v, topk %d", err, s.Sampling.TopK)
	}
}

// NaN is in no range: /set and the flags refuse it with the range error
// rather than store a value JSON cannot encode.
func TestNumericSettingsRefuseNaN(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	for _, key := range []string{"temp", "topp", "topk", "minp", "presencepenalty"} {
		spec, ok := appconfig.SettingSpecFor(key)
		if !ok {
			t.Fatalf("no %q row", key)
		}
		for _, value := range []string{"NaN", "nan"} {
			s := &appconfig.Settings{}
			if err := spec.Parse(s, value); err == nil || !strings.Contains(err.Error(), "must be") {
				t.Fatalf("/set %s %s = %v, want a range error", key, value, err)
			}
			if !s.Sampling.IsZero() || s.Temperature != 0 {
				t.Fatalf("/set %s %s stored a value: %+v", key, value, s)
			}
		}
		cmd := getCommand()
		cmd.Action = func(context.Context, *cli.Command) error { return nil }
		err := cmd.Run(context.Background(), normalizeCommandArgs([]string{"polly", "--" + key, "nan"}))
		if err == nil || !strings.Contains(err.Error(), "must be") {
			t.Fatalf("--%s nan = %v, want a range error", key, err)
		}
	}
}
