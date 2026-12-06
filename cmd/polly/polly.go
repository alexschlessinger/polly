package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/appconfig"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/backend"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/engine"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/host"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/lineui"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/tui"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/turnui"
	"os"
	"strings"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/panes"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/sessiontree"
	"github.com/alexschlessinger/pollytool/internal/log"
	"github.com/alexschlessinger/pollytool/llm/replay"
	"github.com/alexschlessinger/pollytool/messages"
	"github.com/alexschlessinger/pollytool/sessions"
	"github.com/urfave/cli/v3"
)

func getCommand() *cli.Command {
	return appconfig.NewRootCommand(
		runCommand,
		tui.BenchCommand(),
		embedCommand(),
		paneCommand(),
	)
}

func main() {
	if len(os.Args) > 1 && os.Args[1] == "pane" {
		var err error
		if len(os.Args) != 4 {
			err = errors.New("polly pane is started by polly for a pane it opens")
		} else {
			err = runPaneProxy(os.Args[2], os.Args[3])
		}
		if err != nil {
			exitMainError(err)
		}
		return
	}
	command := getCommand()
	if err := command.Run(context.Background(), normalizeCommandArgs(os.Args)); err != nil {
		exitMainError(err)
	}
}

func exitMainError(err error) {
	// Signal cancellation travels through the ordinary command return path so
	// session, store, and terminal defers all run before the process exits.
	// Do not render that expected shutdown as a generic command error.
	code, report := 1, err
	var ee *turnui.ExitError
	if signalCode, remaining, ok := host.SplitSignalError(err); ok {
		code, report = signalCode, remaining
	} else if errors.As(err, &ee) {
		code, report = ee.Code, ee.Err
	}
	if report != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", report)
	}
	host.CleanupAndExit(code)
}

// normalizeCommandArgs treats the leading ask command exactly like -p,
// leaving prompt values and arguments to other commands untouched.
func normalizeCommandArgs(args []string) []string {
	if len(args) > 1 && args[1] == "ask" {
		args = append([]string(nil), args...)
		args[1] = "-p"
	}
	return appconfig.NormalizeOptionalValueFlags(args)
}

type commandRunner struct {
	engine.ConversationOpener
	controlBackend *backend.RemoteBackend
	shot           *tui.LoadedShotFixture
	ctx            context.Context
	contextID      string
	// autoContext marks a generated REPL context name (no -c given): its
	// creation is silent and it is discarded on exit if no turn ever ran.
	autoContext bool
}

type conversationInput struct {
	mode   turnui.ConversationMode
	prompt string
	// attached holds stdin piped alongside a prompt, sent after it.
	attached []messages.ContentPart
	// script drives a REPL run off-screen in place of a keyboard
	// (--shot-script); nil for the interactive REPL.
	script *tui.HeadlessRun
}

func newCommandRunner(ctx context.Context, cmd *cli.Command) (*commandRunner, error) {
	config := appconfig.ParseConfig(cmd)

	log.InitLogger(config.Debug)

	contextID := config.ContextID
	if config.UseLastContext {
		contextID = ""
	}
	var shot *tui.LoadedShotFixture
	if config.ShotFixture != "" {
		var err error
		if shot, err = tui.LoadShotFixture(config); err != nil {
			return nil, err
		}
		if shot.Launch != "" {
			contextID = shot.Launch
		}
	}

	if err := appconfig.ValidateBackendConfig(cmd, config); err != nil {
		return nil, err
	}
	// An interactive REPL with no context gets a generated, disk-backed one so
	// the conversation survives exit (resume with -L or -c <name>). Contexts
	// that never see a turn are discarded on exit.
	autoContext := contextID == "" && wantsAutoREPLContext(config)

	var remote *backend.RemoteBackend
	var convBackend engine.ConversationBackend
	var sessionStore sessions.SessionStore
	var err error
	if config.Backend.Enabled() {
		// Every session is the backend's, read over its socket.
		if remote, err = backend.NewRemoteBackend(config); err != nil {
			return nil, err
		}
		convBackend = remote
		sessionStore = remote.Store()
	} else if sessionStore, err = engine.SetupSessionStore(config, contextID, autoContext); err != nil {
		return nil, fmt.Errorf("failed to create context store: %w", err)
	}

	closeStartup := func(err error) error {
		err = engine.CloseAfterError(sessionStore, "context store", err)
		if remote != nil {
			err = engine.CloseAfterError(remote, "backend", err)
		}
		return err
	}

	if config.UseLastContext {
		contextID, err = sessionStore.GetLast(ctx)
		if err != nil {
			return nil, closeStartup(fmt.Errorf("failed to find last context: %w", err))
		}
		if contextID == "" {
			return nil, closeStartup(fmt.Errorf("no last context found"))
		}
	}
	if autoContext {
		contextID, err = engine.GenerateSessionName(ctx, sessionStore)
		if err != nil {
			return nil, closeStartup(err)
		}
	}
	if shot != nil && shot.Fixture != nil {
		if err := tui.SeedShotFixture(ctx, sessionStore, config, shot.Fixture); err != nil {
			return nil, closeStartup(err)
		}
	}

	return &commandRunner{
		ConversationOpener: engine.ConversationOpener{Config: config, LlmClient: appconfig.NewLLMRouter(), SessionStore: sessionStore, Cmd: cmd, Backend: convBackend},
		controlBackend:     remote,
		shot:               shot,
		ctx:                ctx,
		contextID:          contextID,
		autoContext:        autoContext,
	}, nil
}

// openNew opens the launch session and refuses to run without a credential
// for its provider: every launch path opens through here, and the session's
// own stored model is what gets judged. A workspace already open in another
// process never reaches this; its turns run there, on that process's keys.
// A run that opens the setup form is not judged: the form is where a
// provider and key get chosen, and it refuses to apply a keyless provider.
func (r *commandRunner) openNew(ctx context.Context, contextID string, autoContext bool) (*engine.ConversationState, error) {
	state, err := r.ConversationOpener.OpenNew(ctx, contextID, autoContext)
	if err != nil {
		return nil, err
	}
	if r.Config.Setup || state.Remote != nil {
		// A backend's turns run on the backend's keys, which its worker
		// checks as it is reached.
		return state, nil
	}
	if err := appconfig.MissingKeyError(r.LlmClient, state.Settings.Model, r.Config.BaseURL); err != nil {
		return nil, errors.Join(err, state.Close())
	}
	if err := appconfig.LoginRequiredError(r.LlmClient, state.Settings.Model); err != nil {
		return nil, errors.Join(err, state.Close())
	}
	return state, nil
}

// wantsAutoREPLContext reports whether this invocation will land in the
// interactive REPL with no context of its own: the same mode selection the
// conversation makes later, minus a context-management flag. Only those runs
// get an auto-generated persistent context.
func wantsAutoREPLContext(config *appconfig.Config) bool {
	if engine.NeedsFileStore(config, "") {
		return false
	}
	mode, err := selectConversationMode(config, host.HasStdinData())
	return err == nil && mode == turnui.ConversationModeREPL
}

func (r *commandRunner) Run() (retErr error) {
	defer func() {
		if err := r.SessionStore.Close(); err != nil {
			retErr = errors.Join(retErr, fmt.Errorf("close context store: %w", err))
		}
		if r.Backend != nil {
			retErr = errors.Join(retErr, r.Backend.Close())
		}
	}()
	if op := r.Config.Management; op != nil {
		return r.runManagement(op, r.Config.ManagementArg)
	}
	if b := r.Config.Backend; b.Attach || b.Stop {
		return r.runAttachOrStop()
	}
	if err := appconfig.ValidateSandboxFlagCombination(r.Cmd, r.Config); err != nil {
		return err
	}

	// Auto-generated contexts are created silently inside initializeSession;
	// the "Created new context" stderr notice would garble the TUI splash.
	// A backend makes a named session with its first prompt.
	if r.contextID != "" && !r.autoContext && r.Backend == nil {
		contextID, err := engine.CheckAndPromptForMissingContext(r.ctx, r.SessionStore, r.contextID)
		if err != nil {
			return err
		}
		if contextID == "" {
			return nil
		}
		r.contextID = contextID
	}

	return r.runConversation()
}

func (r *commandRunner) runManagement(op *appconfig.ManagementFlag, name string) error {
	switch op.Name {
	case "reset":
		return engine.HandleResetContext(r.ctx, r.SessionStore, r.Config, r.Cmd, name)
	case "list":
		return engine.HandleListContexts(r.ctx, r.SessionStore, r.Cmd.Bool("flat"))
	case "listskills":
		return engine.HandleListSkills(r.Config)
	case "delete":
		return engine.HandleDeleteContext(r.ctx, r.SessionStore, name)
	case "add":
		return engine.HandleAddToContext(r.ctx, r.SessionStore, r.Config, r.contextID)
	case "purge":
		return engine.HandlePurgeAll(r.ctx, r.SessionStore)
	case "create":
		return engine.HandleCreateContext(r.ctx, r.SessionStore, r.Config, name)
	case "show":
		return engine.HandleShowContext(r.ctx, r.SessionStore, name)
	case "export":
		return tui.HandleExportContext(r.ctx, r.SessionStore, name, r.Cmd.Bool("artifacts"))
	case "login":
		return appconfig.HandleLoginFlag(r.ctx, name, r.Cmd.Bool("device"))
	case "logout":
		return appconfig.HandleLogoutFlag(name)
	default:
		return fmt.Errorf("unknown management command: %s", op.Name)
	}
}

// runAttachOrStop serves --attach and --stop on a control backend: it finds
// the worker that runs the session's turn, whatever its setup, and follows
// that turn here, or stops it, as Ctrl-C in its own launch would.
func (r *commandRunner) runAttachOrStop() error {
	b := r.Config.Backend
	name := b.AttachName
	if b.Stop {
		name = b.StopOf
	}
	if name == "" && r.contextID != "" {
		name = r.contextID
	}
	ctx := r.ctx
	if name == "" {
		last, err := r.controlBackend.Store().GetLast(ctx)
		if err != nil {
			return err
		}
		if last == "" {
			return errors.New("no session to follow: name one")
		}
		name = last
	}
	signalCtx, cancel := host.SetupSignalHandling(ctx)
	defer cancel()
	if b.Stop {
		return r.controlBackend.StopSession(ctx, name, os.Stdout)
	}
	line := lineui.NewLineTurnUIWithCapabilities(r.Config, nil, r.OutputCapabilities)
	line.Interactive = true
	return r.controlBackend.AttachSession(signalCtx, r.Config, name, line)
}

func runCommand(ctx context.Context, cmd *cli.Command) error {
	runner, err := newCommandRunner(ctx, cmd)
	if err != nil {
		return err
	}

	return runner.Run()
}

// runConversation runs the one-shot path, the interactive TUI, or a headless
// shot run.
func (r *commandRunner) runConversation() (retErr error) {
	ctx, config := r.ctx, r.Config
	input, err := resolveConversationInputWithShot(config, r.shot)
	if err != nil {
		return err
	}

	// The frontend is fixed for the life of the run; resolve it once so the
	// display contract and the REPL flavor cannot disagree. A shot run plays a
	// script and writes PNGs, so it paints the managed TUI without a tty.
	managedREPL := tui.SupportsManagedREPL() || input.script != nil
	interactive := input.mode == turnui.ConversationModeREPL && input.script == nil
	if config.Setup && !interactive {
		return fmt.Errorf("--setup asks questions in the terminal: run polly --setup without a prompt or piped input, or pass --model, --effort, --theme and --sandbox or --nosandbox to save without them")
	}
	// The first run opens setup whatever else was passed; it starts from the
	// launch's resolved settings. A shot run never takes it implicitly: its
	// input is a script, and a form would swallow it, so an unconfigured run
	// captures polly's defaults instead.
	firstRun := !config.Setup && interactive && appconfig.FirstRunPending()
	if (config.Setup || firstRun) && appconfig.SetupFlagsComplete(r.Cmd) {
		// A command line naming every default is setup without a form:
		// --setup saves it and exits, and a first run saves it and goes on.
		if config.Setup {
			return appconfig.SaveSetupFromFlags(config, r.LlmClient, os.Stdout)
		}
		if err := appconfig.SaveSetupFromFlags(config, r.LlmClient, os.Stderr); err != nil {
			return err
		}
	} else if (config.Setup || firstRun) && !managedREPL {
		// Without the TUI the questions are asked one line at a time, before
		// anything opens, so the answers are this launch's settings too. A
		// non-terminal has nobody to answer them.
		if !host.TerminalFD(int(os.Stdin.Fd())) || !host.TerminalFD(int(os.Stdout.Fd())) {
			return fmt.Errorf("setup asks questions in the terminal: run polly --setup in one, or pass --model, --effort, --theme and --sandbox or --nosandbox to save without them")
		}
		if err := appconfig.RunTextSetup(ctx, config, r.LlmClient, os.Stdin, os.Stdout); err != nil {
			return err
		}
	} else {
		// The TUI opens the form once the REPL is up, and the launch's open
		// stands aside for it (see openNew).
		config.Setup = config.Setup || firstRun
	}
	r.OutputCapabilities = turnui.OutputCapabilitiesForRun(input.mode, managedREPL)
	if input.script != nil {
		// The frame is laid out for the scripted size, so width-dependent
		// display decisions follow it instead of an absent terminal.
		r.OutputCapabilities.Columns = input.script.Width
	}
	r.DisplayContract = engine.DisplayContractFor(r.OutputCapabilities)
	// The theme is applied here, once: it rewrites the process-global color
	// table every surface resolves through, and both frontends read it. A bad
	// theme is a notice, never a startup failure.
	appconfig.ApplyStartupTheme(config, os.Stderr)

	// Set up signal handling
	signalCtx, cancelSignal := host.SetupSignalHandling(ctx)
	defer cancelSignal()

	if input.mode == turnui.ConversationModeREPL && managedREPL {
		// A backend session whose turn runs elsewhere opens to follow it.
		r.FollowRunning = true
		// Each session's lease context parents that session's turns and ends
		// the run when it is lost (see managedREPL.Run), so the run context
		// carries signals only. The REPL owns the opened session from here:
		// it closes every session it holds at exit, which also discards a
		// generated session that never ran a turn.
		first, err := r.openFirstWorkspace(ctx)
		if err != nil {
			return err
		}
		opener := &engine.SessionOpener{
			Prepare: r.Prepare,
			Open:    r.Open,
			NewName: func(ctx context.Context) (string, error) {
				return engine.GenerateSessionName(ctx, r.SessionStore)
			},
		}
		return tui.RunManagedREPL(signalCtx, config, first, opener, input.script)
	}

	state, err := r.openNew(ctx, r.contextID, r.autoContext)
	if err != nil {
		return err
	}

	defer func() {
		if err := state.Close(); err != nil {
			retErr = errors.Join(retErr, fmt.Errorf("close conversation state: %w", err))
		}
	}()
	// The lease context is the direct parent so lease loss is observable
	// synchronously by the agent and TUI; signal/caller cancellation is
	// bridged into the same typed-cause context.
	ctx, cancelRun := engine.TurnContext(signalCtx, state)
	defer cancelRun()

	switch input.mode {
	case turnui.ConversationModeOneShot:
		lineui.DrainSandboxWarningsToWriter(os.Stderr, state)
		defer lineui.DrainSandboxWarningsToWriter(os.Stderr, state)
		schema, err := engine.LoadSchemaFile(config.SchemaPath)
		if err != nil {
			return fmt.Errorf("failed to load schema: %w", err)
		}
		userMsg, err := engine.BuildMessageWithFiles(input.prompt, config.Files, input.attached...)
		if err != nil {
			return fmt.Errorf("error processing files: %w", err)
		}
		turnUI := lineui.NewLineTurnUIWithCapabilities(config, bufio.NewReader(os.Stdin), state.OutputCapabilities)
		code, err := engine.ExecuteTurnWithUserMessage(ctx, config, state, userMsg, schema, nil, turnUI, false)
		if err != nil {
			return &turnui.ExitError{Code: code, Err: err}
		}
		if code != 0 {
			// Output completed; the code alone signals an incomplete outcome
			// (e.g. truncation -> 2) with no error message to print.
			return &turnui.ExitError{Code: code}
		}
		return nil
	case turnui.ConversationModeREPL:
		replErr := lineui.RunFallbackREPL(ctx, config, state, newFallbackCommands)
		if r.autoContext {
			if err := discardUnusedAutoContext(ctx, state); replErr == nil && err != nil {
				replErr = err
			}
		}
		return replErr
	default:
		return fmt.Errorf("unknown conversation mode")
	}
}

func newFallbackCommands(hooks lineui.FallbackCommandHooks) lineui.CommandSession {
	commandCtx := tui.NewWriterReplCommandContext(hooks.Config, hooks.State, hooks.ErrWriter)
	commandCtx.Ctx = hooks.Ctx
	commandCtx.ReadInput = hooks.ReadInput
	commandCtx.StorageWork = hooks.StorageWork
	commandCtx.CompactConversation = hooks.CompactConversation
	if hooks.RunUserMessageTurn != nil {
		// A command's turn runs here, before the command returns, as the loop
		// runs every turn; /sandbox-init's names its skill, which activates as
		// it runs.
		commandCtx.StartTurn = func(_ string, msg messages.ChatMessage) error {
			return hooks.RunUserMessageTurn(func(turnCtx context.Context) (messages.ChatMessage, error) {
				return tui.ActivateComposerSkills(turnCtx, hooks.State, msg)
			})
		}
	}
	return commandCtx
}

// discardUnusedAutoContext closes a generated context that never saw a turn,
// so launch-and-quit REPL runs leave no durable session behind. SQLite session
// close owns this retention transition: it atomically removes an unused auto
// session while preserving one promoted to named via /rename. In particular,
// there must be no follow-up store operation using the now-cancelled session
// context.
func discardUnusedAutoContext(ctx context.Context, state *engine.ConversationState) error {
	if state.Session == nil {
		return nil
	}
	history, err := sessions.HistorySnapshot(ctx, state.Session)
	if err != nil {
		return fmt.Errorf("read generated context history: %w", err)
	}
	for _, msg := range history {
		if msg.Role != messages.MessageRoleSystem {
			return nil
		}
	}
	if err := state.Session.Close(); err != nil {
		return fmt.Errorf("close generated context: %w", err)
	}
	return nil
}

// openFirstWorkspace opens the run's first session for the managed REPL.
// A named context is resolved to its workspace: the open lands on the root
// of its ancestry, under the root's stored identity, and the named session
// is selected for inspection when it is a descendant. A root another polly
// holds is not opened; the result carries the store for a read-only tab. A
// generated or unnamed context opens directly.
func (r *commandRunner) openFirstWorkspace(ctx context.Context) (tui.OpenResult, error) {
	res := tui.OpenResult{Name: r.contextID, Store: r.SessionStore}
	reader, ok := r.SessionStore.(sessions.ViewStore)
	if ok && !r.autoContext && r.contextID != "" {
		entry, err := sessiontree.ResolveWorkspace(ctx, reader, r.contextID)
		if err != nil && !errors.Is(err, sessions.ErrSessionNotFound) {
			return tui.OpenResult{}, err
		}
		if entry != nil {
			res.WorkspaceEntry = entry
			res.Name = entry.Root.Metadata.Name
			// A backend's session holds no lease here: one whose turn runs
			// elsewhere opens to follow that turn, not read-only.
			if entry.Root.InUse && r.Backend == nil {
				return res, nil
			}
			ctx = context.WithValue(ctx, engine.ChildViewIdentityKey{}, entry.Root.ID)
		}
	}
	state, err := r.openNew(ctx, res.Name, r.autoContext)
	if err != nil {
		return tui.OpenResult{}, err
	}
	res.State = state
	return res, nil
}

func selectConversationMode(config *appconfig.Config, stdinAvailable bool) (turnui.ConversationMode, error) {
	// A shot script is the REPL's input, so it decides the mode before anything
	// asks about a prompt or a pipe: stdin may be the script itself.
	if config.ShotScript != "" {
		if config.PromptSet {
			return turnui.ConversationModeREPL, errors.New("--shot-script plays its own input: drop --prompt")
		}
	} else if config.PromptSet || stdinAvailable {
		return turnui.ConversationModeOneShot, nil
	}

	if err := validateREPLConfig(config); err != nil {
		return turnui.ConversationModeOneShot, err
	}

	return turnui.ConversationModeREPL, nil
}

func resolveConversationInput(config *appconfig.Config) (conversationInput, error) {
	return resolveConversationInputWithShot(config, nil)
}

func resolveConversationInputWithShot(config *appconfig.Config, shot *tui.LoadedShotFixture) (conversationInput, error) {
	stdinAvailable := host.HasStdinData()
	mode, err := selectConversationMode(config, stdinAvailable)
	if err != nil {
		return conversationInput{}, err
	}

	switch mode {
	case turnui.ConversationModeOneShot:
		input := conversationInput{mode: turnui.ConversationModeOneShot, prompt: config.Prompt}
		if !stdinAvailable {
			return input, nil
		}
		// Piped stdin is the prompt when none is given, and otherwise the
		// material the prompt is about: git diff | polly ask "explain this".
		piped, err := host.ReadFromStdin()
		if err != nil {
			return conversationInput{}, err
		}
		if input.prompt == "" {
			input.prompt = piped
		} else if piped != "" {
			input.attached = []messages.ContentPart{engine.PipedInputPart(piped)}
		}
		return input, nil
	case turnui.ConversationModeREPL:
		input := conversationInput{mode: turnui.ConversationModeREPL}
		if config.ShotScript != "" {
			// The script is the input, so nothing is read from stdin here:
			// stdin may be the script itself.
			width, height, err := tui.ParseHeadlessSize(config.ShotSize)
			if err != nil {
				return conversationInput{}, err
			}
			var fixture *tui.ShotFixture
			var bus *replay.Bus
			if shot != nil {
				fixture, bus = shot.Fixture, shot.Bus
			}
			if input.script, err = tui.LoadHeadlessRun(config.ShotScript, width, height, fixture, bus); err != nil {
				return conversationInput{}, err
			}
		}
		return input, nil
	default:
		return conversationInput{}, fmt.Errorf("unknown conversation mode")
	}
}

func validateREPLConfig(config *appconfig.Config) error {
	var rejected []string
	if len(config.Files) > 0 {
		rejected = append(rejected, "--file")
	}
	if config.SchemaPath != "" {
		rejected = append(rejected, "--schema")
	}
	// Metadata writes raw JSON to stderr, which would garble the managed
	// REPL's tcell screen and interleave with the fallback REPL's prompt.
	if config.Metadata {
		rejected = append(rejected, "--metadata")
	}
	if len(rejected) == 0 {
		return nil
	}

	verb := "require"
	if len(rejected) == 1 {
		verb = "requires"
	}

	return fmt.Errorf("%s %s -p or stdin; bare polly starts a text-only REPL", strings.Join(rejected, " and "), verb)
}

// paneCommand is the proxy half. The owning polly starts it in the pane it
// opens; it is not something a person runs, so it stays out of the help.
func paneCommand() *cli.Command {
	return &cli.Command{
		Name:            "pane",
		Usage:           "Serve this terminal to the polly that opened it",
		ArgsUsage:       "<socket> <token>",
		Hidden:          true,
		SkipFlagParsing: true,
		Action: func(_ context.Context, cmd *cli.Command) error {
			if cmd.Args().Len() != 2 {
				return errors.New("polly pane is started by polly for a pane it opens")
			}
			return runPaneProxy(cmd.Args().Get(0), cmd.Args().Get(1))
		},
	}
}

func runPaneProxy(socket, token string) error {
	err := panes.RunProxy(socket, token)
	var se *panes.SignalError
	if errors.As(err, &se) {
		return &host.ShutdownSignal{Signal: se.Signal}
	}
	return err
}
