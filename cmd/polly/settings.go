package main

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/turnfmt"
	"github.com/alexschlessinger/pollytool/llm"
	"github.com/alexschlessinger/pollytool/sessions"
	"github.com/urfave/cli/v3"
)

// settingSession is the live session surface that setting display, completion,
// validation, and post-change hooks inspect. A nil value means no live session
// is attached.
type settingSession interface {
	isRemoteSession() bool
	currentBudget(settings *Settings) *turnfmt.BudgetDetails
	cachedModelInfo(target llm.ModelTarget) *llm.ModelInfo
	modelInfoFor(ctx context.Context, model, modelHost string) (llm.ModelInfo, string, bool)
	missingAPIKey(model, baseURL string) (string, bool)
	loginRequired(model string) bool
	setCompactionModel(model string)
	setToolTimeout(d time.Duration)
}

// settingContext carries the launch config and optional live session surface
// for setting rendering, completion, validation, and post-change hooks. Its
// zero value is safe to use when no config or session is attached.
type settingContext struct {
	ctx     context.Context
	config  *Config
	session settingSession
}

func (e settingContext) baseURL() string {
	if e.config == nil {
		return ""
	}
	return e.config.BaseURL
}

func (e settingContext) operationContext() context.Context {
	if e.ctx != nil {
		return e.ctx
	}
	return context.Background()
}

// settingSpec declares one session setting. The table drives the /set key
// lists, rendering, parsing, and the metadata copy gates.
//
// The gates are deliberately distinct and must stay distinct:
//   - flagged rows (fromCmd != nil; the flag shares the row's key) gate the
//     flagGiven twin walks in conversationOpener.prepare (restore from metadata
//     when NOT given) and applyFlagSettings (override metadata when given), and are
//     updateContextInfo's startup write-back set: the resolved settings hold
//     the stored value unless a flag overrode it, so the copy is a no-op for
//     an untouched row;
//   - parse != nil marks the /set-able rows, and exactly those are what
//     persistReplSettings writes after a /set: what /set can change, /set
//     must persist, or the change silently dies at relaunch.
type settingSpec struct {
	// key is the REPL name used by /set, and the CLI flag name on flagged
	// rows. Table order defines the listing order and settable-keys error text.
	key string

	// alias is a former key that /set still accepts. It is absent
	// from the key lists, so it is never advertised or offered.
	alias string

	// alternateFlag also overrides this row when explicitly given on the CLI.
	alternateFlag string

	// parse validates value and writes it onto s; nil marks the key
	// read-only for /set. Error texts appear in transcripts; keep stable.
	parse func(s *Settings, value string) error

	// show renders the value for /set; nil hides the key from the REPL
	// entirely (maxiterations). Formats are test-pinned; keep stable.
	show func(env settingContext, s *Settings) string

	// setWords are value completions offered after "/set <key> "; nil for
	// free-form values. setWordsFor narrows them to the session when a
	// context is at hand, so completion never names a key.
	setWords    []string
	setWordsFor func(env settingContext, s *Settings) []string

	// validate rejects a value the session's model would refuse, before
	// parse stores it. It sees the context parse cannot.
	validate func(env settingContext, s *Settings, value string) error

	// postReplSet runs after a successful /set of this key, for settings a
	// live component captures at construction.
	postReplSet func(env settingContext, s *Settings)

	// fromCmd reads the flag's parsed value onto s in parseConfig.
	fromCmd func(s *Settings, cmd *cli.Command)

	// fromMeta restores a persisted value onto s (flag not set at launch);
	// toMeta copies the resolved value onto md and is shared by every copy
	// gate.
	fromMeta func(s *Settings, md *sessions.Metadata)
	toMeta   func(s *Settings, md *sessions.Metadata)
}

// defaultThinkingEffort is the reasoning effort a launch runs at when nothing
// names one: the flag's built-in value, and what the setup form offers with no
// saved line. A model that cannot spend it has its provider clamp or drop it.
const defaultThinkingEffort = "high"

// effortFormerKey is what the effort setting and its flag used to be called.
// Declared once so the settings row and the flag alias cannot drift apart.
const effortFormerKey = "thinking"

// settingSpecs lists editable session preferences first, then launch-only
// preferences, then the REPL-invisible maxiterations. This order drives /set
// output, completions, and the settable-keys error text.
//
// system and skilldir stay launch-time only (parse == nil): the system prompt
// is embedded in session history at creation, and skills are wired during tool
// loading. Derived display and sandbox status belong to /context and /sandbox.
var settingSpecs = []settingSpec{
	{
		key: "model",
		parse: func(s *Settings, value string) error {
			if value == "" {
				return fmt.Errorf("model requires a provider/model value")
			}
			if err := validateModel(value); err != nil {
				return err
			}
			s.Model = value
			s.ModelHost = ""
			if s.AutoMaxContext {
				s.MaxHistoryTokens = defaultContextBudget
			}
			return nil
		},
		show:     func(_ settingContext, s *Settings) string { return s.Model },
		fromCmd:  func(s *Settings, cmd *cli.Command) { s.Model = cmd.String("model") },
		fromMeta: func(s *Settings, md *sessions.Metadata) { s.Model = md.Model },
		toMeta:   func(s *Settings, md *sessions.Metadata) { md.Model = s.Model },
	},
	{
		key: "modelhost",
		parse: func(s *Settings, value string) error {
			if strings.EqualFold(value, "automatic") {
				value = ""
			}
			if value != "" && !strings.HasPrefix(s.Model, "openrouter/") {
				return fmt.Errorf("modelhost is supported only for OpenRouter")
			}
			if strings.ContainsAny(value, " \t\r\n") {
				return fmt.Errorf("modelhost must be an upstream routing identifier")
			}
			s.ModelHost = value
			return nil
		},
		show: func(_ settingContext, s *Settings) string {
			if s.ModelHost == "" {
				return "automatic"
			}
			return s.ModelHost
		},
		fromCmd: func(s *Settings, cmd *cli.Command) {
			s.ModelHost = cmd.String("modelhost")
			if strings.EqualFold(s.ModelHost, "automatic") {
				s.ModelHost = ""
			}
		},
		fromMeta: func(s *Settings, md *sessions.Metadata) { s.ModelHost = md.ModelHost },
		toMeta:   func(s *Settings, md *sessions.Metadata) { md.ModelHost = s.ModelHost },
	},

	{
		key: "temp",
		parse: func(s *Settings, value string) error {
			f, err := strconv.ParseFloat(value, 64)
			if err != nil {
				return fmt.Errorf("temp must be a number, got %q", value)
			}
			if err := validateTemperature(f); err != nil {
				return err
			}
			s.Temperature = f
			return nil
		},
		show: func(_ settingContext, s *Settings) string {
			return fmt.Sprintf("%.2f", s.Temperature)
		},
		fromCmd:  func(s *Settings, cmd *cli.Command) { s.Temperature = cmd.Float64("temp") },
		fromMeta: func(s *Settings, md *sessions.Metadata) { s.Temperature = md.Temperature },
		toMeta:   func(s *Settings, md *sessions.Metadata) { md.Temperature = s.Temperature },
	},
	samplingSetting("topp", validateTopP,
		func(s *llm.Sampling) *float64 { return &s.TopP }, func(md *sessions.Metadata) *float64 { return &md.TopP }),
	samplingSetting("topk", validateTopK,
		func(s *llm.Sampling) *int { return &s.TopK }, func(md *sessions.Metadata) *int { return &md.TopK }),
	samplingSetting("minp", validateMinP,
		func(s *llm.Sampling) *float64 { return &s.MinP }, func(md *sessions.Metadata) *float64 { return &md.MinP }),
	samplingSetting("presencepenalty", validatePresencePenalty,
		func(s *llm.Sampling) *float64 { return &s.PresencePenalty }, func(md *sessions.Metadata) *float64 { return &md.PresencePenalty }),
	{
		key: "maxtokens",
		parse: func(s *Settings, value string) error {
			n, err := strconv.Atoi(value)
			if err != nil {
				return fmt.Errorf("maxtokens must be a non-negative integer (0 = provider default), got %q", value)
			}
			if err := validateMaxTokens(n); err != nil {
				return err
			}
			s.MaxTokens = n
			return nil
		},
		show: func(_ settingContext, s *Settings) string {
			return fmt.Sprintf("%d", s.MaxTokens)
		},
		fromCmd:  func(s *Settings, cmd *cli.Command) { s.MaxTokens = cmd.Int("maxtokens") },
		fromMeta: func(s *Settings, md *sessions.Metadata) { s.MaxTokens = md.MaxTokens },
		toMeta:   func(s *Settings, md *sessions.Metadata) { md.MaxTokens = s.MaxTokens },
	},
	{
		key: "maxcontext",
		parse: func(s *Settings, value string) error {
			if strings.EqualFold(value, "auto") {
				s.AutoMaxContext = true
				s.MaxHistoryTokens = defaultContextBudget
				return nil
			}
			n, err := strconv.Atoi(value)
			if err != nil {
				return fmt.Errorf("maxcontext must be a non-negative integer (0 = unlimited), got %q", value)
			}
			if err := validateMaxContext(n); err != nil {
				return err
			}
			s.MaxHistoryTokens = n
			s.AutoMaxContext = false
			return nil
		},
		show: func(env settingContext, s *Settings) string {
			value := fmt.Sprint(s.MaxHistoryTokens)
			if s.AutoMaxContext {
				value = "auto"
			}
			if env.session != nil {
				if budget := env.session.currentBudget(s); budget != nil && budget.Window > 0 {
					if budget.Input <= 0 {
						return fmt.Sprintf("%s (window %d → unlimited)", value, budget.Window)
					}
					return fmt.Sprintf("%s (window %d → budget %d)", value, budget.Window, budget.Input)
				}
			}
			if s.AutoMaxContext {
				return fmt.Sprintf("auto (window unknown → %d)", s.contextLimit(0))
			}
			return value
		},
		fromCmd: func(s *Settings, cmd *cli.Command) {
			s.MaxHistoryTokens = cmd.Int("maxcontext")
			s.AutoMaxContext = !cmd.IsSet("maxcontext")
		},
		fromMeta: func(s *Settings, md *sessions.Metadata) {
			s.MaxHistoryTokens = md.MaxHistoryTokens
			s.AutoMaxContext = md.AutoMaxContext
		},
		toMeta: func(s *Settings, md *sessions.Metadata) {
			md.MaxHistoryTokens = s.MaxHistoryTokens
			md.AutoMaxContext = s.AutoMaxContext
		},
	},
	{
		key: "compactmodel",
		parse: func(s *Settings, value string) error {
			if err := validateCompactModel(value); err != nil {
				return err
			}
			s.CompactModel = compactModelValue(value)
			return nil
		},
		show: func(_ settingContext, s *Settings) string {
			if s.CompactModel == "" {
				return "auto (the session model)"
			}
			return s.CompactModel
		},
		validate: validateCompactModelAccess,
		// The agent captures the compaction model at construction; push the
		// change through so the next turn compacts with it.
		postReplSet: func(env settingContext, s *Settings) {
			if env.session != nil && s != nil {
				env.session.setCompactionModel(s.CompactModel)
			}
		},
		fromCmd:  func(s *Settings, cmd *cli.Command) { s.CompactModel = compactModelValue(cmd.String("compactmodel")) },
		fromMeta: func(s *Settings, md *sessions.Metadata) { s.CompactModel = md.CompactModel },
		toMeta:   func(s *Settings, md *sessions.Metadata) { md.CompactModel = s.CompactModel },
	},
	{
		key:   "effort",
		alias: effortFormerKey,
		parse: func(s *Settings, value string) error {
			if _, err := llm.ParseThinkingEffort(value); err != nil {
				return err
			}
			s.ThinkingEffort = value
			return nil
		},
		show: func(env settingContext, s *Settings) string {
			display, err := thinkingEffortDisplay(env, s)
			switch {
			case err != nil:
				return s.ThinkingEffort + " (" + metadataDisplayText(err.Error(), false) + ")"
			case display == "":
				return s.ThinkingEffort
			}
			return metadataDisplayText(display, false)
		},
		validate: validateThinkingEffort,
		// A raw token budget is also accepted; "auto" is deliberately not
		// offered. The completion narrows to the words the session's model
		// accepts.
		setWords: llm.ThinkingEffortWords(),
		setWordsFor: func(env settingContext, s *Settings) []string {
			if s == nil {
				s = &Settings{}
			}
			return llm.ThinkingEffortWordsFor(s.Model, cachedCapabilities(env, s))
		},
		fromCmd:  func(s *Settings, cmd *cli.Command) { s.ThinkingEffort = cmd.String("effort") },
		fromMeta: func(s *Settings, md *sessions.Metadata) { s.ThinkingEffort = md.ThinkingEffort },
		toMeta:   func(s *Settings, md *sessions.Metadata) { md.ThinkingEffort = s.ThinkingEffort },
	},
	{
		key:           "speed",
		alias:         "fast",
		alternateFlag: "fast",
		parse: func(s *Settings, value string) error {
			tier, err := parseSpeed(value)
			if err != nil {
				return err
			}
			s.ServiceTier = tier
			return nil
		},
		show:        speedDisplay,
		validate:    validateSpeed,
		setWordsFor: speedWordsFor,
		fromCmd: func(s *Settings, cmd *cli.Command) {
			value := cmd.String("speed")
			if cmd.IsSet("fast") {
				value = cmd.String("fast")
			}
			s.ServiceTier, _ = parseSpeed(value) // validated by the flag actions
		},
		fromMeta: func(s *Settings, md *sessions.Metadata) {
			s.ServiceTier = md.ServiceTier
			if s.ServiceTier == "" && md.Fast {
				s.ServiceTier = llm.ServiceTierPriority
			}
		},
		toMeta: func(s *Settings, md *sessions.Metadata) {
			// Keep priority readable by older versions; never write two tiers.
			md.ServiceTier = s.ServiceTier
			md.Fast = s.ServiceTier == llm.ServiceTierPriority
			if md.Fast {
				md.ServiceTier = ""
			}
		},
	},
	{
		key: "tooltimeout",
		parse: func(s *Settings, value string) error {
			d, err := time.ParseDuration(value)
			if err != nil {
				return fmt.Errorf("tooltimeout must be a non-negative duration (e.g. 45s; 0 = no timeout), got %q", value)
			}
			if err := validateToolTimeout(d); err != nil {
				return err
			}
			s.ToolTimeout = d
			return nil
		},
		show: func(_ settingContext, s *Settings) string { return s.ToolTimeout.String() },
		// The agent captures the tool timeout at construction; push the change
		// through so it applies to the next turn, not the next launch.
		postReplSet: func(env settingContext, s *Settings) {
			if env.session != nil && s != nil {
				env.session.setToolTimeout(s.ToolTimeout)
			}
		},
		fromCmd:  func(s *Settings, cmd *cli.Command) { s.ToolTimeout = cmd.Duration("tooltimeout") },
		fromMeta: func(s *Settings, md *sessions.Metadata) { s.ToolTimeout = md.ToolTimeout },
		toMeta:   func(s *Settings, md *sessions.Metadata) { md.ToolTimeout = s.ToolTimeout },
	},
	{
		key: "system",
		show: func(_ settingContext, s *Settings) string {
			if s.SystemPrompt == "" {
				return "(none)"
			}
			return s.SystemPrompt
		},
		fromCmd: func(s *Settings, cmd *cli.Command) { s.SystemPrompt = cmd.String("system") },
		// The -s conversation-reset detection is control flow, not a copy, and
		// stays in conversationOpener.prepare ahead of the table walk.
		fromMeta: func(s *Settings, md *sessions.Metadata) { s.SystemPrompt = md.SystemPrompt },
		toMeta:   func(s *Settings, md *sessions.Metadata) { md.SystemPrompt = s.SystemPrompt },
	},
	{
		key: "skilldir",
		show: func(_ settingContext, s *Settings) string {
			if len(s.SkillDirs) == 0 {
				return "[]"
			}
			return strings.Join(s.SkillDirs, ", ")
		},
		fromCmd: func(s *Settings, cmd *cli.Command) { s.SkillDirs = cmd.StringSlice("skilldir") },
		fromMeta: func(s *Settings, md *sessions.Metadata) {
			s.SkillDirs = append([]string(nil), md.SkillDirs...)
		},
		toMeta: func(s *Settings, md *sessions.Metadata) { md.SkillDirs = s.SkillDirs },
	},
	{
		// maxiterations rides the flag-persistence gates but stays invisible
		// to /set and completions.
		key:      "maxiterations",
		fromCmd:  func(s *Settings, cmd *cli.Command) { s.MaxIterations = cmd.Int("maxiterations") },
		fromMeta: func(s *Settings, md *sessions.Metadata) { s.MaxIterations = md.MaxIterations },
		toMeta:   func(s *Settings, md *sessions.Metadata) { md.MaxIterations = s.MaxIterations },
	},
}

// samplingSetting builds the row for one sampling control: field and meta
// locate its value in Settings and in session metadata. Zero leaves the field
// off the request, so the provider default applies; "default" is accepted as
// a spelling of zero. A session of a control backend accepts no other value.
func samplingSetting[T float64 | int](key string, validate func(float64) error,
	field func(*llm.Sampling) *T, meta func(*sessions.Metadata) *T) settingSpec {
	return settingSpec{
		key: key,
		// A backend's turns cannot carry the control, so only clearing one
		// is accepted there: a value that is saved must be a value in use.
		validate: func(env settingContext, _ *Settings, value string) error {
			if env.session == nil || !env.session.isRemoteSession() {
				return nil
			}
			if f, err := strconv.ParseFloat(value, 64); strings.EqualFold(value, "default") || (err == nil && f == 0) {
				return nil
			}
			return fmt.Errorf("%s is not supported with --backend: the control contract carries no sampling control but temperature", key)
		},
		parse: func(s *Settings, value string) error {
			f := 0.0
			if !strings.EqualFold(value, "default") {
				var err error
				if f, err = strconv.ParseFloat(value, 64); err != nil {
					return fmt.Errorf("%s must be a number (0 or default = provider default), got %q", key, value)
				}
				if err := validate(f); err != nil {
					return err
				}
			}
			*field(&s.Sampling) = T(f)
			return nil
		},
		show: func(_ settingContext, s *Settings) string {
			if v := *field(&s.Sampling); v != 0 {
				return strconv.FormatFloat(float64(v), 'g', -1, 64)
			}
			return "default"
		},
		fromCmd:  func(s *Settings, cmd *cli.Command) { *field(&s.Sampling) = T(cmd.Float64(key)) },
		fromMeta: func(s *Settings, md *sessions.Metadata) { *field(&s.Sampling) = *meta(md) },
		toMeta:   func(s *Settings, md *sessions.Metadata) { *meta(md) = *field(&s.Sampling) },
	}
}

// The REPL key lists are derived from the table so contents and order can
// never drift from it.
var (
	replSettingKeys    = settingKeysWhere(func(s settingSpec) bool { return s.show != nil })
	replSettableKeys   = settingKeysWhere(func(s settingSpec) bool { return s.parse != nil })
	replLaunchOnlyKeys = settingKeysWhere(func(s settingSpec) bool { return s.show != nil && s.parse == nil })
)

func settingKeysWhere(pred func(settingSpec) bool) []string {
	keys := make([]string, 0, len(settingSpecs))
	for _, s := range settingSpecs {
		if pred(s) {
			keys = append(keys, s.key)
		}
	}
	return keys
}

// flagged reports whether a CLI flag named key backs the row.
func (s settingSpec) flagged() bool {
	return s.fromCmd != nil
}

// flagSet reports whether the setting's flag was given on the command line,
// so its value must reach metadata even outside the startup write-back set.
// An explicit zero (--maxcontext 0 = unlimited) counts; an environment or
// configuration-file default does not override a stored session.
func (s settingSpec) flagSet(cmd *cli.Command) bool {
	return s.flagged() && (flagGiven(cmd, s.key) || (s.alternateFlag != "" && flagGiven(cmd, s.alternateFlag)))
}

func settingSpecFor(key string) (settingSpec, bool) {
	for _, s := range settingSpecs {
		if s.key == key || (s.alias != "" && s.alias == key) {
			return s, true
		}
	}
	return settingSpec{}, false
}
