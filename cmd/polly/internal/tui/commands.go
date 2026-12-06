package tui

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

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/markdown"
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
type managedCommandUI interface {
	replyMarkup(line string)
	clearTranscript() error
	settingsApplied(resized bool)
	lastTurnSummary() string
	refreshSandboxPosture()
	openSandboxTry(try *engine.SandboxTry)
	openSandboxTryPicker(commands []string)
	attachImage(path string) (string, error)
	setContextName(name string)
	titleChanged()
	requestScreenshot(path string)
	themeCommand(name string) []string
	planChanged(plan *sessions.Plan, todos []sessions.PlanTodo)
	planBusy() bool
	openTodoPanel()
	openContextPopover()
	openHelp(lines []string, title string)
	pickCommandInHost() bool
	pickModelInHost() bool
	editTitle()
	openKeyManager()
	openSetupForm()
	openSessionsPicker()
	openLogin(provider string, device bool)
	requestNewTabLocked()
	requestCloseTabLocked()
	requestSpawnLocked(req subagent.Request)
	toggleWall()
	openSwarm(section string)
	startSwarmMaintenance(label, success string, run func(context.Context) error) error
}

var _ managedCommandUI = (*managedREPL)(nil)

type ReplCommandContext struct {
	Ctx    context.Context
	config *appconfig.Config
	// settings are the session the commands act on: /set reads, changes,
	// and persists them. Nil when no session is attached, which
	// makes /set report that settings are unavailable.
	settings *appconfig.Settings
	state    *engine.ConversationState
	registry *replCommandRegistry
	// line is the command line as typed, for a command that takes the rest
	// of it verbatim; dispatch sets it.
	line  string
	reply func(string) error
	// ReadInput reads a line of the user's answer to a command that asks.
	// The fallback REPL sets it when stdin is a terminal; nil means nothing
	// can be asked.
	ReadInput           func(prompt string) (string, error)
	resetConversation   func() error
	CompactConversation func() error
	// StartTurn starts a turn on a user message a command composed, showing
	// display as its prompt: the managed TUI queues it, and the fallback
	// REPL runs it before the command returns. /sandbox-init starts its turn
	// so.
	StartTurn func(display string, msg messages.ChatMessage) error
	// copyResponse copies the last completed answer through the frontend's
	// terminal clipboard support, without including live streaming text.
	copyResponse   func() error
	openPlanEditor func(path string) error
	StorageWork    func(label string, run func(context.Context) ([]string, error)) error

	// managed holds the managed TUI's command operations, or nil outside
	// the managed TUI (line/fallback REPL and writer contexts).
	managed managedCommandUI
}

func (c *ReplCommandContext) operationContext() context.Context {
	if c != nil && c.Ctx != nil {
		return c.Ctx
	}
	if c != nil && c.state != nil && c.state.Session != nil {
		return c.state.Session.Context()
	}
	return context.Background()
}

func (c *ReplCommandContext) settingContext() appconfig.SettingContext {
	if c == nil {
		return appconfig.SettingContext{}
	}
	return appconfig.SettingContext{
		Ctx:     c.operationContext(),
		Config:  c.config,
		Session: c.state.SettingSession(),
	}
}

func (c *ReplCommandContext) Dispatch(line string) (handled, quit bool, err error) {
	reg := DefaultReplCommands
	if c != nil && c.registry != nil {
		reg = c.registry
	}
	return reg.Dispatch(line, c)
}

func (c *ReplCommandContext) UnknownCommandNotice(line string) string {
	reg := DefaultReplCommands
	if c != nil && c.registry != nil {
		reg = c.registry
	}
	return reg.unknownCommandNotice(line)
}

func (c *ReplCommandContext) ReplyLine(line string) error {
	return c.replyLine(line)
}

func (c *ReplCommandContext) State() *engine.ConversationState {
	if c == nil {
		return nil
	}
	return c.state
}

var DefaultReplCommands = newDefaultReplCommandRegistry()

func newDefaultReplCommandRegistry() *replCommandRegistry {
	r := newReplCommandRegistry()
	// /swarm is temporarily disabled. Keep its implementation available for
	// later re-enablement; agent tools and the Agents inspector are independent.
	registerWorkflowCommand(r)
	registerPlanCommands(r)
	r.register(replCommand{
		name:    "/add-dir",
		usage:   "/add-dir [path]",
		summary: "add a read-only directory, or list current ones",
		// The no-argument list form is read-only inspection; the mutating
		// add form queues behind an in-flight turn, which serializes it.
		busySafeWhen: func(args []string) bool { return len(args) == 1 },
		run:          replAddDirCommand,
	})
	r.register(replCommand{
		name:     "/attach",
		usage:    "/attach <image-path>",
		summary:  "attach a local image to the next prompt",
		busySafe: true,
		run:      replAttachCommand,
	})
	r.register(replCommand{
		name:     "/clear",
		usage:    "/clear",
		summary:  "clear the display (keep conversation history)",
		busySafe: true,
		run:      replClearCommand,
	})
	r.register(replCommand{
		name:     "/close",
		usage:    "/close",
		summary:  "close this session (it stays saved)",
		busySafe: true,
		run:      replCloseCommand,
	})
	r.register(replCommand{
		name:    "/compact",
		usage:   "/compact",
		summary: "summarize session context now (keep the saved transcript)",
		run:     replCompactCommand,
	})
	r.register(replCommand{
		name:     "/context",
		usage:    "/context [text]",
		summary:  "open popup; text prints full report (line mode default)",
		busySafe: true,
		run:      replContextCommand,
		complete: completeContextCommand,
	})
	r.register(replCommand{
		name:     "/copy",
		usage:    "/copy",
		summary:  "copy the last completed response to the clipboard",
		busySafe: true,
		run:      replCopyCommand,
	})
	r.register(replCommand{
		name:         "/effort",
		usage:        "/effort [value]",
		summary:      "compatibility shortcut for /set effort [value]",
		hidden:       true,
		busySafeWhen: func(args []string) bool { return len(args) == 1 },
		run:          replEffortCommand,
		complete:     completeEffortCommand,
	})
	r.register(replCommand{
		name:         "/fast",
		usage:        "/fast [on|off|ultrafast]",
		summary:      "compatibility shortcut for /speed",
		hidden:       true,
		busySafeWhen: func(args []string) bool { return len(args) == 1 },
		run:          replSpeedCommand,
		complete:     completeSpeedCommand,
	})
	r.register(replCommand{
		name:    "/exit",
		aliases: []string{"/quit"},
		usage:   "/exit",
		summary: "leave the REPL",
		run: func(*ReplCommandContext, []string) replCommandResult {
			return replCommandResult{quit: true}
		},
	})
	r.register(replCommand{
		name:     "/help",
		usage:    "/help [command]",
		summary:  "show this help",
		busySafe: true,
		run:      replHelpCommand,
		complete: completeHelpCommand,
	})
	r.register(replCommand{
		name:    "/keys",
		usage:   "/keys",
		summary: "compatibility shortcut for /setup focused on its process-only key override",
		hidden:  true,
		run:     replKeysCommand,
	})
	registerLoginCommands(r)
	r.register(replCommand{
		name:    "/model",
		usage:   "/model",
		summary: "compatibility shortcut for /setup",
		hidden:  true,
		run:     replModelCommand,
	})
	r.register(replCommand{
		name:    "/setup",
		usage:   "/setup",
		summary: "save launch defaults; keys remain process-only",
		run:     replSetupCommand,
	})
	r.register(replCommand{
		name:     "/new",
		usage:    "/new",
		summary:  "open a fresh session",
		busySafe: true,
		run:      replNewCommand,
	})
	r.register(replCommand{
		name:    "/rename",
		usage:   "/rename <name>",
		summary: "change this session's stored name",
		run:     replRenameCommand,
	})
	r.register(replCommand{
		name: "/title", usage: "/title [text]", summary: "edit the current session title", run: replTitleCommand,
	})
	r.register(replCommand{
		name:    "/sandbox-init",
		usage:   "/sandbox-init [notes for the model]",
		summary: "set up sandbox and save tested commands in AGENTS.md",
		run:     replSandboxInitCommand,
	})
	r.register(replCommand{
		name:         "/sandbox",
		usage:        "/sandbox [show|storage|clean caches|reset environment|try [command]|allow <kind> <item>|forget <item>]",
		summary:      "inspect sandbox posture; manage workspace profile",
		busySafeWhen: sandboxCommandBusySafe,
		run:          replSandboxCommand,
		complete:     completeSandboxCommand,
	})
	r.register(replCommand{
		name:     "/sessions",
		aliases:  []string{"/resume"},
		usage:    "/sessions",
		summary:  "switch to an open session or resume a saved one",
		busySafe: true,
		run:      replSessionsCommand,
	})
	r.register(replCommand{
		name:    "/reset",
		usage:   "/reset confirm",
		summary: "clear durable conversation history",
		run:     replResetCommand,
	})
	r.register(replCommand{
		name:         "/set",
		usage:        "/set [key [value]]",
		summary:      "show preferences or save a change to this session",
		busySafeWhen: func(args []string) bool { return len(args) < 3 },
		run:          replSetCommand,
		complete:     completeSetCommand,
	})
	r.register(replCommand{
		name:         "/speed",
		usage:        "/speed [default|fast|ultrafast]",
		summary:      "show or change processing speed for this session",
		busySafeWhen: func(args []string) bool { return len(args) == 1 },
		run:          replSpeedCommand,
		complete:     completeSpeedCommand,
	})
	r.register(replCommand{
		name:     "/screenshot",
		usage:    "/screenshot [path]",
		summary:  "write a PNG of the current screen",
		busySafe: true,
		run:      replScreenshotCommand,
	})
	r.register(replCommand{
		name:     "/spawn",
		usage:    "/spawn [--read-only] [--review] <brief>",
		summary:  "start a background swarm member; inspect with /sessions",
		busySafe: true,
		run:      replSpawnCommand,
	})
	r.register(replCommand{
		name:     "/wall",
		usage:    "/wall",
		summary:  "watch the running agents side by side, a pane each",
		busySafe: true,
		run:      replWallCommand,
	})
	r.register(replCommand{
		name:         "/tools",
		usage:        "/tools [list [namespace]|show <name>|restart <server>]",
		summary:      "inspect loaded tools and skills, or restart an MCP server",
		busySafeWhen: toolsCommandBusySafe,
		run:          replToolsCommand,
		complete:     completeToolsCommand,
	})
	// /theme is busySafe because switching a theme mid-turn is exactly what the
	// style epoch exists for: the streaming prefix and every cached row
	// re-resolve on the next frame.
	r.register(replCommand{
		name:     "/theme",
		usage:    "/theme [name]",
		summary:  "pick or name a UI theme and save it for later launches",
		busySafe: true,
		run:      replThemeCommand,
		complete: completeThemeCommand,
	})
	return r
}

func (ctx *ReplCommandContext) configOrDefault() *appconfig.Config {
	if ctx != nil && ctx.config != nil {
		return ctx.config
	}
	return &appconfig.Config{}
}

func (ctx *ReplCommandContext) settingsOrDefault() *appconfig.Settings {
	if ctx != nil && ctx.settings != nil {
		return ctx.settings
	}
	return &appconfig.Settings{}
}

func (ctx *ReplCommandContext) replyLine(line string) error {
	if ctx != nil && ctx.reply != nil {
		return ctx.reply(line)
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

func newManagedReplCommandContext(r *managedREPL) *ReplCommandContext {
	cfg := &appconfig.Config{}
	if r.config != nil {
		cfg = r.config
	}
	return &ReplCommandContext{
		config:              cfg,
		settings:            r.sessionSettings(),
		state:               r.state,
		registry:            DefaultReplCommands,
		reply:               r.replyNotice,
		resetConversation:   r.resetConversation,
		CompactConversation: r.submitCompactTurnLocked,
		StartTurn:           r.submitCommandTurnLocked,
		copyResponse:        r.copyLastResponse,
		openPlanEditor:      r.openEditor,
		StorageWork:         r.startSandboxStorageWork,
		managed:             r,
	}
}

func (r *managedREPL) replyNotice(line string) error {
	r.model.appendNoticeLine(line)
	return nil
}

func (r *managedREPL) replyMarkup(line string) {
	r.model.appendLine(line)
}

func (r *managedREPL) lastTurnSummary() string {
	return r.model.lastTurnSummary()
}

func (r *managedREPL) clearTranscript() error {
	r.model.clearScreen()
	return nil
}

// Commands run on the event loop with the model lock held, so this
// mutates the model directly like reply/clearTranscript do.
func (r *managedREPL) setContextName(name string) {
	r.model.setContextName(name)
	if i := r.visibleTabIndex(); i >= 0 {
		r.tabs[i].name = name
	}
}

func (r *managedREPL) titleChanged() {
	r.refreshSessionTitle(r.visibleTab().viewID(), r.model)
}

// Commands run on the event loop with the model lock held, which is why
// applyTheme does not render itself: the repaint rides this frame.
func (r *managedREPL) themeCommand(name string) []string {
	if name == "" {
		r.openThemePicker()
		return nil
	}
	return r.switchTheme(name)
}

func (r *managedREPL) resetConversation() error {
	if r.state == nil || r.state.Session == nil {
		return fmt.Errorf("no active session")
	}
	queued, err := r.model.materializeQueuedImagesForReset(r.state.Session.Context())
	if err != nil {
		r.model.discardQueuedInputs()
		return fmt.Errorf("preserve queued images: %w", err)
	}
	if err := r.state.Session.Clear(r.state.Session.Context()); err != nil {
		// A queued reset is a barrier. A Clear error means the history
		// was not cleared, so later prompts must not run against the old
		// history. Restore the snapshot only long enough to mark it not sent.
		r.model.queue = queued
		r.model.discardQueuedInputs()
		return err
	}
	r.state.PlanReview = ""
	plan, todos, err := engine.ReadChecklist(r.state.Session.Context(), r.state)
	if err != nil {
		return err
	}
	r.model.setPlanProgress(plan, todos)
	r.model.clearDisplay()
	r.model.clearRestoredDraft()
	r.model.lastOutcome = turnfmt.OutcomeNone
	r.model.lastIn = 0
	r.model.lastOut = 0
	r.model.lastEstimated = false
	r.model.lastCost = turnfmt.Cost{}
	r.model.settledDock = turnDockState{}
	// Keep the epoch moving so an inspector on a wiped item sees the change.
	r.model.displayCatalog = displayCatalog{epoch: r.model.displayCatalog.epoch + 1}
	// The conversation starts over; how its requests are sized
	// does not change.
	r.model.status.contextUsed, r.model.status.contextEstimated = 0, false
	r.model.lastElapsed = 0
	r.model.turnHasOutput = false
	r.model.outcomeLabeled = false
	if err := r.model.restoreQueuedImagesAfterReset(r.state.Session.Context(), queued); err != nil {
		r.model.discardQueuedInputs()
		return fmt.Errorf("restore queued images: %w", err)
	}
	return nil
}

func (r *managedREPL) attachImage(path string) (string, error) {
	img, ok := markdown.ResolveLocalImage(path, "", r.model.imageBaseDir)
	if !ok {
		return "", fmt.Errorf("not a readable local image")
	}
	token := r.model.registerAttachment(img.Path, filepath.Base(img.Path))
	r.model.insertEditorText(token + " ")
	return token, nil
}

func (r *managedREPL) settingsApplied(resized bool) {
	settings := r.sessionSettings()
	if settings == nil {
		return
	}
	r.model.setModelName(settings.Model)
	r.model.status.rememberModel(settings.Model)
	if resized {
		r.model.status.resizeContext(r.state.CurrentBudget(settings))
	}
}

func (r *managedREPL) planChanged(plan *sessions.Plan, todos []sessions.PlanTodo) {
	r.model.setPlanProgress(plan, todos)
}

func (r *managedREPL) toggleWall() {
	r.wallRequested = true
}

func (r *managedREPL) openSwarm(section string) {
	target := tabViewTarget(r.visibleTab())
	target.kind = swarmViewKind
	target.item = section
	r.inspect(target)
}

func NewWriterReplCommandContext(config *appconfig.Config, state *engine.ConversationState, w io.Writer) *ReplCommandContext {
	ctx := &ReplCommandContext{
		Ctx:            context.Background(),
		config:         config,
		state:          state,
		registry:       DefaultReplCommands,
		openPlanEditor: host.OpenExternal,
		reply: func(line string) error {
			_, err := fmt.Fprintln(w, line)
			return err
		},
	}
	ctx.copyResponse = func() error { return copyWriterResponse(ctx, w) }
	if state != nil {
		ctx.settings = &state.Settings
	}
	if state != nil && state.Session != nil {
		ctx.Ctx = state.Session.Context()
		ctx.resetConversation = func() error { return state.Session.Clear(ctx.Ctx) }
	}
	return ctx
}

// Only local display and exit commands bypass baseline initialization.
// Other commands may start agents, load executable tools or change policy.
func startupSafeCommand(line string) bool {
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

func (r *managedREPL) runCommand(line string) (handled, quit bool) {
	if r.state.WorkspaceChangesPending() && !startupSafeCommand(line) {
		r.model.appendNoticeLine("Workspace initialization is still running")
		return true, false
	}
	handled, quit, err := DefaultReplCommands.Dispatch(line, newManagedReplCommandContext(r))
	if err != nil {
		r.model.appendNoticeLine("Error: " + err.Error())
		return true, false
	}
	return handled, quit
}

func replHelpCommand(ctx *ReplCommandContext, args []string) replCommandResult {
	if ctx == nil || ctx.registry == nil {
		return replCommandResult{}
	}
	if ctx.managed != nil {
		if len(args) == 1 && ctx.managed.pickCommandInHost() {
			return replCommandResult{}
		}
		lines, title := ctx.registry.helpLines(), "Help"
		if len(args) > 1 {
			lines, title = ctx.registry.helpFor(args[1]), "Help · "+args[1]
		}
		ctx.managed.openHelp(lines, title)
		return replCommandResult{}
	}
	if len(args) > 1 {
		return replCommandResult{err: ctx.replyLines(ctx.registry.helpFor(args[1]))}
	}
	return replCommandResult{err: ctx.replyLines(ctx.registry.helpLines())}
}

// replScreenshotCommand implements /screenshot: the managed TUI parks a capture
// of the next painted frame and reports the path it wrote, so the command
// returns before any file exists. The fallback REPL has no cell grid and
// reports that instead.
func replScreenshotCommand(ctx *ReplCommandContext, args []string) replCommandResult {
	if ctx == nil || ctx.managed == nil {
		return replCommandResult{err: ctx.replyLine("screenshots require the managed REPL")}
	}
	path := ""
	if len(args) > 1 {
		// Fields-split args lose original spacing; rejoining and reusing the
		// drag-drop splitter recovers a quoted path with spaces.
		if paths := splitDroppedPaths(strings.Join(args[1:], " ")); len(paths) > 0 {
			path = paths[0]
		}
	}
	ctx.managed.requestScreenshot(path)
	return replCommandResult{}
}

func replAttachCommand(ctx *ReplCommandContext, args []string) replCommandResult {
	if len(args) < 2 {
		return replCommandResult{err: ctx.replyLine("usage: /attach <image-path>")}
	}
	if ctx == nil || ctx.managed == nil {
		return replCommandResult{err: ctx.replyLine("attachments require the managed REPL")}
	}
	// Fields-split args lose original spacing; rejoining and reusing the
	// drag-drop splitter recovers quoted and escaped paths with spaces.
	raw := strings.Join(args[1:], " ")
	paths := splitDroppedPaths(raw)
	if len(paths) == 0 {
		paths = []string{raw}
	}
	var lines []string
	for _, path := range paths {
		token, err := ctx.managed.attachImage(path)
		if err != nil {
			lines = append(lines, fmt.Sprintf("attach %s: %v", path, err))
			continue
		}
		lines = append(lines, fmt.Sprintf("attached %s as %s", filepath.Base(path), token))
	}
	return replCommandResult{err: ctx.replyLines(lines)}
}

// replAddDirCommand implements /add-dir: with no argument it lists the
// session's extra read-only directories; with a path it validates the
// candidate against the workspace (the tool registry's execution root, the
// same anchor repository instructions use), appends it to the live sandbox
// config and the session record, and reports the resulting list. The loaded
// bash and shell tools are rebuilt under the widened policy; the reply names
// any running MCP server, which keeps its earlier one. Entries are
// read-only and one-way for the session's lifetime: there is no removal.
func replAddDirCommand(ctx *ReplCommandContext, args []string) replCommandResult {
	if ctx == nil || ctx.state == nil || ctx.state.Session == nil {
		return replCommandResult{err: ctx.replyLine("no active session")}
	}
	if len(args) > 2 {
		return replCommandResult{err: ctx.replyLine("usage: /add-dir [path]")}
	}
	opCtx := ctx.operationContext()
	if len(args) == 1 {
		md, err := ctx.state.Session.GetMetadata(opCtx)
		if err != nil {
			return replCommandResult{err: ctx.replyLine(fmt.Sprintf("add-dir failed: %v", err))}
		}
		if len(md.ExtraReadDirs) == 0 {
			return replCommandResult{err: ctx.replyLine("no extra read-only dirs")}
		}
		return replCommandResult{err: ctx.replyLine("extra read-only dirs: " + strings.Join(md.ExtraReadDirs, ", "))}
	}

	workspace, err := engine.WorkspaceAnchor(ctx.state.ToolRegistry)
	if err != nil {
		return replCommandResult{err: ctx.replyLine(fmt.Sprintf("add-dir failed: resolve working directory: %v", err))}
	}
	canonical, err := sandbox.ValidateExtraReadDir(workspace, args[1])
	if err != nil {
		return replCommandResult{err: ctx.replyLine(err.Error())}
	}
	var merged []string
	if err := engine.UpdateMetadata(opCtx, ctx.state.Session, func(md *sessions.Metadata) {
		md.ExtraReadDirs = sandbox.MergeExtraReadDirs(md.ExtraReadDirs, []string{canonical})
		merged = md.ExtraReadDirs
	}); err != nil {
		return replCommandResult{err: ctx.replyLine(fmt.Sprintf("add-dir failed: %v", err))}
	}
	var change tools.SandboxChange
	if ctx.state.ToolRegistry != nil {
		if change, err = ctx.state.ToolRegistry.AppendBaseReadPaths(canonical); err != nil {
			return replCommandResult{err: ctx.replyLine(fmt.Sprintf("add-dir failed: %v", err))}
		}
	}
	reply := "extra read-only dirs: " + strings.Join(merged, ", ")
	if ctx.state.ToolRegistry != nil && !ctx.state.ToolRegistry.HasSandbox() {
		reply += " (sandboxing is off, so this read-only grant is not enforced)"
	}
	if note := staleServersNote(change.StaleServers); note != "" {
		reply += " (" + note + ")"
	}
	return replCommandResult{err: ctx.replyLine(reply)}
}

// staleServersNote names the running MCP servers a sandbox change does not
// reach, and how to restart them: a server keeps the policy it started with.
func staleServersNote(servers []string) string {
	switch len(servers) {
	case 0:
		return ""
	case 1:
		return "MCP server " + servers[0] + " keeps its earlier sandbox until /tools restart " + servers[0]
	}
	return "MCP servers " + strings.Join(servers, ", ") + " keep their earlier sandbox until /tools restart <server>"
}

func replClearCommand(ctx *ReplCommandContext, args []string) replCommandResult {
	if len(args) != 1 {
		return replCommandResult{err: ctx.replyLine("usage: /clear")}
	}
	if ctx == nil || ctx.managed == nil {
		return replCommandResult{err: ctx.replyLine("display clear unavailable")}
	}
	if err := ctx.managed.clearTranscript(); err != nil {
		return replCommandResult{err: ctx.replyLine(fmt.Sprintf("failed to clear display: %v", err))}
	}
	return replCommandResult{err: ctx.replyLine("display cleared")}
}

func replRenameCommand(ctx *ReplCommandContext, args []string) replCommandResult {
	if len(args) != 2 {
		return replCommandResult{err: ctx.replyLine("usage: /rename <name>")}
	}
	if ctx.state == nil || ctx.state.Session == nil {
		return replCommandResult{err: ctx.replyLine("no active session")}
	}
	opCtx := ctx.operationContext()
	oldName, err := ctx.state.Session.GetName(opCtx)
	if err != nil {
		return replCommandResult{err: ctx.replyLine(fmt.Sprintf("rename failed: %v", err))}
	}
	newName := args[1]
	if err := ctx.state.Session.Rename(opCtx, newName); err != nil {
		return replCommandResult{err: ctx.replyLine(fmt.Sprintf("rename failed: %v", err))}
	}
	if ctx.managed != nil {
		ctx.managed.setContextName(newName)
	}
	return replCommandResult{err: ctx.replyLine(fmt.Sprintf("renamed context '%s' to '%s'", oldName, newName))}
}

func replTitleCommand(ctx *ReplCommandContext, args []string) replCommandResult {
	if len(args) < 2 {
		if ctx != nil && ctx.managed != nil {
			ctx.managed.editTitle()
			return replCommandResult{}
		}
		return replCommandResult{err: ctx.replyLine("usage: /title <text>")}
	}
	if ctx.state == nil || ctx.state.Session == nil {
		return replCommandResult{err: ctx.replyLine("no active session")}
	}
	setter, ok := ctx.state.Session.(sessions.TitleSession)
	if !ok {
		return replCommandResult{err: ctx.replyLine("session titles are unavailable")}
	}
	if _, err := setter.SetTitle(ctx.operationContext(), strings.Join(args[1:], " "), sessions.TitleSourceUser); err != nil {
		return replCommandResult{err: ctx.replyLine("title update failed: " + err.Error())}
	}
	if ctx.managed != nil {
		ctx.managed.titleChanged()
	}
	return replCommandResult{}
}

func replResetCommand(ctx *ReplCommandContext, args []string) replCommandResult {
	if len(args) != 2 || args[1] != "confirm" {
		return replCommandResult{err: ctx.replyLine("reset clears durable conversation history; run /reset confirm")}
	}
	if ctx == nil || ctx.resetConversation == nil {
		return replCommandResult{err: ctx.replyLine("conversation reset unavailable")}
	}
	if err := ctx.resetConversation(); err != nil {
		return replCommandResult{err: ctx.replyLine(fmt.Sprintf("failed to reset conversation: %v", err))}
	}
	return replCommandResult{err: ctx.replyLine("conversation reset")}
}

// uiCommand runs an argument-free command that opens a TUI surface: run
// invokes the operation on the managed TUI, and unavailable is the reply when
// no managed TUI is attached.
func uiCommand(ctx *ReplCommandContext, args []string, usage, unavailable string, run func(managedCommandUI)) replCommandResult {
	if len(args) != 1 {
		return replCommandResult{err: ctx.replyLine("usage: " + usage)}
	}
	if ctx == nil || ctx.managed == nil {
		return replCommandResult{err: ctx.replyLine(unavailable)}
	}
	run(ctx.managed)
	return replCommandResult{}
}

func replWallCommand(ctx *ReplCommandContext, args []string) replCommandResult {
	return uiCommand(ctx, args, "/wall", "the agent wall is available only in the managed TUI", managedCommandUI.toggleWall)
}

const setupFormUnavailable = "setup form is available only in the managed TUI; edit " + appconfig.UserConfigDisplayPath + " or set POLLYTOOL_* variables"

func replModelCommand(ctx *ReplCommandContext, args []string) replCommandResult {
	if len(args) == 1 && ctx != nil && ctx.managed != nil && ctx.managed.pickModelInHost() {
		return replCommandResult{}
	}
	return uiCommand(ctx, args, "/model", setupFormUnavailable+"; use /set model provider/model for this session", managedCommandUI.openSetupForm)
}

func replSetupCommand(ctx *ReplCommandContext, args []string) replCommandResult {
	return uiCommand(ctx, args, "/setup", setupFormUnavailable, managedCommandUI.openSetupForm)
}

func replKeysCommand(ctx *ReplCommandContext, args []string) replCommandResult {
	return uiCommand(ctx, args, "/keys", setupFormUnavailable, managedCommandUI.openKeyManager)
}

func replSessionsCommand(ctx *ReplCommandContext, args []string) replCommandResult {
	return uiCommand(ctx, args, "/sessions", "session picker is available only in the managed TUI", managedCommandUI.openSessionsPicker)
}

func replNewCommand(ctx *ReplCommandContext, args []string) replCommandResult {
	return uiCommand(ctx, args, "/new", "multiple open sessions are available only in the managed TUI", managedCommandUI.requestNewTabLocked)
}

func replCloseCommand(ctx *ReplCommandContext, args []string) replCommandResult {
	return uiCommand(ctx, args, "/close", "multiple open sessions are available only in the managed TUI", managedCommandUI.requestCloseTabLocked)
}

func replSpawnCommand(ctx *ReplCommandContext, args []string) replCommandResult {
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
		return replCommandResult{err: ctx.replyLine("usage: /spawn [--read-only] [--review] <brief>")}
	}
	if ctx == nil || ctx.managed == nil {
		return replCommandResult{err: ctx.replyLine("agents are available only in the managed TUI")}
	}
	ctx.managed.requestSpawnLocked(subagent.Request{Task: brief, Label: turnui.SpawnLabel("", brief), ReadOnly: readOnly, Review: review})
	return replCommandResult{}
}

// resizesRequests reports whether setting key changes how the session's
// requests are sized: its model, or its context or output limit.
func resizesRequests(key string) bool {
	switch key {
	case "model", "modelhost", "maxcontext", "maxtokens":
		return true
	}
	return false
}

func replContextCommand(ctx *ReplCommandContext, args []string) replCommandResult {
	if len(args) > 2 || len(args) == 2 && args[1] != "text" {
		return replCommandResult{err: ctx.replyLine("usage: /context [text]")}
	}
	if len(args) == 1 && ctx != nil && ctx.managed != nil {
		ctx.managed.openContextPopover()
		return replCommandResult{}
	}
	return replCommandResult{err: ctx.replyLines(contextDetails(ctx))}
}

func completeContextCommand(_ *ReplCommandContext, fields []string, prefix string) []string {
	if completionArgPos(fields, prefix) != 1 {
		return nil
	}
	return matchingWords([]string{"text"}, prefix)
}

// contextDetails is the full /context text report, also the line-mode default.
func contextDetails(ctx *ReplCommandContext) []string {
	if ctx == nil || ctx.state == nil || ctx.state.Session == nil {
		return []string{"no active session"}
	}
	settings := ctx.settingsOrDefault()
	s := ctx.state.Session
	opCtx := ctx.operationContext()
	name, err := s.GetName(opCtx)
	if err != nil {
		return []string{fmt.Sprintf("context unavailable: %v", err)}
	}
	lines := []string{"context: " + name}
	if display := ctx.state.DisplayContract; display != "" {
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
	if budget := ctx.state.CurrentBudget(settings); budget != nil {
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
	if ctx.managed != nil {
		if turn := ctx.managed.lastTurnSummary(); turn != "" {
			lines = append(lines, "last turn: "+turn)
		}
	}
	if n := len(lines); lines[n-1] != "" {
		lines = append(lines, "")
	}
	stats, err := engine.ContextStats(opCtx, ctx.config, ctx.state, history)
	if err != nil {
		return append(lines, fmt.Sprintf("message stats unavailable: %v", err))
	}
	toolCalls := 0
	for _, message := range history {
		toolCalls += len(message.ToolCalls)
	}
	return append(append(lines, stats...), fmt.Sprintf("tool calls: %d", toolCalls))
}

func replEffortCommand(ctx *ReplCommandContext, args []string) replCommandResult {
	if len(args) > 2 {
		return replCommandResult{err: ctx.replyLine("usage: /effort [value]")}
	}
	return replSetCommand(ctx, append([]string{"/set", "effort"}, args[1:]...))
}

func completeEffortCommand(ctx *ReplCommandContext, fields []string, prefix string) []string {
	return completeSetCommand(ctx, append([]string{"/set", "effort"}, fields[1:]...), prefix)
}

func replSpeedCommand(ctx *ReplCommandContext, args []string) replCommandResult {
	if len(args) > 2 {
		return replCommandResult{err: ctx.replyLine("usage: /speed [default|fast|ultrafast]")}
	}
	return replSetCommand(ctx, append([]string{"/set", "speed"}, args[1:]...))
}

func completeSpeedCommand(ctx *ReplCommandContext, fields []string, prefix string) []string {
	return completeSetCommand(ctx, append([]string{"/set", "speed"}, fields[1:]...), prefix)
}

func completeSetCommand(ctx *ReplCommandContext, fields []string, prefix string) []string {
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
func replSetCommand(ctx *ReplCommandContext, args []string) replCommandResult {
	if len(args) >= 2 {
		switch args[1] {
		case "display":
			return replCommandResult{err: ctx.replyLine("display is status, not a preference; use /context text")}
		case "sandbox":
			return replCommandResult{err: ctx.replyLine("sandbox is workspace status and policy, not a session preference; use /sandbox")}
		}
	}
	switch len(args) {
	case 1:
		lines := []string{"session preferences (changes saved to this session, not launch defaults):"}
		for _, k := range appconfig.ReplSettableKeys {
			v, _ := replSettingValue(ctx, k)
			lines = append(lines, fmt.Sprintf("  %s: %s", k, v))
		}
		lines = append(lines, "", "launch-only preferences (read-only here; change with launch flags):")
		for _, k := range appconfig.ReplLaunchOnlyKeys {
			v, _ := replSettingValue(ctx, k)
			lines = append(lines, fmt.Sprintf("  %s: %s", k, v))
		}
		return replCommandResult{err: ctx.replyLines(lines)}
	case 2:
		value, ok := replSettingValue(ctx, args[1])
		if !ok {
			return replCommandResult{err: ctx.replyLine("unknown key: " + args[1] + " (keys: " + strings.Join(appconfig.ReplSettingKeys, ", ") + ")")}
		}
		spec, _ := appconfig.SettingSpecFor(args[1])
		if spec.Parse == nil {
			value += " (launch-only; use --" + spec.Key + " at launch)"
		}
		return replCommandResult{err: ctx.replyLine(args[1] + ": " + value)}
	case 3:
		if ctx == nil || ctx.settings == nil {
			return replCommandResult{err: ctx.replyLine("settings unavailable")}
		}
		line, err := applyAndPersistSetting(ctx, args[1], args[2])
		if err != nil {
			return replCommandResult{err: ctx.replyLine(err.Error())}
		}
		return replCommandResult{err: ctx.replyLine(line)}
	default:
		return replCommandResult{err: ctx.replyLine("usage: /set [key [value]]. settable: " + strings.Join(appconfig.ReplSettableKeys, ", "))}
	}
}

func applyAndPersistSetting(ctx *ReplCommandContext, key, value string) (string, error) {
	if ctx == nil || ctx.settings == nil {
		return "", fmt.Errorf("settings unavailable")
	}
	candidate := ctx.settings.Clone()
	if err := ParseReplSetting(ctx, &candidate, key, value); err != nil {
		return "", err
	}
	if err := applyReplSettings(ctx, candidate, key); err != nil {
		return "", err
	}
	spec, _ := appconfig.SettingSpecFor(key)
	return spec.Key + ": " + spec.Show(ctx.settingContext(), ctx.settings) + " (" + replSettingsScope(ctx) + ")", nil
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
func applyReplSettings(ctx *ReplCommandContext, candidate appconfig.Settings, keys ...string) error {
	old := *ctx.settings
	*ctx.settings = candidate
	if err := persistReplSettings(ctx); err != nil {
		*ctx.settings = old
		return fmt.Errorf("settings unchanged: saving to this session failed: %w", err)
	}
	resized := false
	for _, key := range keys {
		spec, _ := appconfig.SettingSpecFor(key)
		if spec.PostReplSet != nil {
			spec.PostReplSet(ctx.settingContext(), ctx.settings)
		}
		resized = resized || resizesRequests(spec.Key)
	}
	if ctx.managed != nil {
		ctx.managed.settingsApplied(resized)
	}
	return nil
}

func replSettingsScope(ctx *ReplCommandContext) string {
	if ctx.state == nil || ctx.state.Session == nil {
		return "applied for this run; no session to save"
	}
	return "saved to this session"
}

// persistReplSettings writes the resolved settings back to session metadata —
// the same fields updateContextInfo records at startup — so a /set survives
// into the next launch of this context.
func persistReplSettings(ctx *ReplCommandContext) error {
	if ctx.state == nil || ctx.state.Session == nil {
		return nil
	}
	settings := ctx.settingsOrDefault()
	// What /set can change, /set must persist: every settable row reaches
	// metadata here, or the change would silently die at relaunch.
	return engine.UpdateMetadata(ctx.operationContext(), ctx.state.Session, func(md *sessions.Metadata) {
		for _, spec := range appconfig.SettingSpecs {
			if spec.Parse != nil {
				spec.ToMeta(settings, md)
			}
		}
	})
}

func replSettingValue(ctx *ReplCommandContext, key string) (string, bool) {
	spec, ok := appconfig.SettingSpecFor(key)
	if !ok || spec.Show == nil {
		return "", false
	}
	return spec.Show(ctx.settingContext(), ctx.settingsOrDefault()), true
}

func completeHelpCommand(ctx *ReplCommandContext, fields []string, prefix string) []string {
	if completionArgPos(fields, prefix) != 1 || ctx == nil || ctx.registry == nil {
		return nil
	}
	return matchingWords(ctx.registry.commandNames(), prefix)
}
