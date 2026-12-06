package lineui

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/appconfig"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/engine"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/host"
	"github.com/alexschlessinger/pollytool/messages"
)

// CommandSession adapts the slash-command registry for the fallback line REPL.
type CommandSession interface {
	Dispatch(line string) (handled, quit bool, err error)
	UnknownCommandNotice(line string) string
	ReplyLine(line string) error
	State() *engine.ConversationState
}

// FallbackCommandHooks supplies the fallback REPL's I/O and turn callbacks
// when constructing a CommandSession.
type FallbackCommandHooks struct {
	Ctx                 context.Context
	Config              *appconfig.Config
	State               *engine.ConversationState
	ErrWriter           io.Writer
	ReadInput           func(prompt string) (string, error)
	StorageWork         func(label string, run func(context.Context) ([]string, error)) error
	CompactConversation func() error
	// RunUserMessageTurn runs a command-initiated user message turn (such as
	// /sandbox-init), invoking prepare inside the turn's cancellable context
	// before ExecuteTurnWithUserMessage.
	RunUserMessageTurn func(prepare func(context.Context) (messages.ChatMessage, error)) error
}

// FallbackCommandFactory constructs a CommandSession for runFallbackREPL.
type FallbackCommandFactory func(FallbackCommandHooks) CommandSession

type fallbackWork struct {
	ctx    context.Context
	cancel context.CancelFunc
	mu     sync.Mutex
	wg     sync.WaitGroup
	closed bool
}

func newFallbackWork() *fallbackWork {
	ctx, cancel := context.WithCancel(context.Background())
	return &fallbackWork{ctx: ctx, cancel: cancel}
}

func (w *fallbackWork) begin() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return false
	}
	w.wg.Add(1)
	return true
}

func (w *fallbackWork) close() {
	w.mu.Lock()
	w.closed = true
	w.cancel()
	w.mu.Unlock()
	w.wg.Wait()
}

type syncLineWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (s *syncLineWriter) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.w.Write(p)
}

func RunFallbackREPL(ctx context.Context, config *appconfig.Config, state *engine.ConversationState, newCommands FallbackCommandFactory) error {
	storageWork := newFallbackWork()
	defer storageWork.close()
	reader := bufio.NewReader(os.Stdin)
	lineReader := NewFallbackLineReader(reader)
	errWriter := &syncLineWriter{w: os.Stderr}
	DrainSandboxWarningsToWriter(errWriter, state)
	WriteFallbackSandboxNotice(errWriter, config, state)

	var activeUIMu sync.Mutex
	var activeUI *LineTurnUI
	var commandCtx CommandSession
	writeStorageLine := func(line string) {
		activeUIMu.Lock()
		ui := activeUI
		activeUIMu.Unlock()
		if ui != nil {
			ui.AppendNotice(line)
			return
		}
		if commandCtx != nil {
			_ = commandCtx.ReplyLine(line)
			return
		}
		_, _ = fmt.Fprintln(errWriter, line)
	}

	runTurn := func(execute func(turnCtx context.Context, ui *LineTurnUI) error) error {
		turnCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		ui := NewLineTurnUIWithCapabilities(config, reader, state.OutputCapabilities)
		ui.Interactive = true
		ui.ErrWriter = errWriter
		if ui.Input != nil {
			ui.lineReader = lineReader
		}
		activeUIMu.Lock()
		activeUI = ui
		activeUIMu.Unlock()
		defer func() {
			activeUIMu.Lock()
			activeUI = nil
			activeUIMu.Unlock()
		}()
		err := execute(turnCtx, ui)
		DrainSandboxWarningsToWriter(errWriter, state)
		// If the turn was cancelled but the parent context is still alive
		// (not a shutdown signal), treat it as a recoverable per-turn
		// cancellation and let the loop continue.
		if errors.Is(err, context.Canceled) && ctx.Err() == nil {
			return fmt.Errorf("cancelled")
		}
		return err
	}

	hooks := FallbackCommandHooks{
		Ctx:       ctx,
		Config:    config,
		State:     state,
		ErrWriter: errWriter,
		StorageWork: func(label string, run func(context.Context) ([]string, error)) error {
			if !storageWork.begin() {
				return errors.New("workspace is closing")
			}
			state.PlanWork.Add(1)
			go func() {
				defer state.PlanWork.Add(-1)
				defer storageWork.wg.Done()
				workCtx, cancel := context.WithCancel(ctx)
				stop := context.AfterFunc(storageWork.ctx, cancel)
				defer cancel()
				defer stop()
				lines, err := run(workCtx)
				if err != nil {
					writeStorageLine(label + ": " + err.Error())
					return
				}
				for _, line := range lines {
					writeStorageLine(line)
				}
			}()
			if commandCtx != nil {
				_ = commandCtx.ReplyLine(label + " started")
			}
			return nil
		},
		CompactConversation: func() error {
			return runTurn(func(turnCtx context.Context, ui *LineTurnUI) error {
				return engine.ExecuteCompaction(turnCtx, config, state, ui)
			})
		},
		RunUserMessageTurn: func(prepare func(context.Context) (messages.ChatMessage, error)) error {
			return runTurn(func(turnCtx context.Context, ui *LineTurnUI) error {
				prepared, err := prepare(turnCtx)
				if err != nil {
					return err
				}
				_, err = engine.ExecuteTurnWithUserMessage(turnCtx, config, state, prepared, nil, reader, ui, false)
				return err
			})
		},
	}
	if host.CanPromptOnStdin() {
		hooks.ReadInput = func(prompt string) (string, error) {
			if _, err := fmt.Fprint(errWriter, prompt); err != nil {
				return "", err
			}
			return lineReader.Read(ctx)
		}
	}
	if newCommands != nil {
		commandCtx = newCommands(hooks)
	}
	return runREPLLoopWithLineReader(ctx, lineReader, errWriter, commandCtx, func(prompt string) error {
		return runTurn(func(turnCtx context.Context, ui *LineTurnUI) error {
			// The exit code is a one-shot concern; the REPL already rendered
			// any warning.
			_, err := engine.ExecuteTurn(turnCtx, config, state, prompt, nil, reader, ui)
			return err
		})
	})
}

func DrainSandboxWarningsToWriter(w io.Writer, state *engine.ConversationState) {
	if w == nil || state == nil {
		return
	}
	for _, body := range state.DrainSandboxWarnings() {
		fmt.Fprintln(w, "Warning: "+body)
	}
}

func WriteFallbackSandboxNotice(w io.Writer, config *appconfig.Config, state *engine.ConversationState) {
	if config == nil || config.Quiet {
		return
	}
	if notice := engine.SandboxNoticeLine(config, state); notice != "" {
		fmt.Fprintln(w, notice)
	}
}

type fallbackLineResult struct {
	line string
	err  error
}

// fallbackLineReader serializes line reads on a shared *bufio.Reader so a
// canceled per-turn prompt never leaves an orphaned goroutine racing the next
// REPL read on the same buffered reader.
type fallbackLineReader struct {
	mu      sync.Mutex
	reader  *bufio.Reader
	pending chan fallbackLineResult
}

func NewFallbackLineReader(reader *bufio.Reader) *fallbackLineReader {
	return &fallbackLineReader{reader: reader}
}

func (r *fallbackLineReader) Read(ctx context.Context) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := context.Cause(ctx); err != nil {
		return "", err
	}
	r.mu.Lock()
	ch := r.pending
	if ch == nil {
		ch = make(chan fallbackLineResult, 1)
		r.pending = ch
		go func(reader *bufio.Reader, out chan fallbackLineResult) {
			line, err := host.ReadLine(reader)
			out <- fallbackLineResult{line: line, err: err}
		}(r.reader, ch)
	}
	r.mu.Unlock()
	select {
	case <-ctx.Done():
		return "", context.Cause(ctx)
	case read := <-ch:
		r.mu.Lock()
		if r.pending == ch {
			r.pending = nil
		}
		r.mu.Unlock()
		if err := context.Cause(ctx); err != nil {
			return "", err
		}
		return read.line, read.err
	}
}

// readFallbackLine starts at most one blocked read while the fallback REPL is
// idle. Cancellation can therefore release the session/store promptly without
// racing a background stdin consumer against confirmation reads during turns.
func readFallbackLine(ctx context.Context, reader *bufio.Reader) (string, error) {
	return NewFallbackLineReader(reader).Read(ctx)
}

func RunREPLLoopWithCommands(ctx context.Context, reader *bufio.Reader, promptWriter io.Writer, commandCtx CommandSession, runTurn func(string) error) error {
	return runREPLLoopWithLineReader(ctx, NewFallbackLineReader(reader), promptWriter, commandCtx, runTurn)
}

func runREPLLoopWithLineReader(ctx context.Context, lineReader *fallbackLineReader, promptWriter io.Writer, commandCtx CommandSession, runTurn func(string) error) error {
	if ctx == nil {
		ctx = context.Background()
	}
	for first := true; ; first = false {
		if err := context.Cause(ctx); err != nil {
			return err
		}
		prompt, err := LinePlanPrompt(ctx, commandCtx, first)
		if err != nil {
			return err
		}
		if _, err := fmt.Fprint(promptWriter, prompt); err != nil {
			return err
		}
		line, err := lineReader.Read(ctx)
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		if strings.HasPrefix(trimmed, "/") && commandCtx != nil {
			handled, quit, err := commandCtx.Dispatch(trimmed)
			if err != nil {
				return err
			}
			if quit {
				return nil
			}
			if handled {
				continue
			}
			if _, err := fmt.Fprintln(promptWriter, commandCtx.UnknownCommandNotice(trimmed)); err != nil {
				return err
			}
			continue
		}
		if err := runTurn(line); err != nil {
			// Lease loss and store shutdown end the whole session. Other per-turn
			// failures remain recoverable and are rendered inline.
			if engine.TerminalSessionError(err) {
				return err
			}
			if cause := context.Cause(ctx); cause != nil {
				return cause
			}
			if errors.Is(err, context.Canceled) {
				return nil
			}
			if _, werr := fmt.Fprintf(promptWriter, "Error: %v\n", err); werr != nil {
				return werr
			}
		}
	}
}
