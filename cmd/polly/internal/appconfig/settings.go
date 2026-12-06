package appconfig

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
type SettingSession interface {
	IsRemoteSession() bool
	CurrentBudget(settings *Settings) *turnfmt.BudgetDetails
	CachedModelInfo(target llm.ModelTarget) *llm.ModelInfo
	ModelInfoFor(ctx context.Context, model, modelHost string) (llm.ModelInfo, string, bool)
	MissingAPIKey(model, BaseURL string) (string, bool)
	LoginRequired(model string) bool
	SetCompactionModel(model string)
	SetToolTimeout(d time.Duration)
}

// settingContext carries the launch config and optional live session surface
// for setting rendering, completion, validation, and post-change hooks. Its
// zero value is safe to use when no config or session is attached.
type SettingContext struct {
	Ctx     context.Context
	Config  *Config
	Session SettingSession
}

func (e SettingContext) BaseURL() string {
	if e.Config == nil {
		return ""
	}
	return e.Config.BaseURL
}

func (e SettingContext) OperationContext() context.Context {
	if e.Ctx != nil {
		return e.Ctx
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
type SettingSpec struct {
	// key is the REPL name used by /set, and the CLI flag name on flagged
	// rows. Table order defines the listing order and settable-keys error text.
	Key string

	// alias is a former key that /set still accepts. It is absent
	// from the key lists, so it is never advertised or offered.
	Alias string

	// alternateFlag also overrides this row when explicitly given on the CLI.
	AlternateFlag string

	// parse validates value and writes it onto s; nil marks the key
	// read-only for /set. Error texts appear in transcripts; keep stable.
	Parse func(s *Settings, value string) error

	// show renders the value for /set; nil hides the key from the REPL
	// entirely (maxiterations). Formats are test-pinned; keep stable.
	Show func(env SettingContext, s *Settings) string

	// setWords are value completions offered after "/set <key> "; nil for
	// free-form values. setWordsFor narrows them to the session when a
	// context is at hand, so completion never names a key.
	SetWords    []string
	SetWordsFor func(env SettingContext, s *Settings) []string

	// validate rejects a value the session's model would refuse, before
	// parse stores it. It sees the context parse cannot.
	Validate func(env SettingContext, s *Settings, value string) error

	// postReplSet runs after a successful /set of this key, for settings a
	// live component captures at construction.
	PostReplSet func(env SettingContext, s *Settings)

	// fromCmd reads the flag's parsed value onto s in parseConfig.
	FromCmd func(s *Settings, cmd *cli.Command)

	// fromMeta restores a persisted value onto s (flag not set at launch);
	// toMeta copies the resolved value onto md and is shared by every copy
	// gate.
	FromMeta func(s *Settings, md *sessions.Metadata)
	ToMeta   func(s *Settings, md *sessions.Metadata)
}

// defaultThinkingEffort is the reasoning effort a launch runs at when nothing
// names one: the flag's built-in value, and what the setup form offers with no
// saved line. A model that cannot spend it has its provider clamp or drop it.
const DefaultContextBudget = 256_000

const DefaultThinkingEffort = "high"

// effortFormerKey is what the effort setting and its flag used to be called.
// Declared once so the settings row and the flag alias cannot drift apart.
const EffortFormerKey = "thinking"

// settingSpecs lists editable session preferences first, then launch-only
// preferences, then the REPL-invisible maxiterations. This order drives /set
// output, completions, and the settable-keys error text.
//
// system and skilldir stay launch-time only (parse == nil): the system prompt
// is embedded in session history at creation, and skills are wired during tool
// loading. Derived display and sandbox status belong to /context and /sandbox.
var SettingSpecs = []SettingSpec{
	{
		Key: "model",
		Parse: func(s *Settings, value string) error {
			if value == "" {
				return fmt.Errorf("model requires a provider/model value")
			}
			if err := ValidateModel(value); err != nil {
				return err
			}
			s.Model = value
			s.ModelHost = ""
			if s.AutoMaxContext {
				s.MaxHistoryTokens = DefaultContextBudget
			}
			return nil
		},
		Show:     func(_ SettingContext, s *Settings) string { return s.Model },
		FromCmd:  func(s *Settings, cmd *cli.Command) { s.Model = cmd.String("model") },
		FromMeta: func(s *Settings, md *sessions.Metadata) { s.Model = md.Model },
		ToMeta:   func(s *Settings, md *sessions.Metadata) { md.Model = s.Model },
	},
	{
		Key: "modelhost",
		Parse: func(s *Settings, value string) error {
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
		Show: func(_ SettingContext, s *Settings) string {
			if s.ModelHost == "" {
				return "automatic"
			}
			return s.ModelHost
		},
		FromCmd: func(s *Settings, cmd *cli.Command) {
			s.ModelHost = cmd.String("modelhost")
			if strings.EqualFold(s.ModelHost, "automatic") {
				s.ModelHost = ""
			}
		},
		FromMeta: func(s *Settings, md *sessions.Metadata) { s.ModelHost = md.ModelHost },
		ToMeta:   func(s *Settings, md *sessions.Metadata) { md.ModelHost = s.ModelHost },
	},

	{
		Key: "temp",
		Parse: func(s *Settings, value string) error {
			f, err := strconv.ParseFloat(value, 64)
			if err != nil {
				return fmt.Errorf("temp must be a number, got %q", value)
			}
			if err := ValidateTemperature(f); err != nil {
				return err
			}
			s.Temperature = f
			return nil
		},
		Show: func(_ SettingContext, s *Settings) string {
			return fmt.Sprintf("%.2f", s.Temperature)
		},
		FromCmd:  func(s *Settings, cmd *cli.Command) { s.Temperature = cmd.Float64("temp") },
		FromMeta: func(s *Settings, md *sessions.Metadata) { s.Temperature = md.Temperature },
		ToMeta:   func(s *Settings, md *sessions.Metadata) { md.Temperature = s.Temperature },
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
		Key: "maxtokens",
		Parse: func(s *Settings, value string) error {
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
		Show: func(_ SettingContext, s *Settings) string {
			return fmt.Sprintf("%d", s.MaxTokens)
		},
		FromCmd:  func(s *Settings, cmd *cli.Command) { s.MaxTokens = cmd.Int("maxtokens") },
		FromMeta: func(s *Settings, md *sessions.Metadata) { s.MaxTokens = md.MaxTokens },
		ToMeta:   func(s *Settings, md *sessions.Metadata) { md.MaxTokens = s.MaxTokens },
	},
	{
		Key: "maxcontext",
		Parse: func(s *Settings, value string) error {
			if strings.EqualFold(value, "auto") {
				s.AutoMaxContext = true
				s.MaxHistoryTokens = DefaultContextBudget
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
		Show: func(env SettingContext, s *Settings) string {
			value := fmt.Sprint(s.MaxHistoryTokens)
			if s.AutoMaxContext {
				value = "auto"
			}
			if env.Session != nil {
				if budget := env.Session.CurrentBudget(s); budget != nil && budget.Window > 0 {
					if budget.Input <= 0 {
						return fmt.Sprintf("%s (window %d → unlimited)", value, budget.Window)
					}
					return fmt.Sprintf("%s (window %d → budget %d)", value, budget.Window, budget.Input)
				}
			}
			if s.AutoMaxContext {
				return fmt.Sprintf("auto (window unknown → %d)", s.ContextLimit(0))
			}
			return value
		},
		FromCmd: func(s *Settings, cmd *cli.Command) {
			s.MaxHistoryTokens = cmd.Int("maxcontext")
			s.AutoMaxContext = !cmd.IsSet("maxcontext")
		},
		FromMeta: func(s *Settings, md *sessions.Metadata) {
			s.MaxHistoryTokens = md.MaxHistoryTokens
			s.AutoMaxContext = md.AutoMaxContext
		},
		ToMeta: func(s *Settings, md *sessions.Metadata) {
			md.MaxHistoryTokens = s.MaxHistoryTokens
			md.AutoMaxContext = s.AutoMaxContext
		},
	},
	{
		Key: "compactmodel",
		Parse: func(s *Settings, value string) error {
			if err := ValidateCompactModel(value); err != nil {
				return err
			}
			s.CompactModel = CompactModelValue(value)
			return nil
		},
		Show: func(_ SettingContext, s *Settings) string {
			if s.CompactModel == "" {
				return "auto (the session model)"
			}
			return s.CompactModel
		},
		Validate: ValidateCompactModelAccess,
		// The agent captures the compaction model at construction; push the
		// change through so the next turn compacts with it.
		PostReplSet: func(env SettingContext, s *Settings) {
			if env.Session != nil && s != nil {
				env.Session.SetCompactionModel(s.CompactModel)
			}
		},
		FromCmd:  func(s *Settings, cmd *cli.Command) { s.CompactModel = CompactModelValue(cmd.String("compactmodel")) },
		FromMeta: func(s *Settings, md *sessions.Metadata) { s.CompactModel = md.CompactModel },
		ToMeta:   func(s *Settings, md *sessions.Metadata) { md.CompactModel = s.CompactModel },
	},
	{
		Key:   "effort",
		Alias: EffortFormerKey,
		Parse: func(s *Settings, value string) error {
			if _, err := llm.ParseThinkingEffort(value); err != nil {
				return err
			}
			s.ThinkingEffort = value
			return nil
		},
		Show: func(env SettingContext, s *Settings) string {
			display, err := ThinkingEffortDisplay(env, s)
			switch {
			case err != nil:
				return s.ThinkingEffort + " (" + MetadataDisplayText(err.Error(), false) + ")"
			case display == "":
				return s.ThinkingEffort
			}
			return MetadataDisplayText(display, false)
		},
		Validate: ValidateThinkingEffort,
		// A raw token budget is also accepted; "auto" is deliberately not
		// offered. The completion narrows to the words the session's model
		// accepts.
		SetWords: llm.ThinkingEffortWords(),
		SetWordsFor: func(env SettingContext, s *Settings) []string {
			if s == nil {
				s = &Settings{}
			}
			return llm.ThinkingEffortWordsFor(s.Model, CachedCapabilities(env, s))
		},
		FromCmd:  func(s *Settings, cmd *cli.Command) { s.ThinkingEffort = cmd.String("effort") },
		FromMeta: func(s *Settings, md *sessions.Metadata) { s.ThinkingEffort = md.ThinkingEffort },
		ToMeta:   func(s *Settings, md *sessions.Metadata) { md.ThinkingEffort = s.ThinkingEffort },
	},
	{
		Key:           "speed",
		Alias:         "fast",
		AlternateFlag: "fast",
		Parse: func(s *Settings, value string) error {
			tier, err := ParseSpeed(value)
			if err != nil {
				return err
			}
			s.ServiceTier = tier
			return nil
		},
		Show:        SpeedDisplay,
		Validate:    ValidateSpeed,
		SetWordsFor: SpeedWordsFor,
		FromCmd: func(s *Settings, cmd *cli.Command) {
			value := cmd.String("speed")
			if cmd.IsSet("fast") {
				value = cmd.String("fast")
			}
			s.ServiceTier, _ = ParseSpeed(value) // validated by the flag actions
		},
		FromMeta: func(s *Settings, md *sessions.Metadata) {
			s.ServiceTier = md.ServiceTier
			if s.ServiceTier == "" && md.Fast {
				s.ServiceTier = llm.ServiceTierPriority
			}
		},
		ToMeta: func(s *Settings, md *sessions.Metadata) {
			// Keep priority readable by older versions; never write two tiers.
			md.ServiceTier = s.ServiceTier
			md.Fast = s.ServiceTier == llm.ServiceTierPriority
			if md.Fast {
				md.ServiceTier = ""
			}
		},
	},
	{
		Key: "tooltimeout",
		Parse: func(s *Settings, value string) error {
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
		Show: func(_ SettingContext, s *Settings) string { return s.ToolTimeout.String() },
		// The agent captures the tool timeout at construction; push the change
		// through so it applies to the next turn, not the next launch.
		PostReplSet: func(env SettingContext, s *Settings) {
			if env.Session != nil && s != nil {
				env.Session.SetToolTimeout(s.ToolTimeout)
			}
		},
		FromCmd:  func(s *Settings, cmd *cli.Command) { s.ToolTimeout = cmd.Duration("tooltimeout") },
		FromMeta: func(s *Settings, md *sessions.Metadata) { s.ToolTimeout = md.ToolTimeout },
		ToMeta:   func(s *Settings, md *sessions.Metadata) { md.ToolTimeout = s.ToolTimeout },
	},
	{
		Key: "system",
		Show: func(_ SettingContext, s *Settings) string {
			if s.SystemPrompt == "" {
				return "(none)"
			}
			return s.SystemPrompt
		},
		FromCmd: func(s *Settings, cmd *cli.Command) { s.SystemPrompt = cmd.String("system") },
		// The -s conversation-reset detection is control flow, not a copy, and
		// stays in conversationOpener.prepare ahead of the table walk.
		FromMeta: func(s *Settings, md *sessions.Metadata) { s.SystemPrompt = md.SystemPrompt },
		ToMeta:   func(s *Settings, md *sessions.Metadata) { md.SystemPrompt = s.SystemPrompt },
	},
	{
		Key: "skilldir",
		Show: func(_ SettingContext, s *Settings) string {
			if len(s.SkillDirs) == 0 {
				return "[]"
			}
			return strings.Join(s.SkillDirs, ", ")
		},
		FromCmd: func(s *Settings, cmd *cli.Command) { s.SkillDirs = cmd.StringSlice("skilldir") },
		FromMeta: func(s *Settings, md *sessions.Metadata) {
			s.SkillDirs = append([]string(nil), md.SkillDirs...)
		},
		ToMeta: func(s *Settings, md *sessions.Metadata) { md.SkillDirs = s.SkillDirs },
	},
	{
		// maxiterations rides the flag-persistence gates but stays invisible
		// to /set and completions.
		Key:      "maxiterations",
		FromCmd:  func(s *Settings, cmd *cli.Command) { s.MaxIterations = cmd.Int("maxiterations") },
		FromMeta: func(s *Settings, md *sessions.Metadata) { s.MaxIterations = md.MaxIterations },
		ToMeta:   func(s *Settings, md *sessions.Metadata) { md.MaxIterations = s.MaxIterations },
	},
}

// samplingSetting builds the row for one sampling control: field and meta
// locate its value in Settings and in session metadata. Zero leaves the field
// off the request, so the provider default applies; "default" is accepted as
// a spelling of zero. A session of a control backend accepts no other value.
func samplingSetting[T float64 | int](key string, check func(float64) error,
	field func(*llm.Sampling) *T, meta func(*sessions.Metadata) *T) SettingSpec {
	return SettingSpec{
		Key: key,
		// A backend's turns cannot carry the control, so only clearing one
		// is accepted there: a value that is saved must be a value in use.
		Validate: func(env SettingContext, _ *Settings, value string) error {
			if env.Session == nil || !env.Session.IsRemoteSession() {
				return nil
			}
			if f, err := strconv.ParseFloat(value, 64); strings.EqualFold(value, "default") || (err == nil && f == 0) {
				return nil
			}
			return fmt.Errorf("%s is not supported with --backend: the control contract carries no sampling control but temperature", key)
		},
		Parse: func(s *Settings, value string) error {
			f := 0.0
			if !strings.EqualFold(value, "default") {
				var err error
				if f, err = strconv.ParseFloat(value, 64); err != nil {
					return fmt.Errorf("%s must be a number (0 or default = provider default), got %q", key, value)
				}
				if err := check(f); err != nil {
					return err
				}
			}
			*field(&s.Sampling) = T(f)
			return nil
		},
		Show: func(_ SettingContext, s *Settings) string {
			if v := *field(&s.Sampling); v != 0 {
				return strconv.FormatFloat(float64(v), 'g', -1, 64)
			}
			return "default"
		},
		FromCmd:  func(s *Settings, cmd *cli.Command) { *field(&s.Sampling) = T(cmd.Float64(key)) },
		FromMeta: func(s *Settings, md *sessions.Metadata) { *field(&s.Sampling) = *meta(md) },
		ToMeta:   func(s *Settings, md *sessions.Metadata) { *meta(md) = *field(&s.Sampling) },
	}
}

// The REPL key lists are derived from the table so contents and order can
// never drift from it.
var (
	ReplSettingKeys    = SettingKeysWhere(func(s SettingSpec) bool { return s.Show != nil })
	ReplSettableKeys   = SettingKeysWhere(func(s SettingSpec) bool { return s.Parse != nil })
	ReplLaunchOnlyKeys = SettingKeysWhere(func(s SettingSpec) bool { return s.Show != nil && s.Parse == nil })
)

func SettingKeysWhere(pred func(SettingSpec) bool) []string {
	keys := make([]string, 0, len(SettingSpecs))
	for _, s := range SettingSpecs {
		if pred(s) {
			keys = append(keys, s.Key)
		}
	}
	return keys
}

// flagged reports whether a CLI flag named key backs the row.
func (s SettingSpec) Flagged() bool {
	return s.FromCmd != nil
}

// flagSet reports whether the setting's flag was given on the command line,
// so its value must reach metadata even outside the startup write-back set.
// An explicit zero (--maxcontext 0 = unlimited) counts; an environment or
// configuration-file default does not override a stored session.
func (s SettingSpec) FlagSet(cmd *cli.Command) bool {
	return s.Flagged() && (FlagGiven(cmd, s.Key) || (s.AlternateFlag != "" && FlagGiven(cmd, s.AlternateFlag)))
}

func SettingSpecFor(key string) (SettingSpec, bool) {
	for _, s := range SettingSpecs {
		if s.Key == key || (s.Alias != "" && s.Alias == key) {
			return s, true
		}
	}
	return SettingSpec{}, false
}
