package appconfig

import (
	"time"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/turnfmt"
	"github.com/alexschlessinger/pollytool/llm"
)

// Settings are the per-session settings: the values a session stores in its
// metadata, restores when it is opened, and changes through /set. Every open
// session carries its own copy, so a change made in one tab never reaches
// another, and every turn reads the settings of the session it runs on.
type Settings struct {
	ChatGPTAccount string
	// Model configuration
	Model            string
	ModelHost        string
	Temperature      float64
	Sampling         llm.Sampling // top_p, top_k, min_p, presence_penalty; zero = provider default
	MaxTokens        int
	MaxHistoryTokens int  // context limit requests are budgeted and compacted against
	AutoMaxContext   bool // follow detected model capacity; MaxHistoryTokens is then a snapshot
	ThinkingEffort   string
	ServiceTier      string // empty (off), priority, or ultrafast
	CompactModel     string // summarizes the conversation when it outgrows MaxHistoryTokens; empty = Model
	SystemPrompt     string

	// Agent configuration
	ToolTimeout   time.Duration
	MaxIterations int

	// Skill configuration
	SkillDirs []string
}

// clone returns a copy that shares no slices with s.
func (s Settings) Clone() Settings {
	s.SkillDirs = append([]string(nil), s.SkillDirs...)
	return s
}

// agentConfig is the agent run configuration the settings decide: the
// iteration cap and per-tool timeout. Callers add the run-specific fields.

// ContextLimit resolves the configured limit before the room a request keeps
// for its reply: the agent clamps it to the model's window.
func (s *Settings) ContextLimit(window int) int {
	if !s.AutoMaxContext {
		return s.MaxHistoryTokens
	}
	if window > 0 {
		return window
	}
	return DefaultContextBudget
}

// RequestBudget is how a request on a model with caps is sized, as the
// agent clamps it.
func (s *Settings) RequestBudget(caps llm.ModelCapabilities) turnfmt.BudgetDetails {
	window := caps.ContextWindow()
	req := &llm.CompletionRequest{Model: s.Model, MaxTokens: s.MaxTokens, MaxContextTokens: s.ContextLimit(window)}
	if prepared, _, err := llm.PrepareCapabilities(req, caps, false); err == nil {
		req = prepared
	}
	return turnfmt.BudgetDetails{Window: window, Input: req.MaxContextTokens, Response: req.MaxTokens}
}

func (s Settings) AgentConfig() llm.AgentConfig {
	return llm.AgentConfig{MaxIterations: s.MaxIterations, ToolTimeout: s.ToolTimeout, CompactionModel: s.CompactModel}
}

// Config is the process configuration: everything that holds for the whole
// run whichever session is visible. Launch carries the settings resolved from
// flags, environment, and defaults at startup: a new session starts from
// them, and a flag given explicitly overrides the stored value of every
// session this process opens.
type Config struct {
	Stream                           bool
	SwarmConcurrent, SwarmExecutions int
	SwarmDirectory                   string
	SwarmApplyTimeout                time.Duration
	Launch                           Settings
	FlagTracker                      *flagTracker

	// Runtime configuration
	Timeout       time.Duration
	Deadline      time.Duration
	RetryPolicy   *llm.RetryPolicy
	BaseURL       string
	Confirm       bool
	NoSandbox     bool
	SandboxPreset string
	DenyPaths     []string
	WritePaths    []string
	ReadPaths     []string
	// AgentSandbox applies a restrictive sandbox floor to children only.
	AgentSandbox string
	// AddDirs are the extra read-only directories from --add-dir: each is
	// validated at open, merged into the session's persisted
	// ExtraReadDirs (a resume adds to the stored list instead of replacing
	// it), and granted to the sandbox as read-only paths.
	AddDirs  []string
	AllowNet bool
	// NoSandboxProfile leaves the workspace's sandbox profile out of this
	// launch; /sandbox still shows and edits the file.
	NoSandboxProfile bool

	// Skill configuration
	NoSkills bool

	// Theme configuration: the theme this process starts with, naming a
	// builtin preset, a file under ~/.pollytool/themes, or a path. It is
	// process-wide: applying a theme rewrites the global color table every
	// surface resolves through, so it is not a per-session setting and has no
	// settingSpecs row.
	Theme string
	// activeTheme is the selection the startup apply resolved (see theme.go).
	// The managed REPL only receives *Config, so this is how the reload
	// watcher finds the same file to stat.
	ActiveTheme ThemeSelection

	// Setup opens the setup form at TUI start: --setup, or a first run with
	// nothing configured (decided in runConversation).
	Setup bool

	// Context operations
	ContextID      string
	UseLastContext bool // --last
	// Management is the context-management flag given instead of a prompt
	// (nil for a conversation); ManagementArg names its context when the
	// flag takes one.
	Management    *ManagementFlag
	ManagementArg string

	// Input/Output configuration
	Prompt     string
	PromptSet  bool
	Files      []string // Files/images to include
	SchemaPath string   // Path to JSON schema file
	Metadata   bool     // Emit a JSON run-outcome metadata object to stderr
	Quiet      bool
	Debug      bool
	// ShotScript is a headless shot script to play instead of reading a
	// keyboard ("-" is stdin), and ShotSize is the virtual terminal it paints
	// at, as WxH. Both describe the run only, so they stay out of sessions.
	ShotScript string
	ShotSize   string
	// ShotFixture is the fixture a shot run seeds sessions from and plays
	// model turns from.
	ShotFixture string

	// Temporary storage for command line tools (before conversion to ActiveTools)
	Tools []string

	// Skills to load directly (local paths or URLs, auto-activated)
	Skills []string

	// Backend runs turns in a control daemon instead of this process (see
	// backend_config.go); its zero value is the in-process engine.
	Backend BackendConfig
}

// backgroundSnapshot returns an isolated shallow copy of Config with cloned
// Launch settings and slices so background workers never race with event-loop
// mutations (e.g. BaseURL, Launch defaults, or activeTheme).
func (c *Config) BackgroundSnapshot() *Config {
	if c == nil {
		return &Config{}
	}
	cp := *c
	cp.Launch = c.Launch.Clone()
	cp.DenyPaths = append([]string(nil), c.DenyPaths...)
	cp.WritePaths = append([]string(nil), c.WritePaths...)
	cp.ReadPaths = append([]string(nil), c.ReadPaths...)
	cp.AddDirs = append([]string(nil), c.AddDirs...)
	cp.Tools = append([]string(nil), c.Tools...)
	cp.Skills = append([]string(nil), c.Skills...)
	return &cp
}
