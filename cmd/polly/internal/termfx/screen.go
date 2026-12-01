package termfx

import (
	"os"

	tcell "github.com/gdamore/tcell/v3"
)

// Printer writes raw escape sequences to the terminal (such as tcell's
// tScreen.Print or an underlying Tty).
type Printer interface {
	Print(string)
}

// ScreenUnwrapper is implemented by tcell.Screen decorators that wrap an
// underlying screen, letting ScreenFX unwrap them to reach the raw Printer.
type ScreenUnwrapper interface {
	UnwrapScreen() tcell.Screen
}

// ScreenFX emits window-level terminal effects — title, taskbar progress,
// OSC 7501 program status, desktop notifications — through the tcell screen so
// every escape shares tcell's output path and lifecycle (tcell pushes the title
// stack on entry and pops it on exit). Callers pass desired state each frame;
// only changes reach the terminal. All methods are called from the render/event
// goroutine and are inert on a nil controller, so unit tests and the fallback
// REPL need no stubs.
type ScreenFX struct {
	screen tcell.Screen
	// printer is tcell's raw writer (tScreen.Print), used for OSC 9;4 progress
	// and OSC 7501 program status sequences that tcell has no API for; nil when
	// the screen implementation doesn't expose it.
	printer         Printer
	progressOK      bool
	programStatusOK bool
	lastTitle       string
	osc             OSCState
}

func NewScreenFX(screen tcell.Screen) *ScreenFX {
	return &ScreenFX{
		screen:          screen,
		printer:         ScreenPrinter(screen),
		progressOK:      SupportsProgressOSC(os.Getenv),
		programStatusOK: SupportsProgramStatusOSC(os.Getenv),
	}
}

func NewScreenFXWithPrinter(screen tcell.Screen, printer Printer, progressOK, programStatusOK bool) *ScreenFX {
	return &ScreenFX{
		screen:          screen,
		printer:         printer,
		progressOK:      progressOK,
		programStatusOK: programStatusOK,
	}
}

type ttyStringPrinter struct {
	tty tcell.Tty
}

func (p ttyStringPrinter) Print(s string) {
	_, _ = p.tty.Write([]byte(s))
}

// ScreenPrinter unwraps screen decorators implementing ScreenUnwrapper so raw
// OSC escapes still reach tcell's tScreen.Print or its underlying Tty.
func ScreenPrinter(screen tcell.Screen) Printer {
	for screen != nil {
		if p, ok := screen.(Printer); ok {
			return p
		}
		if wrapped, ok := screen.(ScreenUnwrapper); ok {
			screen = wrapped.UnwrapScreen()
			continue
		}
		if tty, ok := screen.Tty(); ok && tty != nil {
			return ttyStringPrinter{tty: tty}
		}
		return nil
	}
	return nil
}

func (fx *ScreenFX) SetTitle(title string) {
	if fx == nil || fx.screen == nil || title == fx.lastTitle {
		return
	}
	fx.lastTitle = title
	fx.screen.SetTitle(title)
}

func (fx *ScreenFX) SetProgress(state string) {
	if fx == nil || fx.printer == nil {
		return
	}
	fx.osc.WriteProgress(fx.progressOK, state, fx.printer.Print)
}

func (fx *ScreenFX) SetProgramStatus(snap ProgramStatusSnapshot) {
	if fx == nil || fx.printer == nil {
		return
	}
	fx.osc.WriteProgramStatus(fx.programStatusOK, snap, fx.printer.Print)
}

func (fx *ScreenFX) Notify(title, body string) {
	if fx == nil || fx.screen == nil {
		return
	}
	fx.screen.ShowNotification(SanitizeNotice(title), SanitizeNotice(body))
}

// Shutdown clears any lingering taskbar progress and OSC 7501 status records.
// Must run while the screen is still active; tcell itself restores the window
// title on Close.
func (fx *ScreenFX) Shutdown() {
	fx.SetProgress(ProgressNone)
	if fx == nil || fx.printer == nil {
		return
	}
	fx.osc.ClearProgramStatus(fx.programStatusOK, fx.printer.Print)
}
