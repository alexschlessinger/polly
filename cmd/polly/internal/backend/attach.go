package backend

import (
	"context"
	"errors"
	"fmt"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/appconfig"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/engine"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/turnui"
	"os"
	"time"

	"github.com/alexschlessinger/pollytool/control"
	"github.com/alexschlessinger/pollytool/messages"
	"github.com/alexschlessinger/pollytool/sessions"
)

// sessionBoot is a bootstrap that reaches the backend's daemon, whatever
// setup holds a session there.
func (b *RemoteBackend) sessionBoot(ctx context.Context) (control.Bootstrap, error) {
	w, err := b.WorkerFor(ctx, b.Config.Launch.Model)
	if err != nil {
		return control.Bootstrap{}, err
	}
	return w.Boot, nil
}

// joinRunning reaches the worker that runs session id's turn: nil when no
// worker runs it.
func (b *RemoteBackend) joinRunning(ctx context.Context, id control.ID) (*control.Client, error) {
	boot, err := b.sessionBoot(ctx)
	if err != nil {
		return nil, err
	}
	join := control.JoinSession
	if b.JoinSessionFn != nil {
		join = b.JoinSessionFn
	}
	c, err := join(ctx, boot, id)
	if control.ErrNoWorker(err) {
		return nil, nil
	}
	return c, err
}

// rejoinRunningFunc returns a remoteFollow.reach callback for standalone
// followers of session id.
func (b *RemoteBackend) rejoinRunningFunc(id control.ID) func(context.Context) (*control.Client, error) {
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
func (b *RemoteBackend) StopSession(ctx context.Context, name string, out *os.File) error {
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
		return &turnui.ExitError{Code: 1, Err: fmt.Errorf("no turn of session %s runs", md.Name)}
	}
	defer c.Close()
	watched, err := c.Watch(ctx, control.Watch{Agent: view.ID, Kinds: []string{control.KindEnd}})
	if err != nil {
		return err
	}
	defer c.Unwatch(context.WithoutCancel(ctx), view.ID)
	if watched.Row == nil || !watched.Row.Running() || watched.Row.From == nil {
		return &turnui.ExitError{Code: 1, Err: fmt.Errorf("no turn of session %s runs", md.Name)}
	}
	stopped, err := c.Stop(ctx, control.StopReq{Agent: view.ID, From: watched.Row.From})
	if err != nil {
		return err
	}
	if !stopped.Running {
		return &turnui.ExitError{Code: 1, Err: fmt.Errorf("no turn of session %s runs", md.Name)}
	}
	fmt.Fprintf(out, "stopped the running turn of %s\n", md.Name)
	return nil
}

// attachSession follows the running turn of the session named name here:
// its own lines from where the turn began, then what it tells, to its end.
// Ctrl-C detaches and leaves the turn running. A session at rest says how
// its last turn ended.
func (b *RemoteBackend) AttachSession(ctx context.Context, config *appconfig.Config, name string, turnUI turnui.TurnUI) error {
	settings := config.Launch.Clone()
	sess, remote, err := b.Open(ctx, name, settings, false, false)
	if err != nil {
		return err
	}
	defer func() {
		_ = remote.Close()
		_ = sess.Close()
	}()
	id := remote.SessionID()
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
		ui = turnui.Noop{}
	}
	turnui.SetTurnModel(ui, settings.Model, appconfig.TurnModelSpeed(config, nil, &settings))
	view := NewRemoteTurnView(RemoteTurnViewConfig{
		Root:          id,
		Settings:      settings,
		Session:       sess,
		ArtifactStore: sess.ArtifactStore(),
		Ui:            ui,
	})
	follow := &RemoteFollow{
		Client:     c,
		ownsClient: true,
		Id:         id,
		View:       view,
		Detach:     true,
		Reach:      b.rejoinRunningFunc(id),
	}
	ui.Start()
	defer ui.Stop()
	defer follow.Close()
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
	if row := follow.LastRow; row != nil && row.Running() {
		// The turn that watch found running is the one followed from here on:
		// one the session runs later, found on a connection reached again, is
		// another's.
		follow.Found = row.From
	}
	var reply control.Reply
	if view.Ended {
		// The turn ended between the join and the watch.
		reply, err = view.EndAnswer()
	} else {
		reply, err = follow.Run(ctx, nil)
	}
	if errors.Is(err, ErrDetached) {
		detached = true
		fmt.Fprintln(os.Stderr, "\ndetached: the turn goes on in the backend")
		return nil
	}
	if err != nil {
		finalErr = err
		return err
	}
	code, err := view.Finish(ctx, config, nil, reply, complete, settings.Model, started)
	if code != 0 {
		finalErr = err
		return &turnui.ExitError{Code: code, Err: err}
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
	Client *control.Client
	from   uint64
	prompt messages.ChatMessage
}

// runningTurn finds the turn that runs the session now, if one does, and
// hides its lines from the session's history until it is followed.
func (b *RemoteBackend) runningTurn(ctx context.Context, sess *control.RPCSession) (*remoteAttach, error) {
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
	a := &remoteAttach{Client: c, from: from}
	if len(lines) == 1 {
		if msg, err := control.LineToMessage(lines[0], sess.ID(), b.store.Artifacts(sess.ID())); err == nil {
			a.prompt = msg
		}
	}
	sess.HideFrom(from)
	return a, nil
}

// FollowTurn follows the session's turn that runs elsewhere to its end
// in req.TurnUI. ctx's end stops the turn.
func (r *RemoteSession) FollowTurn(ctx context.Context, req engine.RemoteFollowRequest) (err error) {
	r.mu.Lock()
	a := r.attach
	r.attach = nil
	r.mu.Unlock()
	if a == nil {
		return errors.New("no turn to follow")
	}
	defer r.Session.ShowAll()
	turnUI := req.TurnUI
	if turnUI == nil {
		turnUI = turnui.Noop{}
	}
	turnUI.Start()
	defer turnUI.Stop()
	started := time.Now()
	id := r.Session.ID()
	view := NewRemoteTurnView(RemoteTurnViewConfig{
		Root:          id,
		Settings:      req.Settings,
		Session:       r.Session,
		ArtifactStore: req.ArtifactStore,
		Budget:        req.Budget,
		Ui:            turnUI,
	})
	complete, finishOnError := newRemoteTurnCompleter(turnUI, view, started)
	defer func() { finishOnError(err) }()
	from := a.from
	follow := &RemoteFollow{
		Client:     a.Client,
		ownsClient: true,
		Id:         id,
		View:       view,
		StopFrom:   &from,
		Reach:      r.Backend.rejoinRunningFunc(id),
	}
	defer follow.Close()
	catchFrom := a.from + 1
	if err := follow.watchAndCatchUp(ctx, &catchFrom); err != nil {
		return err
	}
	var reply control.Reply
	if view.Ended {
		reply, err = view.EndAnswer()
	} else {
		reply, err = follow.Run(ctx, nil)
	}
	if err != nil {
		return err
	}
	_, err = view.Finish(ctx, req.Config, nil, reply, complete, req.Settings.Model, started)
	if errors.Is(err, ErrStoppedElsewhere) && view.Interrupted {
		err = context.Cause(ctx)
	}
	return err
}
