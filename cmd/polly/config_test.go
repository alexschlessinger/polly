package main

import (
	"context"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/alexschlessinger/pollytool/messages"
	"github.com/urfave/cli/v3"
)

func TestValidateModel(t *testing.T) {
	tests := []struct {
		name    string
		model   string
		wantErr string
	}{
		{name: "empty uses default", model: ""},
		{name: "known provider", model: "openai/gpt-5.4"},
		{name: "qwencloud provider", model: "qwencloud/qwen3.8-max"},
		{name: "missing provider prefix", model: "gpt-5.4", wantErr: "model must include provider prefix"},
		{name: "unknown provider", model: "custom/model", wantErr: "unknown provider 'custom'"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateModel(tt.model)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("validateModel(%q) error = %v", tt.model, err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("validateModel(%q) error = %v, want substring %q", tt.model, err, tt.wantErr)
			}
		})
	}
}

func TestValidateTemperature(t *testing.T) {
	tests := []struct {
		name    string
		temp    float64
		wantErr string
	}{
		{name: "lower bound", temp: 0.0},
		{name: "upper bound", temp: 2.0},
		{name: "below range", temp: -0.1, wantErr: "temperature must be between 0.0 and 2.0"},
		{name: "above range", temp: 2.1, wantErr: "temperature must be between 0.0 and 2.0"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateTemperature(tt.temp)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("validateTemperature(%v) error = %v", tt.temp, err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("validateTemperature(%v) error = %v, want substring %q", tt.temp, err, tt.wantErr)
			}
		})
	}
}

func TestConfigFlagsRejectPromptAndFileOnManagementCommands(t *testing.T) {
	tests := []struct {
		name    string
		args    []string
		wantErr string
	}{
		{
			name:    "reset rejects prompt",
			args:    []string{"--reset", "ctx", "--prompt", "hello"},
			wantErr: "--reset does not take prompts or files",
		},
		{
			name:    "listskills rejects file",
			args:    []string{"--listskills", "--file", "README.md"},
			wantErr: "--listskills does not take prompts or files",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := runConfigValidationCommand(tt.args...)
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("run error = %v, want substring %q", err, tt.wantErr)
			}
		})
	}
}

// The CLI flags enforce the same bounds /set does, so a launch cannot store
// a value the REPL would refuse. Zero stays accepted on every row: it is the
// documented runtime sentinel (no max_tokens, no clamp, no tool timeout).
func TestConfigFlagsShareSetBounds(t *testing.T) {
	rejected := []struct {
		args    []string
		wantErr string
	}{
		{[]string{"--maxtokens=-1"}, "maxtokens must be a non-negative integer"},
		{[]string{"--maxcontext=-1"}, "maxcontext must be a non-negative integer"},
		{[]string{"--tooltimeout=-1s"}, "tooltimeout must be a non-negative duration"},
	}
	for _, tt := range rejected {
		err := runConfigValidationCommand(tt.args...)
		if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
			t.Errorf("run(%v) error = %v, want substring %q", tt.args, err, tt.wantErr)
		}
	}
	for _, args := range [][]string{
		{"--maxtokens", "1"}, {"--maxcontext", "0"}, {"--tooltimeout", "1s"},
		{"--maxtokens", "0"}, {"--tooltimeout", "0s"},
	} {
		if err := runConfigValidationCommand(args...); err != nil {
			t.Errorf("run(%v) error = %v, want the bound accepted", args, err)
		}
	}
}

// The flags read from the environment, and the validator runs on env-sourced
// values before any command, so an exported zero must not break a launch.
func TestConfigFlagsAcceptEnvSourcedZero(t *testing.T) {
	t.Setenv("POLLYTOOL_MAXTOKENS", "0")
	t.Setenv("POLLYTOOL_TOOLTIMEOUT", "0s")
	if err := runConfigValidationCommand(); err != nil {
		t.Fatalf("run with zero env values error = %v, want accepted", err)
	}
}

func TestConfigFlagsRejectPurgeWithOtherFlags(t *testing.T) {
	tests := [][]string{
		{"--purge", "--model", "openai/gpt-5.4"},
		{"--purge", "--confirm"},
		{"--purge", "--meta"},
		{"--purge", "--sandbox", "base"},
		{"--purge", "--nosandbox"},
		{"--purge", "--denypath", "/secrets"},
		{"--purge", "--writepath", "/output"},
		{"--purge", "--allownet"},
		{"--purge", "--maxiterations", "3"},
		{"--purge", "--timeout", "1s"},
		{"--purge", "--last"},
		{"--purge", "-m", "openai/gpt-5.4"},
	}
	for _, args := range tests {
		err := runConfigValidationCommand(args...)
		if err == nil || !strings.Contains(err.Error(), "--purge must be used alone (only --quiet or --debug allowed)") {
			t.Errorf("run(%v) error = %v, want purge validation error", args, err)
		}
	}

	// Companions are accepted under their aliases too.
	for _, args := range [][]string{{"--purge", "--quiet"}, {"--purge", "--debug"}, {"--purge", "-d"}} {
		if err := runConfigValidationCommand(args...); err != nil {
			t.Errorf("run(%v) error = %v, want quiet/debug allowed with purge", args, err)
		}
	}
}

func TestDefineFlagsWithGroupsContextManagementMutex(t *testing.T) {
	_, groups := defineFlagsWithGroups(nil)
	if len(groups) != 1 {
		t.Fatalf("len(groups) = %d, want 1", len(groups))
	}

	got := make([]string, 0, len(groups[0].Flags))
	for _, flagSet := range groups[0].Flags {
		if len(flagSet) != 1 {
			t.Fatalf("len(flagSet) = %d, want 1", len(flagSet))
		}
		got = append(got, flagSet[0].Names()[0])
	}

	want := []string{"reset", "purge", "create", "show", "list", "delete", "export", "add", "login", "logout"}
	if len(got) != len(want) {
		t.Fatalf("len(got) = %d, want %d (%v)", len(got), len(want), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("got[%d] = %q, want %q (full=%v)", i, got[i], want[i], got)
		}
	}
}

func TestAskAliases(t *testing.T) {
	for _, args := range [][]string{
		{"-p", "hello"},
		{"--prompt", "hello"},
		{"--ask", "hello"},
		{"--ask=hello"},
		{"ask", "hello"},
		{"ask", "hello", "--quiet"},
		{"ask", ""},
		{"ask"},
		{"--ask"},
	} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			cmd := getCommand()
			var got *Config
			cmd.Action = func(_ context.Context, c *cli.Command) error {
				got = parseConfig(c)
				return nil
			}
			err := cmd.Run(context.Background(), normalizeCommandArgs(append([]string{"polly"}, args...)))
			if len(args) == 1 && args[0] != "--ask=hello" {
				if err == nil {
					t.Fatal("missing prompt should fail")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			want := "hello"
			if len(args) > 1 && args[1] == "" {
				want = ""
			}
			if got == nil || !got.PromptSet || got.Prompt != want {
				t.Fatalf("config = %+v, want explicit prompt %q", got, want)
			}
			if len(args) == 3 && !got.Quiet {
				t.Fatal("flag following ask prompt was not parsed")
			}
		})
	}
}

func TestParseConfigMeta(t *testing.T) {
	var got bool
	tracker := newFlagTracker()
	cmd := &cli.Command{
		Flags:    func() []cli.Flag { f, _ := defineFlagsWithGroups(tracker); return f }(),
		Metadata: tracker.metadata(),
		Action: func(_ context.Context, c *cli.Command) error {
			got = parseConfig(c).Meta
			return nil
		},
	}
	if err := cmd.Run(context.Background(), []string{"polly", "--meta", "-p", "hi"}); err != nil {
		t.Fatalf("run error = %v", err)
	}
	if !got {
		t.Fatal("Meta = false, want true when --meta is set")
	}
}

func TestParseConfigActivityDetails(t *testing.T) {
	for _, tc := range []struct {
		name, env string
		args      []string
		want      bool
	}{
		{"default", "", nil, false},
		{"flag", "", []string{"--activity-details"}, true},
		{"environment", "true", nil, true},
		{"explicit false", "true", []string{"--activity-details=false"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("POLLYTOOL_ACTIVITY_DETAILS", tc.env)
			var config *Config
			tracker := newFlagTracker()
			cmd := &cli.Command{Flags: outputConfigFlags(tracker), Metadata: tracker.metadata(), Action: func(_ context.Context, c *cli.Command) error { config = parseConfig(c); return nil }}
			if err := cmd.Run(context.Background(), append([]string{"polly"}, tc.args...)); err != nil {
				t.Fatal(err)
			}
			if config.ActivityDetails != tc.want {
				t.Fatalf("details=%v want=%v", config.ActivityDetails, tc.want)
			}
			// The env var may be exported globally; a bare REPL must still
			// start and simply ignore the one-shot trailer.
			mode, err := selectConversationMode(config, false)
			if err != nil || mode != conversationModeREPL || config.ActivityDetails {
				t.Fatalf("mode=%v err=%v details=%v", mode, err, config.ActivityDetails)
			}
		})
	}
}

func TestSandboxPresetFlagDefaultsAndValidation(t *testing.T) {
	var parsed *Config
	tracker := newFlagTracker()
	flags, groups := defineFlagsWithGroups(tracker)
	cmd := &cli.Command{
		Name:                   "polly",
		Flags:                  flags,
		MutuallyExclusiveFlags: groups,
		Metadata:               tracker.metadata(),
		Action: func(ctx context.Context, cmd *cli.Command) error {
			parsed = parseConfig(cmd)
			return nil
		},
	}

	if err := cmd.Run(context.Background(), []string{"polly"}); err != nil {
		t.Fatalf("run error = %v", err)
	}
	// Sandboxing is opt-in: nothing asked for one, so none is configured.
	if parsed.SandboxPreset != "" || !parsed.NoSandbox {
		t.Fatalf("an untold launch configured a sandbox: preset %q nosandbox %v", parsed.SandboxPreset, parsed.NoSandbox)
	}

	// A grant with no preset is a grant on top of the standard policy, not a
	// setting with nothing to apply to.
	if err := cmd.Run(context.Background(), []string{"polly", "--writepath", "/data"}); err != nil {
		t.Fatalf("run error = %v", err)
	}
	if parsed.SandboxPreset != defaultSandboxPreset || parsed.NoSandbox {
		t.Fatalf("a lone grant did not ask for a sandbox: preset %q nosandbox %v", parsed.SandboxPreset, parsed.NoSandbox)
	}

	if err := cmd.Run(context.Background(), []string{"polly", "--sandbox", "readonly", "--writepath", "/data", "--allownet"}); err != nil {
		t.Fatalf("run error = %v", err)
	}
	if parsed.SandboxPreset != "readonly" || parsed.NoSandbox || !parsed.AllowNet || len(parsed.WritePaths) != 1 || parsed.WritePaths[0] != "/data" {
		t.Fatalf("parsed sandbox flags = preset %q, allownet %v, writepaths %v",
			parsed.SandboxPreset, parsed.AllowNet, parsed.WritePaths)
	}

	// --sandbox given an empty value names no preset, like a lone grant: it
	// asks for a sandbox rather than silently running without one.
	if err := cmd.Run(context.Background(), []string{"polly", "--sandbox="}); err != nil {
		t.Fatalf("run error = %v", err)
	}
	if parsed.SandboxPreset != defaultSandboxPreset || parsed.NoSandbox {
		t.Fatalf("an empty preset ran unsandboxed: preset %q nosandbox %v", parsed.SandboxPreset, parsed.NoSandbox)
	}

	// The variable asks for one the same way the flag does, on a command of
	// its own: a flag keeps what an earlier parse put in it.
	t.Setenv(envVarSandbox, "base")
	fromEnv, _ := parseEnvTestConfig(t)
	if fromEnv.SandboxPreset != "base" || fromEnv.NoSandbox {
		t.Fatalf("the environment did not ask for a sandbox: preset %q nosandbox %v", fromEnv.SandboxPreset, fromEnv.NoSandbox)
	}
	os.Unsetenv(envVarSandbox)

	// "default" is an input spelling: it passes validation, pairs git with a
	// workspace, and reaches the policy as the parts it names, so the posture
	// and the saved configuration report what is enforced.
	if err := cmd.Run(context.Background(), []string{"polly", "--sandbox", "default+private-home"}); err != nil {
		t.Fatalf("run error = %v", err)
	}
	if parsed.SandboxPreset != defaultSandboxPreset+"+private-home" || parsed.NoSandbox {
		t.Fatalf("default did not expand: preset %q nosandbox %v", parsed.SandboxPreset, parsed.NoSandbox)
	}

	// A typo'd preset must fail flag validation, not run with another policy.
	if err := runConfigValidationCommand("--sandbox", "workspace+typo"); err == nil || !strings.Contains(err.Error(), "unknown sandbox preset") {
		t.Fatalf("run error = %v, want unknown-preset validation error", err)
	}
}

func TestSandboxPresetFlagValidationDoesNotInspectWorkspace(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home) // Windows os.UserHomeDir
	t.Setenv("POLLYTOOL_SANDBOX", defaultSandboxPreset)
	t.Chdir(home)

	// This command never constructs a sandbox. Supplying the documented default
	// through the environment must not turn flag validation into a workspace
	// scan (which rejects a home-directory cwd).
	if err := runConfigValidationCommand("--list"); err != nil {
		t.Fatalf("run error = %v, want syntax-only preset validation", err)
	}

	// Subcommands inherit root flag parsing but do not use the chat sandbox.
	// Reaching embed's own input validation proves the preset validator did not
	// inspect (and reject) the home-directory workspace first.
	err := getCommand().Run(context.Background(), []string{"polly", "embed"})
	if err == nil || !strings.Contains(err.Error(), "no input provided") {
		t.Fatalf("polly embed error = %v, want embed input validation after syntax-only root parsing", err)
	}
}

func TestSandboxFlagsConflictWithEffectiveNoSandbox(t *testing.T) {
	for _, tt := range []struct {
		args         []string
		wantConflict bool
	}{
		{args: []string{"--sandbox", "readonly"}, wantConflict: true},
		{args: []string{"--denypath", "/secrets"}, wantConflict: true},
		{args: []string{"--writepath", "/output"}, wantConflict: true},
		{args: []string{"--readpath", "/docs"}, wantConflict: true},
		{args: []string{"--allownet"}, wantConflict: true},
		// --add-dir deliberately does not conflict with --nosandbox:
		// platforms without a sandbox backend can only run --nosandbox, and
		// the extra dirs must still persist and reach model context there.
		{args: []string{"--add-dir", "/docs"}},
	} {
		t.Run(strings.Join(tt.args, "_"), func(t *testing.T) {
			t.Setenv("POLLYTOOL_NOSANDBOX", "true")
			err := runConfigValidationCommand(tt.args...)
			if tt.wantConflict {
				if err == nil || !strings.Contains(err.Error(), "--nosandbox cannot be enabled with") {
					t.Errorf("run(%v) error = %v, want nosandbox conflict", tt.args, err)
				}
				return
			}
			if err != nil {
				t.Errorf("run(%v) error = %v, want no nosandbox conflict", tt.args, err)
			}
		})
	}
}

func TestSandboxFlagsFromEnvConflictWithCLINoSandbox(t *testing.T) {
	for _, tc := range []struct {
		name  string
		env   string
		value string
		// wantConflict is false for --add-dir: it is deliberately allowed
		// with --nosandbox, and POLLYTOOL_ADDDIRS is not a source at all
		// (extra dirs are per-session, never an ambient grant).
		wantConflict bool
	}{
		{name: "sandbox", env: "POLLYTOOL_SANDBOX", value: "readonly", wantConflict: true},
		{name: "denypath", env: "POLLYTOOL_DENYPATHS", value: "/secrets", wantConflict: true},
		{name: "writepath", env: "POLLYTOOL_WRITEPATHS", value: "/output", wantConflict: true},
		{name: "readpath", env: "POLLYTOOL_READPATHS", value: "/docs", wantConflict: true},
		{name: "allownet", env: "POLLYTOOL_ALLOWNET", value: "true", wantConflict: true},
		{name: "add-dir", env: "POLLYTOOL_ADDDIRS", value: "/docs"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(tc.env, tc.value)
			err := runConfigValidationCommand("--nosandbox")
			if tc.wantConflict {
				if err == nil || !strings.Contains(err.Error(), "--"+tc.name) {
					t.Fatalf("run error = %v, want env-sourced --%s conflict", err, tc.name)
				}
				return
			}
			if err != nil {
				t.Fatalf("run error = %v, want --%s to coexist with --nosandbox", err, tc.name)
			}
		})
	}
}

func TestNoSandboxDoesNotConflictWithDefaultPreset(t *testing.T) {
	if err := runConfigValidationCommand("--nosandbox"); err != nil {
		t.Fatalf("run error = %v, default --sandbox value must not count as explicitly set", err)
	}
}

func TestSandboxFlagsAllowExplicitNoSandboxFalse(t *testing.T) {
	t.Setenv("POLLYTOOL_NOSANDBOX", "true")
	if err := runConfigValidationCommand("--nosandbox=false", "--sandbox", "readonly", "--denypath", "/secrets"); err != nil {
		t.Fatalf("run error = %v, want explicit --nosandbox=false to restore sandboxing", err)
	}
}

func TestManagementCommandIgnoresAmbientNoSandboxPolicyConflict(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home) // Windows os.UserHomeDir
	t.Setenv("POLLYTOOL_NOSANDBOX", "true")
	t.Setenv("POLLYTOOL_SANDBOX", "readonly")

	if err := getCommand().Run(context.Background(), []string{"polly", "--list"}); err != nil {
		t.Fatalf("polly --list error = %v, management command must not validate unused sandbox policy", err)
	}
}

// --add-dir is repeatable and has deliberately no POLLYTOOL_* environment
// source: extra read dirs are per-session, never an ambient grant that
// widens every session.
func TestParseConfigCollectsRepeatedAddDirFlags(t *testing.T) {
	t.Setenv("POLLYTOOL_ADDDIRS", "/from-env")
	config, _ := parseEnvTestConfig(t, "--add-dir", "/opt", "--add-dir", "/usr/local")
	if !slices.Equal(config.AddDirs, []string{"/opt", "/usr/local"}) {
		t.Fatalf("config.AddDirs = %v, want both repeated flags", config.AddDirs)
	}
	config, _ = parseEnvTestConfig(t)
	if len(config.AddDirs) != 0 {
		t.Fatalf("config.AddDirs = %v, want the unread POLLYTOOL_ADDDIRS environment value ignored", config.AddDirs)
	}
}

func runConfigValidationCommand(args ...string) error {
	tracker := newFlagTracker()
	flags, groups := defineFlagsWithGroups(tracker)
	cmd := &cli.Command{
		Name:                   "polly",
		Flags:                  flags,
		MutuallyExclusiveFlags: groups,
		Metadata:               tracker.metadata(),
		Action: func(ctx context.Context, cmd *cli.Command) error {
			return validateSandboxFlagCombination(cmd, parseConfig(cmd))
		},
	}

	return cmd.Run(context.Background(), append([]string{"polly"}, args...))
}

func TestDisplayContractFor(t *testing.T) {
	if got := displayContractFor(outputCapabilities{surface: outputSurfaceManagedTUI}); got != richTerminalDisplayContract {
		t.Fatalf("managed REPL contract = %q, want the TUI contract", got)
	}
	if got := displayContractFor(outputCapabilities{surface: outputSurfaceLineANSI}); got != richTerminalDisplayContract {
		t.Fatalf("ANSI line contract = %q, want the rich contract", got)
	}
	if got := displayContractFor(outputCapabilities{surface: outputSurfaceLineRaw}); got != markdownDisplayContract {
		t.Fatalf("raw line contract = %q, want the Markdown-capable contract", got)
	}
	if strings.Contains(strings.ToLower(markdownDisplayContract), "do not use markdown") {
		t.Fatalf("raw contract still forbids Markdown: %q", markdownDisplayContract)
	}
}

func TestApplyDisplayContract(t *testing.T) {
	system := func(content string) messages.ChatMessage {
		return messages.ChatMessage{Role: messages.MessageRoleSystem, Content: content}
	}
	user := messages.ChatMessage{Role: messages.MessageRoleUser, Content: "hi"}

	// Persona present: the contract is appended to the same system message.
	got := applyDisplayContract([]messages.ChatMessage{system("be a pirate"), user}, richTerminalDisplayContract)
	if len(got) != 2 || got[0].Content != "be a pirate\n\n"+richTerminalDisplayContract {
		t.Fatalf("persona merge = %+v", got)
	}

	// No system message: one is prepended holding only the contract.
	got = applyDisplayContract([]messages.ChatMessage{user}, markdownDisplayContract)
	if len(got) != 2 || got[0].Role != messages.MessageRoleSystem || got[0].Content != markdownDisplayContract || got[1].Content != "hi" {
		t.Fatalf("prepend = %+v", got)
	}

	// Empty contract: untouched.
	in := []messages.ChatMessage{system("be a pirate"), user}
	got = applyDisplayContract(in, "")
	if len(got) != 2 || got[0].Content != "be a pirate" {
		t.Fatalf("empty contract mutated messages: %+v", got)
	}
}

func TestSendTimeContractsAppendContextMechanics(t *testing.T) {
	joined := sendTimeContracts(richTerminalDisplayContract)
	if joined != richTerminalDisplayContract+"\n\n"+contextMechanicsContract {
		t.Fatalf("joined contracts = %q", joined)
	}
	if got := sendTimeContracts(""); got != contextMechanicsContract {
		t.Fatalf("empty display contract composition = %q", got)
	}
}

func TestLoadQwenCloudKey(t *testing.T) {
	t.Setenv("POLLYTOOL_QWENCLOUDKEY", "qwen-fixture")
	if got := loadAPIKeys()["qwencloud"]; got != "qwen-fixture" {
		t.Fatalf("QwenCloud key = %q", got)
	}
}
