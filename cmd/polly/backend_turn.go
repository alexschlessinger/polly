package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/alexschlessinger/pollytool/artifacts"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/turnfmt"
	"github.com/alexschlessinger/pollytool/control"
	"github.com/alexschlessinger/pollytool/llm"
	"github.com/alexschlessinger/pollytool/messages"
)

// A turn on a control backend: polly asks the backend's worker for the turn,
// watches its session's root (and its children) from before it starts, and
// tells the turn's UI what the events say, as a turn of its own engine tells
// it through the agent's callbacks. The turn is the backend's: a cancel here
// asks it to stop, and a connection that ends is reached again and caught up
// from the session's committed lines.

// errStoppedElsewhere is a turn another terminal stopped.
var errStoppedElsewhere = errors.New("the turn was stopped from elsewhere")

// runRemoteTurn runs one turn of state's session in its backend and returns
// the exit code its outcome maps to.
func runRemoteTurn(ctx context.Context, config *Config, state *conversationState, userMsg messages.ChatMessage, schema *llm.Schema, inputReader *bufio.Reader, turnUI TurnUI) (exitCode int, finalErr error) {
	r := state.remote
	r.mu.Lock()
	if r.running {
		r.mu.Unlock()
		return 1, errors.New("a turn of this session is already running")
	}
	r.running = true
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		r.running = false
		r.mu.Unlock()
	}()

	settings := state.settings.clone()
	worker, err := r.backend.workerFor(ctx, settings.Model)
	if err != nil {
		return 1, err
	}
	client, err := worker.conn(ctx)
	if err != nil {
		return 1, err
	}
	content, err := control.PromptLine(userMsg, func(ref *artifacts.Ref) ([]byte, error) {
		return readImageArtifact(ctx, state.artifactStore, ref)
	})
	if err != nil {
		return 1, fmt.Errorf("prompt was not added to the conversation: %w", err)
	}

	if turnUI == nil {
		turnUI = newLineTurnUIWithCapabilities(config, inputReader, state.outputCapabilities)
	}
	settled := false
	if line, ok := turnUI.(*lineTurnUI); ok {
		settled = !config.Stream && !line.interactive
		line.settledOutput = settled
	}
	setTurnModel(turnUI, settings.Model, turnModelSpeed(config, state, &settings))
	view := newRemoteTurnView(state, turnUI, settled, config.SchemaPath != "")
	view.settings = settings
	turnUI.Start()
	defer turnUI.Stop()
	state.setTurnUI(turnUI)
	defer state.setTurnUI(nil)

	started := time.Now()
	complete, finishOnError := newRemoteTurnCompleter(turnUI, view, started)
	defer func() { finishOnError(finalErr) }()

	session := r.session
	id := session.ID()
	// A turn asked of the session while it was new may have failed here after
	// the backend made it: it is not asked for as a new one again.
	r.learnMade(ctx, client)
	name, _ := session.GetName(ctx)
	promptReq := control.Prompt{
		Cwd:           worker.boot.Start.Setup.Dir,
		Model:         settings.Model,
		System:        settings.SystemPrompt,
		MaxIterations: uint32(max(settings.MaxIterations, 0)),
		MaxTokens:     uint32(max(settings.MaxTokens, 0)),
		MaxContext:    uint32(max(settings.MaxHistoryTokens, 0)),
		Timeout:       control.Nanos(remoteTurnTimeout),
		ToolTimeout:   control.Nanos(settings.ToolTimeout),
		Effort:        control.Effort(settings.ThinkingEffort),
		Env:           control.PromptEnv(r.backend.environ),
		Content:       content,
	}
	if promptReq.MaxIterations == 0 {
		promptReq.MaxIterations = 1024
	}
	if config.Timeout > 0 {
		promptReq.Timeout = control.Nanos(config.Timeout)
	}
	if settings.Temperature != 0 {
		t := float32(settings.Temperature)
		promptReq.Temperature = &t
	}
	if _, _, allow := backendToolSelection(config.Tools); len(allow) > 0 {
		promptReq.Allow = allow
	}
	if schema != nil {
		raw, err := os.ReadFile(config.SchemaPath)
		if err != nil {
			return 1, fmt.Errorf("failed to read schema: %w", err)
		}
		promptReq.ResponseSchema = json.RawMessage(compactJSON(raw))
	}
	if session.Pending() {
		promptReq.Session = control.Session{New: true, NewID: id, NewName: name}
	} else {
		promptReq.Session = control.Session{ID: id}
	}

	follow := &remoteFollow{worker: worker, client: client, id: id, view: view}
	if err := follow.watch(ctx, false); err != nil {
		return 1, err
	}
	defer follow.close()
	counted := session.Pending() || follow.lastRow != nil
	if !session.Pending() {
		// The store says how many lines the session holds. The worker's row
		// of a session at rest is as old as its own last turn of it: another
		// worker may have kept lines since, and one that never ran the
		// session tells no row.
		if info, err := client.Info(ctx, control.InfoReq{ID: id}); err == nil {
			view.committed, counted = max(view.committed, info.Lines), true
		}
	}
	if counted {
		// The session is at rest: the turn's lines begin where its own end.
		// One neither the worker nor the store counted has no count to go by.
		began := view.committed
		follow.began = &began
	}

	replies := make(chan promptAnswer, 1)
	r.asked = r.asked || session.Pending()
	go func() {
		// The prompt is the backend's once asked: a cancel here stops the
		// turn by `stop`, and the answer is still waited for.
		reply, err := client.Prompt(context.WithoutCancel(ctx), promptReq)
		replies <- promptAnswer{reply, err}
	}()

	reply, err := follow.run(ctx, replies)
	if err != nil {
		if control.IsRefusal(err, control.RefusedBusy) {
			err = fmt.Errorf("session %s has a turn running elsewhere: follow it with --attach %s", name, name)
		}
		// No answer says whether the backend made a session that was new.
		madeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		r.learnMade(madeCtx, follow.currentClient())
		cancel()
		return 1, err
	}
	if session.Pending() || reply.Name != "" {
		session.Made(reply.Name)
	}
	if reply.Unkept != "" {
		turnUI.AppendWarning("the session could not be kept: " + reply.Unkept)
	}
	return view.finish(ctx, config, schema, reply, complete, settings.Model, started)
}

// learnMade asks the store, on c, whether the backend made a session that is
// still new here though a turn was asked of it. The backend makes a session
// on the first prompt it takes of it, and the prompt's answer says so; a turn
// that failed here had no answer to say it, and the session may be there all
// the same, for the next turn to ask for by its id. A connection that has
// ended, or a store that does not have the session, leaves it new here: the
// next turn asks again.
func (r *remoteSession) learnMade(ctx context.Context, c *control.Client) {
	if !r.asked || !r.session.Pending() || c == nil || c.Err() != nil {
		return
	}
	if info, err := c.Info(ctx, control.InfoReq{ID: r.session.ID()}); err == nil {
		r.session.Made(info.Metadata.Name)
	}
}

func compactJSON(raw []byte) []byte {
	var v any
	if json.Unmarshal(raw, &v) != nil {
		data, _ := json.Marshal(string(raw))
		return data
	}
	out, _ := json.Marshal(v)
	return out
}

// newRemoteTurnCompleter builds the once-only completion callback shared by
// runRemoteTurn, followRemoteTurn, and attachSession so view.agg.finish() and
// error-path CompleteTurn stay consistent across all remote turn entry points.
func newRemoteTurnCompleter(turnUI TurnUI, view *remoteTurnView, started time.Time) (complete func(messages.StopReason, error), finishOnError func(error)) {
	completed := false
	complete = func(reason messages.StopReason, err error) {
		if !completed {
			completed = true
			view.agg.Finish()
			turnUI.CompleteTurn(turnfmt.Completion{Reason: reason, Err: err, Elapsed: time.Since(started), ProgressSaved: true})
		}
	}
	finishOnError = func(err error) {
		if !completed {
			complete(messages.StopReasonError, err)
		}
	}
	return complete, finishOnError
}
