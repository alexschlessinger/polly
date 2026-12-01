package main

import (
	"os"

	tcell "github.com/gdamore/tcell/v3"
)

// terminalFX emits window-level terminal effects — title, taskbar progress,
// OSC 7501 program status, desktop notifications — through the tcell screen so
// every escape shares tcell's output path and lifecycle (tcell pushes the title
// stack on entry and pops it on exit). Callers pass desired state each frame;
// only changes reach the terminal. All methods are called from the render/event
// goroutine and are inert on a nil controller, so unit tests and the fallback
// REPL need no stubs.
type terminalFX struct {
	screen tcell.Screen
	// printer is tcell's raw writer (tScreen.Print), used for OSC 9;4 progress
	// and OSC 7501 program status sequences that tcell has no API for; nil when
	// the screen implementation doesn't expose it.
	printer         interface{ Print(string) }
	progressOK      bool
	programStatusOK bool
	lastTitle       string
	osc             oscFXState
}

func newTerminalFX(screen tcell.Screen) *terminalFX {
	return &terminalFX{
		screen:          screen,
		printer:         screenPrinter(screen),
		progressOK:      supportsProgressOSC(os.Getenv),
		programStatusOK: supportsProgramStatusOSC(os.Getenv),
	}
}

type ttyStringPrinter struct {
	tty tcell.Tty
}

func (p ttyStringPrinter) Print(s string) {
	_, _ = p.tty.Write([]byte(s))
}

// screenPrinter unwraps Polly's screen decorators (themedScreen and
// trackedPaintScreen) so raw OSC escapes still reach tcell's tScreen.Print or
// its underlying Tty.
func screenPrinter(screen tcell.Screen) interface{ Print(string) } {
	for screen != nil {
		if p, ok := screen.(interface{ Print(string) }); ok {
			return p
		}
		switch wrapped := screen.(type) {
		case themedScreen:
			screen = wrapped.Screen
		case *trackedPaintScreen:
			screen = wrapped.Screen
		default:
			if tty, ok := screen.Tty(); ok && tty != nil {
				return ttyStringPrinter{tty: tty}
			}
			return nil
		}
	}
	return nil
}

func (fx *terminalFX) setTitle(title string) {
	if fx == nil || fx.screen == nil || title == fx.lastTitle {
		return
	}
	fx.lastTitle = title
	fx.screen.SetTitle(title)
}

func (fx *terminalFX) setProgress(state string) {
	if fx == nil || fx.printer == nil {
		return
	}
	fx.osc.writeProgress(fx.progressOK, state, fx.printer.Print)
}

func (fx *terminalFX) setProgramStatus(snap programStatusSnapshot) {
	if fx == nil || fx.printer == nil {
		return
	}
	fx.osc.writeProgramStatus(fx.programStatusOK, snap, fx.printer.Print)
}

func (fx *terminalFX) notify(title, body string) {
	if fx == nil || fx.screen == nil {
		return
	}
	fx.screen.ShowNotification(sanitizeNotice(title), sanitizeNotice(body))
}

// shutdown clears any lingering taskbar progress and OSC 7501 status records.
// Must run while the screen is still active; tcell itself restores the window
// title on Close.
func (fx *terminalFX) shutdown() {
	fx.setProgress(progressNone)
	if fx == nil || fx.printer == nil {
		return
	}
	fx.osc.clearProgramStatus(fx.programStatusOK, fx.printer.Print)
}
