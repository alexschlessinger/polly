package backend

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/alexschlessinger/pollytool/control"
)

// remoteFollow follows one root's turn on a worker's connection, and reaches
// the worker again where the connection ends.
type RemoteFollow struct {
	Worker   *RemoteWorker
	clientMu sync.Mutex
	Client   *control.Client
	// ownsClient closes client when replaced by rejoin or when close runs
	// (standalone joinRunning connections not owned by a remoteWorker).
	ownsClient bool
	Id         control.ID
	View       *RemoteTurnView
	Sub        *control.Subscription
	// reconnected is set once the connection was reached again: the
	// prompt's own answer is gone with the old one, and the end event is
	// what ends the turn.
	reconnected bool
	// detach makes ctx's end leave the turn running: an attach's Ctrl-C.
	Detach bool
	// lastRow is the root's row as the last watch found it.
	LastRow *control.Row
	// reach reaches the worker again after the connection ended; nil uses
	// worker's.
	Reach func(ctx context.Context) (*control.Client, error)
	// stopFrom names the turn a stop is for, by where its lines begin: a
	// turn followed from elsewhere, which never stops a later one.
	StopFrom *uint64
	// began is where the lines of a turn asked here begin: what the session
	// had committed when the prompt was asked, or nil where the backend did
	// not say. Its first stop names no turn, since the turn may not have
	// begun; one asked again on a connection reached again names it by this.
	Began *uint64
	// found is where the lines of the turn an attach follows begin, as its
	// first watch found that turn running, or nil where the turn had not said.
	// An attach lets go of its turn and stops none, so this names no stop.
	Found *uint64
}

// turnFrom is where the lines of the turn followed here begin: stopFrom of
// one a tab follows from elsewhere, found of one an attach follows, began of
// one asked here, and nil where none is known.
func (f *RemoteFollow) turnFrom() *uint64 {
	switch {
	case f.StopFrom != nil:
		return f.StopFrom
	case f.Found != nil:
		return f.Found
	}
	return f.Began
}

// own reports whether a turn whose lines begin at from may be the one
// followed here. A turn that has not said where its lines begin, and a
// follower that was not told where its own turn's do, tell nothing apart:
// the turn is taken as the one followed.
func (f *RemoteFollow) own(from *uint64) bool {
	mine := f.turnFrom()
	return mine == nil || from == nil || *from == *mine
}

func (f *RemoteFollow) CurrentClient() *control.Client {
	f.clientMu.Lock()
	defer f.clientMu.Unlock()
	return f.Client
}

func (f *RemoteFollow) ReplaceClient(c *control.Client) *control.Client {
	f.clientMu.Lock()
	old := f.Client
	f.Client = c
	f.clientMu.Unlock()
	return old
}

// errDetached is an attach whose follower let go of the turn.
var ErrDetached = errors.New("detached; the turn goes on in the backend")

// watch watches the root on the current connection. One that asks for the
// root's answer (reply) comes after the turn was asked: it ends the turn
// where the root no longer runs it.
func (f *RemoteFollow) Watch(ctx context.Context, reply bool) error {
	c := f.CurrentClient()
	f.Sub = c.SubscribeAgents(true, f.Id)
	watched, err := c.Watch(ctx, control.Watch{Agent: f.Id, Kinds: control.AllKinds, Children: true, Reply: reply})
	if err != nil {
		f.Sub.Close()
		return err
	}
	f.LastRow = watched.Row
	f.View.watched(watched)
	if reply {
		f.Settle(watched)
	}
	return nil
}

// settle takes what a watch that asked for the root's answer found. The turn
// followed here was asked before it, so a root that does not run that turn
// says it is over: by the answer the backend kept of it, or by none where
// the backend kept none, or where the root runs or rests from another turn,
// whose answer is not this one's.
func (f *RemoteFollow) Settle(w control.Watched) {
	row := w.Row
	switch {
	case row != nil && !f.own(row.From):
		f.View.over(nil, nil)
	case row == nil || !row.Running():
		f.View.over(w.Reply, w.Refused)
	}
}

// watchAndCatchUp subscribes with replay enabled and catches up committed
// history from `from` (or from f.lastRow.From when from is nil), as far as
// the lines of a later turn: those are not this turn's to tell.
func (f *RemoteFollow) watchAndCatchUp(ctx context.Context, from *uint64) error {
	if err := f.Watch(ctx, true); err != nil {
		return err
	}
	row := f.LastRow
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
	lines, err := f.CurrentClient().HistoryFrom(ctx, f.Id, start, upto)
	if err != nil {
		return err
	}
	f.View.CatchUp(start, lines)
	return nil
}

func (f *RemoteFollow) Close() {
	if f.Sub != nil {
		f.Sub.Close()
	}
	c := f.ReplaceClient(nil)
	if c != nil && c.Err() == nil {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_ = c.Unwatch(ctx, f.Id)
		cancel()
	}
	if f.ownsClient && c != nil {
		_ = c.Close()
	}
}

// stopTurn asks the backend on c to stop the root's turn, again until it
// says the turn ran, stopCtx ends (the turn finished here), or c ends.
// from names the turn by where its lines begin; nil is whatever turn the root
// runs, so the stop stays on the connection it began on: one reached again may
// find a later turn there.
func (f *RemoteFollow) stopTurn(stopCtx context.Context, c *control.Client, from *uint64) {
	if c == nil {
		return
	}
	pause := 200 * time.Microsecond
	for {
		if stopCtx.Err() != nil {
			return
		}
		rpcCtx, cancel := context.WithTimeout(stopCtx, 5*time.Second)
		stopped, err := c.Stop(rpcCtx, control.StopReq{Agent: f.Id, From: from})
		cancel()
		if err != nil || stopped.Running || from != nil {
			// A stop that names its turn is said once: running false means
			// that turn is over.
			return
		}
		select {
		case <-stopCtx.Done():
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
func (f *RemoteFollow) StopAgainFrom() *uint64 {
	from := f.turnFrom()
	row := f.LastRow
	if !f.View.Interrupted || from == nil || row == nil || !row.Running() || row.From == nil || *row.From != *from {
		return nil
	}
	return from
}

// promptAnswer is how a prompt was answered.
type PromptAnswer struct {
	Reply control.Reply
	Err   error
}

// handleDisconnect drains remaining events on a dropped connection, checks if
// the prompt already landed before the drop, rejoins the worker, and re-issues
// a named stop if the turn was interrupted.
func (f *RemoteFollow) handleDisconnect(ctx context.Context, replies *<-chan PromptAnswer, stopCtx context.Context) (reply control.Reply, finished bool, err error) {
	f.drain()
	if *replies != nil {
		// The prompt was asked on this connection, so the connection's end
		// answers it. An answer that came before the end is the turn's,
		// though the end was heard of first here; a failure is that end itself.
		if a := <-*replies; a.Err == nil {
			return a.Reply, true, nil
		}
		*replies = nil
	}
	if err := f.Rejoin(ctx); err != nil {
		return control.Reply{}, true, err
	}
	// The old connection gave no answer: what ends the turn now is its end
	// event, or the watch that reached the backend again, where the root no
	// longer runs the turn.
	if f.View.Ended {
		reply, err := f.View.EndAnswer()
		return reply, true, err
	}
	if from := f.StopAgainFrom(); from != nil {
		go f.stopTurn(stopCtx, f.CurrentClient(), from)
	}
	return control.Reply{}, false, nil
}

// run tells the turn's events until it ends: by the prompt's answer, or, on
// a connection reached again (or an attach, which asked no prompt), by the
// root's end event or by a watch that finds the root no longer runs the
// turn. ctx's end asks the backend to stop the turn, which is then told to
// its end.
func (f *RemoteFollow) Run(ctx context.Context, replies <-chan PromptAnswer) (control.Reply, error) {
	done := ctx.Done()
	stopCtx, cancelStop := context.WithCancel(context.Background())
	defer cancelStop()
	for {
		client := f.CurrentClient()
		select {
		case a := <-replies:
			replies = nil
			if a.Err != nil {
				if client.Err() != nil {
					// The connection ended: it is reached again below.
					continue
				}
				return control.Reply{}, a.Err
			}
			prevSub := f.Sub
			if err := f.drainOrRecover(ctx); err != nil {
				return control.Reply{}, err
			}
			if f.Sub != prevSub && f.LastRow != nil && !f.LastRow.Running() {
				return a.Reply, nil
			}
			// The end may come just after the answer on a hub.
			deadline := time.After(2 * time.Second)
			for !f.View.Ended {
				select {
				case <-f.Sub.Ready():
					prevSub := f.Sub
					if err := f.drainOrRecover(ctx); err != nil {
						return control.Reply{}, err
					}
					if f.Sub != prevSub && f.LastRow != nil && !f.LastRow.Running() {
						return a.Reply, nil
					}
				case <-deadline:
					return a.Reply, nil
				case <-client.Done():
					f.drain()
					return a.Reply, nil
				}
			}
			return a.Reply, nil
		case <-f.Sub.Ready():
			if client.Err() != nil {
				if reply, finished, err := f.handleDisconnect(ctx, &replies, stopCtx); finished {
					return reply, err
				}
				continue
			}
			if err := f.drainOrRecover(ctx); err != nil {
				return control.Reply{}, err
			}
			if replies == nil && f.View.Ended {
				return f.View.EndAnswer()
			}
		case <-client.Done():
			if reply, finished, err := f.handleDisconnect(ctx, &replies, stopCtx); finished {
				return reply, err
			}
		case <-done:
			if f.Detach {
				return control.Reply{}, ErrDetached
			}
			done = nil
			f.View.Interrupted = true
			go f.stopTurn(stopCtx, client, f.StopFrom)
		}
	}
}

// rejoin reaches the worker again after the connection ended during the
// turn, says it fell behind where the daemon said so, and catches up from
// the session's committed lines.
func (f *RemoteFollow) Rejoin(ctx context.Context) error {
	oldClient := f.CurrentClient()
	behind := oldClient != nil && oldClient.Behind()
	if f.Sub != nil {
		f.Sub.Close()
	}
	baseCtx := context.WithoutCancel(ctx)
	if f.Detach {
		baseCtx = ctx
	}
	reachCtx, cancel := context.WithTimeout(baseCtx, 30*time.Second)
	defer cancel()
	var client *control.Client
	var err error
	reach := f.Reach
	if reach == nil {
		reach = f.Worker.Reconnect
	}
	for attempt := 0; attempt < 5; attempt++ {
		if f.Detach && ctx.Err() != nil {
			return ErrDetached
		}
		client, err = reach(reachCtx)
		if err == nil {
			break
		}
		if f.Detach && ctx.Err() != nil {
			return ErrDetached
		}
		timer := time.NewTimer(time.Duration(attempt+1) * 100 * time.Millisecond)
		select {
		case <-reachCtx.Done():
			timer.Stop()
			if f.Detach && ctx.Err() != nil {
				return ErrDetached
			}
			return fmt.Errorf("lost the connection to the backend during the turn (it goes on there: follow it with --attach): %w", reachCtx.Err())
		case <-timer.C:
		}
	}
	if err != nil {
		if f.Detach && ctx.Err() != nil {
			return ErrDetached
		}
		return fmt.Errorf("lost the connection to the backend during the turn (it goes on there: follow it with --attach): %w", err)
	}
	if behind {
		f.View.Ui.AppendNotice("fell behind the backend; caught up from the session")
	} else {
		f.View.Ui.AppendNotice("reconnected to the backend")
	}
	if prev := f.ReplaceClient(client); f.ownsClient && prev != nil && prev != client {
		_ = prev.Close()
	}
	f.reconnected = true
	committed := f.View.Committed
	return f.watchAndCatchUp(reachCtx, &committed)
}

func (f *RemoteFollow) RecoverBehind(ctx context.Context) error {
	if f.Sub != nil {
		f.Sub.Close()
	}
	baseCtx := context.WithoutCancel(ctx)
	if f.Detach {
		baseCtx = ctx
	}
	catchupCtx, cancel := context.WithTimeout(baseCtx, 30*time.Second)
	defer cancel()
	f.View.Ui.AppendNotice("fell behind the backend; caught up from the session")
	committed := f.View.Committed
	err := f.watchAndCatchUp(catchupCtx, &committed)
	if err != nil && f.Detach && ctx.Err() != nil {
		return ErrDetached
	}
	return err
}

func (f *RemoteFollow) drainOrRecover(ctx context.Context) error {
	f.drain()
	if errors.Is(f.Sub.Err(), control.ErrSubscriptionBehind) {
		if c := f.CurrentClient(); c != nil && c.Err() != nil {
			return f.Rejoin(ctx)
		}
		return f.RecoverBehind(ctx)
	}
	return nil
}

func (f *RemoteFollow) drain() {
	for {
		ev, ok := f.Sub.TryNext()
		if !ok {
			return
		}
		f.Tell(ev)
	}
}

// tell tells the view one event. The end of another turn of the root is not
// this turn's, and neither is its answer: a later turn's says this one was
// over before that one began, and an earlier one's, told late, says nothing
// of this one.
func (f *RemoteFollow) Tell(ev control.Event) {
	if ev.Agent == f.Id && ev.End != nil && !f.own(ev.End.From) {
		if *ev.End.From > *f.turnFrom() {
			f.View.over(nil, nil)
		}
		return
	}
	f.View.event(ev)
}
