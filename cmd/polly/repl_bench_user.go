package main

import (
	"context"
	"image"
	"math/rand/v2"
	"sync/atomic"
	"time"

	"github.com/gdamore/tcell/v3"
	ui "github.com/metaspartan/gotui/v5"
)

var benchPrompts = []string{
	"Profile the transcript wrap cache and patch the frame diff hotpath",
	"Run go test -race on the REPL benchmark suite and fix any race",
	"Spawn two workers to audit visual row caching and streaming markdown latency",
	"Write a bounded ring buffer and check streaming Chroma highlighting",
	"Add a SQLite index migration and tune WAL autocheckpoint",
	"Launch a layout geometry worker while tightening transcriptHeight",
	"Deep dive on context compaction thresholds and prompt cache reuse",
	"Verify tool disclosure hitboxes and scrollback anchor preservation",
	"Check swarm child agent delivery and update the session checklist",
	"Benchmark full-screen repaints under docked Sessions and Agents panels",
}

// benchUserInput drives managedREPL.Run as a simulated interactive user,
// injecting real keyboard and mouse ui.Events onto its own channel.
type benchUserInput struct {
	events chan ui.Event
	rng    *rand.Rand

	modalsOpened     atomic.Int64
	scrollActions    atomic.Int64
	expansions       atomic.Int64
	queuedPrompts    atomic.Int64
	promptsSubmitted atomic.Int64
}

func newBenchUserInput(seed int64) *benchUserInput {
	return &benchUserInput{
		events: make(chan ui.Event),
		rng:    rand.New(rand.NewPCG(uint64(seed), uint64(seed)^0x9e3779b97f4a7c15)),
	}
}

func (u *benchUserInput) send(ctx context.Context, r *managedREPL, ev ui.Event) error {
	select {
	case u.events <- ev:
		return nil
	case <-r.bench.stopCh:
		return context.Canceled
	case <-r.work.ctx.Done():
		return context.Canceled
	case <-ctx.Done():
		return context.Cause(ctx)
	}
}

func (u *benchUserInput) press(ctx context.Context, r *managedREPL, name string) error {
	if name == "alt+p" {
		return u.send(ctx, r, ui.Event{Type: ui.KeyboardEvent, ID: "<M-p>"})
	}
	ev, ok := headlessKeyEvent(name)
	if !ok {
		return nil
	}
	return u.send(ctx, r, ev)
}

func (u *benchUserInput) typeText(ctx context.Context, r *managedREPL, text string) error {
	for _, ch := range text {
		ev := convertTcellKey(tcell.NewEventKey(tcell.KeyRune, string(ch), tcell.ModNone))
		if err := u.send(ctx, r, ev); err != nil {
			return err
		}
	}
	return nil
}

func (u *benchUserInput) submitLine(ctx context.Context, r *managedREPL, line string) error {
	if err := u.typeText(ctx, r, line); err != nil {
		return err
	}
	return u.press(ctx, r, "enter")
}

func (u *benchUserInput) click(ctx context.Context, r *managedREPL, pt image.Point) error {
	for _, id := range []string{"<MouseLeft>", "<MouseRelease>"} {
		if err := u.send(ctx, r, ui.Event{Type: ui.MouseEvent, ID: id, Payload: ui.Mouse{X: pt.X, Y: pt.Y}}); err != nil {
			return err
		}
	}
	return nil
}

func (u *benchUserInput) wheel(ctx context.Context, r *managedREPL, pt image.Point, up bool) error {
	id := "<MouseWheelDown>"
	if up {
		id = "<MouseWheelUp>"
	}
	return u.send(ctx, r, ui.Event{Type: ui.MouseEvent, ID: id, Payload: ui.Mouse{X: pt.X, Y: pt.Y}})
}

func (u *benchUserInput) onLoop(ctx context.Context, r *managedREPL, fn func()) error {
	done := make(chan struct{})
	if !r.postUI(ctx, func() { fn(); close(done) }) {
		if ctx.Err() != nil {
			return context.Cause(ctx)
		}
		return context.Canceled
	}
	select {
	case <-done:
		return nil
	case <-r.bench.stopCh:
		return context.Canceled
	case <-r.work.ctx.Done():
		return context.Canceled
	case <-ctx.Done():
		return context.Cause(ctx)
	}
}

func (u *benchUserInput) sleepPaced(ctx context.Context, r *managedREPL, _, _ time.Duration) error {
	return r.bench.waitPlayable(ctx)
}

func (u *benchUserInput) waitIdle(ctx context.Context, r *managedREPL) error {
	for {
		if err := r.bench.waitPlayable(ctx); err != nil {
			return err
		}
		ch := r.bench.idleWaitCh()
		ready := false
		if err := u.onLoop(ctx, r, func() {
			ready = r.acceptsInput()
		}); err != nil {
			return err
		}
		if ready {
			return nil
		}
		timer := time.NewTimer(5 * time.Millisecond)
		select {
		case <-ch:
			timer.Stop()
		case <-timer.C:
		case <-r.bench.stopCh:
			timer.Stop()
			return context.Canceled
		case <-r.work.ctx.Done():
			timer.Stop()
			return context.Canceled
		case <-ctx.Done():
			timer.Stop()
			return context.Cause(ctx)
		}
	}
}

func (u *benchUserInput) ensureCleanState(ctx context.Context, r *managedREPL) error {
	for range 6 {
		var sendEsc, retry bool
		if err := u.onLoop(ctx, r, func() {
			r.model.mu.Lock()
			if !r.model.ed.Empty() {
				r.model.ed.Clear()
			}
			switch {
			case r.model.modal != nil || r.focusedOwnWindow() != nil || r.workspace().inspector.open:
				sendEsc = true
			case len(r.panes.ownWindows()) > 0:
				own := r.panes.ownWindows()
				if r.giveKeys(own[0]) {
					sendEsc = true
				} else {
					r.endFloat(own[0], true)
					retry = true
				}
			}
			r.model.mu.Unlock()
		}); err != nil {
			return err
		}
		if !sendEsc && !retry {
			return nil
		}
		if sendEsc {
			if err := u.press(ctx, r, "esc"); err != nil {
				return err
			}
		}
	}
	return nil
}

func (u *benchUserInput) run(ctx context.Context, r *managedREPL) {
	if err := u.waitIdle(ctx, r); err != nil {
		return
	}

	submitted := 0
	for {
		if r.bench.opts.Turns > 0 && submitted >= r.bench.opts.Turns {
			break
		}
		if err := u.ensureCleanState(ctx, r); err != nil {
			return
		}
		if err := u.waitIdle(ctx, r); err != nil {
			return
		}
		if r.bench.opts.Turns > 0 && submitted >= r.bench.opts.Turns {
			break
		}

		prompt := benchPrompts[submitted%len(benchPrompts)]
		if err := u.submitLine(ctx, r, prompt); err != nil {
			return
		}
		submitted++
		u.promptsSubmitted.Add(1)

		// Occasionally queue a follow-up prompt mid-turn when autopilot is on.
		queuedThisTurn := false
		if r.bench.autopilotEnabled() && submitted%5 == 0 && (r.bench.opts.Turns == 0 || submitted < r.bench.opts.Turns) {
			var busy bool
			if err := u.onLoop(ctx, r, func() {
				r.model.mu.Lock()
				busy = r.model.busy
				r.model.mu.Unlock()
			}); err != nil {
				return
			}
			if busy {
				followUp := benchPrompts[(submitted+3)%len(benchPrompts)]
				if err := u.submitLine(ctx, r, followUp); err != nil {
					return
				}
				submitted++
				u.promptsSubmitted.Add(1)
				u.queuedPrompts.Add(1)
				queuedThisTurn = true
			}
		}

		doUI := r.bench.autopilotEnabled()
		if doUI && !queuedThisTurn {
			if err := u.runMidTurnAction(ctx, r, submitted); err != nil {
				return
			}
		}

		if err := u.waitIdle(ctx, r); err != nil {
			return
		}

		if doUI {
			if err := u.runPostTurnAction(ctx, r, submitted); err != nil {
				return
			}
		}
	}

	_ = u.waitIdle(ctx, r)
	_ = u.ensureCleanState(ctx, r)
}

func (u *benchUserInput) runMidTurnAction(ctx context.Context, r *managedREPL, turn int) error {
	switch turn % 4 {
	case 1:
		// Scroll back during streaming to exercise the activity ticker and followBottom=false.
		var pt image.Point
		var ok bool
		if err := u.onLoop(ctx, r, func() {
			w, h := ui.TerminalDimensions()
			if w > 4 && h > 6 {
				pt = image.Pt(w/2, max(1, (h-4)/2))
				ok = true
			}
		}); err != nil || !ok {
			return err
		}
		for range 6 {
			if err := u.wheel(ctx, r, pt, true); err != nil {
				return err
			}
		}
		u.scrollActions.Add(1)
		if err := u.sleepPaced(ctx, r, 160*time.Millisecond, 4*time.Millisecond); err != nil {
			return err
		}
		for range 2 {
			if err := u.wheel(ctx, r, pt, false); err != nil {
				return err
			}
		}
		u.scrollActions.Add(1)
		return u.press(ctx, r, "end")

	case 2:
		// Open TODO panel, dock/float with Alt-P, and close.
		if err := u.submitLine(ctx, r, "/todo"); err != nil {
			return err
		}
		u.modalsOpened.Add(1)
		if err := u.sleepPaced(ctx, r, 200*time.Millisecond, 5*time.Millisecond); err != nil {
			return err
		}
		if err := u.press(ctx, r, "alt+p"); err != nil {
			return err
		}
		if err := u.sleepPaced(ctx, r, 160*time.Millisecond, 4*time.Millisecond); err != nil {
			return err
		}
		return u.ensureCleanState(ctx, r)

	case 3:
		// Open Agents inspector if agents status field is visible, drill into a child agent, dock, scroll, close.
		var pt image.Point
		var hasAgents bool
		if err := u.onLoop(ctx, r, func() {
			_, h := ui.TerminalDimensions()
			r.model.mu.Lock()
			f := r.model.status.agentsField
			r.model.mu.Unlock()
			if f.Cols > 0 && h > 1 {
				pt = image.Pt(f.X, h-1)
				hasAgents = true
			}
		}); err != nil {
			return err
		}
		if !hasAgents {
			return u.openAndInspectContext(ctx, r)
		}
		if err := u.click(ctx, r, pt); err != nil {
			return err
		}
		u.modalsOpened.Add(1)
		if err := u.sleepPaced(ctx, r, 180*time.Millisecond, 6*time.Millisecond); err != nil {
			return err
		}
		_ = u.press(ctx, r, "down")
		_ = u.press(ctx, r, "enter")
		if err := u.sleepPaced(ctx, r, 180*time.Millisecond, 6*time.Millisecond); err != nil {
			return err
		}
		_ = u.press(ctx, r, "alt+p")
		_ = u.press(ctx, r, "pgup")
		_ = u.press(ctx, r, "pgdn")
		u.scrollActions.Add(1)
		if err := u.sleepPaced(ctx, r, 160*time.Millisecond, 4*time.Millisecond); err != nil {
			return err
		}
		return u.ensureCleanState(ctx, r)

	default:
		return u.openAndInspectContext(ctx, r)
	}
}

func (u *benchUserInput) openAndInspectContext(ctx context.Context, r *managedREPL) error {
	if err := u.submitLine(ctx, r, "/context"); err != nil {
		return err
	}
	u.modalsOpened.Add(1)
	if err := u.sleepPaced(ctx, r, 180*time.Millisecond, 5*time.Millisecond); err != nil {
		return err
	}
	_ = u.press(ctx, r, "enter")
	if err := u.sleepPaced(ctx, r, 160*time.Millisecond, 4*time.Millisecond); err != nil {
		return err
	}
	return u.ensureCleanState(ctx, r)
}

func (u *benchUserInput) runPostTurnAction(ctx context.Context, r *managedREPL, turn int) error {
	switch turn % 4 {
	case 1:
		// Expand a visible tool output or disclosure row, then toggle Ctrl-O bulk expand/collapse.
		var pt image.Point
		var found bool
		if err := u.onLoop(ctx, r, func() {
			r.model.mu.Lock()
			if len(r.model.toolOutputLinks) > 0 {
				l := r.model.toolOutputLinks[len(r.model.toolOutputLinks)-1]
				pt = image.Pt(l.X, l.Y)
				found = true
			} else {
				for _, list := range r.model.disclosurePlacements {
					if len(list) > 0 {
						d := list[len(list)-1]
						pt = image.Pt(d.X, d.Y)
						found = true
						break
					}
				}
			}
			r.model.mu.Unlock()
		}); err != nil {
			return err
		}
		if found {
			if err := u.click(ctx, r, pt); err != nil {
				return err
			}
			u.expansions.Add(1)
			if err := u.sleepPaced(ctx, r, 220*time.Millisecond, 8*time.Millisecond); err != nil {
				return err
			}
		}
		if err := u.press(ctx, r, "c-o"); err != nil {
			return err
		}
		u.expansions.Add(1)
		if err := u.sleepPaced(ctx, r, 180*time.Millisecond, 6*time.Millisecond); err != nil {
			return err
		}
		if err := u.press(ctx, r, "c-o"); err != nil {
			return err
		}
		u.expansions.Add(1)
		return nil

	case 2:
		// Open Sessions picker (Ctrl-G), navigate, toggle dock, close with Escape (never Enter).
		if err := u.press(ctx, r, "c-g"); err != nil {
			return err
		}
		u.modalsOpened.Add(1)
		if err := u.sleepPaced(ctx, r, 220*time.Millisecond, 8*time.Millisecond); err != nil {
			return err
		}
		_ = u.press(ctx, r, "down")
		_ = u.press(ctx, r, "down")
		_ = u.press(ctx, r, "up")
		_ = u.press(ctx, r, "alt+p")
		if err := u.sleepPaced(ctx, r, 160*time.Millisecond, 4*time.Millisecond); err != nil {
			return err
		}
		return u.ensureCleanState(ctx, r)

	case 3:
		// Open Help modal, scroll, filter, clear filter, close.
		if err := u.submitLine(ctx, r, "/help"); err != nil {
			return err
		}
		u.modalsOpened.Add(1)
		if err := u.sleepPaced(ctx, r, 220*time.Millisecond, 8*time.Millisecond); err != nil {
			return err
		}
		_ = u.press(ctx, r, "down")
		_ = u.press(ctx, r, "pgdn")
		u.scrollActions.Add(1)
		_ = u.typeText(ctx, r, "scroll")
		if err := u.sleepPaced(ctx, r, 200*time.Millisecond, 6*time.Millisecond); err != nil {
			return err
		}
		for range len("scroll") {
			_ = u.press(ctx, r, "backspace")
		}
		return u.ensureCleanState(ctx, r)

	default:
		// Open Theme picker, live-preview 3 shipped themes, and revert cleanly with Escape.
		if err := u.submitLine(ctx, r, "/theme"); err != nil {
			return err
		}
		u.modalsOpened.Add(1)
		for range 3 {
			if err := u.sleepPaced(ctx, r, 160*time.Millisecond, 6*time.Millisecond); err != nil {
				return err
			}
			_ = u.press(ctx, r, "down")
		}
		if err := u.sleepPaced(ctx, r, 180*time.Millisecond, 6*time.Millisecond); err != nil {
			return err
		}
		return u.ensureCleanState(ctx, r)
	}
}
