package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/headlessscreen"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/sandboxprofile"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/screenimg"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/style"
	tcell "github.com/gdamore/tcell/v3"
	ui "github.com/metaspartan/gotui/v5"
)

// defaultScreenshotSentinel marks a parked /screenshot with no explicit path
// so writeScreenshot allocates a fresh 0600 temp file when the frame is ready.
const defaultScreenshotSentinel = "\x00default"

// requestScreenshot parks a /screenshot for the next painted frame. The capture
// has to read the screen after the composer cleared and before the command's
// own notice lands, which is exactly the frame the loop paints once the command
// has run.
func (r *managedREPL) requestScreenshot(path string) {
	if path == "" {
		r.shotPath = defaultScreenshotSentinel
		return
	}
	r.shotPath = sandboxprofile.ExpandHome(path)
}

// finishPendingScreenshot writes the frame render just painted and appends its
// notice, which therefore lands on the following frame rather than inside the
// image it reports. Caller must not hold the model lock: the capture reads the
// screen and encodes a PNG.
func (r *managedREPL) finishPendingScreenshot() {
	path := r.shotPath
	if path == "" {
		return
	}
	r.shotPath = ""
	if path == defaultScreenshotSentinel {
		path = ""
	}
	saved, err := r.writeScreenshot(path)
	r.model.mu.Lock()
	if err != nil {
		r.model.appendNoticeLine("screenshot: " + err.Error())
	} else {
		r.model.appendNoticeLine("screenshot: " + saved)
	}
	r.model.mu.Unlock()
	r.wakeTabs()
}

// captureSource reads presented output when the installed screen can decode
// it, whatever wrappers the run put around it, and logical cells otherwise.
func captureSource(screen tcell.Screen) (screenimg.Source, error) {
	if screen == nil {
		return nil, errors.New("no screen")
	}
	for {
		switch s := screen.(type) {
		case themedScreen:
			screen = s.Screen
		case *trackedPaintScreen:
			screen = s.Screen
		case interface {
			Snapshot() (*headlessscreen.Frame, error)
		}:
			return s.Snapshot()
		default:
			return screen, nil
		}
	}
}

// writeScreenshot writes a PNG of the cells the screen currently holds, with the
// images polly placed painted over them, and returns the absolute path it
// wrote. Native graphics are escape sequences rather than cells, so without
// those overlays a capture would show empty cells where a terminal shows a
// thumbnail. When path is empty, a fresh 0600 file is allocated in os.TempDir.
func (r *managedREPL) writeScreenshot(path string) (string, error) {
	source, err := captureSource(ui.DefaultBackend.Screen)
	if err != nil {
		return "", err
	}
	fg, bg := screenshotSurface()
	if path == "" {
		return screenimg.SavePNGTemp(os.TempDir(), "polly-screenshot-*.png", source, fg, bg, r.images.Placements()...)
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", fmt.Errorf("resolve screenshot path: %w", err)
	}
	if err := screenimg.SavePNG(abs, source, fg, bg, r.images.Placements()...); err != nil {
		return "", err
	}
	return abs, nil
}

// screenshotSurface is the pair a cell that names no color of its own is
// painted with: the theme's resolved surface roles, or the capture's own
// assumption about the terminal for a theme that leaves them at "inherit",
// since a PNG cell cannot be transparent.
func screenshotSurface() (tcell.Color, tcell.Color) {
	fg, bg := style.Surface()
	if !fg.Valid() {
		fg = screenimg.DefaultForeground
	}
	if !bg.Valid() {
		bg = screenimg.DefaultBackground
	}
	return fg, bg
}
