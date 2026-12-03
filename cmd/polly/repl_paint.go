package main

import (
	"image"
	"sync"
	"time"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/style"
	"github.com/gdamore/tcell/v3"
	ui "github.com/metaspartan/gotui/v5"
)

// framePainter retains two widget buffers to find changed spans before
// consulting tcell's live cells. trackedPaintScreen also records writes made
// between frames, so animations and hover cannot leave stale cells behind.
type framePainter struct {
	buffer, previous *ui.Buffer
	damage           []paintSpan
	runs             []paintRun
	invalid          bool
	epoch            uint64
}

type paintSpan struct{ start, end int }
type paintRun struct {
	paintSpan
	y int
}

// Native tcell screens expose bulk cell access on their concrete backend.
// Other Screen implementations still work through the public Get/Put API.
type paintCellAccess interface {
	sync.Locker
	GetCells() *tcell.CellBuffer
}

// draw updates the logical screen without presenting it. The caller adds
// screen-only decorations, such as underlines, before one final Show.
// It returns whether any screen cell changed or the screen requires a present.
func (p *framePainter) draw(screen tcell.Screen, items ...ui.Drawable) bool {
	w, h := screen.Size()
	rect := image.Rect(0, 0, w, h)
	if p.buffer == nil || p.buffer.Rectangle != rect {
		p.buffer = ui.NewBuffer(rect)
		p.previous = ui.NewBuffer(rect)
		p.damage = make([]paintSpan, h)
		p.invalid = true
	} else {
		p.buffer, p.previous = p.previous, p.buffer
		p.buffer.Fill(ui.CellClear, rect)
	}
	for _, item := range items {
		item.Lock()
		item.Draw(p.buffer)
		item.Unlock()
	}
	target := screen
	if themed, ok := screen.(themedScreen); ok {
		target = themed.Screen
	}
	tracked, ok := target.(*trackedPaintScreen)
	// Untracked custom screens may be changed through another reference;
	// retain the full live-screen comparison for those callers.
	untracked := !ok || tracked.painter != p
	wasInvalid := p.invalid
	full := untracked || wasInvalid || p.epoch != style.Epoch()
	p.changedRuns(full)
	flushed := p.flush(screen)
	clear(p.damage)
	p.invalid = false
	p.epoch = style.Epoch()
	return untracked || wasInvalid || flushed
}

// Compare fixed-size blocks before consulting the screen. Untouched blank
// columns never reach tcell's Get/Put path.
// Separate runs preserve blank gaps between content in different panes.
func (p *framePainter) changedRuns(full bool) {
	const block = 32
	p.runs = p.runs[:0]
	w := p.buffer.Dx()
	for y := 0; y < p.buffer.Dy(); y++ {
		if full {
			p.addRun(y, 0, w)
			continue
		}
		after := p.buffer.Cells[y*w:][:w]
		before := p.previous.Cells[y*w:][:w]
		damage := p.damage[y]
		for x := 0; x < w; x += block {
			end := min(x+block, w)
			dirty := damage.end > x && damage.start < end
			if !dirty {
				if end-x == block {
					dirty = *(*[block]ui.Cell)(after[x:]) != *(*[block]ui.Cell)(before[x:])
				} else {
					for i := x; i < end; i++ {
						if after[i] != before[i] {
							dirty = true
							break
						}
					}
				}
			}
			if dirty {
				// Include neighbors when a wide glyph crosses a block edge.
				p.addRun(y, max(0, x-1), min(w, end+1))
			}
		}
	}
}

func (p *framePainter) addRun(y, start, end int) {
	if n := len(p.runs); n > 0 && p.runs[n-1].y == y && p.runs[n-1].end >= start {
		p.runs[n-1].end = max(p.runs[n-1].end, end)
		return
	}
	p.runs = append(p.runs, paintRun{paintSpan{start, end}, y})
}

// ASCII cells reuse substrings instead of allocating a string for each cell.
const paintASCII = "\x00\x01\x02\x03\x04\x05\x06\x07\x08\x09\x0a\x0b\x0c\x0d\x0e\x0f" +
	"\x10\x11\x12\x13\x14\x15\x16\x17\x18\x19\x1a\x1b\x1c\x1d\x1e\x1f" +
	" !\"#$%&'()*+,-./0123456789:;<=>?@ABCDEFGHIJKLMNOPQRSTUVWXYZ[\\]^_`abcdefghijklmnopqrstuvwxyz{|}~\x7f"

func (p *framePainter) flush(screen tcell.Screen) bool {
	if len(p.runs) == 0 {
		return false
	}
	// Native screens expose their cell buffer and lock for bulk access. Lock
	// once rather than taking it for each cell; never call screen methods
	// that acquire it while here. Show handles dirty output and image locks.
	target := screen
	if themed, ok := screen.(themedScreen); ok {
		target = themed.Screen
	}
	if tracked, ok := target.(*trackedPaintScreen); ok && tracked.painter == p {
		target = tracked.Screen
	}
	w, h := screen.Size()
	// The painter already resolves the theme and owns the frame. Its writes
	// bypass tracking; only writes made outside this flush create damage.
	get, put := target.Get, target.Put
	if backend, ok := target.(paintCellAccess); ok {
		backend.Lock()
		defer backend.Unlock()
		cells := backend.GetCells()
		w, h = cells.Size()
		get, put = cells.Get, cells.Put
	}
	w, h = min(w, p.buffer.Dx()), min(h, p.buffer.Dy())
	var last ui.Style
	var resolved tcell.Style
	validStyle := false
	wrote := false
	for _, run := range p.runs {
		y := run.y
		if y >= h {
			continue
		}
		row := p.buffer.Cells[y*p.buffer.Dx():][:w]
		for x := run.start; x < min(run.end, w); x++ {
			cell := row[x]
			if cell.Rune == 0 {
				cell = ui.CellClear
			}
			if !validStyle || cell.Style != last {
				last = cell.Style
				resolved = tcell.StyleDefault.Foreground(last.Fg).Background(last.Bg).Attributes(last.Modifier)
				if themed, ok := screen.(themedScreen); ok {
					resolved = themed.surface(resolved)
				}
				validStyle = true
			}
			text := ""
			if cell.Rune >= 0 && cell.Rune < 128 {
				text = paintASCII[cell.Rune : cell.Rune+1]
			} else {
				text = string(cell.Rune)
			}
			oldText, oldStyle, _ := get(x, y)
			if text != oldText || resolved != oldStyle {
				put(x, y, text, resolved)
				wrote = true
			}
		}
	}
	return wrote
}

// All content writers use this screen on the UI loop, including the image
// manager and style-only ticks. The wrapped screen remains responsible for
// synchronization and terminal output. Damage belongs to the same UI loop as
// the painter; reads and terminal event delivery do not mutate it.
type trackedPaintScreen struct {
	tcell.Screen
	painter *framePainter
	style   tcell.Style
}

func (s *trackedPaintScreen) UnwrapScreen() tcell.Screen { return s.Screen }

func (p *framePainter) track(screen tcell.Screen) tcell.Screen {
	if themed, ok := screen.(themedScreen); ok {
		return themedScreen{p.track(themed.Screen)}
	}
	if tracked, ok := screen.(*trackedPaintScreen); ok {
		if tracked.painter == p {
			return screen
		}
		screen = tracked.Screen
	}
	p.invalid = true
	return &trackedPaintScreen{Screen: screen, painter: p, style: tcell.StyleDefault}
}

func (p *framePainter) damageRect(rect image.Rectangle) {
	if p.buffer == nil {
		p.invalid = true
		return
	}
	rect = rect.Intersect(p.buffer.Rectangle)
	if rect.Empty() {
		return
	}
	for y := rect.Min.Y; y < rect.Max.Y; y++ {
		d := &p.damage[y]
		if d.end == 0 {
			d.start, d.end = rect.Min.X, rect.Max.X
		} else {
			d.start, d.end = min(d.start, rect.Min.X), max(d.end, rect.Max.X)
		}
	}
}

func (s *trackedPaintScreen) SetContent(x, y int, primary rune, combining []rune, st tcell.Style) {
	s.painter.damageRect(image.Rect(x-1, y, x+2, y+1))
	s.Screen.SetContent(x, y, primary, combining, st)
}

func (s *trackedPaintScreen) Put(x, y int, str string, st tcell.Style) (string, int) {
	s.painter.damageRect(image.Rect(x-1, y, x+2, y+1))
	return s.Screen.Put(x, y, str, st)
}

func (s *trackedPaintScreen) PutStrStyled(x, y int, str string, st tcell.Style) {
	w, _ := s.Screen.Size()
	s.painter.damageRect(image.Rect(x-1, y, w, y+1))
	s.Screen.PutStrStyled(x, y, str, st)
}

func (s *trackedPaintScreen) PutStr(x, y int, str string) {
	w, _ := s.Screen.Size()
	s.painter.damageRect(image.Rect(x-1, y, w, y+1))
	s.Screen.PutStr(x, y, str)
}

func (s *trackedPaintScreen) Clear() {
	s.painter.invalid = true
	s.Screen.Clear()
}

func (s *trackedPaintScreen) Fill(r rune, st tcell.Style) {
	s.painter.invalid = true
	s.Screen.Fill(r, st)
}

func (s *trackedPaintScreen) SetStyle(st tcell.Style) {
	if st != s.style {
		s.painter.invalid = true
		s.style = st
	}
	s.Screen.SetStyle(st)
}

func (s *trackedPaintScreen) SetSize(w, h int) {
	s.painter.invalid = true
	s.Screen.SetSize(w, h)
}

func (s *trackedPaintScreen) Resize(w, h, pixelW, pixelH int) {
	s.painter.invalid = true
	s.Screen.Resize(w, h, pixelW, pixelH)
}

func (s *trackedPaintScreen) Resume() error {
	s.painter.invalid = true
	return s.Screen.Resume()
}

func (s *trackedPaintScreen) Sync() {
	s.painter.invalid = true
	s.Screen.Sync()
}

func (s *trackedPaintScreen) LockRegion(x, y, w, h int, lock bool) {
	if !lock {
		s.painter.damageRect(image.Rect(x, y, x+w, y+h))
	}
	s.Screen.LockRegion(x, y, w, h, lock)
}

func (s *trackedPaintScreen) FillArea(x, y, w, h int, r rune, st tcell.Style) {
	// Clamp the extent to the screen so an overflowing x+w cannot wrap; damageRect clips the rest.
	if w > 0 && h > 0 {
		sw, sh := s.Screen.Size()
		s.painter.damageRect(image.Rect(x-1, y, x+min(w, sw)+1, y+min(h, sh)))
	}
	s.Screen.FillArea(x, y, w, h, r, st)
}

func isWheelEvent(ev ui.Event) bool {
	return ev.Type == ui.MouseEvent && (ev.ID == "<MouseWheelUp>" || ev.ID == "<MouseWheelDown>")
}

func (r *managedREPL) handlePaintEvent(ev ui.Event) bool {
	// A click must see the hitboxes of the scrolled frame, and keys must not
	// overtake pending visual navigation.
	if !isWheelEvent(ev) && r.wheelPaintC != nil {
		r.render()
	}
	return r.handleEvent(ev)
}

func (r *managedREPL) paintAfterEvent(ev ui.Event) {
	if !r.wantsRenderForEvent(ev) {
		return
	}
	if isWheelEvent(ev) {
		r.scheduleWheelPaint()
	} else {
		r.render()
	}
}

// Do not reset the deadline on each event: continuous scrolling must still
// paint. The handlers apply every delta in order, including at scroll bounds.
func (r *managedREPL) scheduleWheelPaint() {
	if r.wheelPaintC != nil {
		return
	}
	if r.wheelPaintTimer == nil {
		r.wheelPaintTimer = time.NewTimer(time.Second / 60)
	} else {
		r.wheelPaintTimer.Reset(time.Second / 60)
	}
	r.wheelPaintC = r.wheelPaintTimer.C
}

func (r *managedREPL) cancelWheelPaint() {
	if r.wheelPaintTimer != nil {
		r.wheelPaintTimer.Stop()
	}
	r.wheelPaintC = nil
}
