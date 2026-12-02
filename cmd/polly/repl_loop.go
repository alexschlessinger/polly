package main

import (
	"context"
	"sync"
	"time"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/screenimg"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/termfx"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/termimg"
	tcell "github.com/gdamore/tcell/v3"
	ui "github.com/metaspartan/gotui/v5"
)

func (r *managedREPL) Run(ctx context.Context, runTurn turnRunner) error {
	// The screen this run paints on: the terminal's own, or an off-screen
	// terminal emulator when a shot script supplies the input.
	if r.headless == nil {
		if err := ui.Init(); err != nil {
			return err
		}
	} else if err := r.headless.installScreen(); err != nil {
		return err
	}
	// gotui inits the tcell screen with a white default foreground, and tcell
	// substitutes that default for any cell drawn with the zero style — which is
	// exactly our ColorClear body text (input + LLM responses). Reset the screen
	// default to all-defaults so unstyled text emits the terminal's own
	// foreground (SGR 39) and follows the theme instead of being forced white.
	// themedScreen then substitutes the theme's surface roles for those
	// defaults; with both at inherit it is the same all-defaults style.
	ui.DefaultBackend.Screen = themedScreen{r.painter.track(ui.DefaultBackend.Screen)}
	syncThemeSurface()
	// Motion reports route inspector navigation by pointer position and allow
	// divider dragging. Button reports keep wheel scrolling separate from keys.
	// Native text selection uses the terminal's shift/option override.
	ui.DefaultBackend.Screen.EnableMouse(tcell.MouseButtonEvents | tcell.MouseMotionEvents)
	// Focus reports gate desktop notifications (notify only when the user is
	// known to be elsewhere); terminals without focus reporting simply never
	// flip the gate open.
	ui.DefaultBackend.Screen.EnableFocus()
	r.fx = termfx.NewScreenFX(ui.DefaultBackend.Screen)
	r.startPanes()
	r.affordanceW = &affordanceLayer{}
	if r.headless == nil {
		r.images = termimg.NewManager(ui.DefaultBackend.Screen)
	} else {
		// Nothing off-screen speaks kitty or sixel, so the images a frame would
		// have drawn are tracked as pixels instead (see termimg.Placements) and
		// painted into each capture by repl_screenshot.go. The cell pixel size
		// is the capture's own, so placements land on the same pixels the PNG
		// draws.
		width, height := ui.DefaultBackend.Screen.Size()
		cellWidth, cellHeight := screenimg.CellSize()
		r.images = termimg.NewRenderManager(ui.DefaultBackend.Screen, width, height, cellWidth, cellHeight)
	}
	r.model.mu.Lock()
	r.model.affordances.enabled = ui.DefaultBackend.Screen.Colors() > 0
	r.model.affordances.inputAt = time.Now()
	r.model.nativeImages = r.images != nil
	r.model.visual.invalidate()
	r.model.mu.Unlock()
	// Restore the terminal exactly once. Signal cancellation unwinds through
	// this defer; terminal effects clear first so the progress OSC goes out
	// while the screen is still up.
	var closeOnce sync.Once
	closeUI := func() {
		closeOnce.Do(func() {
			if r.images != nil {
				r.images.Shutdown()
				r.images = nil
			}
			r.fx.Shutdown()
			r.closePanes()
			ui.Close()
		})
	}
	setBeforeExit(closeUI)
	defer func() {
		setBeforeExit(nil)
		closeUI()
	}()

	r.runCtx = ctx
	r.runTurn = runTurn
	defer r.drainOpen()

	r.initHistory()
	defer r.closeHistory()

	// Clipboard captures and materialized prepared-payload previews share this
	// cache; once their transcripts are gone, stale files serve no one.
	go func() {
		if dir, err := attachmentCacheDir(); err == nil {
			sweepAttachmentCache(dir, time.Now())
		}
	}()

	r.setupWidgets()
	r.model.mu.Lock()
	// The sandbox posture reads from the masthead, exceptional or not; the
	// line frontends keep their startup notice.
	r.model.masthead = mastheadState{enabled: true, sandbox: mastheadPosture(r.config, r.state)}
	r.model.visual.invalidate()
	r.appendPendingSandboxWarningsLocked()
	if r.config.Setup {
		r.openSetupForm()
		if m := r.model.modal; m != nil && m.modelForm != nil && r.panes.opener == nil {
			m.modelForm.startupPending = true
		}
	}
	r.model.mu.Unlock()
	r.render()

	// Input comes from the terminal's event queue, or from a shot script that
	// plays on its own goroutine: its keys arrive here as the events a terminal
	// would deliver, and its other steps ride uiTasks (see repl_headless.go).
	var events <-chan ui.Event
	eventsDone := make(chan struct{})
	defer close(eventsDone)
	if r.headless == nil {
		events = pollManagedEvents(ui.DefaultBackend.Screen, eventsDone)
	} else {
		events = r.headless.keys
		go r.headless.play(ctx, r)
	}
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	defer r.cancelWheelPaint()

	for {
		select {
		case <-ctx.Done():
			r.cancelTurns()
			return context.Cause(ctx)
		case <-r.tabEvents:
			// A turn settled, a lease ended, or a cancel grace ran out on
			// some tab. A lost lease that leaves nothing to show ends the
			// run with its typed cause, as it did when the run context was
			// parented on the session.
			if err := r.settleTabs(ctx, runTurn); err != nil {
				r.cancelTurns()
				return err
			}
			if r.quitSettled() {
				return nil
			}
			r.render()
		case <-r.quitDeadline:
			// The grace for running turns is up; they are cut off.
			r.quitTimedOut = true
			return nil
		case res := <-r.openDone:
			r.finishOpen(res)
			r.render()
		case <-r.quit:
			if r.beginQuit() {
				return nil
			}
			r.render()
		case <-r.suspend:
			if err := r.suspendUI(ui.DefaultBackend.Screen); err != nil {
				r.model.mu.Lock()
				r.model.appendNoticeLine("Suspend failed · " + err.Error())
				r.model.mu.Unlock()
			}
			r.render()
		case <-r.state.sandboxWarningNotify():
			if r.drainAllTabSandboxWarnings() {
				r.render()
			}
		case <-r.images.ReadyEvents():
			// CPU-heavy image preparation finishes off-thread. The event loop
			// remains the sole owner of terminal writes and cell locks.
			r.render()
		case <-ticker.C:
			visibleWarned := r.drainAllTabSandboxWarnings()
			workspaceChanged := false
			for _, tab := range r.tabs {
				if tab.state.finishWorkspaceChanges(ctx) {
					tab.model.mu.Lock()
					tab.model.setWorkspaceChanges(workspaceChangesPresentation(tab.state.workspaceChanges.currentReport()))
					tab.model.mu.Unlock()
					r.startQueued(ctx, tab, runTurn)
					workspaceChanged = true
				}
			}
			// A theme edit is applied here and repaints on its own: needsTick()
			// is false for an idle REPL, so the watcher cannot ride that branch
			// or the new colors would wait for the next keystroke.
			now := time.Now()
			themed := r.pollTheme(now)
			if visibleWarned || themed || workspaceChanged || r.needsTick() {
				r.render()
			} else {
				r.tickAffordances(now)
			}
		case <-r.wheelPaintC:
			r.render()
		case ev, ok := <-events:
			if !ok {
				events = nil
				continue
			}
			if r.handlePaintEvent(ev) {
				if r.beginQuit() {
					return nil
				}
				r.render()
				continue
			}
			r.applyTabRequests()
			r.startPendingTurn(ctx, runTurn)
			if tab := r.visibleTab(); tab.turnDone == nil {
				r.startQueued(ctx, tab, runTurn)
			}
			r.paintAfterEvent(ev)
		case p := <-r.pending:
			r.startManagedTurn(ctx, r.tabForModel(p.model), p.turn, runTurn)
			r.render()
		case task := <-r.uiTasks:
			task()
			r.render()
		case ev := <-r.panes.events:
			// The pane shows this process's state, so its events repaint like
			// the main screen's: wheel turns coalesce, the rest paint at once.
			if r.handlePaneEvent(ev) {
				if isWheelEvent(ev.ev) {
					r.scheduleWheelPaint()
				} else {
					r.render()
				}
			}
		}
		// Every arm may leave a recorded tab request behind (a queued /close
		// drained by settleTabs, a picker choice landing with an open
		// session), so the loop applies them once per iteration rather than
		// trusting each arm to remember.
		if r.applyTabRequests() {
			r.render()
		}
	}
}

// acceptsInput reports whether the composer would submit rather than queue,
// which is what a shot script waits for before its first typed line: the
// startup workspace baseline runs behind the first frame.
func (r *managedREPL) acceptsInput() bool {
	if r.opening != "" || r.state.workspaceChangesPending() {
		return false
	}
	r.model.mu.Lock()
	defer r.model.mu.Unlock()
	return !r.model.busy
}

// appendPendingSandboxWarningsLocked moves every queued sandbox warning into
// the transcript. The managed event loop owns this drain so warnings found by
// background tool activation cannot mutate the model or terminal directly.
// Caller must hold r.model.mu.
func (r *managedREPL) appendPendingSandboxWarningsLocked() bool {
	if r == nil {
		return false
	}
	warnings := r.state.drainSandboxWarnings()
	for _, body := range warnings {
		r.model.appendNoticeLine("Warning: " + body)
	}
	return len(warnings) > 0
}

// drainAllTabSandboxWarnings drains queued sandbox warnings across every open
// tab (including hidden tabs) into each tab's own transcript, returning whether
// the visible tab received any warnings. Runs on the event loop with no model
// lock held.
func (r *managedREPL) drainAllTabSandboxWarnings() bool {
	if r == nil {
		return false
	}
	visibleAppended := false
	seenVisible := false
	for _, tab := range r.tabs {
		if tab == nil || tab.state == nil || tab.model == nil {
			continue
		}
		if tab.model == r.model {
			seenVisible = true
		}
		warnings := tab.state.drainSandboxWarnings()
		if len(warnings) == 0 {
			continue
		}
		tab.model.mu.Lock()
		for _, body := range warnings {
			tab.model.appendNoticeLine("Warning: " + body)
		}
		tab.model.mu.Unlock()
		if tab.model == r.model {
			visibleAppended = true
		}
	}
	if !seenVisible && r.state != nil && r.model != nil {
		if warnings := r.state.drainSandboxWarnings(); len(warnings) > 0 {
			r.model.mu.Lock()
			for _, body := range warnings {
				r.model.appendNoticeLine("Warning: " + body)
			}
			r.model.mu.Unlock()
			visibleAppended = true
		}
	}
	return visibleAppended
}

// needsTick reports whether the periodic render tick should repaint. Only a
// live turn needs whole-frame refreshes (spinners and elapsed timers). Idle
// affordance feedback has a separate cell-only tick, avoiding a full repaint
// ~20 times a second while sitting at the prompt.
func (r *managedREPL) needsTick() bool {
	if r.viewNeedsTick() {
		return true
	}
	if wall := r.panes.wall; wall != nil {
		for _, p := range wall.panes {
			tick := false
			r.within(p, func() { tick = r.viewNeedsTick() })
			if tick {
				return true
			}
		}
	}
	for _, tab := range r.tabs {
		if tab.state != nil && tab.state.swarm != nil && (tab.swarmActive || tab.state.swarm.HasActive()) {
			return true
		}
	}
	r.model.mu.Lock()
	defer r.model.mu.Unlock()
	// Context reads at most once a second; its short transitions alone need
	// animation frames. Other live listings repaint to follow the tabs.
	if r.floatsNeedTick(time.Now()) {
		return true
	}
	return r.model.busy || r.model.modal != nil && r.model.modal.refresh != nil
}

// viewNeedsTick reports whether the inspected view wants the periodic
// repaint: a failed read is due a retry, its session's turn is running, or
// its saved state is due another read.
func (r *managedREPL) viewNeedsTick() bool {
	if !r.workspace().inspector.open {
		return false
	}
	i := &r.workspace().inspector
	v := i.current
	if v != nil && !v.loading && !v.unavailable && v.failures > 0 && !time.Now().Before(v.retryAt) {
		return true
	}
	tab := r.inspectionTab(i.target)
	if tab != nil {
		tab.model.mu.Lock()
		busy := tab.model.busy
		tab.model.mu.Unlock()
		if busy {
			return true
		}
	}
	if (i.target.kind == agentsViewKind || tab == nil || v != nil && v.saved != nil) && (v == nil || !v.loading && !v.unavailable && v.failures == 0) && time.Since(i.refreshAt) >= r.inspectorRefreshInterval(i.target) {
		return true
	}
	return false
}

// wantsRenderForEvent reports whether to repaint after handling ev. Bracketed
// paste arrives as one event per rune; those are coalesced into a single
// repaint when the paste's closing marker flips m.pasting back off (handleEvent
// clears it), so a large paste draws once instead of once per character.
func (r *managedREPL) wantsRenderForEvent(ev ui.Event) bool {
	// Button-free motion and release only update pointer/drag state; a
	// repaint is due only when the target under the pointer changed (the
	// grip, a thumb, or a hover-marked link, label, row, or button).
	if ev.Type == ui.MouseEvent && ev.ID == "<MouseRelease>" {
		return r.chromeHoverChanged
	}
	if mouse, ok := ev.Payload.(ui.Mouse); ok && r.passiveDrag(mouse) {
		return false
	}
	if ev.ID == pasteStartID {
		return false
	}
	r.model.mu.Lock()
	defer r.model.mu.Unlock()
	return !r.model.pasting
}
