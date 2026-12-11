package appconfig

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/alexschlessinger/pollytool/llm"
	"github.com/alexschlessinger/pollytool/tools"
	"github.com/alexschlessinger/pollytool/tools/sandbox"
	"github.com/urfave/cli/v3"
)

// defaultSandboxPreset is the policy a sandbox gets when something asks for
// one without naming a preset: the working directory is writable, outbound
// network is allowed, and Git works — .git stays writable with only its
// dangerous leaves (config, hooks, routing pointers) pinned read-only.
// Tighten with e.g. --sandbox workspace+net (whole .git read-only) or
// --sandbox base. It is not what a launch gets untold: sandboxing is opt-in,
// and sandboxPolicyGiven says what asks for it.
const DefaultSandboxPreset = sandbox.DefaultPresetSpec

var (
	ValidModelProviders = llm.ModelProviders()
	validEmbedProviders = llm.EmbedProviders()
	// purgeCompanionFlags are the only flags --purge accepts alongside
	// itself, each under every name cmd.LocalFlagNames reports it by: the
	// primary name first, then aliases. The guard checks all of them and the
	// error text advertises the primary ones, so neither can drift.
	purgeCompanionFlags = [][]string{{"quiet"}, {"debug", "d"}}
)

// managementFlag is one of the mutually exclusive context-management flags.
// Given instead of a prompt, it runs and the process exits.
type ManagementFlag struct {
	Name string
	// TakesName marks a string flag naming a context; the rest are booleans.
	TakesName bool
	// Store marks a flag that opens the on-disk session store.
	Store bool
}

// managementFlags lists the flags in dispatch order.
var ManagementFlags = []*ManagementFlag{
	{Name: "reset", TakesName: true, Store: true},
	{Name: "list", Store: true},
	{Name: "listskills"},
	{Name: "delete", TakesName: true, Store: true},
	{Name: "add", Store: true},
	{Name: "purge", Store: true},
	{Name: "create", TakesName: true, Store: true},
	{Name: "show", TakesName: true, Store: true},
	{Name: "export", TakesName: true, Store: true},
	{Name: "login", TakesName: true},
	{Name: "logout", TakesName: true},
}

// parseManagementFlag returns the management flag the command line gives,
// with the context it names, or nil for a conversation.
func parseManagementFlag(cmd *cli.Command) (*ManagementFlag, string) {
	for _, flag := range ManagementFlags {
		if flag.TakesName {
			if name := cmd.String(flag.Name); name != "" {
				return flag, name
			}
		} else if cmd.Bool(flag.Name) {
			return flag, ""
		}
	}
	return nil, ""
}

// NormalizeCommandArgs treats the leading ask command like -p, leaving prompt
// values and arguments to other commands untouched.
func NormalizeCommandArgs(args []string) []string {
	if len(args) > 1 && args[1] == "ask" {
		args = append([]string(nil), args...)
		args[1] = "-p"
	}
	return normalizeOptionalValueFlags(args)
}

func NewRootCommand(action cli.ActionFunc, subcommands ...*cli.Command) *cli.Command {
	tracker := NewFlagTracker()
	flags, mutuallyExclusiveGroups := DefineFlagsWithGroups(tracker)
	return &cli.Command{
		Name:                   "polly",
		Usage:                  "Chat with LLMs using various providers",
		UsageText:              "polly [options]\n   polly ask <prompt> [options]\n   polly bench [options]\n   polly embed [options]",
		Flags:                  flags,
		MutuallyExclusiveFlags: mutuallyExclusiveGroups,
		Metadata:               tracker.Metadata(),
		Action:                 action,
		Commands:               subcommands,
		OnUsageError: func(ctx context.Context, cmd *cli.Command, err error, isSubcommand bool) error {
			// Just return the error without showing usage
			return err
		},
	}
}

// parseConfig extracts configuration from command-line flags. Settings flags
// are read through the spec table; only runtime configuration is hand-listed.
func ParseConfig(cmd *cli.Command) *Config {
	config := &Config{
		FlagTracker:     flagTrackerFrom(cmd),
		Stream:          cmd.Bool("stream"),
		SwarmConcurrent: cmd.Int("swarm-concurrent"), SwarmExecutions: cmd.Int("swarm-executions"), SwarmDirectory: cmd.String("swarm-directory"), SwarmApplyTimeout: cmd.Duration("swarm-apply-timeout"),
		// Runtime configuration
		Timeout:  cmd.Duration("timeout"),
		Deadline: cmd.Duration("deadline"),
		RetryPolicy: &llm.RetryPolicy{
			MaxRetries: cmd.Int("retries"), MaxElapsed: cmd.Duration("retry-budget"),
			InitialDelay: llm.DefaultRetryPolicy().InitialDelay, MaxDelay: llm.DefaultRetryPolicy().MaxDelay,
		},
		BaseURL:       cmd.String("baseurl"),
		Confirm:       cmd.Bool("confirm"),
		NoSandbox:     cmd.Bool("nosandbox"),
		SandboxPreset: cmd.String("sandbox"),
		AgentSandbox:  cmd.String("agent-sandbox"),
		DenyPaths:     cmd.StringSlice("denypath"),
		WritePaths:    cmd.StringSlice("writepath"),
		ReadPaths:     cmd.StringSlice("readpath"),
		AddDirs:       cmd.StringSlice("add-dir"),
		AllowNet:      cmd.Bool("allownet"),

		NoSandboxProfile: cmd.Bool("nosandboxprofile"),

		// Skill configuration
		NoSkills: cmd.Bool("noskills"),

		// Theme configuration
		Theme: cmd.String("theme"),

		Setup: cmd.Bool("setup"),

		// Context operations
		ContextID:      cmd.String("context"),
		UseLastContext: cmd.Bool("last"),

		ShotScript:  cmd.String("shot-script"),
		ShotSize:    cmd.String("shot-size"),
		ShotFixture: cmd.String("shot-fixture"),

		// Input/Output configuration
		Prompt:     cmd.String("prompt"),
		PromptSet:  cmd.IsSet("prompt"),
		Files:      cmd.StringSlice("file"),
		SchemaPath: cmd.String("schema"),
		Metadata:   cmd.Bool("metadata"),
		Quiet:      cmd.Bool("quiet"),
		Debug:      cmd.Bool("debug"),
		Tools:      cmd.StringSlice("tool"),
		Skills:     cmd.StringSlice("skill"),
	}
	// Sandboxing is opt-in: a policy is what asks for one, and a launch
	// nothing asked runs unsandboxed. A policy that names no preset gets the
	// standard one, so a lone --writepath is a grant on top of a sandbox
	// rather than a setting with nothing to apply to.
	if !sandboxPolicyGiven(cmd, config) {
		config.NoSandbox = true
	} else {
		config.SandboxPreset = expandSandboxPreset(config.SandboxPreset)
	}
	config.Management, config.ManagementArg = parseManagementFlag(cmd)
	config.Backend = parseBackendConfig(cmd)
	for _, spec := range SettingSpecs {
		if spec.FromCmd != nil {
			spec.FromCmd(&config.Launch, cmd)
		}
	}

	return config
}

// loadAPIKeys loads API keys from environment variables
func LoadAPIKeys() map[string]string {
	return llm.LoadAPIKeysFromEnv()
}

func DefineFlagsWithGroups(tracker *flagTracker) ([]cli.Flag, []cli.MutuallyExclusiveFlags) {
	if tracker == nil {
		tracker = NewFlagTracker()
	}
	resetFlag := newPromptAndFileFreeStringFlag("reset", "Reset the specified context (clear conversation history, keep settings)")
	purgeFlag := newPurgeFlag()
	createFlag := newCreateFlag()
	showFlag := newPromptAndFileFreeStringFlag("show", "Show configuration for the specified context")
	listFlag := newPromptAndFileFreeBoolFlag("list", "List all available context IDs")
	listSkillsFlag := newPromptAndFileFreeBoolFlag("listskills", "List discovered Agent Skills")
	deleteFlag := newPromptAndFileFreeStringFlag("delete", "Delete the specified context")
	exportFlag := newPromptAndFileFreeStringFlag("export", "Print the specified context and the agents it spawned as a --shot-fixture file (JSON)")
	addFlag := &cli.BoolFlag{
		Name:  "add",
		Usage: "Add stdin content to context without making an API call",
	}
	loginFlag := newLoginFlag()
	logoutFlag := newLogoutFlag()

	flags := slices.Concat(
		ModelConfigFlags(tracker),
		apiConfigFlags(tracker),
		skillConfigFlags(tracker, listSkillsFlag),
		toolConfigFlags(tracker),
		inputConfigFlags(tracker),
		contextManagementFlags(tracker),
		HistoryConfigFlags(tracker),
		approvalConfigFlags(),
		sandboxConfigFlags(tracker),
		outputConfigFlags(tracker),
		ThemeConfigFlags(tracker),
		headlessConfigFlags(tracker),
		loginConfigFlags(),
		backendConfigFlags(tracker),
	)

	return flags, []cli.MutuallyExclusiveFlags{
		{
			Flags: [][]cli.Flag{
				{resetFlag},
				{purgeFlag},
				{createFlag},
				{showFlag},
				{listFlag},
				{deleteFlag},
				{exportFlag},
				{addFlag},
				{loginFlag},
				{logoutFlag},
			},
		},
	}
}

func ModelConfigFlags(tracker *flagTracker) []cli.Flag {
	return []cli.Flag{
		&cli.BoolFlag{Name: "setup", Usage: "Choose and save the default provider, model, key, endpoint, reasoning effort, theme, and sandbox: a form in the TUI, questions in other terminals; with --model, --effort, --theme and --sandbox or --nosandbox all given, saves them and exits"},
		&cli.StringFlag{Name: "modelhost", Usage: "Pin an OpenRouter upstream host (automatic clears)", Sources: tracker.EnvDefault(EnvVarModelHost)},
		&cli.StringFlag{
			Name:      "model",
			Aliases:   []string{"m"},
			Usage:     "Model to use (provider/model format)",
			Value:     "anthropic/claude-opus-5",
			Sources:   tracker.EnvDefault(EnvVarModel),
			Validator: ValidateModel,
		},
		&cli.Float64Flag{
			Name:      "temp",
			Usage:     "Temperature for sampling",
			Value:     1.0,
			Sources:   tracker.EnvDefault("POLLYTOOL_TEMP"),
			Validator: ValidateTemperature,
		},
		samplingFlag(tracker, "topp", "Nucleus sampling top_p, 0-1 (0 = provider default)", validateTopP),
		samplingFlag(tracker, "topk", "Sample from the k likeliest tokens (0 = provider default); llama.cpp, vLLM, Ollama, Anthropic, Gemini, OpenRouter", validateTopK),
		samplingFlag(tracker, "minp", "Min-p sampling floor, 0-1 (0 = provider default); llama.cpp, vLLM, Ollama, OpenRouter", validateMinP),
		samplingFlag(tracker, "presencepenalty", "Presence penalty, -2 to 2 (0 = provider default)", validatePresencePenalty),
		&cli.IntFlag{
			Name:      "maxtokens",
			Usage:     "Maximum tokens to generate, 0 = provider default; requests keep room for this much output, up to a quarter of the context window",
			Value:     32000,
			Sources:   tracker.EnvDefault("POLLYTOOL_MAXTOKENS"),
			Validator: validateMaxTokens,
		},
		&cli.IntFlag{
			Name:    "maxiterations",
			Usage:   "Maximum agent iterations (LLM calls) before stopping",
			Value:   1024,
			Sources: tracker.EnvDefault("POLLYTOOL_MAXITERATIONS"),
		},
		&cli.DurationFlag{
			Name:    "timeout",
			Usage:   "Stream stall timeout: cancel a request after this long with no provider data (0 disables)",
			Value:   30 * time.Minute,
			Sources: tracker.EnvDefault("POLLYTOOL_TIMEOUT"),
		},
		&cli.DurationFlag{
			Name:    "deadline",
			Usage:   "Hard per-request ceiling: cancel a request after this total time even if data is still arriving (0 = no ceiling)",
			Value:   2 * time.Hour,
			Sources: tracker.EnvDefault("POLLYTOOL_DEADLINE"),
		},
		&cli.IntFlag{
			Name: "retries", Usage: "Maximum additional attempts per model call, shared by HTTP and stream recovery (0 disables)",
			Value: llm.DefaultRetryPolicy().MaxRetries, Sources: tracker.EnvDefault("POLLYTOOL_RETRIES"),
			Validator: func(n int) error {
				if n < 0 {
					return fmt.Errorf("retries must be non-negative")
				}
				return nil
			},
		},
		&cli.DurationFlag{
			Name: "retry-budget", Usage: "Recovery window from the first transient model failure; does not cancel a healthy generation",
			Value: llm.DefaultRetryPolicy().MaxElapsed, Sources: tracker.EnvDefault("POLLYTOOL_RETRY_BUDGET"),
			Validator: func(d time.Duration) error {
				if d <= 0 {
					return fmt.Errorf("retry-budget must be positive")
				}
				return nil
			},
		},
		newThinkingFlag(tracker),
		newSpeedFlag(tracker),
		newFastFlag(),
	}
}

func apiConfigFlags(tracker *flagTracker) []cli.Flag {
	return []cli.Flag{
		&cli.StringFlag{
			Name:    "baseurl",
			Usage:   "Base URL for API (for OpenAI-compatible endpoints or Ollama)",
			Value:   "",
			Sources: tracker.EnvDefault(EnvVarBaseURL),
		},
	}
}

func skillConfigFlags(tracker *flagTracker, listSkillsFlag *cli.BoolFlag) []cli.Flag {
	return []cli.Flag{
		&cli.StringSliceFlag{
			Name:    "skilldir",
			Usage:   "Skill directory or directory containing skill folders; replaces project and user discovery (repeatable)",
			Sources: tracker.EnvDefault("POLLYTOOL_SKILLDIR"),
		},
		&cli.StringSliceFlag{
			Name:    "skill",
			Aliases: []string{"S"},
			Usage:   "Skill to load: local directory, git repo URL, or archive URL. Auto-activated on start.",
		},
		&cli.BoolFlag{
			Name:  "noskills",
			Usage: "Disable Agent Skill discovery and runtime skill tools",
		},
		listSkillsFlag,
	}
}

func toolConfigFlags(tracker *flagTracker) []cli.Flag {
	return []cli.Flag{
		&cli.StringSliceFlag{
			Name:    "tool",
			Aliases: []string{"t"},
			Usage:   "Tool selection: native name, restore_artifact, shell script (1 tool), or MCP server (multiple tools). Replaces defaults; can be specified multiple times",
		},
		&cli.DurationFlag{
			Name:      "tooltimeout",
			Usage:     "Timeout for tool execution",
			Value:     5 * time.Minute,
			Sources:   tracker.EnvDefault("POLLYTOOL_TOOLTIMEOUT"),
			Validator: validateToolTimeout,
		},
	}
}

func inputConfigFlags(tracker *flagTracker) []cli.Flag {
	return []cli.Flag{
		&cli.StringFlag{
			Name:    "prompt",
			Aliases: []string{"p", "ask"},
			Usage:   "Initial prompt (piped stdin is attached to it, or is the prompt if none is given; starts REPL when neither is provided)",
		},
		&cli.StringFlag{
			Name:    "system",
			Aliases: []string{"s"},
			Usage:   "Custom persona (replaces coding defaults and AGENTS.md loading; display and recall guidance is added automatically)",
			Sources: tracker.EnvDefault("POLLYTOOL_SYSTEM"),
		},
		&cli.StringSliceFlag{
			Name:    "file",
			Aliases: []string{"f"},
			Usage:   "File, image, or URL to include (can be specified multiple times)",
		},
		&cli.StringFlag{
			Name:  "schema",
			Usage: "Path to JSON schema file for structured output",
		},
	}
}

func contextManagementFlags(tracker *flagTracker) []cli.Flag {
	return []cli.Flag{
		&cli.StringFlag{
			Name:    "context",
			Aliases: []string{"c"},
			Usage:   "Context name for conversation continuity",
			Sources: tracker.EnvDefault("POLLYTOOL_CONTEXT"),
		},
		&cli.BoolFlag{
			Name:    "last",
			Aliases: []string{"L"},
			Usage:   "Use the last active context",
		},
		&cli.BoolFlag{
			Name:  "flat",
			Usage: "With --list, print one line per context instead of nesting agents under the context that spawned them",
		},
		&cli.BoolFlag{
			Name:  "artifacts",
			Usage: "With --export, embed the artifacts (attached images, stored tool output) the transcripts reference",
		},
	}
}

func HistoryConfigFlags(tracker *flagTracker) []cli.Flag {
	return []cli.Flag{
		&cli.IntFlag{
			Name:        "maxcontext",
			Usage:       "Context budget the conversation is compacted to stay within (default: the detected window less the room kept for the reply; 256000 when unknown); explicit limits are still held to the window, 0 = compact only when the provider rejects a request",
			Value:       DefaultContextBudget,
			DefaultText: "detected model context",
			Validator:   validateMaxContext,
		},
		&cli.StringFlag{
			Name:      "compactmodel",
			Usage:     "Model that summarizes the conversation when it outgrows the context limit (provider/model; auto = the session model)",
			Sources:   tracker.EnvDefault("POLLYTOOL_COMPACTMODEL"),
			Validator: validateCompactModel,
		},
	}
}

func approvalConfigFlags() []cli.Flag {
	return []cli.Flag{
		&cli.BoolFlag{
			Name:        "confirm",
			Usage:       "Require confirmation before each tool call",
			DefaultText: "false",
		},
	}
}

func sandboxConfigFlags(tracker *flagTracker) []cli.Flag {
	return []cli.Flag{
		&cli.StringFlag{
			Name:      "agent-sandbox",
			Usage:     "Sandbox children under this preset even when the parent is unsandboxed; per-agent policies can only tighten it (e.g. workspace+private-home)",
			Sources:   tracker.EnvDefault(envVarAgentSandbox),
			Validator: tools.ValidateAgentSandboxPreset,
		},
		&cli.StringFlag{
			Name:      "sandbox",
			Usage:     "Sandbox tool commands under this preset: base, readonly, workspace, git, net, ssh, sshkeys, rex, private-home — join with + (e.g. " + DefaultSandboxPreset + "); git requires workspace. Unset runs them unsandboxed",
			Sources:   tracker.EnvDefault(EnvVarSandbox),
			Validator: validateSandboxPresetSpec,
		},
		&cli.BoolFlag{
			Name:    "nosandbox",
			Usage:   "Run tool commands unsandboxed, as they are without a sandbox policy; refuses to coexist with one",
			Sources: tracker.EnvDefault(EnvVarNoSandbox),
		},
		&cli.StringSliceFlag{
			Name:    "denypath",
			Usage:   "Additional path blocked from sandboxed reads (repeatable, supports ~)",
			Sources: tracker.EnvDefault(envVarDenyPaths),
		},
		&cli.StringSliceFlag{
			Name:    "writepath",
			Usage:   "Additional path sandboxed tools may write to (repeatable, supports ~)",
			Sources: tracker.EnvDefault(envVarWritePaths),
		},
		&cli.StringSliceFlag{
			Name:    "readpath",
			Usage:   "Additional path sandboxed tools may read inside the private home directory (repeatable, supports ~)",
			Sources: tracker.EnvDefault(envVarReadPaths),
		},
		&cli.StringSliceFlag{
			// No Sources on purpose: extra read dirs are a per-session
			// surface, never an ambient grant that widens every session.
			Name:  "add-dir",
			Usage: "Extra read-only directory sandboxed tools may read (repeatable; validated; persisted per session and merged on resume)",
		},
		&cli.BoolFlag{
			Name:    "allownet",
			Usage:   "Allow sandboxed tools outbound network access",
			Sources: tracker.EnvDefault(envVarAllowNet),
		},
		&cli.BoolFlag{
			Name:    "nosandboxprofile",
			Usage:   "Leave this workspace's sandbox profile (see /sandbox) out of this launch",
			Sources: tracker.EnvDefault("POLLYTOOL_NOSANDBOXPROFILE"),
		},
	}
}

// validateSandboxPresetSpec validates only the user-facing preset syntax.
// Building a workspace policy resolves and scans the filesystem, which belongs
// at sandbox startup rather than flag parsing: management commands, embed, and
// --nosandbox do not construct a sandbox at all.
// expandSandboxPreset spells a spec out into the presets it names, so one
// canonical form reaches the policy, the posture and the saved configuration.
// "default" and a spec that names nothing at all are input spellings of the
// standard preset, never what a launch reports it runs under.
func expandSandboxPreset(spec string) string {
	if strings.TrimSpace(spec) == "" {
		return DefaultSandboxPreset
	}
	parts := strings.Split(spec, "+")
	for i, part := range parts {
		if strings.TrimSpace(part) == "default" {
			parts[i] = DefaultSandboxPreset
		}
	}
	return strings.Join(parts, "+")
}

func validateSandboxPresetSpec(spec string) error {
	if strings.TrimSpace(spec) == "" {
		return nil
	}
	var workspaceSelected, gitSelected bool
	for _, part := range strings.Split(spec, "+") {
		name := strings.TrimSpace(part)
		if !slices.Contains(sandbox.PresetNames, name) {
			return fmt.Errorf("unknown sandbox preset %q (valid: %s, joined with +)",
				name, strings.Join(sandbox.PresetNames, ", "))
		}
		// "default" selects both, so it pairs git with a workspace the way
		// its expansion does.
		workspaceSelected = workspaceSelected || name == "workspace" || name == "default"
		gitSelected = gitSelected || name == "git"
	}
	// Pure spec-level pairing check, mirrored from sandbox.ParsePreset so the
	// mistake surfaces at flag parsing instead of sandbox startup.
	if gitSelected && !workspaceSelected {
		return fmt.Errorf("sandbox preset %q requires %q (e.g. workspace+git): it selects how workspace Git metadata is protected", "git", "workspace")
	}
	return nil
}

// sandboxPolicyFlags are the flags that carry a sandbox policy: what asks a
// launch for a sandbox, and what an explicit --nosandbox refuses to coexist
// with. --add-dir is not one: it widens a sandbox rather than asking for one.
var sandboxPolicyFlags = []string{"sandbox", "denypath", "writepath", "readpath", "allownet"}

// sandboxPolicyGiven reports whether anything asked this launch for a
// sandbox: a preset, a path grant or a network grant, from a flag, the
// environment or the configuration file. Sandboxing is opt-in, so a launch
// nothing asked runs its tool commands unsandboxed. --sandbox counts even
// when it names no preset (--sandbox=, POLLYTOOL_SANDBOX=): an empty value
// asks for a sandbox the way a lone grant does, and gets the standard preset
// rather than silently running without one.
func sandboxPolicyGiven(cmd *cli.Command, config *Config) bool {
	return cmd.IsSet("sandbox") || config.SandboxPreset != "" || config.AllowNet ||
		len(config.DenyPaths) > 0 || len(config.WritePaths) > 0 || len(config.ReadPaths) > 0
}

// noSandboxExported reports whether the environment turns the sandbox off.
// Only the environment counts: a configuration file's line is one the setup
// form writes over, while an exported variable outlives the save and would
// meet a saved policy at the next launch, which refuses the pair.
func noSandboxExported() bool {
	value, ok := os.LookupEnv(EnvVarNoSandbox)
	if !ok {
		return false
	}
	off, err := strconv.ParseBool(strings.TrimSpace(value))
	return err == nil && off
}

func ValidateSandboxFlagCombination(cmd *cli.Command, config *Config) error {
	if config == nil || !config.NoSandbox {
		return nil
	}

	// A policy from the environment conflicts too: sandboxing fails closed,
	// so an ambient policy and an explicit --nosandbox must not coexist.
	var conflicts []string
	for _, flag := range sandboxPolicyFlags {
		if cmd.IsSet(flag) {
			conflicts = append(conflicts, "--"+flag)
		}
	}
	if len(conflicts) == 0 {
		return nil
	}
	return fmt.Errorf("--nosandbox cannot be enabled with %s; pass --nosandbox=false to re-enable sandboxing or remove the sandbox policy flags",
		strings.Join(conflicts, ", "))
}

// headlessConfigFlags are the off-screen shot run's own flags: they describe
// how a frame is captured, never what goes into a session, so they have no
// settingSpecs row and no session record.
func headlessConfigFlags(tracker *flagTracker) []cli.Flag {
	return []cli.Flag{
		&cli.StringFlag{
			Name:    "shot-script",
			Usage:   "Run the TUI off-screen, playing this script of typed input, keys and captures (\"-\" reads stdin)",
			Sources: tracker.EnvDefault("POLLYTOOL_SHOT_SCRIPT"),
		},
		&cli.StringFlag{
			Name:    "shot-size",
			Value:   "120x40",
			Usage:   "Virtual terminal size a --shot-script run paints at, as WxH",
			Sources: tracker.EnvDefault("POLLYTOOL_SHOT_SIZE"),
		},
		&cli.StringFlag{
			Name:    "shot-fixture",
			Usage:   "Seed sessions and play scripted model turns from this fixture file during a --shot-script run",
			Sources: tracker.EnvDefault("POLLYTOOL_SHOT_FIXTURE"),
		},
	}
}

func outputConfigFlags(tracker *flagTracker) []cli.Flag {
	return []cli.Flag{
		&cli.BoolFlag{Name: "stream", Usage: "Stream one-shot assistant text immediately (default: emit the settled answer)", Sources: tracker.EnvDefault("POLLYTOOL_STREAM")},
		&cli.IntFlag{Name: "swarm-concurrent", Value: 32, Usage: "Maximum concurrent child executions", Sources: tracker.EnvDefault("POLLYTOOL_SWARM_CONCURRENT")},
		&cli.IntFlag{Name: "swarm-executions", Value: 256, Usage: "Total logical child executions per swarm run", Sources: tracker.EnvDefault("POLLYTOOL_SWARM_EXECUTIONS")},
		&cli.DurationFlag{Name: "swarm-apply-timeout", Value: 2 * time.Minute, Usage: "Timeout for a started integration write; outcome recording is separately bounded", Sources: tracker.EnvDefault("POLLYTOOL_SWARM_APPLY_TIMEOUT")},
		&cli.StringFlag{Name: "swarm-directory", Usage: "Runtime-owned worktree directory Outside the source checkout", Sources: tracker.EnvDefault("POLLYTOOL_SWARM_DIRECTORY")},
		&cli.BoolFlag{
			Name:  "quiet",
			Usage: "Suppress status, tool display, and sandbox notice output",
		},
		&cli.BoolFlag{
			Name:    "debug",
			Aliases: []string{"d"},
			Usage:   "Enable debug logging",
		},
		&cli.BoolFlag{
			Name:  "metadata",
			Usage: "Emit a JSON run-outcome metadata object to stderr",
		},
	}
}

func newThinkingFlag(tracker *flagTracker) *cli.StringFlag {
	return &cli.StringFlag{
		Name: "effort",
		// --thinking was this flag's name; it still parses, and the help
		// text lists it alongside --effort.
		Aliases: []string{effortFormerKey},
		Usage:   "Reasoning effort: " + llm.ThinkingEffortForms(),
		Value:   DefaultThinkingEffort,
		Sources: tracker.EnvDefault(EnvVarEffort, EnvVarThinking),
		Validator: func(v string) error {
			_, err := llm.ParseThinkingEffort(v)
			return err
		},
	}
}

func newSpeedFlag(tracker *flagTracker) *cli.StringFlag {
	return &cli.StringFlag{
		Name:    "speed",
		Usage:   "Processing speed: `default|fast|ultrafast` (paid tiers depend on the model)",
		Value:   "default",
		Sources: tracker.EnvDefault("POLLYTOOL_SPEED", "POLLYTOOL_FAST"),
		Action: func(_ context.Context, cmd *cli.Command, value string) error {
			// An explicit legacy flag overrides defaults too. Let its action
			// validate the selected value and reject two explicit flags.
			if cmd.IsSet("fast") || (value == "" && !FlagGiven(cmd, "speed")) {
				return nil
			}
			_, err := ParseSpeed(value)
			return err
		},
	}
}

// fastFlag accepts a tier after '=', but a bare --fast means true and must
// leave the next argument alone (it may be the user's prompt).
type fastFlag struct{ *cli.StringFlag }

func (*fastFlag) IsBoolFlag() bool { return true }
func (*fastFlag) TakesValue() bool { return false } // no separate argument
func (f *fastFlag) String() string { return cli.FlagStringer(f) }

func newFastFlag() *fastFlag {
	return &fastFlag{&cli.StringFlag{
		Name:   "fast",
		Hidden: true,
		Action: func(_ context.Context, cmd *cli.Command, value string) error {
			if FlagGiven(cmd, "speed") {
				return fmt.Errorf("--speed and --fast cannot be used together")
			}
			if value == "" {
				return nil
			}
			_, err := ParseSpeed(value)
			return err
		},
	}}
}

func newPromptAndFileFreeStringFlag(name, usage string) *cli.StringFlag {
	return &cli.StringFlag{
		Name:  name,
		Usage: usage,
		Action: func(ctx context.Context, cmd *cli.Command, v string) error {
			return validateNoPromptOrFiles(cmd, name)
		},
	}
}

func newPromptAndFileFreeBoolFlag(name, usage string) *cli.BoolFlag {
	return &cli.BoolFlag{
		Name:  name,
		Usage: usage,
		Action: func(ctx context.Context, cmd *cli.Command, v bool) error {
			if !v {
				return nil
			}
			return validateNoPromptOrFiles(cmd, name)
		},
	}
}

func newCreateFlag() *cli.StringFlag {
	return &cli.StringFlag{
		Name:  "create",
		Usage: "Create a new context with specified name and configuration",
		Action: func(ctx context.Context, cmd *cli.Command, v string) error {
			if cmd.String("prompt") != "" {
				return fmt.Errorf("--create does not take a prompt (use model/settings flags to configure)")
			}
			return nil
		},
	}
}

func newPurgeFlag() *cli.BoolFlag {
	return &cli.BoolFlag{
		Name:  "purge",
		Usage: "Delete all sessions (requires confirmation)",
		Action: func(ctx context.Context, cmd *cli.Command, v bool) error {
			if !v {
				return nil
			}
			// LocalFlagNames lists every name of every flag set by argument
			// or default source, mutually exclusive groups included; only
			// the ones given on the command line count as companions.
			for _, name := range cmd.LocalFlagNames() {
				if name != "purge" && !purgeCompanionFlag(name) && FlagGiven(cmd, name) {
					return fmt.Errorf("--purge must be used alone (only %s allowed)", purgeCompanionUsage())
				}
			}
			return nil
		},
	}
}

func purgeCompanionFlag(name string) bool {
	for _, names := range purgeCompanionFlags {
		if slices.Contains(names, name) {
			return true
		}
	}
	return false
}

// purgeCompanionUsage renders the companion flags by primary name for the
// --purge error text.
func purgeCompanionUsage() string {
	names := make([]string, len(purgeCompanionFlags))
	for i, flag := range purgeCompanionFlags {
		names[i] = "--" + flag[0]
	}
	if len(names) == 1 {
		return names[0]
	}
	return strings.Join(names[:len(names)-1], ", ") + " or " + names[len(names)-1]
}

func validateNoPromptOrFiles(cmd *cli.Command, flagName string) error {
	if cmd.String("prompt") != "" || len(cmd.StringSlice("file")) > 0 {
		return fmt.Errorf("--%s does not take prompts or files", flagName)
	}
	return nil
}

func ValidateModel(model string) error {
	return validateModelWithProviders(model, ValidModelProviders, "anthropic/claude-opus-5")
}

// validateCompactModel accepts a provider/model, or auto (or nothing) for the
// session model.
func validateCompactModel(model string) error {
	return ValidateModel(compactModelValue(model))
}

// validateCompactModelAccess refuses a compaction model the session cannot
// reach: its provider needs a key or a sign-in it does not have. A summary
// that cannot be made only costs headroom, but it would fail on every turn
// that compacts.
func ValidateCompactModelAccess(env SettingContext, _ *Settings, value string) error {
	model := compactModelValue(value)
	if model == "" || env.Session == nil {
		return nil
	}
	if envVar, missing := env.Session.MissingAPIKey(model, env.BaseURL()); missing {
		return errors.New(MissingKeyNotice(model, envVar))
	}
	if env.Session.LoginRequired(model) {
		return errors.New(MissingLoginNotice(model))
	}
	return nil
}

// compactModelValue is the compaction model a setting names: auto is the
// session model, which the agent takes as empty.
func compactModelValue(model string) string {
	if strings.EqualFold(model, "auto") {
		return ""
	}
	return model
}

func ValidateEmbedModel(model string) error {
	return validateModelWithProviders(model, validEmbedProviders, "openai/text-embedding-3-large")
}

func validateModelWithProviders(model string, providers []string, example string) error {
	if model == "" {
		return nil
	}

	provider, _, found := strings.Cut(model, "/")
	if !found {
		return fmt.Errorf("model must include provider prefix (e.g., %q). Got: %s", example, model)
	}

	provider = strings.ToLower(provider)
	if !slices.Contains(providers, provider) {
		return fmt.Errorf("unknown provider '%s'. Valid providers: %s", provider, strings.Join(providers, ", "))
	}

	return nil
}

// outside reports whether v lies outside [lo, hi]. NaN, which every
// comparison answers false, counts as outside: a range check written as
// v < lo || v > hi would let it through to fail later as unencodable JSON.
func outside(v, lo, hi float64) bool { return !(v >= lo && v <= hi) }

func ValidateTemperature(temp float64) error {
	if outside(temp, 0, 2) {
		return fmt.Errorf("temperature must be between 0.0 and 2.0, got %.1f", temp)
	}
	return nil
}

// samplingFlag declares a sampling control's flag; its environment default is
// POLLYTOOL_<NAME>.
func samplingFlag(tracker *flagTracker, name, usage string, validate func(float64) error) *cli.Float64Flag {
	return &cli.Float64Flag{
		Name:      name,
		Usage:     usage,
		Sources:   tracker.EnvDefault("POLLYTOOL_" + strings.ToUpper(name)),
		Validator: validate,
	}
}

func validateTopP(v float64) error {
	if outside(v, 0, 1) {
		return fmt.Errorf("topp must be between 0 and 1, got %g", v)
	}
	return nil
}

func validateTopK(v float64) error {
	if v < 0 || v != float64(int(v)) {
		return fmt.Errorf("topk must be a non-negative integer, got %g", v)
	}
	return nil
}

func validateMinP(v float64) error {
	if outside(v, 0, 1) {
		return fmt.Errorf("minp must be between 0 and 1, got %g", v)
	}
	return nil
}

func validatePresencePenalty(v float64) error {
	if outside(v, -2, 2) {
		return fmt.Errorf("presencepenalty must be between -2 and 2, got %g", v)
	}
	return nil
}

// validateMaxTokens, validateMaxContext, and validateToolTimeout are shared
// by the CLI flags and /set, so a value one path rejects the other cannot
// smuggle into metadata. Zero is a sentinel on every row: no max_tokens on
// the request, no clamp, no per-tool timeout.
func validateMaxTokens(n int) error {
	if n < 0 {
		return fmt.Errorf("maxtokens must be a non-negative integer (0 = provider default), got %d", n)
	}
	return nil
}

func validateMaxContext(n int) error {
	if n < 0 {
		return fmt.Errorf("maxcontext must be a non-negative integer (0 = unlimited), got %d", n)
	}
	return nil
}

func validateToolTimeout(d time.Duration) error {
	if d < 0 {
		return fmt.Errorf("tooltimeout must be a non-negative duration (e.g. 45s; 0 = no timeout), got %s", d)
	}
	return nil
}
