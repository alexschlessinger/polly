package tui

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/appconfig"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/commands"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/engine"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/lineui"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/style"
	"github.com/alexschlessinger/pollytool/llm"
	"github.com/alexschlessinger/pollytool/messages"
	"github.com/alexschlessinger/pollytool/schema"
	"github.com/alexschlessinger/pollytool/sessions"
	"github.com/alexschlessinger/pollytool/subagent"
	"github.com/alexschlessinger/pollytool/tools"
	"github.com/alexschlessinger/pollytool/tools/sandbox"
	rw "github.com/mattn/go-runewidth"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type passthroughSandbox struct{}

func (passthroughSandbox) Wrap(cmd *exec.Cmd) error {
	return nil
}

// testManagedCommandUI is a lightweight managedCommandUI stub for unit tests
// that exercise a few managed hooks without constructing a full managedREPL.
type testManagedCommandUI struct {
	onReplyMarkup           func(string)
	onClearTranscript       func() error
	onSettingsApplied       func(bool)
	onLastTurnSummary       func() string
	onSetContextName        func(string)
	onPlanBusy              func() bool
	onOpenContextPopover    func()
	onOpenHelp              func([]string, string)
	onPickCommandInHost     func() bool
	onOpenKeyManager        func()
	onOpenSetupForm         func()
	onStartSwarmMaintenance func(label, success string, run func(context.Context) error) error
}

var _ commands.ManagedCommandUI = (*testManagedCommandUI)(nil)

func (u *testManagedCommandUI) ReplyMarkup(line string) {
	if u.onReplyMarkup != nil {
		u.onReplyMarkup(line)
	}
}
func (u *testManagedCommandUI) ClearTranscript() error {
	if u.onClearTranscript != nil {
		return u.onClearTranscript()
	}
	return nil
}
func (u *testManagedCommandUI) SettingsApplied(resized bool) {
	if u.onSettingsApplied != nil {
		u.onSettingsApplied(resized)
	}
}
func (u *testManagedCommandUI) LastTurnSummary() string {
	if u.onLastTurnSummary != nil {
		return u.onLastTurnSummary()
	}
	return ""
}
func (*testManagedCommandUI) RefreshSandboxPosture()             {}
func (*testManagedCommandUI) OpenSandboxTry(*engine.SandboxTry)  {}
func (*testManagedCommandUI) OpenSandboxTryPicker([]string)      {}
func (*testManagedCommandUI) AttachImage(string) (string, error) { return "", nil }
func (u *testManagedCommandUI) SetContextName(name string) {
	if u.onSetContextName != nil {
		u.onSetContextName(name)
	}
}
func (*testManagedCommandUI) TitleChanged()                                   {}
func (*testManagedCommandUI) RequestScreenshot(string)                        {}
func (*testManagedCommandUI) ThemeCommand(string) []string                    { return nil }
func (*testManagedCommandUI) PlanChanged(*sessions.Plan, []sessions.PlanTodo) {}
func (u *testManagedCommandUI) PlanBusy() bool {
	if u.onPlanBusy != nil {
		return u.onPlanBusy()
	}
	return false
}
func (*testManagedCommandUI) OpenPlanDialog(engine.AskRequest, func(engine.AskAnswer)) {}
func (*testManagedCommandUI) OpenTodoPanel()                                           {}
func (u *testManagedCommandUI) OpenContextPopover() {
	if u.onOpenContextPopover != nil {
		u.onOpenContextPopover()
	}
}
func (u *testManagedCommandUI) OpenHelp(lines []string, title string) {
	if u.onOpenHelp != nil {
		u.onOpenHelp(lines, title)
	}
}
func (u *testManagedCommandUI) PickCommandInHost() bool {
	if u.onPickCommandInHost != nil {
		return u.onPickCommandInHost()
	}
	return false
}
func (*testManagedCommandUI) PickModelInHost() bool { return false }
func (*testManagedCommandUI) EditTitle()            {}
func (u *testManagedCommandUI) OpenKeyManager() {
	if u.onOpenKeyManager != nil {
		u.onOpenKeyManager()
	}
}
func (u *testManagedCommandUI) OpenSetupForm() {
	if u.onOpenSetupForm != nil {
		u.onOpenSetupForm()
	}
}
func (*testManagedCommandUI) StartLogin(appconfig.LoginFlow, string, string, bool) {}
func (*testManagedCommandUI) StartSessionBackgroundWork(string, func(context.Context) ([]string, error)) error {
	return nil
}

func (*testManagedCommandUI) OpenSessionsPicker()                 {}
func (*testManagedCommandUI) OpenLogin(string, bool)              {}
func (*testManagedCommandUI) RequestNewTabLocked()                {}
func (*testManagedCommandUI) RequestCloseTabLocked()              {}
func (*testManagedCommandUI) RequestSpawnLocked(subagent.Request) {}
func (*testManagedCommandUI) ToggleWall()                         {}
func (*testManagedCommandUI) OpenSwarm(string)                    {}
func (u *testManagedCommandUI) StartSwarmMaintenance(label, success string, run func(context.Context) error) error {
	if u.onStartSwarmMaintenance != nil {
		return u.onStartSwarmMaintenance(label, success, run)
	}
	return nil
}

func TestReplCommandRegistryDispatchAliasesAndHelp(t *testing.T) {
	registry := commands.NewReplCommandRegistry()
	ran := false
	registry.Register(commands.ReplCommand{
		Name:    "/one",
		Aliases: []string{"/uno"},
		Usage:   "/one",
		Summary: "run one",
		Run: func(ctx *commands.ReplCommandContext, args []string) commands.ReplCommandResult {
			ran = true
			if len(args) != 2 || args[1] != "arg" {
				t.Fatalf("args = %v, want [/uno arg]", args)
			}
			return commands.ReplCommandResult{}
		},
	})

	handled, quit, err := registry.Dispatch("/uno arg", &commands.ReplCommandContext{Registry: registry})
	if err != nil {
		t.Fatalf("dispatch error = %v", err)
	}
	if !handled || quit || !ran {
		t.Fatalf("handled=%v quit=%v ran=%v, want handled non-quit execution", handled, quit, ran)
	}

	handled, _, err = registry.Dispatch("/missing", &commands.ReplCommandContext{Registry: registry})
	if err != nil {
		t.Fatalf("unknown dispatch error = %v", err)
	}
	if handled {
		t.Fatal("unknown command should not be handled")
	}

	help := strings.Join(registry.HelpLines(), "\n")
	if !strings.Contains(help, "/one, /uno") || !strings.Contains(help, "run one") {
		t.Fatalf("help missing registered command: %q", help)
	}
}

func TestSetCommandGroupsPreferencesByScope(t *testing.T) {
	r := newManagedREPL(&appconfig.Config{}, "ctx", 0, 0)
	r.state = &engine.ConversationState{Settings: appconfig.Settings{
		Model:            "openai/gpt-5.4",
		Temperature:      0.7,
		MaxTokens:        1234,
		MaxHistoryTokens: 5678,
		ThinkingEffort:   "medium",
		SystemPrompt:     "be useful",
		ToolTimeout:      3 * time.Second,
		SkillDirs:        []string{"/tmp/skills"},
	}}

	if handled, quit := r.runCommand("/set model"); !handled || quit {
		t.Fatalf("/set model handled=%v quit=%v", handled, quit)
	}
	if got := strings.Join(transcriptTexts(r.model), "\n"); !strings.Contains(got, "model: openai/gpt-5.4") {
		t.Fatalf("/set model output = %q", got)
	}

	clearTranscriptForTest(r.model)
	if handled, quit := r.runCommand("/set"); !handled || quit {
		t.Fatalf("/set handled=%v quit=%v", handled, quit)
	}
	got := strings.Join(transcriptTexts(r.model), "\n")
	for _, want := range []string{"session preferences (changes saved to this session, not launch defaults):", "launch-only preferences (read-only here; change with launch flags):", "temp: 0.70", "maxtokens: 1234", "tooltimeout: 3s", "skilldir: /tmp/skills"} {
		if !strings.Contains(got, want) {
			t.Fatalf("/set missing %q in %q", want, got)
		}
	}

	if strings.Index(got, "tooltimeout:") > strings.Index(got, "launch-only preferences") || strings.Index(got, "system:") < strings.Index(got, "launch-only preferences") {
		t.Fatalf("editable preferences must precede launch-only preferences: %q", got)
	}
	for _, key := range []string{"system", "skilldir"} {
		clearTranscriptForTest(r.model)
		r.runCommand("/set " + key)
		if got := strings.Join(transcriptTexts(r.model), "\n"); !strings.Contains(got, "launch-only; use --"+key+" at launch") {
			t.Fatalf("/set %s scope missing: %q", key, got)
		}
	}

	clearTranscriptForTest(r.model)
	r.runCommand("/set unknown")
	if got := strings.Join(transcriptTexts(r.model), "\n"); !strings.Contains(got, "unknown key: unknown") {
		t.Fatalf("/set unknown output = %q", got)
	}
}

func TestToolsCommandListNamespaceAndShow(t *testing.T) {
	registry := tools.NewToolRegistry([]tools.Tool{
		&tools.Func{Name: "git__status", Desc: "Show git status", Params: schema.Params{"path": schema.S("Repository path")}, Required: []string{"path"}},
		&tools.Func{Name: "git__diff", Desc: "Show git diff"},
		tools.NewUnsafeBashTool(""),
	})
	r := newManagedREPL(&appconfig.Config{}, "ctx", 0, 0)
	r.state = &engine.ConversationState{ToolRegistry: registry}

	if handled, quit := r.runCommand("/tools list git"); !handled || quit {
		t.Fatalf("/tools list handled=%v quit=%v", handled, quit)
	}
	got := strings.Join(transcriptTexts(r.model), "\n")
	if !strings.Contains(got, "git__status") || !strings.Contains(got, "git__diff") || strings.Contains(got, "bash") {
		t.Fatalf("/tools list git output = %q", got)
	}

	clearTranscriptForTest(r.model)
	if handled, quit := r.runCommand("/tools show git__status"); !handled || quit {
		t.Fatalf("/tools show handled=%v quit=%v", handled, quit)
	}
	got = strings.Join(transcriptTexts(r.model), "\n")
	for _, want := range []string{"name: git__status", "type: native", "source: builtin", "description: Show git status", "required: path"} {
		if !strings.Contains(got, want) {
			t.Fatalf("/tools show missing %q in %q", want, got)
		}
	}

	clearTranscriptForTest(r.model)
	r.runCommand("/tools show missing")
	if got := strings.Join(transcriptTexts(r.model), "\n"); !strings.Contains(got, "tool not found: missing") {
		t.Fatalf("/tools show missing output = %q", got)
	}
}

// stubSandboxRegistry returns a registry whose factory hands out no-op
// sandboxes, with bash loaded (and therefore sandboxed).
func stubSandboxRegistry(t *testing.T) *tools.ToolRegistry {
	t.Helper()
	factory := func(cfg sandbox.Config) (sandbox.Sandbox, error) {
		return probeFailSandbox{}, nil
	}
	registry := tools.NewToolRegistry(nil, tools.WithNativeTools(),
		tools.WithSandboxFactory(factory, sandbox.Config{}),
		tools.WithUnsafeNoSandbox())
	if _, err := registry.LoadToolAuto("bash"); err != nil {
		t.Fatalf("LoadToolAuto(bash) error = %v", err)
	}
	return registry
}

func TestSetCommandSeparatesStatus(t *testing.T) {
	ctx := &commands.ReplCommandContext{Settings: &appconfig.Settings{}}
	for _, key := range []string{"display", "sandbox"} {
		command := "/context text"
		if key == "sandbox" {
			command = "/sandbox"
		}
		for _, suffix := range []string{"", " value"} {
			got := strings.Join(dispatchDefaultCommandForTest(t, "/set "+key+suffix, ctx), "\n")
			if !strings.Contains(got, "use "+command) {
				t.Fatalf("/set %s should direct to status command: %q", key, got)
			}
		}
		if _, _, ok := commands.DefaultReplCommands.Complete("/set "+key, ctx); ok {
			t.Fatalf("/set offers status key %q as a preference", key)
		}
	}
	got := strings.Join(dispatchDefaultCommandForTest(t, "/set", ctx), "\n")
	if strings.Contains(got, "display:") || strings.Contains(got, "sandbox:") {
		t.Fatalf("/set lists status as preferences: %q", got)
	}
}

func TestContextShowsDisplayStatus(t *testing.T) {
	store := testOpenMemoryStore(t, nil)
	session := testAcquireSession(t, store, "display-status")
	ctx := &commands.ReplCommandContext{State: &engine.ConversationState{Session: session, DisplayContract: "terminal markdown"}}
	got := strings.Join(dispatchDefaultCommandForTest(t, "/context", ctx), "\n")
	if !strings.Contains(got, "display: terminal markdown") {
		t.Fatalf("/context missing display status: %q", got)
	}
}

func TestToolsListMarksSandboxed(t *testing.T) {
	registry := stubSandboxRegistry(t)
	registry.Register(&tools.Func{Name: "plain", Desc: "no sandbox support"})
	r := newManagedREPL(&appconfig.Config{}, "ctx", 0, 0)
	r.state = &engine.ConversationState{ToolRegistry: registry}

	if handled, quit := r.runCommand("/tools list"); !handled || quit {
		t.Fatalf("/tools list handled=%v quit=%v", handled, quit)
	}
	got := plainStyledText(strings.Join(transcriptTexts(r.model), "\n"))
	if !strings.Contains(got, "bash [sandboxed: net off, temp writes, env filtered]") {
		t.Fatalf("/tools list missing sandbox details for bash: %q", got)
	}
	if strings.Contains(got, "plain [sandboxed]") {
		t.Fatalf("/tools list wrongly marked plain tool: %q", got)
	}

	clearTranscriptForTest(r.model)
	if handled, quit := r.runCommand("/tools show bash"); !handled || quit {
		t.Fatalf("/tools show handled=%v quit=%v", handled, quit)
	}
	got = strings.Join(transcriptTexts(r.model), "\n")
	for _, want := range []string{
		"sandboxed: true",
		"sandbox: network off; writes limited to temp; env filters credential-like variables",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("/tools show missing %q in %q", want, got)
		}
	}
}

func TestToolsSandboxBadges(t *testing.T) {
	tests := []struct {
		name string
		cfg  sandbox.Config
		want string
	}{
		{
			name: "network allowed",
			cfg:  sandbox.Config{AllowNetwork: true},
			want: "bash [sandboxed: net on, temp writes, env filtered]",
		},
		{
			name: "dns denied",
			cfg:  sandbox.Config{AllowNetwork: true, DenyDNS: true},
			want: "bash [sandboxed: net on, dns off, temp writes, env filtered]",
		},
		{
			name: "read only",
			cfg:  sandbox.Config{DenyWrite: true},
			want: "bash [sandboxed: net off, read-only, env filtered]",
		},
		{
			name: "custom writes",
			cfg:  sandbox.Config{WritablePaths: []string{"/tmp", "/workspace/out"}},
			want: "bash [sandboxed: net off, temp+custom writes, env filtered]",
		},
		{
			name: "env allowlist",
			cfg:  sandbox.Config{AllowEnv: []string{"PATH"}},
			want: "bash [sandboxed: net off, temp writes, env allowlist]",
		},
		{
			name: "env passthrough",
			cfg:  sandbox.Config{PassEnv: []string{"SSH_AUTH_SOCK"}},
			want: "bash [sandboxed: net off, temp writes, env filtered+pass, credentials exposed]",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.name == "custom writes" {
				home, err := os.UserHomeDir()
				if err != nil {
					t.Fatal(err)
				}
				custom, err := os.MkdirTemp(home, ".polly-badge-")
				if err != nil {
					t.Skipf("cannot create a grant under the home directory: %v", err)
				}
				t.Cleanup(func() { _ = os.RemoveAll(custom) })
				tt.cfg.WritablePaths = []string{os.TempDir(), custom}
			}
			factory := func(cfg sandbox.Config) (sandbox.Sandbox, error) {
				return probeFailSandbox{}, nil
			}
			registry := tools.NewToolRegistry(nil, tools.WithNativeTools(), tools.WithSandboxFactory(factory, tt.cfg))
			if _, err := registry.LoadToolAuto("bash"); err != nil {
				t.Fatalf("LoadToolAuto(bash) error = %v", err)
			}
			r := newManagedREPL(&appconfig.Config{}, "ctx", 0, 0)
			r.state = &engine.ConversationState{ToolRegistry: registry}
			if handled, quit := r.runCommand("/tools list"); !handled || quit {
				t.Fatalf("/tools list handled=%v quit=%v", handled, quit)
			}
			if got := plainStyledText(strings.Join(transcriptTexts(r.model), "\n")); !strings.Contains(got, tt.want) {
				t.Fatalf("/tools list missing %q in %q", tt.want, got)
			}
		})
	}
}

func TestSandboxSummariesReportUnixSocketGrants(t *testing.T) {
	info := tools.SandboxInfo{
		Capable: true,
		Active:  true,
		Config:  &sandbox.Config{AllowUnixSockets: []string{"/tmp/agent.sock"}},
	}
	if got := engine.SandboxCompactSummary(info); !strings.Contains(got, "1 unix socket(s)") {
		t.Fatalf("sandboxCompactSummary = %q, want a unix-socket token", got)
	}
	if got := engine.SandboxShowDetail(info); !strings.Contains(got, "Unix sockets: 1 granted") {
		t.Fatalf("sandboxShowDetail = %q, want a unix-socket line", got)
	}
	info.Config = &sandbox.Config{PassEnv: []string{"SSH_AUTH_SOCK"}}
	if got := engine.SandboxShowDetail(info); !strings.Contains(got, "passing: SSH_AUTH_SOCK") {
		t.Fatalf("sandboxShowDetail = %q, want the passed names listed", got)
	}
}

func TestSandboxNoticeReportsMissingSSHAgent(t *testing.T) {
	skipIfWindows(t)
	state := &engine.ConversationState{ToolRegistry: stubSandboxRegistry(t)}
	t.Setenv("SSH_AUTH_SOCK", "/nonexistent/agent.sock")
	got := engine.SandboxNoticeLine(&appconfig.Config{SandboxPreset: "workspace+net+git+ssh"}, state)
	if !strings.Contains(got, "ssh agent unavailable") {
		t.Fatalf("sandboxNoticeLine = %q, want an agent-unavailable hint", got)
	}
	// Without the ssh component the hint must not appear.
	got = engine.SandboxNoticeLine(&appconfig.Config{SandboxPreset: "workspace+net+git"}, state)
	if strings.Contains(got, "agent unavailable") {
		t.Fatalf("sandboxNoticeLine = %q, hint must be scoped to the ssh component", got)
	}

	// A symlinked agent path is live for the sandbox (the grant resolves
	// symlinks), so it must read as live here too.
	dir, err := os.MkdirTemp("", "pagent")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sock := filepath.Join(dir, "agent.sock")
	listener, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatalf("bind test agent socket: %v", err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	alias := filepath.Join(dir, "alias.sock")
	if err := os.Symlink(sock, alias); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SSH_AUTH_SOCK", alias)
	got = engine.SandboxNoticeLine(&appconfig.Config{SandboxPreset: "workspace+net+git+ssh"}, state)
	if strings.Contains(got, "agent unavailable") {
		t.Fatalf("sandboxNoticeLine = %q, symlinked live agent socket must not read as unavailable", got)
	}
}

func TestPreparedDefaultSandboxTempPathsAreNotCustom(t *testing.T) {
	root := t.TempDir()
	realTemp := filepath.Join(root, "real-temp")
	if err := os.Mkdir(realTemp, 0700); err != nil {
		t.Fatalf("create real temp: %v", err)
	}
	tempAlias := filepath.Join(root, "temp-alias")
	if err := os.Symlink(realTemp, tempAlias); err != nil {
		t.Skipf("create temp symlink: %v", err)
	}
	t.Setenv("TMPDIR", tempAlias)

	prepared, err := sandbox.PrepareConfig(sandbox.DefaultConfig())
	if err != nil {
		t.Fatalf("PrepareConfig(DefaultConfig()) error = %v", err)
	}
	if len(prepared.WritablePaths) == 0 {
		t.Fatal("prepared default config has no temp writable path")
	}

	tests := []struct {
		name        string
		allowNet    bool
		wantCompact string
		wantDetail  string
	}{
		{
			name:        "base",
			wantCompact: "net off, temp writes, env filtered",
			wantDetail:  "network off; writes limited to temp; env filters credential-like variables",
		},
		{
			name:        "net",
			allowNet:    true,
			wantCompact: "net on, temp writes, env filtered",
			wantDetail:  "network on; writes limited to temp; env filters credential-like variables",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := prepared
			cfg.AllowNetwork = tt.allowNet
			info := tools.SandboxInfo{Capable: true, Active: true, Config: &cfg}
			if got := engine.SandboxCompactSummary(info); got != tt.wantCompact {
				t.Fatalf("sandboxCompactSummary() = %q, want %q", got, tt.wantCompact)
			}
			if got := engine.SandboxShowDetail(info); got != tt.wantDetail {
				t.Fatalf("sandboxShowDetail() = %q, want %q", got, tt.wantDetail)
			}
		})
	}
}

func TestToolsSandboxOptOutAndFallbackBadges(t *testing.T) {
	skipIfWindows(t)
	dir := t.TempDir()
	script := `#!/bin/bash
if [ "$1" = "--schema" ]; then
	echo '{"title":"unsandboxed_tool","description":"Opts out","type":"object","sandbox":false,"properties":{}}'
elif [ "$1" = "--execute" ]; then
	echo "ok"
fi
`
	scriptPath := filepath.Join(dir, "unsandboxed.sh")
	if err := os.WriteFile(scriptPath, []byte(script), 0755); err != nil {
		t.Fatalf("write script: %v", err)
	}
	factory := func(cfg sandbox.Config) (sandbox.Sandbox, error) {
		return passthroughSandbox{}, nil
	}
	registry := tools.NewToolRegistry(nil, tools.WithNativeTools(),
		tools.WithSandboxFactory(factory, sandbox.Config{}),
		tools.WithUnsafeNoSandbox())
	if _, err := registry.LoadShellTool(scriptPath); err != nil {
		t.Fatalf("LoadShellTool() error = %v", err)
	}
	r := newManagedREPL(&appconfig.Config{}, "ctx", 0, 0)
	r.state = &engine.ConversationState{ToolRegistry: registry}
	if handled, quit := r.runCommand("/tools list"); !handled || quit {
		t.Fatalf("/tools list handled=%v quit=%v", handled, quit)
	}
	got := plainStyledText(strings.Join(transcriptTexts(r.model), "\n"))
	if !strings.Contains(got, "unsandboxed__unsandboxed_tool [not sandboxed: opted out]") {
		t.Fatalf("/tools list missing opt-out badge: %q", got)
	}

	registry = tools.NewToolRegistry([]tools.Tool{tools.NewUnsafeBashTool("").WithSandbox(probeFailSandbox{})})
	r = newManagedREPL(&appconfig.Config{}, "ctx", 0, 0)
	r.state = &engine.ConversationState{ToolRegistry: registry}
	if handled, quit := r.runCommand("/tools list"); !handled || quit {
		t.Fatalf("/tools list handled=%v quit=%v", handled, quit)
	}
	got = plainStyledText(strings.Join(transcriptTexts(r.model), "\n"))
	if !strings.Contains(got, "bash [sandboxed]") || strings.Contains(got, "bash [sandboxed:") {
		t.Fatalf("/tools list should fall back to simple sandbox badge without config: %q", got)
	}
}

func TestSandboxNoticeLine(t *testing.T) {
	if got := engine.SandboxNoticeLine(&appconfig.Config{NoSandbox: true}, nil); got != "Sandbox disabled (no sandbox policy)" {
		t.Fatalf("disabled notice = %q", got)
	}
	if got := engine.SandboxNoticeLine(&appconfig.Config{}, nil); got != "Sandbox unavailable" {
		t.Fatalf("nil-state notice = %q", got)
	}

	registry := stubSandboxRegistry(t)
	state := &engine.ConversationState{ToolRegistry: registry}
	if got := engine.SandboxNoticeLine(&appconfig.Config{SandboxPreset: "workspace+net+git"}, state); got != "" {
		t.Fatalf("healthy active sandbox printed a notice: %q", got)
	}

	// An unsandboxed-but-capable tool is called out by name, with the preset.
	factory := func(cfg sandbox.Config) (sandbox.Sandbox, error) {
		return probeFailSandbox{}, nil
	}
	registry = tools.NewToolRegistry([]tools.Tool{tools.NewUnsafeBashTool("")},
		tools.WithSandboxFactory(factory, sandbox.Config{}))
	state = &engine.ConversationState{ToolRegistry: registry}
	if got := engine.SandboxNoticeLine(&appconfig.Config{SandboxPreset: "workspace+net+git"}, state); got != "Sandbox active · workspace, net, git · 0 tools sandboxed · not sandboxed: bash" {
		t.Fatalf("opt-out notice = %q", got)
	}
}

// The masthead's sandbox row always has something to say, in sentence case,
// with the preset's parts and anything exceptional joined by dots.
func TestSandboxSummaryLine(t *testing.T) {
	if got := engine.CurrentSandboxPosture(&appconfig.Config{NoSandbox: true}, nil).SummaryLine(false); got != "Sandbox disabled (no sandbox policy)" {
		t.Fatalf("disabled summary = %q", got)
	}
	if got := engine.CurrentSandboxPosture(&appconfig.Config{}, nil).SummaryLine(false); got != "Sandbox unavailable" {
		t.Fatalf("unavailable summary = %q", got)
	}
	state := &engine.ConversationState{ToolRegistry: stubSandboxRegistry(t)}
	if got := engine.CurrentSandboxPosture(&appconfig.Config{SandboxPreset: "workspace+net+git"}, state).SummaryLine(false); got != "Sandbox active · workspace, net, git" {
		t.Fatalf("healthy summary = %q", got)
	}
	posture := engine.SandboxPosture{State: engine.SandboxPostureActive, Preset: "workspace+ssh", Unsandboxed: []string{"bash"}, SshAgentUnavailable: true}
	if got := posture.SummaryLine(false); got != "Sandbox active · workspace, ssh · not sandboxed: bash · ssh agent unavailable" {
		t.Fatalf("exceptional summary = %q", got)
	}
	if got := posture.SummaryLine(true); got != "Sandbox active · workspace, ssh · 0 tools sandboxed · not sandboxed: bash · ssh agent unavailable" {
		t.Fatalf("counted summary = %q", got)
	}
}

func TestWriteFallbackSandboxNotice(t *testing.T) {
	var out bytes.Buffer
	lineui.WriteFallbackSandboxNotice(&out, &appconfig.Config{SandboxPreset: "workspace+net+git"}, &engine.ConversationState{ToolRegistry: stubSandboxRegistry(t)})
	if out.Len() != 0 {
		t.Fatalf("active sandbox wrote a startup notice: %q", out.String())
	}
	lineui.WriteFallbackSandboxNotice(&out, &appconfig.Config{NoSandbox: true}, nil)
	if got := out.String(); got != "Sandbox disabled (no sandbox policy)\n" {
		t.Fatalf("fallback sandbox notice = %q", got)
	}

	out.Reset()
	lineui.WriteFallbackSandboxNotice(&out, &appconfig.Config{NoSandbox: true, Quiet: true}, nil)
	if out.Len() != 0 {
		t.Fatalf("quiet fallback wrote sandbox notice: %q", out.String())
	}
}

func TestCompleteSlashSubcommands(t *testing.T) {
	cases := []struct {
		in            string
		wantOK        bool
		wantCompleted string
		wantMatches   []string
	}{
		{"/g", false, "", nil},
		{"/se", true, "/se", []string{"/sessions", "/set", "/setup"}},
		{"/sc", true, "/screenshot", []string{"/screenshot"}},
		{"/set model", true, "/set model", []string{"/set model", "/set modelhost"}},
		{"/tools s", true, "/tools show", []string{"/tools show"}},
		{"/thi", false, "", nil},
		{"/set ef", true, "/set effort", []string{"/set effort"}},
		{"/eff", false, "", nil},
		{"/fas", false, "", nil},
		{"/key", false, "", nil},
		{"/help /eff", false, "", nil},
		{"/effort m", true, "/effort m", []string{"/effort max", "/effort medium", "/effort minimal"}},
		{"/effort high extra", false, "", nil},
		{"/set max", true, "/set max", []string{"/set maxcontext", "/set maxtokens"}},
		// Second arguments complete positionally.
		{"/set effort m", true, "/set effort m", []string{"/set effort max", "/set effort medium", "/set effort minimal"}},
		// The former key still resolves, and completes its values.
		{"/set thinking m", true, "/set thinking m", []string{"/set thinking max", "/set thinking medium", "/set thinking minimal"}},
		{"/help /cl", true, "/help /cl", []string{"/help /clear", "/help /close"}},
		{"/help /cle", true, "/help /clear", []string{"/help /clear"}},
		// Keywords don't leak past their position.
		{"/help me", false, "", nil},
	}
	for _, c := range cases {
		completed, matches, ok := completeSlash(c.in)
		if ok != c.wantOK {
			t.Errorf("completeSlash(%q) ok=%v, want %v", c.in, ok, c.wantOK)
			continue
		}
		if completed != c.wantCompleted {
			t.Errorf("completeSlash(%q) completed=%q, want %q", c.in, completed, c.wantCompleted)
		}
		if strings.Join(matches, ",") != strings.Join(c.wantMatches, ",") {
			t.Errorf("completeSlash(%q) matches=%v, want %v", c.in, matches, c.wantMatches)
		}
	}
}

func TestUnknownCommandNotice(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		// Near misses by edit distance.
		{"/hlep", "unknown command: /hlep — did you mean /help?"},
		{"/quti", "unknown command: /quti — did you mean /quit?"},
		// Unique prefixes.
		{"/con", "unknown command: /con — did you mean /context?"},
		{"/contex", "unknown command: /contex — did you mean /context?"},
		// Only the command token is named, not the arguments.
		{"/hlep me now", "unknown command: /hlep — did you mean /help?"},
		// Ambiguous prefix or nothing close: fall back to /help.
		{"/q", "unknown command: /q — did you mean /quit?"},
		{"/bogus", "unknown command: /bogus (try /help)"},
	}
	for _, c := range cases {
		if got := commands.DefaultReplCommands.UnknownCommandNotice(c.in); got != c.want {
			t.Errorf("unknownCommandNotice(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestDispatchIsCaseInsensitive(t *testing.T) {
	ctx := &commands.ReplCommandContext{}
	var replies []string
	ctx.Reply = func(line string) error {
		replies = append(replies, line)
		return nil
	}
	handled, quit, err := commands.DefaultReplCommands.Dispatch("/HELP", ctx)
	if err != nil || !handled || quit {
		t.Fatalf("dispatch(/HELP) handled=%v quit=%v err=%v", handled, quit, err)
	}
	if len(replies) == 0 || !strings.HasPrefix(replies[0], "  /account") {
		t.Fatalf("dispatch(/HELP) replies = %v", replies)
	}
}

func TestCompleteToolNamesAndNamespaces(t *testing.T) {
	registry := tools.NewToolRegistry([]tools.Tool{
		&tools.Func{Name: "git__status", Desc: "Show git status"},
		&tools.Func{Name: "git__diff", Desc: "Show git diff"},
		tools.NewUnsafeBashTool(""),
	})
	ctx := &commands.ReplCommandContext{State: &engine.ConversationState{ToolRegistry: registry}}

	completed, matches, ok := commands.DefaultReplCommands.Complete("/tools show git__", ctx)
	if !ok || completed != "/tools show git__" {
		t.Fatalf("complete(/tools show git__) = %q %v ok=%v", completed, matches, ok)
	}
	if strings.Join(matches, ",") != "/tools show git__diff,/tools show git__status" {
		t.Fatalf("tool name matches = %v", matches)
	}

	completed, _, ok = commands.DefaultReplCommands.Complete("/tools show git__s", ctx)
	if !ok || completed != "/tools show git__status" {
		t.Fatalf("complete(/tools show git__s) = %q ok=%v", completed, ok)
	}

	completed, _, ok = commands.DefaultReplCommands.Complete("/tools list g", ctx)
	if !ok || completed != "/tools list git" {
		t.Fatalf("complete(/tools list g) = %q ok=%v", completed, ok)
	}

	// Without a registry there is nothing to offer.
	if _, _, ok := commands.DefaultReplCommands.Complete("/tools show git__", &commands.ReplCommandContext{}); ok {
		t.Fatal("tool name completion without a registry should not match")
	}
}

func dispatchDefaultCommandForTest(t *testing.T, line string, ctx *commands.ReplCommandContext) []string {
	t.Helper()
	var replies []string
	ctx.Reply = func(line string) error {
		replies = append(replies, line)
		return nil
	}
	handled, quit, err := commands.DefaultReplCommands.Dispatch(line, ctx)
	if err != nil {
		t.Fatalf("dispatch(%q) error = %v", line, err)
	}
	if !handled || quit {
		t.Fatalf("dispatch(%q) handled=%v quit=%v, want handled non-quit", line, handled, quit)
	}
	return replies
}

func TestEffortCommand(t *testing.T) {
	store := testOpenMemoryStore(t, nil)
	session := testAcquireSession(t, store, "effort-test")
	settings := &appconfig.Settings{Model: "openai/gpt-5.4", ThinkingEffort: "low"}
	applied := 0
	ctx := &commands.ReplCommandContext{
		Settings: settings,
		State:    &engine.ConversationState{Session: session},
		Managed:  &testManagedCommandUI{onSettingsApplied: func(bool) { applied++ }},
	}
	if got := strings.Join(dispatchDefaultCommandForTest(t, "/effort", ctx), "\n"); got != "effort: low" {
		t.Fatalf("current effort: %q", got)
	}
	dispatchDefaultCommandForTest(t, "/effort high", ctx)
	md, err := session.GetMetadata(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if settings.ThinkingEffort != "high" || md.ThinkingEffort != "high" || applied != 1 {
		t.Fatalf("effort not applied and persisted: settings=%+v metadata=%+v applied=%d", settings, md, applied)
	}
	for _, input := range []string{"/effort invalid", "/effort high extra"} {
		dispatchDefaultCommandForTest(t, input, ctx)
		if settings.ThinkingEffort != "high" || applied != 1 {
			t.Fatalf("invalid input changed effort: %s", input)
		}
	}
}

func TestSetCommand(t *testing.T) {
	store := testOpenMemoryStore(t, nil)
	session := testAcquireSession(t, store, "set-test")
	settings := &appconfig.Settings{Model: "anthropic/claude-sonnet-4-6"}
	applied := 0
	ctx := &commands.ReplCommandContext{
		Settings: settings,
		State:    &engine.ConversationState{Session: session},
		Managed:  &testManagedCommandUI{onSettingsApplied: func(bool) { applied++ }},
	}

	replies := dispatchDefaultCommandForTest(t, "/set temp 1.5", ctx)
	if settings.Temperature != 1.5 {
		t.Fatalf("temp = %v, want 1.5", settings.Temperature)
	}
	if got := strings.Join(replies, "\n"); got != "temp: 1.50 (saved to this session)" {
		t.Fatalf("/set temp replies = %q", got)
	}

	dispatchDefaultCommandForTest(t, "/set model openai/gpt-5.4", ctx)
	if settings.Model != "openai/gpt-5.4" {
		t.Fatalf("model = %q, want openai/gpt-5.4", settings.Model)
	}
	dispatchDefaultCommandForTest(t, "/set thinking high", ctx)
	if settings.ThinkingEffort != "high" {
		t.Fatalf("thinking = %q, want high", settings.ThinkingEffort)
	}
	dispatchDefaultCommandForTest(t, "/set tooltimeout 45s", ctx)
	if settings.ToolTimeout != 45*time.Second {
		t.Fatalf("tooltimeout = %v, want 45s", settings.ToolTimeout)
	}
	if applied != 4 {
		t.Fatalf("settingsApplied ran %d times, want 4", applied)
	}

	// Settings persist to session metadata so they survive relaunch.
	md, err := session.GetMetadata(context.Background())
	if err != nil {
		t.Fatalf("GetMetadata() error = %v", err)
	}
	if md == nil || md.Model != "openai/gpt-5.4" || md.Temperature != 1.5 || md.ToolTimeout != 45*time.Second {
		t.Fatalf("metadata not persisted: %+v", md)
	}

	// Invalid input explains the constraint and leaves the settings untouched.
	for _, c := range []struct{ line, wantSub string }{
		{"/set model gpt", "provider prefix"},
		{"/set temp eleven", "must be a number"},
		{"/set temp 9", "between 0.0 and 2.0"},
		{"/set maxtokens zero", "non-negative integer"},
		{"/set maxtokens -1", "non-negative integer"},
		{"/set tooltimeout -1s", "non-negative duration"},
		{"/set thinking sideways", "thinking"},
		{"/set bogus 1", "unknown key"},
		{"/set system terse", "system is launch-only; use --system at launch"},
		{"/set skilldir /tmp/other", "skilldir is launch-only; use --skilldir at launch"},
		{"/set", "session preferences"},
	} {
		replies := dispatchDefaultCommandForTest(t, c.line, ctx)
		if got := strings.Join(replies, "\n"); !strings.Contains(got, c.wantSub) {
			t.Errorf("%s replies = %q, want mention of %q", c.line, got, c.wantSub)
		}
	}
	if settings.Model != "openai/gpt-5.4" || settings.Temperature != 1.5 || settings.ThinkingEffort != "high" {
		t.Fatalf("rejected /set mutated the settings: %+v", *settings)
	}

	// Without a session there are no settings to mutate.
	replies = dispatchDefaultCommandForTest(t, "/set temp 1.0", &commands.ReplCommandContext{})
	if got := strings.Join(replies, "\n"); got != "settings unavailable" {
		t.Fatalf("configless /set replies = %q", got)
	}
}

func TestClearCommandOnlyClearsDisplay(t *testing.T) {
	store := testOpenMemoryStore(t, nil)
	session := testAcquireSession(t, store, "clear-display")
	if err := session.AddMessage(context.Background(), messages.ChatMessage{Role: messages.MessageRoleUser, Content: "keep me"}); err != nil {
		t.Fatalf("AddMessage() error = %v", err)
	}

	cleared := false
	ctx := &commands.ReplCommandContext{
		State: &engine.ConversationState{Session: session},
		Managed: &testManagedCommandUI{
			onClearTranscript: func() error {
				cleared = true
				return nil
			},
		},
	}
	replies := dispatchDefaultCommandForTest(t, "/clear", ctx)
	if !cleared {
		t.Fatal("/clear did not invoke clearTranscript")
	}
	if got := len(testSessionHistory(t, session)); got != 1 {
		t.Fatalf("/clear changed durable history; got %d messages, want 1", got)
	}
	if got := strings.Join(replies, "\n"); got != "display cleared" {
		t.Fatalf("/clear replies = %q, want display cleared", got)
	}

	replies = dispatchDefaultCommandForTest(t, "/clear", &commands.ReplCommandContext{})
	if got := strings.Join(replies, "\n"); got != "display clear unavailable" {
		t.Fatalf("unavailable /clear replies = %q", got)
	}
}

func TestResetCommandRequiresLiteralConfirmation(t *testing.T) {
	resetCalls := 0
	ctx := &commands.ReplCommandContext{
		ResetConversation: func() error {
			resetCalls++
			return nil
		},
	}
	for _, line := range []string{"/reset", "/reset yes", "/reset CONFIRM", "/reset confirm now"} {
		replies := dispatchDefaultCommandForTest(t, line, ctx)
		if resetCalls != 0 {
			t.Fatalf("%q invoked reset without literal confirmation", line)
		}
		if got := strings.Join(replies, "\n"); !strings.Contains(got, "/reset confirm") {
			t.Fatalf("%q reply = %q, want confirmation instruction", line, got)
		}
	}

	replies := dispatchDefaultCommandForTest(t, "/reset confirm", ctx)
	if resetCalls != 1 {
		t.Fatalf("confirmed reset calls = %d, want 1", resetCalls)
	}
	if got := strings.Join(replies, "\n"); got != "conversation reset" {
		t.Fatalf("confirmed reset reply = %q", got)
	}

	replies = dispatchDefaultCommandForTest(t, "/reset confirm", &commands.ReplCommandContext{})
	if got := strings.Join(replies, "\n"); got != "conversation reset unavailable" {
		t.Fatalf("unavailable reset reply = %q", got)
	}
}

func TestLifecycleCommandsAppearInHelp(t *testing.T) {
	help := strings.Join(commands.DefaultReplCommands.HelpLines(), "\n")
	for _, want := range []string{
		"/clear",
		"clear the display (keep conversation history)",
		"/reset",
	} {
		if !strings.Contains(help, want) {
			t.Fatalf("help missing %q in %q", want, help)
		}
	}
	for _, removed := range []string{"/queue", "/retry", "/get", "/skills", "/stats", "/tab", "/parent", "/agents", "commands:", "keys:", "hovered"} {
		if strings.Contains(help, removed) {
			t.Fatalf("help still exposes removed %s command: %q", removed, help)
		}
	}
}

func TestFallbackREPLDispatchesRegistryCommands(t *testing.T) {
	store := testOpenMemoryStore(t, nil)
	session := testAcquireSession(t, store, "fallback")
	testAddMessage(t, session, messages.ChatMessage{Role: messages.MessageRoleUser, Content: "hi"})
	state := &engine.ConversationState{Session: session, ToolRegistry: tools.NewToolRegistry(nil, tools.WithNativeTools()), Settings: appconfig.Settings{Model: "anthropic/claude-sonnet-4-6"}}
	config := &appconfig.Config{}
	var out bytes.Buffer
	reader := bufio.NewReader(strings.NewReader("/set model\n/context\n/reset confirm\n/exit\n"))
	err := lineui.RunREPLLoopWithCommands(context.Background(), reader, &out, commands.NewWriterReplCommandContext(config, state, &out), func(prompt string) error {
		t.Fatalf("runTurn should not be called for command %q", prompt)
		return nil
	})
	if err != nil {
		t.Fatalf("runREPLLoopWithCommands() error = %v", err)
	}
	got := out.String()
	if !strings.Contains(got, "model: anthropic/claude-sonnet-4-6") || !strings.Contains(got, "context: fallback") || !strings.Contains(got, "conversation reset") {
		t.Fatalf("fallback command output = %q", got)
	}
	if history := testSessionHistory(t, session); len(history) != 0 {
		t.Fatalf("fallback /reset confirm did not clear durable history: %#v", history)
	}
}

func TestFallbackREPLReportsUnknownSlashCommand(t *testing.T) {
	var out bytes.Buffer
	reader := bufio.NewReader(strings.NewReader("/bogus\n"))
	err := lineui.RunREPLLoopWithCommands(context.Background(), reader, &out, commands.NewWriterReplCommandContext(nil, nil, &out), func(prompt string) error {
		t.Fatalf("runTurn should not be called for unknown slash command %q", prompt)
		return nil
	})
	if err != nil {
		t.Fatalf("runREPLLoopWithCommands() error = %v", err)
	}
	if got := out.String(); !strings.Contains(got, "unknown command: /bogus") {
		t.Fatalf("unknown slash output = %q", got)
	}
}

func TestFallbackREPLRecoversFromCancelledTurn(t *testing.T) {
	// A per-turn cancellation (context.Canceled from the turn, but parent
	// context still alive) must show an error and keep the loop open, not
	// exit the REPL.
	var out bytes.Buffer
	reader := bufio.NewReader(strings.NewReader("prompt1\nprompt2\n/exit\n"))
	callCount := 0
	err := lineui.RunREPLLoopWithCommands(context.Background(), reader, &out, commands.NewWriterReplCommandContext(nil, nil, &out), func(prompt string) error {
		callCount++
		if callCount == 1 {
			return fmt.Errorf("cancelled")
		}
		return nil
	})
	if err != nil {
		t.Fatalf("runREPLLoopWithCommands() error = %v", err)
	}
	if callCount != 2 {
		t.Fatalf("expected 2 calls to runTurn, got %d", callCount)
	}
	got := out.String()
	if !strings.Contains(got, "Error: cancelled") {
		t.Fatalf("expected 'Error: cancelled' in output, got %q", got)
	}
}

func TestToolsCommandIncludesPrivateAgentBuiltins(t *testing.T) {
	registry := tools.NewToolRegistry(nil, tools.WithNativeTools())
	r := newManagedREPL(&appconfig.Config{}, "ctx", 0, 0)
	r.state = &engine.ConversationState{ToolRegistry: registry, Agent: llm.NewAgent(nil, registry, llm.AgentConfig{})}
	defer r.state.Close()
	r.runCommand("/tools list")
	got := strings.Join(transcriptTexts(r.model), "\n")
	// read_transcript is the agent's private built-in; view_image comes with
	// the registry's native setup and is listed like any configured tool.
	for _, name := range []string{"read_transcript", "view_image"} {
		if !strings.Contains(got, name) {
			t.Errorf("tool list missing %s: %s", name, got)
		}
	}
	if _, ok := registry.Get("read_transcript"); ok {
		t.Error("tool list leaked private read_transcript into configured registry")
	}
	clearTranscriptForTest(r.model)
	r.runCommand("/tools show read_transcript")
	if got := strings.Join(transcriptTexts(r.model), "\n"); !strings.Contains(got, "name: read_transcript") {
		t.Fatalf("private tool inspection failed: %s", got)
	}
}

// Help groups the keys by task and, in the TUI, keeps keys in the text
// color with muted descriptions; the line frontend gets the same rows plain.
func TestHelpGroupsKeysByTask(t *testing.T) {
	plain := strings.Join(commands.DefaultReplCommands.HelpLines(), "\n")
	for _, want := range []string{"\nSend and edit\n", "\nNavigate\n", "\nAgent panel\n", "\nApprove\n", "  Tab", "Home Ctrl-A", "  y  ", "show preferences or save a change to this session"} {
		if !strings.Contains(plain, want) {
			t.Fatalf("help missing %q in %q", want, plain)
		}
	}
	markup := strings.Join(commands.DefaultReplCommands.HelpLinesStyled(true), "\n")
	if !strings.Contains(markup, style.Styled("Send the message", "muted", "")) || !strings.Contains(markup, style.Styled("Send and edit", "", "bold")) {
		t.Fatalf("styled help lacks two-tone rows: %q", markup)
	}
	for _, line := range strings.Split(plain, "\n") {
		if rw.StringWidth(line) > 80 {
			t.Fatalf("help row wider than 80 columns: %q", line)
		}
	}
	if !commands.DefaultReplCommands.BusySafeCommand("/set model") || !commands.DefaultReplCommands.BusySafeCommand("/set") || commands.DefaultReplCommands.BusySafeCommand("/set model x") {
		t.Fatal("/set should show settings mid-turn but queue a change")
	}
}

// addDirRegistry is a registry whose sandbox factory hands out no-op
// sandboxes and whose read policy is observable, so /add-dir's live append
// is asserted through SandboxReadPolicy without spawning anything.
func addDirRegistry(t *testing.T) *tools.ToolRegistry {
	t.Helper()
	factory := func(cfg sandbox.Config) (sandbox.Sandbox, error) {
		return passthroughSandbox{}, nil
	}
	registry := tools.NewToolRegistry(nil, tools.WithNativeTools(), tools.WithSandboxFactory(factory, sandbox.Config{}))
	t.Cleanup(func() { _ = registry.Close() })
	return registry
}

func TestAddDirCommandListsAndAppends(t *testing.T) {
	if !commands.DefaultReplCommands.BusySafeCommand("/add-dir") || commands.DefaultReplCommands.BusySafeCommand("/add-dir /opt") {
		t.Fatal("/add-dir should list mid-turn but queue an add behind an in-flight turn")
	}

	// Without an active session both forms report it.
	r := newManagedREPL(&appconfig.Config{}, "ctx", 0, 0)
	for _, line := range []string{"/add-dir", "/add-dir /opt"} {
		if handled, quit := r.runCommand(line); !handled || quit {
			t.Fatalf("%s handled=%v quit=%v", line, handled, quit)
		}
	}
	if got := strings.Join(transcriptTexts(r.model), "\n"); strings.Count(got, "no active session") != 2 {
		t.Fatalf("/add-dir without a session = %q, want the guard for both forms", got)
	}

	store := testOpenMemoryStore(t, nil)
	session := testAcquireSession(t, store, "ctx")
	r = newManagedREPL(&appconfig.Config{}, "ctx", 0, 0)
	r.state = &engine.ConversationState{Session: session, ToolRegistry: addDirRegistry(t)}
	if _, err := r.state.ToolRegistry.LoadToolAuto("bash"); err != nil {
		t.Fatal(err)
	}

	r.runCommand("/add-dir")
	if got := strings.Join(transcriptTexts(r.model), "\n"); !strings.Contains(got, "no extra read-only dirs") {
		t.Fatalf("/add-dir list output = %q", got)
	}

	if err := engine.UpdateMetadata(context.Background(), session, func(md *sessions.Metadata) {
		md.ExtraReadDirs = []string{"/opt"}
	}); err != nil {
		t.Fatal(err)
	}
	clearTranscriptForTest(r.model)
	r.runCommand("/add-dir")
	if got := strings.Join(transcriptTexts(r.model), "\n"); !strings.Contains(got, "extra read-only dirs: /opt") {
		t.Fatalf("/add-dir list output = %q, want the stored dirs", got)
	}

	// The add form validates, appends to the live registry and the session
	// record, and reports the resulting list; a duplicate stays deduped.
	clearTranscriptForTest(r.model)
	r.runCommand("/add-dir /usr/local")
	r.runCommand("/add-dir /opt")
	got := strings.Join(transcriptTexts(r.model), "\n")
	if !strings.Contains(got, "extra read-only dirs: /opt, /usr/local") {
		t.Fatalf("/add-dir add output = %q, want the merged list", got)
	}
	md, err := session.GetMetadata(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(md.ExtraReadDirs, []string{"/opt", "/usr/local"}) {
		t.Fatalf("session ExtraReadDirs = %v, want the appended dir", md.ExtraReadDirs)
	}
	cfg, active, err := r.state.ToolRegistry.SandboxReadPolicy()
	if err != nil || !active {
		t.Fatalf("SandboxReadPolicy() = %v, %v; want the live policy", cfg, err)
	}
	for _, granted := range []string{"/opt", "/usr/local"} {
		if !slices.Contains(cfg.ReadPaths, granted) {
			t.Fatalf("sandbox ReadPaths = %v, want the extra read dir %q", cfg.ReadPaths, granted)
		}
	}
	// The bash loaded before the adds runs under the widened policy.
	bash, ok := r.state.ToolRegistry.Get("bash")
	if !ok {
		t.Fatal("bash is gone after /add-dir")
	}
	bashCfg := tools.SandboxDetails(bash).Config
	for _, granted := range []string{"/opt", "/usr/local"} {
		if bashCfg == nil || !slices.Contains(bashCfg.ReadPaths, granted) {
			t.Fatalf("bash sandbox config = %+v, want the extra read dir %q", bashCfg, granted)
		}
	}

	// An invalid path is rejected with the validator's message and changes
	// nothing.
	clearTranscriptForTest(r.model)
	r.runCommand("/add-dir /polly-no-such-add-dir")
	if got := strings.Join(transcriptTexts(r.model), "\n"); !strings.Contains(got, "does not exist") {
		t.Fatalf("/add-dir invalid output = %q, want the rejection", got)
	}
	md, err = session.GetMetadata(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(md.ExtraReadDirs, []string{"/opt", "/usr/local"}) {
		t.Fatalf("session ExtraReadDirs = %v, want no change on rejection", md.ExtraReadDirs)
	}
}

func TestStaleServersNoteNamesServersThatKeepTheirSandbox(t *testing.T) {
	for _, tc := range []struct {
		servers []string
		want    string
	}{
		{nil, ""},
		{[]string{"github"}, "MCP server github keeps its earlier sandbox until /tools restart github"},
		{[]string{"fs", "github"}, "MCP servers fs, github keep their earlier sandbox until /tools restart <server>"},
	} {
		if got := commands.StaleServersNote(tc.servers); got != tc.want {
			t.Fatalf("staleServersNote(%v) = %q, want %q", tc.servers, got, tc.want)
		}
	}
}

// testMCPConfig starts an MCP server offering the named tools over HTTP and
// returns a config file naming it srv.
func testMCPConfig(t *testing.T, names ...string) string {
	t.Helper()
	server := mcp.NewServer(&mcp.Implementation{Name: "repl-test", Version: "1"}, nil)
	for _, name := range names {
		server.AddTool(&mcp.Tool{Name: name, InputSchema: map[string]any{"type": "object"}}, func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "reply"}}}, nil
		})
	}
	httpServer := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, nil))
	t.Cleanup(httpServer.Close)
	data, err := json.Marshal(map[string]any{"mcpServers": map[string]any{"srv": map[string]any{"transport": "streamable", "url": httpServer.URL}}})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "mcp.json")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestToolsRestartCommandRestartsAnMCPServer(t *testing.T) {
	if commands.DefaultReplCommands.BusySafeCommand("/tools restart srv") || !commands.DefaultReplCommands.BusySafeCommand("/tools list") || !commands.DefaultReplCommands.BusySafeCommand("/tools") {
		t.Fatal("/tools should inspect mid-turn but queue a restart behind an in-flight turn")
	}
	// The server starts first so it stops last: httptest waits for the
	// client's open stream, which only closing the registry ends.
	config := testMCPConfig(t, "alpha", "beta")
	registry := tools.NewToolRegistry(nil)
	t.Cleanup(func() { _ = registry.Close() })
	if _, err := registry.LoadMCPServer(config); err != nil {
		t.Fatal(err)
	}
	r := newManagedREPL(&appconfig.Config{}, "ctx", 0, 0)
	r.state = &engine.ConversationState{ToolRegistry: registry}
	ctx := &commands.ReplCommandContext{State: r.state}
	if got := commands.CompleteToolsCommand(ctx, []string{"/tools", "restart"}, ""); !slices.Equal(got, []string{"srv"}) {
		t.Fatalf("restart completion = %v, want the loaded server", got)
	}
	if got := commands.CompleteToolsCommand(ctx, []string{"/tools", "re"}, "re"); !slices.Equal(got, []string{"restart"}) {
		t.Fatalf("subcommand completion = %v, want restart", got)
	}

	if handled, quit := r.runCommand("/tools restart srv"); !handled || quit {
		t.Fatalf("/tools restart handled=%v quit=%v", handled, quit)
	}
	if got := strings.Join(transcriptTexts(r.model), "\n"); !strings.Contains(got, "restarted MCP server srv (2 tools)") {
		t.Fatalf("/tools restart output = %q", got)
	}
	clearTranscriptForTest(r.model)
	r.runCommand("/tools restart nope")
	if got := strings.Join(transcriptTexts(r.model), "\n"); !strings.Contains(got, `restart failed: no MCP server "nope" is loaded`) {
		t.Fatalf("/tools restart of an unknown server = %q", got)
	}
	clearTranscriptForTest(r.model)
	r.runCommand("/tools restart")
	if got := strings.Join(transcriptTexts(r.model), "\n"); !strings.Contains(got, "usage: /tools restart <server>") {
		t.Fatalf("/tools restart without a server = %q", got)
	}
}

// With sandboxing off, /add-dir still records the dir and notes that the
// grant is not enforced.
func TestAddDirCommandNotesSandboxOff(t *testing.T) {
	store := testOpenMemoryStore(t, nil)
	session := testAcquireSession(t, store, "ctx")
	r := newManagedREPL(&appconfig.Config{NoSandbox: true}, "ctx", 0, 0)
	registry := tools.NewToolRegistry(nil, tools.WithNativeTools(), tools.WithUnsafeNoSandbox())
	t.Cleanup(func() { _ = registry.Close() })
	r.state = &engine.ConversationState{Session: session, ToolRegistry: registry}
	if handled, quit := r.runCommand("/add-dir /opt"); !handled || quit {
		t.Fatalf("/add-dir handled=%v quit=%v", handled, quit)
	}
	got := strings.Join(transcriptTexts(r.model), "\n")
	if !strings.Contains(got, "extra read-only dirs: /opt") {
		t.Fatalf("/add-dir output = %q, want the recorded dir", got)
	}
	if !strings.Contains(got, "sandboxing is off") {
		t.Fatalf("/add-dir output = %q, want the sandbox-off note", got)
	}
	md, err := session.GetMetadata(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(md.ExtraReadDirs, []string{"/opt"}) {
		t.Fatalf("session ExtraReadDirs = %v, want the dir recorded even without a sandbox", md.ExtraReadDirs)
	}
}

func TestManagedCommandUIWiringAndUnavailableMessages(t *testing.T) {
	// Managed /plan review routes through managedCommandUI.replyMarkup (via
	// newManagedReplCommandContext) and appends styled markup to the transcript.
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	store := testOpenMemoryStore(t, nil)
	session := testAcquireSession(t, store, "plan-markup")
	r := newManagedREPL(&appconfig.Config{}, "plan-markup", 0, 0)
	r.state = &engine.ConversationState{Session: session}
	if handled, quit := r.runCommand("/plan"); !handled || quit {
		t.Fatalf("/plan handled=%v quit=%v", handled, quit)
	}
	plan, err := session.(sessions.PlanSession).GetPlan(context.Background())
	if err != nil || plan == nil {
		t.Fatalf("GetPlan() = %v, %v", plan, err)
	}
	draft := "# Plan\n\nVerify review dialog wiring.\n"
	editPlanInTest(t, plan.Path, draft)
	clearTranscriptForTest(r.model)
	if handled, quit := r.runCommand("/plan review"); !handled || quit {
		t.Fatalf("/plan review handled=%v quit=%v", handled, quit)
	}
	if r.model.modal == nil || r.model.modal.ask == nil {
		t.Fatal("managed /plan review did not open the rendered plan review dialog")
	}
	if rendered := plainStyledText(r.model.modal.text(24, 80)); !strings.Contains(rendered, "Plan review") || !strings.Contains(rendered, "Verify review dialog wiring.") {
		t.Fatalf("managed /plan review dialog missing expected content: %q", rendered)
	}
	r.closeModal()

	// Managed /help routes through pickCommandInHost / openHelp; non-managed /help
	// falls back to plain replyLines.
	picked := false
	var helpTitle string
	var helpLines []string
	managedCtx := &commands.ReplCommandContext{
		Registry: commands.DefaultReplCommands,
		Managed: &testManagedCommandUI{
			onPickCommandInHost: func() bool { return picked },
			onOpenHelp: func(lines []string, title string) {
				helpLines = lines
				helpTitle = title
			},
		},
	}
	if replies := dispatchDefaultCommandForTest(t, "/help", managedCtx); len(replies) != 0 || helpTitle != "Help" || len(helpLines) == 0 {
		t.Fatalf("managed /help without host picker: replies=%v title=%q lines=%d", replies, helpTitle, len(helpLines))
	}
	picked, helpTitle, helpLines = true, "", nil
	if replies := dispatchDefaultCommandForTest(t, "/help", managedCtx); len(replies) != 0 || helpTitle != "" {
		t.Fatalf("managed /help with host picker: replies=%v title=%q", replies, helpTitle)
	}
	if replies := dispatchDefaultCommandForTest(t, "/help /set", managedCtx); len(replies) != 0 || helpTitle != "Help · /set" || len(helpLines) == 0 {
		t.Fatalf("managed /help /set: replies=%v title=%q lines=%d", replies, helpTitle, len(helpLines))
	}
	if replies := dispatchDefaultCommandForTest(t, "/help", &commands.ReplCommandContext{}); len(replies) == 0 {
		t.Fatal("non-managed /help produced no plain reply lines")
	}

	// Non-managed contexts preserve each uiCommand's tailored unavailable message.
	for _, tc := range []struct {
		cmd  string
		want string
	}{
		{"/wall", "the agent wall is available only in the managed TUI"},
		{"/model", commands.SetupFormUnavailable + "; use /set model provider/model for this session"},
		{"/setup", commands.SetupFormUnavailable},
		{"/keys", commands.SetupFormUnavailable},
		{"/sessions", "session picker is available only in the managed TUI"},
		{"/new", "multiple open sessions are available only in the managed TUI"},
		{"/close", "multiple open sessions are available only in the managed TUI"},
		{"/screenshot", "screenshots require the managed REPL"},
		{"/attach a.png", "attachments require the managed REPL"},
		{"/theme", "theme switching unavailable"},
	} {
		replies := dispatchDefaultCommandForTest(t, tc.cmd, &commands.ReplCommandContext{})
		if got := strings.Join(replies, "\n"); got != tc.want {
			t.Errorf("%s unavailable reply = %q, want %q", tc.cmd, got, tc.want)
		}
	}
}
