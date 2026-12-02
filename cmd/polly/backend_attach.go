package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/alexschlessinger/pollytool/control"
	"github.com/alexschlessinger/pollytool/messages"
	"github.com/alexschlessinger/pollytool/sessions"
)

// runAttachOrStop serves --attach and --stop on a control backend: it finds
// the worker that runs the session's turn, whatever its setup, and follows
// that turn here, or stops it, as Ctrl-C in its own launch would.
func (r *commandRunner) runAttachOrStop() error {
	b := r.config.Backend
	name := b.AttachName
	if b.Stop {
		name = b.StopOf
	}
	if name == "" && r.contextID != "" {
		name = r.contextID
	}
	ctx := r.ctx
	if name == "" {
		last, err := r.backend.store.GetLast(ctx)
		if err != nil {
			return err
		}
		if last == "" {
			return errors.New("no session to follow: name one")
		}
		name = last
	}
	signalCtx, cancel := setupSignalHandling(ctx)
	defer cancel()
	if b.Stop {
		return r.backend.stopSession(ctx, name, os.Stdout)
	}
	return r.backend.attachSession(signalCtx, r.config, &r.conversationOpener, name, nil)
}

// sessionBoot is a bootstrap that reaches the backend's daemon, whatever
// setup holds a session there.
func (b *remoteBackend) sessionBoot(ctx context.Context) (control.Bootstrap, error) {
	w, err := b.workerFor(ctx, b.config.Launch.Model)
	if err != nil {
		return control.Bootstrap{}, err
	}
	return w.boot, nil
}

// joinRunning reaches the worker that runs session id's turn: nil when no
// worker runs it.
func (b *remoteBackend) joinRunning(ctx context.Context, id control.ID) (*control.Client, error) {
	boot, err := b.sessionBoot(ctx)
	if err != nil {
		return nil, err
	}
	join := control.JoinSession
	if b.joinSessionFn != nil {
		join = b.joinSessionFn
	}
	c, err := join(ctx, boot, id)
	if control.ErrNoWorker(err) {
		return nil, nil
	}
	return c, err
}

// rejoinRunningFunc returns a remoteFollow.reach callback for standalone
// followers of session id.
func (b *remoteBackend) rejoinRunningFunc(id control.ID) func(context.Context) (*control.Client, error) {
	return func(ctx context.Context) (*control.Client, error) {
		c, err := b.joinRunning(ctx, id)
		if err == nil && c == nil {
			err = errors.New("the turn's worker is gone")
		}
		return c, err
	}
}

// stopSession stops the running turn of the session named name, by where
// its lines begin, so that a later turn is never stopped in its place.
func (b *remoteBackend) stopSession(ctx context.Context, name string, out *os.File) error {
	md, err := b.store.GetMetadata(ctx, name)
	if err != nil {
		return err
	}
	view, err := b.store.ReadView(ctx, sessions.ViewTarget{Name: md.Name}, "")
	if err != nil {
		return err
	}
	c, err := b.joinRunning(ctx, view.ID)
	if err != nil {
		return err
	}
	if c == nil {
		return &exitError{code: 1, err: fmt.Errorf("no turn of session %s runs", md.Name)}
	}
	defer c.Close()
	watched, err := c.Watch(ctx, control.Watch{Agent: view.ID, Kinds: []string{control.KindEnd}})
	if err != nil {
		return err
	}
	defer c.Unwatch(context.WithoutCancel(ctx), view.ID)
	if watched.Row == nil || !watched.Row.Running() || watched.Row.From == nil {
		return &exitError{code: 1, err: fmt.Errorf("no turn of session %s runs", md.Name)}
	}
	stopped, err := c.Stop(ctx, control.StopReq{Agent: view.ID, From: watched.Row.From})
	if err != nil {
		return err
	}
	if !stopped.Running {
		return &exitError{code: 1, err: fmt.Errorf("no turn of session %s runs", md.Name)}
	}
	fmt.Fprintf(out, "stopped the running turn of %s\n", md.Name)
	return nil
}

// attachSession follows the running turn of the session named name here:
// its own lines from where the turn began, then what it tells, to its end.
// Ctrl-C detaches and leaves the turn running. A session at rest says how
// its last turn ended. A nil turnUI tells the turn in lines on the terminal.
func (b *remoteBackend) attachSession(ctx context.Context, config *Config, o *conversationOpener, name string, turnUI TurnUI) error {
	settings := config.Launch.clone()
	state, err := b.openRemoteState(ctx, o, name, settings, false)
	if err != nil {
		return err
	}
	defer state.Close()
	id := state.remote.session.ID()
	c, err := b.joinRunning(ctx, id)
	if err != nil {
		return err
	}
	if c == nil {
		info, err := b.store.ReadView(ctx, sessions.ViewTarget{Name: name}, "")
		if err != nil {
			return err
		}
		fmt.Fprintf(os.Stderr, "no turn of %s runs; its last of %d lines ended %s\n", name, info.Sequence, info.Metadata.LastUsed.Format(time.DateTime))
		return nil
	}
	ui := turnUI
	if ui == nil {
		line := newLineTurnUIWithCapabilities(config, nil, state.outputCapabilities)
		line.interactive = true
		ui = line
	}
	setTurnModel(ui, state.settings.Model, turnModelSpeed(config, state, &state.settings))
	view := newRemoteTurnView(state, ui, false, false)
	follow := &remoteFollow{
		client:     c,
		ownsClient: true,
		id:         id,
		view:       view,
		detach:     true,
		reach:      b.rejoinRunningFunc(id),
	}
	ui.Start()
	defer ui.Stop()
	defer follow.close()
	started := time.Now()
	complete, finishOnError := newRemoteTurnCompleter(ui, view, started)
	detached := false
	var finalErr error
	defer func() {
		if !detached {
			finishOnError(finalErr)
		}
	}()
	if err := follow.watchAndCatchUp(ctx, nil); err != nil {
		finalErr = err
		return err
	}
	if row := follow.lastRow; row != nil && row.Running() {
		// The turn that watch found running is the one followed from here on:
		// one the session runs later, found on a connection reached again, is
		// another's.
		follow.found = row.From
	}
	var reply control.Reply
	if view.ended {
		// The turn ended between the join and the watch.
		reply, err = view.endAnswer()
	} else {
		reply, err = follow.run(ctx, nil)
	}
	if errors.Is(err, errDetached) {
		detached = true
		fmt.Fprintln(os.Stderr, "\ndetached: the turn goes on in the backend")
		return nil
	}
	if err != nil {
		finalErr = err
		return err
	}
	code, err := view.finish(ctx, config, nil, reply, complete, settings.Model, started)
	if code != 0 {
		finalErr = err
		return &exitError{code: code, err: err}
	}
	finalErr = err
	return err
}

// A backend session whose turn runs in another terminal opens in the TUI to
// follow that turn: the tab's transcript ends where the turn began, and the
// turn's own lines and what it tells from then are the tab's turn, as if it
// had been asked here. Esc stops it, by where its lines begin, so that a
// later turn is never stopped in its place; once it ends the composer is the
// tab's as any other's.

// remoteAttach is a turn that runs elsewhere, found as its session opened:
// the connection to the worker that runs it, where its lines begin, and the
// prompt it began with.
type remoteAttach struct {
	client *control.Client
	from   uint64
	prompt messages.ChatMessage
}

// runningTurn finds the turn that runs the session now, if one does, and
// hides its lines from the session's history until it is followed.
func (b *remoteBackend) runningTurn(ctx context.Context, sess *control.RPCSession) (*remoteAttach, error) {
	inUse, err := b.store.InUse(ctx, sess.ID())
	if err != nil || !inUse {
		return nil, err
	}
	c, err := b.joinRunning(ctx, sess.ID())
	if err != nil || c == nil {
		return nil, err
	}
	watched, err := c.Watch(ctx, control.Watch{Agent: sess.ID(), Kinds: []string{control.KindEnd}})
	if err == nil {
		_ = c.Unwatch(ctx, sess.ID())
	}
	if err != nil || watched.Row == nil || !watched.Row.Running() || watched.Row.From == nil {
		c.Close()
		return nil, err
	}
	from := *watched.Row.From
	upto := from + 1
	lines, err := c.HistoryFrom(ctx, sess.ID(), from, &upto)
	if err != nil {
		c.Close()
		return nil, err
	}
	a := &remoteAttach{client: c, from: from}
	if len(lines) == 1 {
		if msg, err := control.LineToMessage(lines[0], sess.ID(), b.store.Artifacts(sess.ID())); err == nil {
			a.prompt = msg
		}
	}
	sess.HideFrom(from)
	return a, nil
}

// followRemoteTurn follows the session's turn that runs elsewhere to its end
// in turnUI. ctx's end stops the turn.
func followRemoteTurn(ctx context.Context, config *Config, state *conversationState, turnUI TurnUI) (err error) {
	r := state.remote
	r.mu.Lock()
	a := r.attach
	r.attach = nil
	r.mu.Unlock()
	if a == nil {
		return errors.New("no turn to follow")
	}
	defer r.session.ShowAll()
	turnUI.Start()
	defer turnUI.Stop()
	state.setTurnUI(turnUI)
	defer state.setTurnUI(nil)
	started := time.Now()
	id := r.session.ID()
	view := newRemoteTurnView(state, turnUI, false, false)
	complete, finishOnError := newRemoteTurnCompleter(turnUI, view, started)
	defer func() { finishOnError(err) }()
	from := a.from
	follow := &remoteFollow{
		client:     a.client,
		ownsClient: true,
		id:         id,
		view:       view,
		stopFrom:   &from,
		reach:      r.backend.rejoinRunningFunc(id),
	}
	defer follow.close()
	catchFrom := a.from + 1
	if err := follow.watchAndCatchUp(ctx, &catchFrom); err != nil {
		return err
	}
	var reply control.Reply
	if view.ended {
		reply, err = view.endAnswer()
	} else {
		reply, err = follow.run(ctx, nil)
	}
	if err != nil {
		return err
	}
	_, err = view.finish(ctx, config, nil, reply, complete, state.settings.Model, started)
	if errors.Is(err, errStoppedElsewhere) && view.interrupted {
		err = context.Cause(ctx)
	}
	return err
}
