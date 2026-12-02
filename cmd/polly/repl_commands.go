package main

import (
	"context"
	"fmt"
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

type replCommandContext struct {
	ctx    context.Context
	config *Config
	// settings are the session the commands act on: /set reads, changes,
	// and persists them. Nil when no session is attached, which
	// makes /set report that settings are unavailable.
	settings *Settings
	state    *conversationState
	registry *replCommandRegistry
	reply    func(string) error
	// replyMarkup, when set, appends a line that carries its own styling
	// (two-tone help rows); the line frontend leaves it nil and gets plain text.
	replyMarkup func(string)

	// Interactive-only operations are callbacks so the command parser stays
	// independent of the managed REPL's turn state. The fallback REPL
	// leaves them nil; handlers report that the operation is unavailable.
	clearTranscript     func() error
	resetConversation   func() error
	compactConversation func() error
	// settingsApplied lets the interactive REPL refresh UI derived from config
	// (e.g. the status-row model name) after /set mutates it; resized reports
	// a change to how requests are sized (see resizesRequests).
	settingsApplied func(resized bool)
	// lastTurn describes the latest settled turn for the context text report: its time,
	// tokens and cost, which the transcript no longer repeats. Nil or ""
	// when nothing is known.
	lastTurn func() string
	// sandboxChanged lets it refresh the sandbox posture it shows after
	// /sandbox changed the workspace profile.
	sandboxChanged func()
	// sandboxTry opens the /sandbox try dialog and runs its first trial, and
	// pickSandboxTry opens a choice of commands to try; the managed TUI sets
	// both, and the fallback REPL reviews a trial in text instead.
	sandboxTry     func(*sandboxTry)
	pickSandboxTry func(commands []string)
	// readInput reads a line of the user's answer to a command that asks.
	// The fallback REPL sets it when stdin is a terminal; nil means nothing
	// can be asked.
	readInput func(prompt string) (string, error)
	// line is the command line as typed, for a command that takes the rest
	// of it verbatim; dispatch sets it.
	line string
	// startTurn starts a turn on a user message a command composed, showing
	// display as its prompt: the managed TUI queues it, and the fallback
	// REPL runs it before the command returns. /sandbox-init starts its turn
	// so.
	startTurn func(display string, msg messages.ChatMessage) error
	// attachImage validates a local image, registers it, and inserts its
	// "[image #N]" token into the composer, returning the token.
	attachImage func(path string) (string, error)
	// setContextName updates the UI's displayed context name after /rename.
	setContextName func(name string)
	titleChanged   func()
	// captureScreen parks a /screenshot of the next painted frame. The managed
	// TUI sets it; the fallback REPL has no cell grid to capture and leaves it
	// nil, so /screenshot reports that it is unavailable.
	captureScreen func(path string)
	// copyResponse copies the last completed answer through the frontend's
	// terminal clipboard support, without including live streaming text.
	copyResponse func() error
	// themeCommand runs /theme inside the managed TUI: with a name it switches
	// the session's theme through the one apply path, with "" it lists what is
	// available. The fallback/writer context leaves it nil — it has no color
	// table to keep a switch in — and the handler then reports that /theme is
	// unavailable instead of applying a theme it cannot hold onto.
	themeCommand func(name string) []string
	// Picker and inspector callbacks are managed-TUI operations. Keeping
	// them out of command parsing lets the fallback REPL retain text reports.
	planChanged        func(*sessions.Plan, []sessions.PlanTodo)
	planBusy           func() bool
	openPlanEditor     func(path string) error
	openTodoPanel      func()
	openContextPopover func()
	openHelp           func([]string, string)
	// pickCommand lists the commands where the terminal's host has a list of
	// its own, and reports whether it did; pickModel does the same for the
	// provider's models, and editTitle asks for the session's title.
	pickCommand        func() bool
	pickModel          func() bool
	editTitle          func()
	openKeyManager     func()
	openSetup          func()
	openSessionsPicker func()
	// openLogin opens the /login dialog; the fallback REPL signs in as
	// text instead.
	openLogin func(provider string, device bool)
	// Tab callbacks are managed-TUI operations too; the fallback REPL holds
	// one session and leaves them nil.
	newTab     func()
	closeTab   func()
	spawnAgent func(subagent.Request)
	// toggleWall opens or closes the agent wall.
	toggleWall func()
	openSwarm  func(string)
	// Maintenance may wait for automatic release; the TUI runs it off-screen.
	swarmMaintenance func(label, success string, run func(context.Context) error) error
	storageWork      func(label string, run func(context.Context) ([]string, error)) error
}

func (c *replCommandContext) operationContext() context.Context {
	if c != nil && c.ctx != nil {
		return c.ctx
	}
	if c != nil && c.state != nil && c.state.session != nil {
		return c.state.session.Context()
	}
	return context.Background()
}

var defaultReplCommands = newDefaultReplCommandRegistry()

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
		run: func(*replCommandContext, []string) replCommandResult {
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

func (ctx *replCommandContext) configOrDefault() *Config {
	if ctx != nil && ctx.config != nil {
		return ctx.config
	}
	return &Config{}
}

func (ctx *replCommandContext) settingsOrDefault() *Settings {
	if ctx != nil && ctx.settings != nil {
		return ctx.settings
	}
	return &Settings{}
}

func (ctx *replCommandContext) replyLine(line string) error {
	if ctx != nil && ctx.reply != nil {
		return ctx.reply(line)
	}
	return nil
}

func (ctx *replCommandContext) replyLines(lines []string) error {
	for _, line := range lines {
		if err := ctx.replyLine(line); err != nil {
			return err
		}
	}
	return nil
}

func newManagedReplCommandContext(r *managedREPL) *replCommandContext {
	cfg := &Config{}
	if r.config != nil {
		cfg = r.config
	}
	settings := r.sessionSettings()
	return &replCommandContext{
		config:           cfg,
		settings:         settings,
		state:            r.state,
		registry:         defaultReplCommands,
		swarmMaintenance: r.startSwarmMaintenance,
		storageWork:      r.startSandboxStorageWork,
		reply: func(line string) error {
			r.model.appendNoticeLine(line)
			return nil
		},
		replyMarkup: r.model.appendLine,
		lastTurn:    r.model.lastTurnSummary,
		clearTranscript: func() error {
			r.model.clearScreen()
			return nil
		},
		// Commands run on the event loop with the model lock held, so this
		// mutates the model directly like reply/clearTranscript do.
		setContextName: func(name string) {
			r.model.setContextName(name)
			if i := r.visibleTabIndex(); i >= 0 {
				r.tabs[i].name = name
			}
		},
		titleChanged: func() {
			r.refreshSessionTitle(r.visibleTab().viewID(), r.model)
		},
		captureScreen: r.requestScreenshot,
		copyResponse:  r.copyLastResponse,
		// Commands run on the event loop with the model lock held, which is why
		// applyTheme does not render itself: the repaint rides this frame.
		themeCommand: func(name string) []string {
			if name == "" {
				r.openThemePicker()
				return nil
			}
			return r.switchTheme(name)
		},
		resetConversation: func() error {
			if r.state == nil || r.state.session == nil {
				return fmt.Errorf("no active session")
			}
			queued, err := r.model.materializeQueuedImagesForReset(r.state.session.Context())
			if err != nil {
				r.model.discardQueuedInputs()
				return fmt.Errorf("preserve queued images: %w", err)
			}
			if err := r.state.session.Clear(r.state.session.Context()); err != nil {
				// A queued reset is a barrier. A Clear error means the history
				// was not cleared, so later prompts must not run against the old
				// history. Restore the snapshot only long enough to mark it not sent.
				r.model.queue = queued
				r.model.discardQueuedInputs()
				return err
			}
			r.state.planReview = ""
			plan, todos, err := readChecklist(r.state.session.Context(), r.state)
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
			if err := r.model.restoreQueuedImagesAfterReset(r.state.session.Context(), queued); err != nil {
				r.model.discardQueuedInputs()
				return fmt.Errorf("restore queued images: %w", err)
			}
			return nil
		},
		attachImage: func(path string) (string, error) {
			img, ok := markdown.ResolveLocalImage(path, "", r.model.imageBaseDir)
			if !ok {
				return "", fmt.Errorf("not a readable local image")
			}
			token := r.model.registerAttachment(img.Path, filepath.Base(img.Path))
			r.model.insertEditorText(token + " ")
			return token, nil
		},
		settingsApplied: func(resized bool) {
			if settings == nil {
				return
			}
			r.model.setModelName(settings.Model)
			r.model.status.rememberModel(settings.Model)
			if resized {
				r.model.status.resizeContext(r.state.currentBudget(settings))
			}
		},
		sandboxChanged:      r.refreshSandboxPosture,
		sandboxTry:          r.openSandboxTry,
		pickSandboxTry:      r.openSandboxTryPicker,
		compactConversation: r.submitCompactTurnLocked,
		planBusy:            r.planBusy,
		planChanged:         r.model.setPlanProgress,
		openTodoPanel:       r.openTodoPanel,
		openPlanEditor:      r.openEditor,
		startTurn:           r.submitCommandTurnLocked,
		openContextPopover:  r.openContextPopover,
		openHelp:            r.openHelp,
		pickCommand:         r.pickCommandInHost,
		pickModel:           r.pickModelInHost,
		editTitle:           r.editTitle,
		openKeyManager:      r.openKeyManager,
		openLogin:           r.openLogin,
		openSetup:           r.openSetupForm,
		openSessionsPicker:  r.openSessionsPicker,
		newTab:              r.requestNewTabLocked,
		closeTab:            r.requestCloseTabLocked,
		spawnAgent:          r.requestSpawnLocked,
		toggleWall:          func() { r.wallRequested = true },
		openSwarm: func(section string) {
			target := tabViewTarget(r.visibleTab())
			target.kind = swarmViewKind
			target.item = section
			r.inspect(target)
		},
	}
}

func newWriterReplCommandContext(config *Config, state *conversationState, w io.Writer) *replCommandContext {
	ctx := &replCommandContext{
		ctx:            context.Background(),
		config:         config,
		state:          state,
		registry:       defaultReplCommands,
		openPlanEditor: openExternal,
		reply: func(line string) error {
			_, err := fmt.Fprintln(w, line)
			return err
		},
	}
	ctx.copyResponse = func() error { return copyWriterResponse(ctx, w) }
	if state != nil {
		ctx.settings = &state.settings
	}
	if state != nil && state.session != nil {
		ctx.ctx = state.session.Context()
		ctx.resetConversation = func() error { return state.session.Clear(ctx.ctx) }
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
	if r.state.workspaceChangesPending() && !startupSafeCommand(line) {
		r.model.appendNoticeLine("Workspace initialization is still running")
		return true, false
	}
	handled, quit, err := defaultReplCommands.dispatch(line, newManagedReplCommandContext(r))
	if err != nil {
		r.model.appendNoticeLine("Error: " + err.Error())
		return true, false
	}
	return handled, quit
}

func replHelpCommand(ctx *replCommandContext, args []string) replCommandResult {
	if ctx == nil || ctx.registry == nil {
		return replCommandResult{}
	}
	if ctx.openHelp != nil {
		if len(args) == 1 && ctx.pickCommand != nil && ctx.pickCommand() {
			return replCommandResult{}
		}
		lines, title := ctx.registry.helpLines(), "Help"
		if len(args) > 1 {
			lines, title = ctx.registry.helpFor(args[1]), "Help · "+args[1]
		}
		ctx.openHelp(lines, title)
		return replCommandResult{}
	}
	if len(args) > 1 {
		return replCommandResult{err: ctx.replyLines(ctx.registry.helpFor(args[1]))}
	}
	if ctx.replyMarkup != nil {
		for _, line := range ctx.registry.helpLinesStyled(true) {
			ctx.replyMarkup(line)
		}
		return replCommandResult{}
	}
	return replCommandResult{err: ctx.replyLines(ctx.registry.helpLines())}
}

// replScreenshotCommand implements /screenshot: the managed TUI parks a capture
// of the next painted frame and reports the path it wrote, so the command
// returns before any file exists. The fallback REPL has no cell grid and
// reports that instead.
func replScreenshotCommand(ctx *replCommandContext, args []string) replCommandResult {
	if ctx == nil || ctx.captureScreen == nil {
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
	ctx.captureScreen(path)
	return replCommandResult{}
}

func replAttachCommand(ctx *replCommandContext, args []string) replCommandResult {
	if len(args) < 2 {
		return replCommandResult{err: ctx.replyLine("usage: /attach <image-path>")}
	}
	if ctx == nil || ctx.attachImage == nil {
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
		token, err := ctx.attachImage(path)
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
func replAddDirCommand(ctx *replCommandContext, args []string) replCommandResult {
	if ctx == nil || ctx.state == nil || ctx.state.session == nil {
		return replCommandResult{err: ctx.replyLine("no active session")}
	}
	if len(args) > 2 {
		return replCommandResult{err: ctx.replyLine("usage: /add-dir [path]")}
	}
	opCtx := ctx.operationContext()
	if len(args) == 1 {
		md, err := ctx.state.session.GetMetadata(opCtx)
		if err != nil {
			return replCommandResult{err: ctx.replyLine(fmt.Sprintf("add-dir failed: %v", err))}
		}
		if len(md.ExtraReadDirs) == 0 {
			return replCommandResult{err: ctx.replyLine("no extra read-only dirs")}
		}
		return replCommandResult{err: ctx.replyLine("extra read-only dirs: " + strings.Join(md.ExtraReadDirs, ", "))}
	}

	workspace, err := workspaceAnchor(ctx.state.toolRegistry)
	if err != nil {
		return replCommandResult{err: ctx.replyLine(fmt.Sprintf("add-dir failed: resolve working directory: %v", err))}
	}
	canonical, err := sandbox.ValidateExtraReadDir(workspace, args[1])
	if err != nil {
		return replCommandResult{err: ctx.replyLine(err.Error())}
	}
	var merged []string
	if err := updateMetadata(opCtx, ctx.state.session, func(md *sessions.Metadata) {
		md.ExtraReadDirs = sandbox.MergeExtraReadDirs(md.ExtraReadDirs, []string{canonical})
		merged = md.ExtraReadDirs
	}); err != nil {
		return replCommandResult{err: ctx.replyLine(fmt.Sprintf("add-dir failed: %v", err))}
	}
	var change tools.SandboxChange
	if ctx.state.toolRegistry != nil {
		if change, err = ctx.state.toolRegistry.AppendBaseReadPaths(canonical); err != nil {
			return replCommandResult{err: ctx.replyLine(fmt.Sprintf("add-dir failed: %v", err))}
		}
	}
	reply := "extra read-only dirs: " + strings.Join(merged, ", ")
	if ctx.state.toolRegistry != nil && !ctx.state.toolRegistry.HasSandbox() {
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

func replClearCommand(ctx *replCommandContext, args []string) replCommandResult {
	if len(args) != 1 {
		return replCommandResult{err: ctx.replyLine("usage: /clear")}
	}
	if ctx == nil || ctx.clearTranscript == nil {
		return replCommandResult{err: ctx.replyLine("display clear unavailable")}
	}
	if err := ctx.clearTranscript(); err != nil {
		return replCommandResult{err: ctx.replyLine(fmt.Sprintf("failed to clear display: %v", err))}
	}
	return replCommandResult{err: ctx.replyLine("display cleared")}
}

func replRenameCommand(ctx *replCommandContext, args []string) replCommandResult {
	if len(args) != 2 {
		return replCommandResult{err: ctx.replyLine("usage: /rename <name>")}
	}
	if ctx.state == nil || ctx.state.session == nil {
		return replCommandResult{err: ctx.replyLine("no active session")}
	}
	opCtx := ctx.operationContext()
	oldName, err := ctx.state.session.GetName(opCtx)
	if err != nil {
		return replCommandResult{err: ctx.replyLine(fmt.Sprintf("rename failed: %v", err))}
	}
	newName := args[1]
	if err := ctx.state.session.Rename(opCtx, newName); err != nil {
		return replCommandResult{err: ctx.replyLine(fmt.Sprintf("rename failed: %v", err))}
	}
	if ctx.setContextName != nil {
		ctx.setContextName(newName)
	}
	return replCommandResult{err: ctx.replyLine(fmt.Sprintf("renamed context '%s' to '%s'", oldName, newName))}
}

func replTitleCommand(ctx *replCommandContext, args []string) replCommandResult {
	if len(args) < 2 {
		if ctx != nil && ctx.editTitle != nil {
			ctx.editTitle()
			return replCommandResult{}
		}
		return replCommandResult{err: ctx.replyLine("usage: /title <text>")}
	}
	if ctx.state == nil || ctx.state.session == nil {
		return replCommandResult{err: ctx.replyLine("no active session")}
	}
	setter, ok := ctx.state.session.(sessions.TitleSession)
	if !ok {
		return replCommandResult{err: ctx.replyLine("session titles are unavailable")}
	}
	if _, err := setter.SetTitle(ctx.operationContext(), strings.Join(args[1:], " "), sessions.TitleSourceUser); err != nil {
		return replCommandResult{err: ctx.replyLine("title update failed: " + err.Error())}
	}
	if ctx.titleChanged != nil {
		ctx.titleChanged()
	}
	return replCommandResult{}
}

func replResetCommand(ctx *replCommandContext, args []string) replCommandResult {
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

// uiCommand runs an argument-free command that opens a TUI surface: pick
// names the context callback, nil outside the managed TUI, and unavailable
// is the reply then.
func uiCommand(ctx *replCommandContext, args []string, usage, unavailable string, pick func(*replCommandContext) func()) replCommandResult {
	if len(args) != 1 {
		return replCommandResult{err: ctx.replyLine("usage: " + usage)}
	}
	var open func()
	if ctx != nil {
		open = pick(ctx)
	}
	if open == nil {
		return replCommandResult{err: ctx.replyLine(unavailable)}
	}
	open()
	return replCommandResult{}
}

func replWallCommand(ctx *replCommandContext, args []string) replCommandResult {
	return uiCommand(ctx, args, "/wall", "the agent wall is available only in the managed TUI", func(ctx *replCommandContext) func() { return ctx.toggleWall })
}

const setupFormUnavailable = "setup form is available only in the managed TUI; edit " + userConfigDisplayPath + " or set POLLYTOOL_* variables"

func replModelCommand(ctx *replCommandContext, args []string) replCommandResult {
	if len(args) == 1 && ctx != nil && ctx.pickModel != nil && ctx.pickModel() {
		return replCommandResult{}
	}
	return uiCommand(ctx, args, "/model", setupFormUnavailable+"; use /set model provider/model for this session", func(ctx *replCommandContext) func() { return ctx.openSetup })
}

func replSetupCommand(ctx *replCommandContext, args []string) replCommandResult {
	return uiCommand(ctx, args, "/setup", setupFormUnavailable, func(ctx *replCommandContext) func() { return ctx.openSetup })
}

func replKeysCommand(ctx *replCommandContext, args []string) replCommandResult {
	return uiCommand(ctx, args, "/keys", setupFormUnavailable, func(ctx *replCommandContext) func() { return ctx.openKeyManager })
}

func replSessionsCommand(ctx *replCommandContext, args []string) replCommandResult {
	return uiCommand(ctx, args, "/sessions", "session picker is available only in the managed TUI", func(ctx *replCommandContext) func() { return ctx.openSessionsPicker })
}

func replNewCommand(ctx *replCommandContext, args []string) replCommandResult {
	return uiCommand(ctx, args, "/new", "multiple open sessions are available only in the managed TUI", func(ctx *replCommandContext) func() { return ctx.newTab })
}

func replCloseCommand(ctx *replCommandContext, args []string) replCommandResult {
	return uiCommand(ctx, args, "/close", "multiple open sessions are available only in the managed TUI", func(ctx *replCommandContext) func() { return ctx.closeTab })
}

func replSpawnCommand(ctx *replCommandContext, args []string) replCommandResult {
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
	if ctx == nil || ctx.spawnAgent == nil {
		return replCommandResult{err: ctx.replyLine("agents are available only in the managed TUI")}
	}
	ctx.spawnAgent(subagent.Request{Task: brief, Label: spawnLabel("", brief), ReadOnly: readOnly, Review: review})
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

func replContextCommand(ctx *replCommandContext, args []string) replCommandResult {
	if len(args) > 2 || len(args) == 2 && args[1] != "text" {
		return replCommandResult{err: ctx.replyLine("usage: /context [text]")}
	}
	if len(args) == 1 && ctx != nil && ctx.openContextPopover != nil {
		ctx.openContextPopover()
		return replCommandResult{}
	}
	return replCommandResult{err: ctx.replyLines(contextDetails(ctx))}
}

func completeContextCommand(_ *replCommandContext, fields []string, prefix string) []string {
	if completionArgPos(fields, prefix) != 1 {
		return nil
	}
	return matchingWords([]string{"text"}, prefix)
}

// contextDetails is the full /context text report, also the line-mode default.
func contextDetails(ctx *replCommandContext) []string {
	if ctx == nil || ctx.state == nil || ctx.state.session == nil {
		return []string{"no active session"}
	}
	settings := ctx.settingsOrDefault()
	s := ctx.state.session
	opCtx := ctx.operationContext()
	name, err := s.GetName(opCtx)
	if err != nil {
		return []string{fmt.Sprintf("context unavailable: %v", err)}
	}
	lines := []string{"context: " + name}
	if display := ctx.state.displayContract; display != "" {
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
	if budget := ctx.state.currentBudget(settings); budget != nil {
		lines = append(lines, budget.Details(settings.CompactModel)...)
	} else if limit := settings.contextLimit(0); limit > 0 {
		lines = append(lines, "input budget: at most "+turnfmt.HumanizeTokens(limit), "")
	} else {
		lines = append(lines, "input budget: unlimited", "")
	}
	history, err := s.GetHistory(opCtx)
	if err != nil {
		return []string{fmt.Sprintf("context unavailable: %v", err)}
	}
	if size, ok := lastCountedSize(history); ok {
		lines = append(lines, "request: "+turnfmt.HumanizeTokens(size)+" (provider count)")
	}
	if ctx.lastTurn != nil {
		if turn := ctx.lastTurn(); turn != "" {
			lines = append(lines, "last turn: "+turn)
		}
	}
	if n := len(lines); lines[n-1] != "" {
		lines = append(lines, "")
	}
	stats, err := contextStats(opCtx, ctx.config, ctx.state, history)
	if err != nil {
		return append(lines, fmt.Sprintf("message stats unavailable: %v", err))
	}
	toolCalls := 0
	for _, message := range history {
		toolCalls += len(message.ToolCalls)
	}
	return append(append(lines, stats...), fmt.Sprintf("tool calls: %d", toolCalls))
}

func replEffortCommand(ctx *replCommandContext, args []string) replCommandResult {
	if len(args) > 2 {
		return replCommandResult{err: ctx.replyLine("usage: /effort [value]")}
	}
	return replSetCommand(ctx, append([]string{"/set", "effort"}, args[1:]...))
}

func completeEffortCommand(ctx *replCommandContext, fields []string, prefix string) []string {
	return completeSetCommand(ctx, append([]string{"/set", "effort"}, fields[1:]...), prefix)
}

func replSpeedCommand(ctx *replCommandContext, args []string) replCommandResult {
	if len(args) > 2 {
		return replCommandResult{err: ctx.replyLine("usage: /speed [default|fast|ultrafast]")}
	}
	return replSetCommand(ctx, append([]string{"/set", "speed"}, args[1:]...))
}

func completeSpeedCommand(ctx *replCommandContext, fields []string, prefix string) []string {
	return completeSetCommand(ctx, append([]string{"/set", "speed"}, fields[1:]...), prefix)
}

func completeSetCommand(ctx *replCommandContext, fields []string, prefix string) []string {
	switch completionArgPos(fields, prefix) {
	case 1:
		return matchingWords(replSettingKeys, prefix)
	case 2:
		spec, ok := settingSpecFor(fields[1])
		if !ok {
			return nil
		}
		if spec.setWordsFor != nil && ctx != nil {
			return matchingWords(spec.setWordsFor(ctx), prefix)
		}
		if spec.setWords != nil {
			return matchingWords(spec.setWords, prefix)
		}
	}
	return nil
}

// replSetCommand shows every setting, one setting, or changes one: /set,
// /set key, /set key value.
func replSetCommand(ctx *replCommandContext, args []string) replCommandResult {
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
		for _, k := range replSettableKeys {
			v, _ := replSettingValue(ctx, k)
			lines = append(lines, fmt.Sprintf("  %s: %s", k, v))
		}
		lines = append(lines, "", "launch-only preferences (read-only here; change with launch flags):")
		for _, k := range replLaunchOnlyKeys {
			v, _ := replSettingValue(ctx, k)
			lines = append(lines, fmt.Sprintf("  %s: %s", k, v))
		}
		return replCommandResult{err: ctx.replyLines(lines)}
	case 2:
		value, ok := replSettingValue(ctx, args[1])
		if !ok {
			return replCommandResult{err: ctx.replyLine("unknown key: " + args[1] + " (keys: " + strings.Join(replSettingKeys, ", ") + ")")}
		}
		spec, _ := settingSpecFor(args[1])
		if spec.parse == nil {
			value += " (launch-only; use --" + spec.key + " at launch)"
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
		return replCommandResult{err: ctx.replyLine("usage: /set [key [value]]. settable: " + strings.Join(replSettableKeys, ", "))}
	}
}

func applyAndPersistSetting(ctx *replCommandContext, key, value string) (string, error) {
	if ctx == nil || ctx.settings == nil {
		return "", fmt.Errorf("settings unavailable")
	}
	candidate := ctx.settings.clone()
	if err := parseReplSetting(ctx, &candidate, key, value); err != nil {
		return "", err
	}
	if err := applyReplSettings(ctx, candidate, key); err != nil {
		return "", err
	}
	spec, _ := settingSpecFor(key)
	return spec.key + ": " + spec.show(ctx, ctx.settings) + " (" + replSettingsScope(ctx) + ")", nil
}

// parseReplSetting validates against the draft, so a form changing several
// preferences follows the same rules as /set without partially applying them.
func parseReplSetting(ctx *replCommandContext, candidate *Settings, key, value string) error {
	spec, ok := settingSpecFor(key)
	if !ok || spec.show == nil {
		return fmt.Errorf("unknown key: %s (settable: %s)", key, strings.Join(replSettableKeys, ", "))
	}
	if spec.parse == nil {
		return fmt.Errorf("%s is launch-only; use --%s at launch", spec.key, spec.key)
	}
	if spec.validate != nil {
		draft := *ctx
		draft.settings = candidate
		if err := spec.validate(&draft, value); err != nil {
			return err
		}
	}
	return spec.parse(candidate, value)
}

// applyReplSettings is the shared commit path for /set and the model form.
// A failed save leaves the session and live components unchanged.
func applyReplSettings(ctx *replCommandContext, candidate Settings, keys ...string) error {
	old := *ctx.settings
	*ctx.settings = candidate
	if err := persistReplSettings(ctx); err != nil {
		*ctx.settings = old
		return fmt.Errorf("settings unchanged: saving to this session failed: %w", err)
	}
	resized := false
	for _, key := range keys {
		spec, _ := settingSpecFor(key)
		if spec.postReplSet != nil {
			spec.postReplSet(ctx)
		}
		resized = resized || resizesRequests(spec.key)
	}
	if ctx.settingsApplied != nil {
		ctx.settingsApplied(resized)
	}
	return nil
}

func replSettingsScope(ctx *replCommandContext) string {
	if ctx.state == nil || ctx.state.session == nil {
		return "applied for this run; no session to save"
	}
	return "saved to this session"
}

// persistReplSettings writes the resolved settings back to session metadata —
// the same fields updateContextInfo records at startup — so a /set survives
// into the next launch of this context.
func persistReplSettings(ctx *replCommandContext) error {
	if ctx.state == nil || ctx.state.session == nil {
		return nil
	}
	settings := ctx.settingsOrDefault()
	// What /set can change, /set must persist: every settable row reaches
	// metadata here, or the change would silently die at relaunch.
	return updateMetadata(ctx.operationContext(), ctx.state.session, func(md *sessions.Metadata) {
		for _, spec := range settingSpecs {
			if spec.parse != nil {
				spec.toMeta(settings, md)
			}
		}
	})
}

func replSettingValue(ctx *replCommandContext, key string) (string, bool) {
	spec, ok := settingSpecFor(key)
	if !ok || spec.show == nil {
		return "", false
	}
	return spec.show(ctx, ctx.settingsOrDefault()), true
}

func completeHelpCommand(ctx *replCommandContext, fields []string, prefix string) []string {
	if completionArgPos(fields, prefix) != 1 || ctx == nil || ctx.registry == nil {
		return nil
	}
	return matchingWords(ctx.registry.commandNames(), prefix)
}
