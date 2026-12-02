package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sync"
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

// remoteFollow follows one root's turn on a worker's connection, and reaches
// the worker again where the connection ends.
type remoteFollow struct {
	worker   *remoteWorker
	clientMu sync.Mutex
	client   *control.Client
	// ownsClient closes client when replaced by rejoin or when close runs
	// (standalone joinRunning connections not owned by a remoteWorker).
	ownsClient bool
	id         control.ID
	view       *remoteTurnView
	sub        *control.Subscription
	// reconnected is set once the connection was reached again: the
	// prompt's own answer is gone with the old one, and the end event is
	// what ends the turn.
	reconnected bool
	// detach makes ctx's end leave the turn running: an attach's Ctrl-C.
	detach bool
	// lastRow is the root's row as the last watch found it.
	lastRow *control.Row
	// reach reaches the worker again after the connection ended; nil uses
	// worker's.
	reach func(ctx context.Context) (*control.Client, error)
	// stopFrom names the turn a stop is for, by where its lines begin: a
	// turn followed from elsewhere, which never stops a later one.
	stopFrom *uint64
	// began is where the lines of a turn asked here begin: what the session
	// had committed when the prompt was asked, or nil where the backend did
	// not say. Its first stop names no turn, since the turn may not have
	// begun; one asked again on a connection reached again names it by this.
	began *uint64
	// found is where the lines of the turn an attach follows begin, as its
	// first watch found that turn running, or nil where the turn had not said.
	// An attach lets go of its turn and stops none, so this names no stop.
	found *uint64
}

// turnFrom is where the lines of the turn followed here begin: stopFrom of
// one a tab follows from elsewhere, found of one an attach follows, began of
// one asked here, and nil where none is known.
func (f *remoteFollow) turnFrom() *uint64 {
	switch {
	case f.stopFrom != nil:
		return f.stopFrom
	case f.found != nil:
		return f.found
	}
	return f.began
}

// own reports whether a turn whose lines begin at from may be the one
// followed here. A turn that has not said where its lines begin, and a
// follower that was not told where its own turn's do, tell nothing apart:
// the turn is taken as the one followed.
func (f *remoteFollow) own(from *uint64) bool {
	mine := f.turnFrom()
	return mine == nil || from == nil || *from == *mine
}

func (f *remoteFollow) currentClient() *control.Client {
	f.clientMu.Lock()
	defer f.clientMu.Unlock()
	return f.client
}

func (f *remoteFollow) replaceClient(c *control.Client) *control.Client {
	f.clientMu.Lock()
	old := f.client
	f.client = c
	f.clientMu.Unlock()
	return old
}

// errDetached is an attach whose follower let go of the turn.
var errDetached = errors.New("detached; the turn goes on in the backend")

// watch watches the root on the current connection. One that asks for the
// root's answer (reply) comes after the turn was asked: it ends the turn
// where the root no longer runs it.
func (f *remoteFollow) watch(ctx context.Context, reply bool) error {
	c := f.currentClient()
	f.sub = c.SubscribeAgents(true, f.id)
	watched, err := c.Watch(ctx, control.Watch{Agent: f.id, Kinds: control.AllKinds, Children: true, Reply: reply})
	if err != nil {
		f.sub.Close()
		return err
	}
	f.lastRow = watched.Row
	f.view.watched(watched)
	if reply {
		f.settle(watched)
	}
	return nil
}

// settle takes what a watch that asked for the root's answer found. The turn
// followed here was asked before it, so a root that does not run that turn
// says it is over: by the answer the backend kept of it, or by none where
// the backend kept none, or where the root runs or rests from another turn,
// whose answer is not this one's.
func (f *remoteFollow) settle(w control.Watched) {
	row := w.Row
	switch {
	case row != nil && !f.own(row.From):
		f.view.over(nil, nil)
	case row == nil || !row.Running():
		f.view.over(w.Reply, w.Refused)
	}
}

// watchAndCatchUp subscribes with replay enabled and catches up committed
// history from `from` (or from f.lastRow.From when from is nil), as far as
// the lines of a later turn: those are not this turn's to tell.
func (f *remoteFollow) watchAndCatchUp(ctx context.Context, from *uint64) error {
	if err := f.watch(ctx, true); err != nil {
		return err
	}
	row := f.lastRow
	var start uint64
	if from != nil {
		start = *from
	} else if row != nil && row.From != nil {
		start = *row.From
	}
	var upto *uint64
	if row != nil && !f.own(row.From) && *row.From > *f.turnFrom() {
		if *row.From <= start {
			return nil
		}
		upto = row.From
	}
	lines, err := f.currentClient().HistoryFrom(ctx, f.id, start, upto)
	if err != nil {
		return err
	}
	f.view.catchUp(start, lines)
	return nil
}

func (f *remoteFollow) close() {
	if f.sub != nil {
		f.sub.Close()
	}
	c := f.replaceClient(nil)
	if c != nil && c.Err() == nil {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_ = c.Unwatch(ctx, f.id)
		cancel()
	}
	if f.ownsClient && c != nil {
		_ = c.Close()
	}
}

// stopTurn asks the backend on c to stop the root's turn, again until it
// says the turn ran, the prompt is answered, or c ends. from names the turn
// by where its lines begin; nil is whatever turn the root runs, so the stop
// stays on the connection it began on: one reached again may find a later
// turn there.
func (f *remoteFollow) stopTurn(c *control.Client, done <-chan struct{}, from *uint64) {
	if c == nil {
		return
	}
	pause := 200 * time.Microsecond
	for {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		stopped, err := c.Stop(ctx, control.StopReq{Agent: f.id, From: from})
		cancel()
		if err != nil || stopped.Running || from != nil {
			// A stop that names its turn is said once: running false means
			// that turn is over.
			return
		}
		select {
		case <-done:
			return
		case <-c.Done():
			return
		case <-time.After(pause):
		}
		pause = min(pause*2, 10*time.Millisecond)
	}
}

// stopAgainFrom names the turn a stop is asked of again once the connection
// was reached again, or nil where none is. The stop asked on the old
// connection may have ended with it, but by now the session may rest or run
// a later turn, which is not this follower's to stop: the stop is asked
// again only of a turn that was interrupted here and that the root still
// runs, named by where its lines begin.
func (f *remoteFollow) stopAgainFrom() *uint64 {
	from := f.turnFrom()
	row := f.lastRow
	if !f.view.interrupted || from == nil || row == nil || !row.Running() || row.From == nil || *row.From != *from {
		return nil
	}
	return from
}

// promptAnswer is how a prompt was answered.
type promptAnswer struct {
	reply control.Reply
	err   error
}

// run tells the turn's events until it ends: by the prompt's answer, or, on
// a connection reached again (or an attach, which asked no prompt), by the
// root's end event or by a watch that finds the root no longer runs the
// turn. ctx's end asks the backend to stop the turn, which is then told to
// its end.
func (f *remoteFollow) run(ctx context.Context, replies <-chan promptAnswer) (control.Reply, error) {
	done := ctx.Done()
	stopDone := make(chan struct{})
	defer close(stopDone)
	for {
		client := f.currentClient()
		select {
		case a := <-replies:
			replies = nil
			if a.err != nil {
				if client.Err() != nil {
					// The connection ended: it is reached again below.
					continue
				}
				return control.Reply{}, a.err
			}
			prevSub := f.sub
			if err := f.drainOrRecover(ctx); err != nil {
				return control.Reply{}, err
			}
			if f.sub != prevSub && f.lastRow != nil && !f.lastRow.Running() {
				return a.reply, nil
			}
			// The end may come just after the answer on a hub.
			deadline := time.After(2 * time.Second)
			for !f.view.ended {
				select {
				case <-f.sub.Ready():
					prevSub := f.sub
					if err := f.drainOrRecover(ctx); err != nil {
						return control.Reply{}, err
					}
					if f.sub != prevSub && f.lastRow != nil && !f.lastRow.Running() {
						return a.reply, nil
					}
				case <-deadline:
					return a.reply, nil
				case <-client.Done():
					f.drain()
					return a.reply, nil
				}
			}
			return a.reply, nil
		case <-f.sub.Ready():
			if err := f.drainOrRecover(ctx); err != nil {
				return control.Reply{}, err
			}
			if replies == nil && f.view.ended {
				return f.view.endAnswer()
			}
		case <-client.Done():
			f.drain()
			if replies != nil {
				// The prompt was asked on this connection, so the connection's
				// end answers it. An answer that came before the end is the
				// turn's, though the end was heard of first here; a failure is
				// that end itself.
				if a := <-replies; a.err == nil {
					return a.reply, nil
				}
				replies = nil
			}
			if err := f.rejoin(ctx); err != nil {
				return control.Reply{}, err
			}
			// The old connection gave no answer: what ends the turn now is its
			// end event, or the watch that reached the backend again, where
			// the root no longer runs the turn.
			if f.view.ended {
				return f.view.endAnswer()
			}
			if from := f.stopAgainFrom(); from != nil {
				go f.stopTurn(f.currentClient(), stopDone, from)
			}
		case <-done:
			if f.detach {
				return control.Reply{}, errDetached
			}
			done = nil
			f.view.interrupted = true
			go f.stopTurn(client, stopDone, f.stopFrom)
		}
	}
}

// rejoin reaches the worker again after the connection ended during the
// turn, says it fell behind where the daemon said so, and catches up from
// the session's committed lines.
func (f *remoteFollow) rejoin(ctx context.Context) error {
	oldClient := f.currentClient()
	behind := oldClient != nil && oldClient.Behind()
	if f.sub != nil {
		f.sub.Close()
	}
	reachCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	var client *control.Client
	var err error
	reach := f.reach
	if reach == nil {
		reach = f.worker.reconnect
	}
	for attempt := 0; attempt < 5; attempt++ {
		client, err = reach(reachCtx)
		if err == nil {
			break
		}
		time.Sleep(time.Duration(attempt+1) * 100 * time.Millisecond)
	}
	if err != nil {
		return fmt.Errorf("lost the connection to the backend during the turn (it goes on there: follow it with --attach): %w", err)
	}
	if behind {
		f.view.ui.AppendNotice("fell behind the backend; caught up from the session")
	} else {
		f.view.ui.AppendNotice("reconnected to the backend")
	}
	if prev := f.replaceClient(client); f.ownsClient && prev != nil && prev != client {
		_ = prev.Close()
	}
	f.reconnected = true
	committed := f.view.committed
	return f.watchAndCatchUp(reachCtx, &committed)
}

func (f *remoteFollow) recoverBehind(ctx context.Context) error {
	if f.sub != nil {
		f.sub.Close()
	}
	catchupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	f.view.ui.AppendNotice("fell behind the backend; caught up from the session")
	committed := f.view.committed
	return f.watchAndCatchUp(catchupCtx, &committed)
}

func (f *remoteFollow) drainOrRecover(ctx context.Context) error {
	f.drain()
	if errors.Is(f.sub.Err(), control.ErrSubscriptionBehind) {
		return f.recoverBehind(ctx)
	}
	return nil
}

func (f *remoteFollow) drain() {
	for {
		ev, ok := f.sub.TryNext()
		if !ok {
			return
		}
		f.tell(ev)
	}
}

// tell tells the view one event. The end of another turn of the root is not
// this turn's, and neither is its answer: a later turn's says this one was
// over before that one began, and an earlier one's, told late, says nothing
// of this one.
func (f *remoteFollow) tell(ev control.Event) {
	if ev.Agent == f.id && ev.End != nil && !f.own(ev.End.From) {
		if *ev.End.From > *f.turnFrom() {
			f.view.over(nil, nil)
		}
		return
	}
	f.view.event(ev)
}
