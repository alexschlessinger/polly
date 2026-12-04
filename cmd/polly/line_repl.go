package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"

	"github.com/alexschlessinger/pollytool/messages"
	"github.com/alexschlessinger/pollytool/sessions"
)

type syncLineWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (s *syncLineWriter) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.w.Write(p)
}

func runFallbackREPL(ctx context.Context, config *Config, state *conversationState) error {
	storageWork := newREPLWork()
	defer storageWork.close()
	reader := bufio.NewReader(os.Stdin)
	lineReader := newFallbackLineReader(reader)
	errWriter := &syncLineWriter{w: os.Stderr}
	drainSandboxWarningsToWriter(errWriter, state)
	writeFallbackSandboxNotice(errWriter, config, state)
	commandCtx := newWriterReplCommandContext(config, state, errWriter)
	commandCtx.ctx = ctx

	var activeUIMu sync.Mutex
	var activeUI *lineTurnUI
	writeStorageLine := func(line string) {
		activeUIMu.Lock()
		ui := activeUI
		activeUIMu.Unlock()
		if ui != nil {
			ui.AppendNotice(line)
			return
		}
		_ = commandCtx.replyLine(line)
	}

	commandCtx.storageWork = func(label string, run func(context.Context) ([]string, error)) error {
		if !storageWork.begin() {
			return errors.New("workspace is closing")
		}
		state.planWork.Add(1)
		go func() {
			defer state.planWork.Add(-1)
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
		_ = commandCtx.replyLine(label + " started")
		return nil
	}
	if canPromptOnStdin() {
		commandCtx.readInput = func(prompt string) (string, error) {
			if _, err := fmt.Fprint(errWriter, prompt); err != nil {
				return "", err
			}
			return lineReader.read(ctx)
		}
	}
	runTurn := func(execute func(turnCtx context.Context, ui *lineTurnUI) error) error {
		turnCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		ui := newLineTurnUIWithCapabilities(config, reader, state.outputCapabilities)
		ui.interactive = true
		ui.errWriter = errWriter
		if ui.input != nil {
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
		drainSandboxWarningsToWriter(errWriter, state)
		// If the turn was cancelled but the parent context is still alive
		// (not a shutdown signal), treat it as a recoverable per-turn
		// cancellation and let the loop continue.
		if errors.Is(err, context.Canceled) && ctx.Err() == nil {
			return fmt.Errorf("cancelled")
		}
		return err
	}
	commandCtx.compactConversation = func() error {
		return runTurn(func(turnCtx context.Context, ui *lineTurnUI) error {
			return executeCompaction(turnCtx, config, state, ui)
		})
	}
	// A command's turn runs here, before the command returns, as the loop
	// runs every turn; /sandbox-init's names its skill, which activates as it
	// runs.
	commandCtx.startTurn = func(_ string, msg messages.ChatMessage) error {
		return runTurn(func(turnCtx context.Context, ui *lineTurnUI) error {
			prepared, err := activateComposerSkills(turnCtx, state, msg)
			if err != nil {
				return err
			}
			_, err = executeTurnWithUserMessage(turnCtx, config, state, prepared, nil, reader, ui, false)
			return err
		})
	}
	return runREPLLoopWithLineReader(ctx, lineReader, errWriter, commandCtx, func(prompt string) error {
		return runTurn(func(turnCtx context.Context, ui *lineTurnUI) error {
			// The exit code is a one-shot concern; the REPL already rendered
			// any warning.
			_, err := executeTurn(turnCtx, config, state, prompt, nil, reader, ui)
			return err
		})
	})
}

func drainSandboxWarningsToWriter(w io.Writer, state *conversationState) {
	if w == nil || state == nil {
		return
	}
	for _, body := range state.drainSandboxWarnings() {
		fmt.Fprintln(w, "Warning: "+body)
	}
}

func writeFallbackSandboxNotice(w io.Writer, config *Config, state *conversationState) {
	if config == nil || config.Quiet {
		return
	}
	if notice := sandboxNoticeLine(config, state); notice != "" {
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

func newFallbackLineReader(reader *bufio.Reader) *fallbackLineReader {
	return &fallbackLineReader{reader: reader}
}

func (r *fallbackLineReader) read(ctx context.Context) (string, error) {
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
			line, err := readLine(reader)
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
	return newFallbackLineReader(reader).read(ctx)
}

func terminalSessionError(err error) bool {
	return errors.Is(err, sessions.ErrSessionLeaseLost) || errors.Is(err, sessions.ErrStoreClosed)
}

func runREPLLoopWithCommands(ctx context.Context, reader *bufio.Reader, promptWriter io.Writer, commandCtx *replCommandContext, runTurn func(string) error) error {
	return runREPLLoopWithLineReader(ctx, newFallbackLineReader(reader), promptWriter, commandCtx, runTurn)
}

func runREPLLoopWithLineReader(ctx context.Context, lineReader *fallbackLineReader, promptWriter io.Writer, commandCtx *replCommandContext, runTurn func(string) error) error {
	if ctx == nil {
		ctx = context.Background()
	}
	for first := true; ; first = false {
		if err := context.Cause(ctx); err != nil {
			return err
		}
		prompt, err := linePlanPrompt(ctx, commandCtx, first)
		if err != nil {
			return err
		}
		if _, err := fmt.Fprint(promptWriter, prompt); err != nil {
			return err
		}
		line, err := lineReader.read(ctx)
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
		if strings.HasPrefix(trimmed, "/") {
			handled, quit, err := defaultReplCommands.dispatch(trimmed, commandCtx)
			if err != nil {
				return err
			}
			if quit {
				return nil
			}
			if handled {
				continue
			}
			if _, err := fmt.Fprintln(promptWriter, defaultReplCommands.unknownCommandNotice(trimmed)); err != nil {
				return err
			}
			continue
		}
		if err := runTurn(line); err != nil {
			// Lease loss and store shutdown end the whole session. Other per-turn
			// failures remain recoverable and are rendered inline.
			if terminalSessionError(err) {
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
