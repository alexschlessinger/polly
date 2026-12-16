package commands

import (
	"context"
	"fmt"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/appconfig"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/engine"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/host"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/turnui"
	"io"
	"path/filepath"
	"strings"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/turnfmt"
	"github.com/alexschlessinger/pollytool/llm"
	"github.com/alexschlessinger/pollytool/messages"
	"github.com/alexschlessinger/pollytool/sessions"
	"github.com/alexschlessinger/pollytool/subagent"
	"github.com/alexschlessinger/pollytool/tools"
	"github.com/alexschlessinger/pollytool/tools/sandbox"
)

// managedCommandUI is the managed-TUI surface that slash commands can invoke
// when running inside managedREPL. Non-managed frontends (line/fallback REPL
// and writer contexts) leave replCommandContext.managed nil.
type ManagedCommandUI interface {
	ReplyMarkup(line string)
	ClearTranscript() error
	SettingsApplied(resized bool)
	LastTurnSummary() string
	RefreshSandboxPosture()
	OpenSandboxTry(try *engine.SandboxTry)
	OpenSandboxTryPicker(commands []string)
	AttachImage(path string) (string, error)
	SetContextName(name string)
	TitleChanged()
	RequestScreenshot(path string)
	ThemeCommand(name string) []string
	PlanChanged(plan *sessions.Plan, todos []sessions.PlanTodo)
	PlanBusy() bool
	OpenPlanDialog(req engine.AskRequest, onAnswer func(engine.AskAnswer))
	OpenTodoPanel()
	OpenContextPopover()
	OpenHelp(lines []string, title string)
	PickCommandInHost() bool
	PickModelInHost() bool
	EditTitle()
	OpenKeyManager()
	OpenSetupForm()
	OpenSessionsPicker()
	OpenLogin(provider string, device bool)
	StartLogin(flow appconfig.LoginFlow, provider, id string, enable bool)
	StartSessionBackgroundWork(label string, run func(context.Context) ([]string, error)) error
	RequestNewTabLocked()
	RequestCloseTabLocked()
	RequestSpawnLocked(req subagent.Request)
	ToggleWall()
	OpenSwarm(section string)
	StartSwarmMaintenance(label, success string, run func(context.Context) error) error
}

type ReplCommandContext struct {
	Ctx    context.Context
	Config *appconfig.Config
	// settings are the session the commands act on: /set reads, changes,
	// and persists them. Nil when no session is attached, which
	// makes /set report that settings are unavailable.
	Settings *appconfig.Settings
	State    *engine.ConversationState
	Registry *replCommandRegistry
	// line is the command line as typed, for a command that takes the rest
	// of it verbatim; dispatch sets it.
	line  string
	Reply func(string) error
	// ReadInput reads a line of the user's answer to a command that asks.
	// The fallback REPL sets it when stdin is a terminal; nil means nothing
	// can be asked.
	ReadInput           func(prompt string) (string, error)
	ResetConversation   func() error
	CompactConversation func() error
	// StartTurn starts a turn on a user message a command composed, showing
	// display as its prompt: the managed TUI queues it, and the fallback
	// REPL runs it before the command returns. /sandbox-init starts its turn
	// so.
	StartTurn func(display string, msg messages.ChatMessage) error
	// copyResponse copies the last completed answer through the frontend's
	// terminal clipboard support, without including live streaming text.
	CopyResponse   func() error
	OpenPlanEditor func(path string) error
	StorageWork    func(label string, run func(context.Context) ([]string, error)) error

	// managed holds the managed TUI's command operations, or nil outside
	// the managed TUI (line/fallback REPL and writer contexts).
	Managed ManagedCommandUI
}

func (c *ReplCommandContext) operationContext() context.Context {
	if c != nil && c.Ctx != nil {
		return c.Ctx
	}
	if c != nil && c.State != nil && c.State.Session != nil {
		return c.State.Session.Context()
	}
	return context.Background()
}

func (c *ReplCommandContext) settingContext() appconfig.SettingContext {
	if c == nil {
		return appconfig.SettingContext{}
	}
	return appconfig.SettingContext{
		Ctx:     c.operationContext(),
		Config:  c.Config,
		Session: c.State.SettingSession(),
	}
}

func (c *ReplCommandContext) Dispatch(line string) (handled, quit bool, err error) {
	reg := DefaultReplCommands
	if c != nil && c.Registry != nil {
		reg = c.Registry
	}
	return reg.Dispatch(line, c)
}

func (c *ReplCommandContext) UnknownCommandNotice(line string) string {
	reg := DefaultReplCommands
	if c != nil && c.Registry != nil {
		reg = c.Registry
	}
	return reg.UnknownCommandNotice(line)
}

func (c *ReplCommandContext) ReplyLine(line string) error {
	return c.replyLine(line)
}

var DefaultReplCommands = NewDefaultReplCommandRegistry()

func NewDefaultReplCommandRegistry() *replCommandRegistry {
	r := NewReplCommandRegistry()
	// /swarm is temporarily disabled. Keep its implementation available for
	// later re-enablement; agent tools and the Agents inspector are independent.
	registerWorkflowCommand(r)
	registerPlanCommands(r)
	r.Register(ReplCommand{
		Name:    "/add-dir",
		Usage:   "/add-dir [path]",
		Summary: "add a read-only directory, or list current ones",
		// The no-argument list form is read-only inspection; the mutating
		// add form queues behind an in-flight turn, which serializes it.
		busySafeWhen: func(args []string) bool { return len(args) == 1 },
		Run:          replAddDirCommand,
	})
	r.Register(ReplCommand{
		Name:     "/attach",
		Usage:    "/attach <image-path>",
		Summary:  "attach a local image to the next prompt",
		busySafe: true,
		Run:      ReplAttachCommand,
	})
	r.Register(ReplCommand{
		Name:     "/clear",
		Usage:    "/clear",
		Summary:  "clear the display (keep conversation history)",
		busySafe: true,
		Run:      replClearCommand,
	})
	r.Register(ReplCommand{
		Name:     "/close",
		Usage:    "/close",
		Summary:  "close this session (it stays saved)",
		busySafe: true,
		Run:      replCloseCommand,
	})
	r.Register(ReplCommand{
		Name:    "/compact",
		Usage:   "/compact",
		Summary: "summarize session context now (keep the saved transcript)",
		Run:     replCompactCommand,
	})
	r.Register(ReplCommand{
		Name:     "/context",
		Usage:    "/context [text]",
		Summary:  "open popup; text prints full report (line mode default)",
		busySafe: true,
		Run:      replContextCommand,
		Complete: completeContextCommand,
	})
	r.Register(ReplCommand{
		Name:     "/copy",
		Usage:    "/copy",
		Summary:  "copy the last completed response to the clipboard",
		busySafe: true,
		Run:      replCopyCommand,
	})
	r.Register(ReplCommand{
		Name:         "/effort",
		Usage:        "/effort [value]",
		Summary:      "compatibility shortcut for /set effort [value]",
		Hidden:       true,
		busySafeWhen: func(args []string) bool { return len(args) == 1 },
		Run:          replEffortCommand,
		Complete:     completeEffortCommand,
	})
	r.Register(ReplCommand{
		Name:         "/fast",
		Usage:        "/fast [on|off|ultrafast]",
		Summary:      "compatibility shortcut for /speed",
		Hidden:       true,
		busySafeWhen: func(args []string) bool { return len(args) == 1 },
		Run:          replSpeedCommand,
		Complete:     CompleteSpeedCommand,
	})
	r.Register(ReplCommand{
		Name:    "/exit",
		Aliases: []string{"/quit"},
		Usage:   "/exit",
		Summary: "leave the REPL",
		Run: func(*ReplCommandContext, []string) ReplCommandResult {
			return ReplCommandResult{Quit: true}
		},
	})
	r.Register(ReplCommand{
		Name:     "/help",
		Usage:    "/help [command]",
		Summary:  "show this help",
		busySafe: true,
		Run:      replHelpCommand,
		Complete: completeHelpCommand,
	})
	r.Register(ReplCommand{
		Name:    "/keys",
		Usage:   "/keys",
		Summary: "compatibility shortcut for /setup focused on its process-only key override",
		Hidden:  true,
		Run:     replKeysCommand,
	})
	registerLoginCommands(r)
	r.Register(ReplCommand{
		Name:    "/model",
		Usage:   "/model",
		Summary: "compatibility shortcut for /setup",
		Hidden:  true,
		Run:     replModelCommand,
	})
	r.Register(ReplCommand{
		Name:    "/setup",
		Usage:   "/setup",
		Summary: "save launch defaults; keys remain process-only",
		Run:     replSetupCommand,
	})
	r.Register(ReplCommand{
		Name:     "/new",
		Usage:    "/new",
		Summary:  "open a fresh session",
		busySafe: true,
		Run:      replNewCommand,
	})
	r.Register(ReplCommand{
		Name:    "/rename",
		Usage:   "/rename <name>",
		Summary: "change this session's stored name",
		Run:     replRenameCommand,
	})
	r.Register(ReplCommand{
		Name: "/title", Usage: "/title [text]", Summary: "edit the current session title", Run: ReplTitleCommand,
	})
	r.Register(ReplCommand{
		Name:    "/sandbox-init",
		Usage:   "/sandbox-init [notes for the model]",
		Summary: "set up sandbox and save tested commands in AGENTS.md",
		Run:     replSandboxInitCommand,
	})
	r.Register(ReplCommand{
		Name:         "/sandbox",
		Usage:        "/sandbox [show|storage|clean caches|reset environment|try [command]|allow <kind> <item>|forget <item>]",
		Summary:      "inspect sandbox posture; manage workspace profile",
		busySafeWhen: sandboxCommandBusySafe,
		Run:          replSandboxCommand,
		Complete:     CompleteSandboxCommand,
	})
	r.Register(ReplCommand{
		Name:     "/sessions",
		Aliases:  []string{"/resume"},
		Usage:    "/sessions",
		Summary:  "switch to an open session or resume a saved one",
		busySafe: true,
		Run:      replSessionsCommand,
	})
	r.Register(ReplCommand{
		Name:    "/reset",
		Usage:   "/reset confirm",
		Summary: "clear durable conversation history",
		Run:     replResetCommand,
	})
	r.Register(ReplCommand{
		Name:         "/set",
		Usage:        "/set [key [value]]",
		Summary:      "show preferences or save a change to this session",
		busySafeWhen: func(args []string) bool { return len(args) < 3 },
		Run:          replSetCommand,
		Complete:     CompleteSetCommand,
	})
	r.Register(ReplCommand{
		Name:         "/speed",
		Usage:        "/speed [default|fast|ultrafast]",
		Summary:      "show or change processing speed for this session",
		busySafeWhen: func(args []string) bool { return len(args) == 1 },
		Run:          replSpeedCommand,
		Complete:     CompleteSpeedCommand,
	})
	r.Register(ReplCommand{
		Name:     "/screenshot",
		Usage:    "/screenshot [path]",
		Summary:  "write a PNG of the current screen",
		busySafe: true,
		Run:      ReplScreenshotCommand,
	})
	r.Register(ReplCommand{
		Name:     "/spawn",
		Usage:    "/spawn [--read-only] [--review] <brief>",
		Summary:  "start a background swarm member; inspect with /sessions",
		busySafe: true,
		Run:      replSpawnCommand,
	})
	r.Register(ReplCommand{
		Name:     "/wall",
		Usage:    "/wall",
		Summary:  "watch the running agents side by side, a pane each",
		busySafe: true,
		Run:      replWallCommand,
	})
	r.Register(ReplCommand{
		Name:         "/tools",
		Usage:        "/tools [list [namespace]|show <name>|restart <server>]",
		Summary:      "inspect loaded tools and skills, or restart an MCP server",
		busySafeWhen: toolsCommandBusySafe,
		Run:          replToolsCommand,
		Complete:     CompleteToolsCommand,
	})
	// /theme is busySafe because switching a theme mid-turn is exactly what the
	// style epoch exists for: the streaming prefix and every cached row
	// re-resolve on the next frame.
	r.Register(ReplCommand{
		Name:     "/theme",
		Usage:    "/theme [name]",
		Summary:  "pick or name a UI theme and save it for later launches",
		busySafe: true,
		Run:      replThemeCommand,
		Complete: CompleteThemeCommand,
	})
	return r
}

func (ctx *ReplCommandContext) configOrDefault() *appconfig.Config {
	if ctx != nil && ctx.Config != nil {
		return ctx.Config
	}
	return &appconfig.Config{}
}

func (ctx *ReplCommandContext) settingsOrDefault() *appconfig.Settings {
	if ctx != nil && ctx.Settings != nil {
		return ctx.Settings
	}
	return &appconfig.Settings{}
}

func (ctx *ReplCommandContext) replyLine(line string) error {
	if ctx != nil && ctx.Reply != nil {
		return ctx.Reply(line)
	}
	return nil
}

func (ctx *ReplCommandContext) replyLines(lines []string) error {
	for _, line := range lines {
		if err := ctx.replyLine(line); err != nil {
			return err
		}
	}
	return nil
}

func NewWriterReplCommandContext(config *appconfig.Config, state *engine.ConversationState, w io.Writer) *ReplCommandContext {
	ctx := &ReplCommandContext{
		Ctx:            context.Background(),
		Config:         config,
		State:          state,
		Registry:       DefaultReplCommands,
		OpenPlanEditor: host.OpenExternal,
		Reply: func(line string) error {
			_, err := fmt.Fprintln(w, line)
			return err
		},
	}
	ctx.CopyResponse = func() error { return copyWriterResponse(ctx, w) }
	if state != nil {
		ctx.Settings = &state.Settings
	}
	if state != nil && state.Session != nil {
		ctx.Ctx = state.Session.Context()
		ctx.ResetConversation = func() error { return state.Session.Clear(ctx.Ctx) }
	}
	return ctx
}

// Only local display and exit commands bypass baseline initialization.
// Other commands may start agents, load executable tools or change policy.
func StartupSafeCommand(line string) bool {
	fields := strings.Fields(line)
	if len(fields) == 0 || strings.Contains(line, "\n") {
		return false
	}
	switch strings.ToLower(fields[0]) {
	case "/help", "/exit", "/quit", "/close", "/clear", "/copy":
		return true
	}
	return false
}

func replHelpCommand(ctx *ReplCommandContext, args []string) ReplCommandResult {
	if ctx == nil || ctx.Registry == nil {
		return ReplCommandResult{}
	}
	if ctx.Managed != nil {
		if len(args) == 1 && ctx.Managed.PickCommandInHost() {
			return ReplCommandResult{}
		}
		lines, title := ctx.Registry.HelpLines(), "Help"
		if len(args) > 1 {
			lines, title = ctx.Registry.HelpFor(args[1]), "Help · "+args[1]
		}
		ctx.Managed.OpenHelp(lines, title)
		return ReplCommandResult{}
	}
	if len(args) > 1 {
		return ReplCommandResult{Err: ctx.replyLines(ctx.Registry.HelpFor(args[1]))}
	}
	return ReplCommandResult{Err: ctx.replyLines(ctx.Registry.HelpLines())}
}

// replScreenshotCommand implements /screenshot: the managed TUI parks a capture
// of the next painted frame and reports the path it wrote, so the command
// returns before any file exists. The fallback REPL has no cell grid and
// reports that instead.
func ReplScreenshotCommand(ctx *ReplCommandContext, args []string) ReplCommandResult {
	if ctx == nil || ctx.Managed == nil {
		return ReplCommandResult{Err: ctx.replyLine("screenshots require the managed REPL")}
	}
	path := ""
	if len(args) > 1 {
		// Fields-split args lose original spacing; rejoining and reusing the
		// drag-drop splitter recovers a quoted path with spaces.
		if paths := SplitDroppedPaths(strings.Join(args[1:], " ")); len(paths) > 0 {
			path = paths[0]
		}
	}
	ctx.Managed.RequestScreenshot(path)
	return ReplCommandResult{}
}

func ReplAttachCommand(ctx *ReplCommandContext, args []string) ReplCommandResult {
	if len(args) < 2 {
		return ReplCommandResult{Err: ctx.replyLine("usage: /attach <image-path>")}
	}
	if ctx == nil || ctx.Managed == nil {
		return ReplCommandResult{Err: ctx.replyLine("attachments require the managed REPL")}
	}
	// Fields-split args lose original spacing; rejoining and reusing the
	// drag-drop splitter recovers quoted and escaped paths with spaces.
	raw := strings.Join(args[1:], " ")
	paths := SplitDroppedPaths(raw)
	if len(paths) == 0 {
		paths = []string{raw}
	}
	var lines []string
	for _, path := range paths {
		token, err := ctx.Managed.AttachImage(path)
		if err != nil {
			lines = append(lines, fmt.Sprintf("attach %s: %v", path, err))
			continue
		}
		lines = append(lines, fmt.Sprintf("attached %s as %s", filepath.Base(path), token))
	}
	return ReplCommandResult{Err: ctx.replyLines(lines)}
}

// replAddDirCommand implements /add-dir: with no argument it lists the
// session's extra read-only directories; with a path it validates the
// candidate against the workspace (the tool registry's execution root, the
// same anchor repository instructions use), appends it to the live sandbox
// config and the session record, and reports the resulting list. The loaded
// bash and shell tools are rebuilt under the widened policy; the reply names
// any running MCP server, which keeps its earlier one. Entries are
// read-only and one-way for the session's lifetime: there is no removal.
func replAddDirCommand(ctx *ReplCommandContext, args []string) ReplCommandResult {
	if ctx == nil || ctx.State == nil || ctx.State.Session == nil {
		return ReplCommandResult{Err: ctx.replyLine("no active session")}
	}
	if len(args) > 2 {
		return ReplCommandResult{Err: ctx.replyLine("usage: /add-dir [path]")}
	}
	opCtx := ctx.operationContext()
	if len(args) == 1 {
		md, err := ctx.State.Session.GetMetadata(opCtx)
		if err != nil {
			return ReplCommandResult{Err: ctx.replyLine(fmt.Sprintf("add-dir failed: %v", err))}
		}
		if len(md.ExtraReadDirs) == 0 {
			return ReplCommandResult{Err: ctx.replyLine("no extra read-only dirs")}
		}
		return ReplCommandResult{Err: ctx.replyLine("extra read-only dirs: " + strings.Join(md.ExtraReadDirs, ", "))}
	}

	workspace, err := engine.WorkspaceAnchor(ctx.State.ToolRegistry)
	if err != nil {
		return ReplCommandResult{Err: ctx.replyLine(fmt.Sprintf("add-dir failed: resolve working directory: %v", err))}
	}
	canonical, err := sandbox.ValidateExtraReadDir(workspace, args[1])
	if err != nil {
		return ReplCommandResult{Err: ctx.replyLine(err.Error())}
	}
	var merged []string
	if err := engine.UpdateMetadata(opCtx, ctx.State.Session, func(md *sessions.Metadata) {
		md.ExtraReadDirs = sandbox.MergeExtraReadDirs(md.ExtraReadDirs, []string{canonical})
		merged = md.ExtraReadDirs
	}); err != nil {
		return ReplCommandResult{Err: ctx.replyLine(fmt.Sprintf("add-dir failed: %v", err))}
	}
	var change tools.SandboxChange
	if ctx.State.ToolRegistry != nil {
		if change, err = ctx.State.ToolRegistry.AppendBaseReadPaths(canonical); err != nil {
			return ReplCommandResult{Err: ctx.replyLine(fmt.Sprintf("add-dir failed: %v", err))}
		}
	}
	reply := "extra read-only dirs: " + strings.Join(merged, ", ")
	if ctx.State.ToolRegistry != nil && !ctx.State.ToolRegistry.HasSandbox() {
		reply += " (sandboxing is off, so this read-only grant is not enforced)"
	}
	if note := StaleServersNote(change.StaleServers); note != "" {
		reply += " (" + note + ")"
	}
	return ReplCommandResult{Err: ctx.replyLine(reply)}
}

// staleServersNote names the running MCP servers a sandbox change does not
// reach, and how to restart them: a server keeps the policy it started with.
func StaleServersNote(servers []string) string {
	switch len(servers) {
	case 0:
		return ""
	case 1:
		return "MCP server " + servers[0] + " keeps its earlier sandbox until /tools restart " + servers[0]
	}
	return "MCP servers " + strings.Join(servers, ", ") + " keep their earlier sandbox until /tools restart <server>"
}

func replClearCommand(ctx *ReplCommandContext, args []string) ReplCommandResult {
	if len(args) != 1 {
		return ReplCommandResult{Err: ctx.replyLine("usage: /clear")}
	}
	if ctx == nil || ctx.Managed == nil {
		return ReplCommandResult{Err: ctx.replyLine("display clear unavailable")}
	}
	if err := ctx.Managed.ClearTranscript(); err != nil {
		return ReplCommandResult{Err: ctx.replyLine(fmt.Sprintf("failed to clear display: %v", err))}
	}
	return ReplCommandResult{Err: ctx.replyLine("display cleared")}
}

func replRenameCommand(ctx *ReplCommandContext, args []string) ReplCommandResult {
	if len(args) != 2 {
		return ReplCommandResult{Err: ctx.replyLine("usage: /rename <name>")}
	}
	if ctx.State == nil || ctx.State.Session == nil {
		return ReplCommandResult{Err: ctx.replyLine("no active session")}
	}
	opCtx := ctx.operationContext()
	oldName, err := ctx.State.Session.GetName(opCtx)
	if err != nil {
		return ReplCommandResult{Err: ctx.replyLine(fmt.Sprintf("rename failed: %v", err))}
	}
	newName := args[1]
	if err := ctx.State.Session.Rename(opCtx, newName); err != nil {
		return ReplCommandResult{Err: ctx.replyLine(fmt.Sprintf("rename failed: %v", err))}
	}
	if ctx.Managed != nil {
		ctx.Managed.SetContextName(newName)
	}
	return ReplCommandResult{Err: ctx.replyLine(fmt.Sprintf("renamed context '%s' to '%s'", oldName, newName))}
}

func ReplTitleCommand(ctx *ReplCommandContext, args []string) ReplCommandResult {
	if len(args) < 2 {
		if ctx != nil && ctx.Managed != nil {
			ctx.Managed.EditTitle()
			return ReplCommandResult{}
		}
		return ReplCommandResult{Err: ctx.replyLine("usage: /title <text>")}
	}
	if ctx.State == nil || ctx.State.Session == nil {
		return ReplCommandResult{Err: ctx.replyLine("no active session")}
	}
	setter, ok := ctx.State.Session.(sessions.TitleSession)
	if !ok {
		return ReplCommandResult{Err: ctx.replyLine("session titles are unavailable")}
	}
	if _, err := setter.SetTitle(ctx.operationContext(), strings.Join(args[1:], " "), sessions.TitleSourceUser); err != nil {
		return ReplCommandResult{Err: ctx.replyLine("title update failed: " + err.Error())}
	}
	if ctx.Managed != nil {
		ctx.Managed.TitleChanged()
	}
	return ReplCommandResult{}
}

func replResetCommand(ctx *ReplCommandContext, args []string) ReplCommandResult {
	if len(args) != 2 || args[1] != "confirm" {
		return ReplCommandResult{Err: ctx.replyLine("reset clears durable conversation history; run /reset confirm")}
	}
	if ctx == nil || ctx.ResetConversation == nil {
		return ReplCommandResult{Err: ctx.replyLine("conversation reset unavailable")}
	}
	if err := ctx.ResetConversation(); err != nil {
		return ReplCommandResult{Err: ctx.replyLine(fmt.Sprintf("failed to reset conversation: %v", err))}
	}
	return ReplCommandResult{Err: ctx.replyLine("conversation reset")}
}

// uiCommand runs an argument-free command that opens a TUI surface: run
// invokes the operation on the managed TUI, and unavailable is the reply when
// no managed TUI is attached.
func uiCommand(ctx *ReplCommandContext, args []string, usage, unavailable string, run func(ManagedCommandUI)) ReplCommandResult {
	if len(args) != 1 {
		return ReplCommandResult{Err: ctx.replyLine("usage: " + usage)}
	}
	if ctx == nil || ctx.Managed == nil {
		return ReplCommandResult{Err: ctx.replyLine(unavailable)}
	}
	run(ctx.Managed)
	return ReplCommandResult{}
}

func replWallCommand(ctx *ReplCommandContext, args []string) ReplCommandResult {
	return uiCommand(ctx, args, "/wall", "the agent wall is available only in the managed TUI", ManagedCommandUI.ToggleWall)
}

const SetupFormUnavailable = "setup form is available only in the managed TUI; edit " + appconfig.UserConfigDisplayPath + " or set POLLYTOOL_* variables"

func replModelCommand(ctx *ReplCommandContext, args []string) ReplCommandResult {
	if len(args) == 1 && ctx != nil && ctx.Managed != nil && ctx.Managed.PickModelInHost() {
		return ReplCommandResult{}
	}
	return uiCommand(ctx, args, "/model", SetupFormUnavailable+"; use /set model provider/model for this session", ManagedCommandUI.OpenSetupForm)
}

func replSetupCommand(ctx *ReplCommandContext, args []string) ReplCommandResult {
	return uiCommand(ctx, args, "/setup", SetupFormUnavailable, ManagedCommandUI.OpenSetupForm)
}

func replKeysCommand(ctx *ReplCommandContext, args []string) ReplCommandResult {
	return uiCommand(ctx, args, "/keys", SetupFormUnavailable, ManagedCommandUI.OpenKeyManager)
}

func replSessionsCommand(ctx *ReplCommandContext, args []string) ReplCommandResult {
	return uiCommand(ctx, args, "/sessions", "session picker is available only in the managed TUI", ManagedCommandUI.OpenSessionsPicker)
}

func replNewCommand(ctx *ReplCommandContext, args []string) ReplCommandResult {
	return uiCommand(ctx, args, "/new", "multiple open sessions are available only in the managed TUI", ManagedCommandUI.RequestNewTabLocked)
}

func replCloseCommand(ctx *ReplCommandContext, args []string) ReplCommandResult {
	return uiCommand(ctx, args, "/close", "multiple open sessions are available only in the managed TUI", ManagedCommandUI.RequestCloseTabLocked)
}

func replSpawnCommand(ctx *ReplCommandContext, args []string) ReplCommandResult {
	args = args[1:]
	readOnly, review := false, false
	for len(args) > 0 && (args[0] == "--read-only" || args[0] == "--review") {
		if args[0] == "--read-only" {
			readOnly = true
		} else {
			review = true
		}
		args = args[1:]
	}
	brief := strings.TrimSpace(strings.Join(args, " "))
	if brief == "" || review && !readOnly {
		return ReplCommandResult{Err: ctx.replyLine("usage: /spawn [--read-only] [--review] <brief>")}
	}
	if ctx == nil || ctx.Managed == nil {
		return ReplCommandResult{Err: ctx.replyLine("agents are available only in the managed TUI")}
	}
	ctx.Managed.RequestSpawnLocked(subagent.Request{Task: brief, Label: turnui.SpawnLabel("", brief), ReadOnly: readOnly, Review: review})
	return ReplCommandResult{}
}

// resizesRequests reports whether setting key changes how the session's
// requests are sized: its model, or its context or output limit.
func ResizesRequests(key string) bool {
	switch key {
	case "model", "modelhost", "maxcontext", "maxtokens":
		return true
	}
	return false
}

func replContextCommand(ctx *ReplCommandContext, args []string) ReplCommandResult {
	if len(args) > 2 || len(args) == 2 && args[1] != "text" {
		return ReplCommandResult{Err: ctx.replyLine("usage: /context [text]")}
	}
	if len(args) == 1 && ctx != nil && ctx.Managed != nil {
		ctx.Managed.OpenContextPopover()
		return ReplCommandResult{}
	}
	return ReplCommandResult{Err: ctx.replyLines(ContextDetails(ctx))}
}

func completeContextCommand(_ *ReplCommandContext, fields []string, prefix string) []string {
	if completionArgPos(fields, prefix) != 1 {
		return nil
	}
	return matchingWords([]string{"text"}, prefix)
}

// contextDetails is the full /context text report, also the line-mode default.
func ContextDetails(ctx *ReplCommandContext) []string {
	if ctx == nil || ctx.State == nil || ctx.State.Session == nil {
		return []string{"no active session"}
	}
	settings := ctx.settingsOrDefault()
	s := ctx.State.Session
	opCtx := ctx.operationContext()
	name, err := s.GetName(opCtx)
	if err != nil {
		return []string{fmt.Sprintf("context unavailable: %v", err)}
	}
	lines := []string{"context: " + name}
	if display := ctx.State.DisplayContract; display != "" {
		lines = append(lines, "display: "+display)
	}
	md, err := s.GetMetadata(opCtx)
	if err != nil {
		return []string{fmt.Sprintf("context unavailable: %v", err)}
	}
	if label := sessions.DisplayLabel(md); label != name {
		lines = append(lines, "title: "+label)
	}
	if settings.Model != "" {
		lines = append(lines, "model: "+llm.ModelName(settings.Model))
	}
	if budget := ctx.State.CurrentBudget(settings); budget != nil {
		lines = append(lines, budget.Details(settings.CompactModel)...)
	} else if limit := settings.ContextLimit(0); limit > 0 {
		lines = append(lines, "input budget: at most "+turnfmt.HumanizeTokens(limit), "")
	} else {
		lines = append(lines, "input budget: unlimited", "")
	}
	history, err := sessions.HistorySnapshot(opCtx, s)
	if err != nil {
		return []string{fmt.Sprintf("context unavailable: %v", err)}
	}
	if size, ok := engine.LastCountedSize(history); ok {
		lines = append(lines, "request: "+turnfmt.HumanizeTokens(size)+" (provider count)")
	}
	if ctx.Managed != nil {
		if turn := ctx.Managed.LastTurnSummary(); turn != "" {
			lines = append(lines, "last turn: "+turn)
		}
	}
	if n := len(lines); lines[n-1] != "" {
		lines = append(lines, "")
	}
	stats, err := engine.ContextStats(opCtx, ctx.Config, ctx.State, history)
	if err != nil {
		return append(lines, fmt.Sprintf("message stats unavailable: %v", err))
	}
	toolCalls := 0
	for _, message := range history {
		toolCalls += len(message.ToolCalls)
	}
	return append(append(lines, stats...), fmt.Sprintf("tool calls: %d", toolCalls))
}

func replEffortCommand(ctx *ReplCommandContext, args []string) ReplCommandResult {
	if len(args) > 2 {
		return ReplCommandResult{Err: ctx.replyLine("usage: /effort [value]")}
	}
	return replSetCommand(ctx, append([]string{"/set", "effort"}, args[1:]...))
}

func completeEffortCommand(ctx *ReplCommandContext, fields []string, prefix string) []string {
	return CompleteSetCommand(ctx, append([]string{"/set", "effort"}, fields[1:]...), prefix)
}

func replSpeedCommand(ctx *ReplCommandContext, args []string) ReplCommandResult {
	if len(args) > 2 {
		return ReplCommandResult{Err: ctx.replyLine("usage: /speed [default|fast|ultrafast]")}
	}
	return replSetCommand(ctx, append([]string{"/set", "speed"}, args[1:]...))
}

func CompleteSpeedCommand(ctx *ReplCommandContext, fields []string, prefix string) []string {
	return CompleteSetCommand(ctx, append([]string{"/set", "speed"}, fields[1:]...), prefix)
}

func CompleteSetCommand(ctx *ReplCommandContext, fields []string, prefix string) []string {
	switch completionArgPos(fields, prefix) {
	case 1:
		return matchingWords(appconfig.ReplSettingKeys, prefix)
	case 2:
		spec, ok := appconfig.SettingSpecFor(fields[1])
		if !ok {
			return nil
		}
		if spec.SetWordsFor != nil && ctx != nil {
			return matchingWords(spec.SetWordsFor(ctx.settingContext(), ctx.settingsOrDefault()), prefix)
		}
		if spec.SetWords != nil {
			return matchingWords(spec.SetWords, prefix)
		}
	}
	return nil
}

// replSetCommand shows every setting, one setting, or changes one: /set,
// /set key, /set key value.
func replSetCommand(ctx *ReplCommandContext, args []string) ReplCommandResult {
	if len(args) >= 2 {
		switch args[1] {
		case "display":
			return ReplCommandResult{Err: ctx.replyLine("display is status, not a preference; use /context text")}
		case "sandbox":
			return ReplCommandResult{Err: ctx.replyLine("sandbox is workspace status and policy, not a session preference; use /sandbox")}
		}
	}
	switch len(args) {
	case 1:
		lines := []string{"session preferences (changes saved to this session, not launch defaults):"}
		for _, k := range appconfig.ReplSettableKeys {
			v, _ := ReplSettingValue(ctx, k)
			lines = append(lines, fmt.Sprintf("  %s: %s", k, v))
		}
		lines = append(lines, "", "launch-only preferences (read-only here; change with launch flags):")
		for _, k := range appconfig.ReplLaunchOnlyKeys {
			v, _ := ReplSettingValue(ctx, k)
			lines = append(lines, fmt.Sprintf("  %s: %s", k, v))
		}
		return ReplCommandResult{Err: ctx.replyLines(lines)}
	case 2:
		value, ok := ReplSettingValue(ctx, args[1])
		if !ok {
			return ReplCommandResult{Err: ctx.replyLine("unknown key: " + args[1] + " (keys: " + strings.Join(appconfig.ReplSettingKeys, ", ") + ")")}
		}
		spec, _ := appconfig.SettingSpecFor(args[1])
		if spec.Parse == nil {
			value += " (launch-only; use --" + spec.Key + " at launch)"
		}
		return ReplCommandResult{Err: ctx.replyLine(args[1] + ": " + value)}
	case 3:
		if ctx == nil || ctx.Settings == nil {
			return ReplCommandResult{Err: ctx.replyLine("settings unavailable")}
		}
		line, err := ApplyAndPersistSetting(ctx, args[1], args[2])
		if err != nil {
			return ReplCommandResult{Err: ctx.replyLine(err.Error())}
		}
		return ReplCommandResult{Err: ctx.replyLine(line)}
	default:
		return ReplCommandResult{Err: ctx.replyLine("usage: /set [key [value]]. settable: " + strings.Join(appconfig.ReplSettableKeys, ", "))}
	}
}

func ApplyAndPersistSetting(ctx *ReplCommandContext, key, value string) (string, error) {
	if ctx == nil || ctx.Settings == nil {
		return "", fmt.Errorf("settings unavailable")
	}
	candidate := ctx.Settings.Clone()
	if err := ParseReplSetting(ctx, &candidate, key, value); err != nil {
		return "", err
	}
	if err := ApplyReplSettings(ctx, candidate, key); err != nil {
		return "", err
	}
	spec, _ := appconfig.SettingSpecFor(key)
	return spec.Key + ": " + spec.Show(ctx.settingContext(), ctx.Settings) + " (" + replSettingsScope(ctx) + ")", nil
}

// parseReplSetting validates against the draft, so a form changing several
// preferences follows the same rules as /set without partially applying them.
func ParseReplSetting(ctx *ReplCommandContext, candidate *appconfig.Settings, key, value string) error {
	spec, ok := appconfig.SettingSpecFor(key)
	if !ok || spec.Show == nil {
		return fmt.Errorf("unknown key: %s (settable: %s)", key, strings.Join(appconfig.ReplSettableKeys, ", "))
	}
	if spec.Parse == nil {
		return fmt.Errorf("%s is launch-only; use --%s at launch", spec.Key, spec.Key)
	}
	if spec.Validate != nil {
		if err := spec.Validate(ctx.settingContext(), candidate, value); err != nil {
			return err
		}
	}
	return spec.Parse(candidate, value)
}

// applyReplSettings is the shared commit path for /set and the model form.
// A failed save leaves the session and live components unchanged.
func ApplyReplSettings(ctx *ReplCommandContext, candidate appconfig.Settings, keys ...string) error {
	old := *ctx.Settings
	*ctx.Settings = candidate
	if err := persistReplSettings(ctx); err != nil {
		*ctx.Settings = old
		return fmt.Errorf("settings unchanged: saving to this session failed: %w", err)
	}
	resized := false
	for _, key := range keys {
		spec, _ := appconfig.SettingSpecFor(key)
		if spec.PostReplSet != nil {
			spec.PostReplSet(ctx.settingContext(), ctx.Settings)
		}
		resized = resized || ResizesRequests(spec.Key)
	}
	if ctx.Managed != nil {
		ctx.Managed.SettingsApplied(resized)
	}
	return nil
}

func replSettingsScope(ctx *ReplCommandContext) string {
	if ctx.State == nil || ctx.State.Session == nil {
		return "applied for this run; no session to save"
	}
	return "saved to this session"
}

// persistReplSettings writes the resolved settings back to session metadata —
// the same fields updateContextInfo records at startup — so a /set survives
// into the next launch of this context.
func persistReplSettings(ctx *ReplCommandContext) error {
	if ctx.State == nil || ctx.State.Session == nil {
		return nil
	}
	settings := ctx.settingsOrDefault()
	// What /set can change, /set must persist: every settable row reaches
	// metadata here, or the change would silently die at relaunch.
	return engine.UpdateMetadata(ctx.operationContext(), ctx.State.Session, func(md *sessions.Metadata) {
		for _, spec := range appconfig.SettingSpecs {
			if spec.Parse != nil {
				spec.ToMeta(settings, md)
			}
		}
	})
}

func ReplSettingValue(ctx *ReplCommandContext, key string) (string, bool) {
	spec, ok := appconfig.SettingSpecFor(key)
	if !ok || spec.Show == nil {
		return "", false
	}
	return spec.Show(ctx.settingContext(), ctx.settingsOrDefault()), true
}

func completeHelpCommand(ctx *ReplCommandContext, fields []string, prefix string) []string {
	if completionArgPos(fields, prefix) != 1 || ctx == nil || ctx.Registry == nil {
		return nil
	}
	return matchingWords(ctx.Registry.CommandNames(), prefix)
}
