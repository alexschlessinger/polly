package lineui

import (
	"bytes"
	"fmt"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/turnui"
	"io"
	"os"
	"strings"
	"time"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/markdown"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/style"
	cellui "github.com/metaspartan/gotui/v5"
	"golang.org/x/term"
)

// Every owned row ends short of the last column and the cursor rests at the
// end of the last row. Scrollback is never cleared (no ED or alternate screen).
// widths also account for reflow when a terminal shrinks between frames.
type lineTerminalFrame struct{ widths []int }

func (f *lineTerminalFrame) physicalRows(columns int) int {
	rows := 0
	for _, width := range f.widths {
		rows += max(1, (width+max(1, columns)-1)/max(1, columns))
	}
	return rows
}

// clear and write each hand the terminal one write: a paint split across a
// write per row lets the terminal show a half-cleared frame in between.
func (f *lineTerminalFrame) clear(w io.Writer, columns, height int) {
	rows := f.physicalRows(columns)
	if height > 0 {
		rows = min(rows, height)
	}
	var b bytes.Buffer
	for i := 0; i < rows; i++ {
		if i > 0 {
			b.WriteString("\x1b[1A")
		}
		b.WriteString("\r\x1b[2K")
	}
	if b.Len() > 0 {
		_, _ = w.Write(b.Bytes())
	}
	f.widths = nil
}

// replace updates the owned frame in a single write. For the common single-row
// live status line it overwrites in place and erases to end-of-line (\x1b[K)
// rather than clearing first, avoiding a blank frame between clear and draw.
func (f *lineTerminalFrame) replace(w io.Writer, columns int, rows []string) {
	oldRows := f.physicalRows(columns)
	if oldRows <= 1 && len(rows) == 1 {
		var b bytes.Buffer
		b.WriteString("\r")
		b.WriteString(rows[0])
		b.WriteString("\x1b[K")
		_, _ = w.Write(b.Bytes())
		f.widths = []int{lineOutputWidth(rows[0])}
		return
	}
	var b bytes.Buffer
	syncWrap := oldRows > 1 || len(rows) > 1
	if syncWrap {
		b.WriteString("\x1b[?2026h")
	}
	for i := 0; i < oldRows; i++ {
		if i > 0 {
			b.WriteString("\x1b[1A")
		}
		b.WriteString("\r\x1b[2K")
	}
	f.widths = f.widths[:0]
	for i, row := range rows {
		if i > 0 {
			b.WriteString("\r\n")
		}
		b.WriteString("\r")
		b.WriteString(row)
		b.WriteString("\x1b[K")
		f.widths = append(f.widths, lineOutputWidth(row))
	}
	if syncWrap {
		b.WriteString("\x1b[?2026l")
	}
	if b.Len() > 0 {
		_, _ = w.Write(b.Bytes())
	}
}

func (f *lineTerminalFrame) write(w io.Writer, rows []string) {
	var b bytes.Buffer
	for i, row := range rows {
		if i > 0 {
			b.WriteString("\r\n")
		}
		b.WriteString("\r")
		b.WriteString(row)
		f.widths = append(f.widths, lineOutputWidth(row))
	}
	if b.Len() > 0 {
		_, _ = w.Write(b.Bytes())
	}
}

func lineOutputWidth(s string) int {
	// ANSI here is renderer-owned SGR, never model-provided cursor controls.
	var plain strings.Builder
	escape := false
	for _, r := range s {
		if r == '\x1b' {
			escape = true
			continue
		}
		if escape {
			if r == 'm' {
				escape = false
			}
			continue
		}
		plain.WriteRune(r)
	}
	return style.StringWidth(plain.String())
}

func (ui *LineTurnUI) answerSizeLocked() (int, int) {
	if ui.Size != nil {
		return ui.Size(true)
	}
	columns, rows := max(2, ui.Capabilities.Columns), 24
	if w, h, err := term.GetSize(int(os.Stdout.Fd())); err == nil {
		if w > 0 {
			columns = w
		}
		if h > 0 {
			rows = h
		}
	}
	return columns, rows
}

func (ui *LineTurnUI) startRendererLocked() {
	if ui.Stream == nil && (ui.Activity == nil || !ui.Activity.caps.live) {
		return
	}
	ui.renderCancel, ui.renderDone = make(chan struct{}), make(chan struct{})
	cancel, done := ui.renderCancel, ui.renderDone
	go func() {
		defer close(done)
		ticker := time.NewTicker(100 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-cancel:
				return
			case <-ticker.C:
				ui.toolMu.Lock()
				ui.renderActivityLocked()
				ui.toolMu.Unlock()
			}
		}
	}()
}

func (ui *LineTurnUI) stopRendererLocked() {
	if ui.renderCancel != nil {
		close(ui.renderCancel)
		ui.renderCancel = nil
	}
}

type lineStream struct {
	frame           lineTerminalFrame
	cache           markdown.CodeCache
	Committed       int // source bytes, not styled cells or rows
	lastPaint       time.Time
	lastSource      string
	lastFooter      string
	columns, height int
	DisplayedImages map[int]bool
}

// lineCellsOutput renders one line-frontend row. colors carries both the
// go/no-go decision (NO_COLOR, raw surfaces) and the color depth, so the
// streaming writer agrees with renderLineMarkdown and the stderr status writer.
func LineCellsOutput(cells []cellui.Cell, colors turnui.LineColorCapabilities) string {
	var out bytes.Buffer
	appendANSIStyledCells(&out, cells, colors)
	return out.String()
}

func (s *lineStream) footer(ui *LineTurnUI) []string {
	if !ui.SameTerminal || ui.Activity == nil || !ui.Activity.caps.live || ui.Activity.paused || ui.Activity.stopped {
		return nil
	}
	return ui.activityRowsLocked(false)
}

func (s *lineStream) clear(ui *LineTurnUI, columns, height int) {
	w := ui.Writer
	if ui.SameTerminal {
		w = ui.ErrWriter
	}
	s.frame.clear(w, columns, height)
}

// resync clears the owned frame after accounting for a shrunken terminal.
// Resizing can itself scroll the top of an old frame out of view: that
// prefix has become scrollback, so its source boundary advances without
// being written again and only the remaining owned rows are cleared. Every
// clear must go through here, or a later flush replays the scrolled-off
// prefix from a stale committed offset.
func (s *lineStream) resync(ui *LineTurnUI, columns, height int) {
	if overflow := s.frame.physicalRows(columns) - height; overflow > 0 && height > 0 {
		src := ui.MarkdownBuffer.String()
		visible := max(markdown.SafeVisibleLen(src), s.Committed)
		if s.Committed < visible {
			doc := markdown.NewDocument(src[:visible], ui.imageBaseDir, true, &s.cache)
			s.Committed = doc.FitPrefix(s.Committed, visible, max(1, columns-1), overflow)
		}
	}
	s.clear(ui, columns, height)
}

func (s *lineStream) emit(ui *LineTurnUI, doc *markdown.Document, start, end, width int) {
	rows, images := doc.Render(start, end, width)
	for _, cells := range rows {
		if index, prefix := lineImageMarker(cells, len(images)); index >= 0 {
			key := doc.ImagePositions[index]
			if !s.DisplayedImages[key] {
				s.DisplayedImages[key] = true
				if payload := lineImagePayload(images[index], ui.Capabilities, style.CellsWidth(cells[:prefix])); len(payload) > 0 {
					_, _ = ui.Writer.Write(payload)
				}
			}
			continue
		}
		fmt.Fprint(ui.Writer, "\r", LineCellsOutput(cells, ui.Capabilities.LineColors()), "\n")
		ui.contentPrinted, ui.endsWithNewline = true, true
	}
	s.Committed = end
}

func (s *lineStream) draw(ui *LineTurnUI, force bool) {
	if ui.prompting || ui.completed {
		return
	}
	if ui.Activity != nil && ui.Activity.paused {
		return
	}
	src := ui.MarkdownBuffer.String()
	columns, height := ui.answerSizeLocked()
	width := max(1, columns-1)
	// Every streamed chunk lands here; the throttle decides before the
	// footer is styled so a skipped paint costs one size probe and nothing
	// else. A resize or an explicit request still paints at once.
	throttled := !force && columns == s.columns && height == s.height && len(s.frame.widths) > 0
	footerOnly := src == s.lastSource && len(s.frame.widths) <= 1 && s.Committed == len(src)
	minInterval := 200 * time.Millisecond
	if footerOnly {
		minInterval = 100 * time.Millisecond
	}
	if throttled && time.Since(s.lastPaint) < minInterval {
		return
	}
	footer := s.footer(ui)
	footerText := strings.Join(footer, "\n")
	if throttled && src == s.lastSource && footerText == s.lastFooter {
		return
	}
	visible := markdown.SafeVisibleLen(src)
	if visible < s.Committed {
		visible = s.Committed
	}
	doc := markdown.NewDocument(src[:visible], ui.imageBaseDir, true, &s.cache)
	budget := max(1, height-len(footer))
	complete := doc.CompletedEnd()
	if complete <= s.Committed && !ui.bufferSeparator && visible == s.Committed && len(footer) == 1 && s.frame.physicalRows(columns) <= 1 {
		s.frame.replace(ui.ErrWriter, columns, footer)
		s.lastPaint, s.lastSource, s.lastFooter = time.Now(), src, footerText
		s.columns, s.height = columns, height
		return
	}
	syncW := ui.Writer
	if ui.SameTerminal {
		syncW = ui.ErrWriter
	}
	needsSync := s.frame.physicalRows(columns) > 0 || len(footer) > 0 || visible > s.Committed
	if needsSync {
		_, _ = io.WriteString(syncW, "\x1b[?2026h")
	}
	s.resync(ui, columns, height)
	if ui.bufferSeparator && visible > s.Committed {
		fmt.Fprintln(ui.Writer)
		ui.bufferSeparator = false
	}
	if complete > s.Committed {
		s.emit(ui, doc, s.Committed, complete, width)
		fmt.Fprintln(ui.Writer)
	}
	rows, images := doc.Render(s.Committed, visible, width)
	for len(rows) > budget {
		cut := doc.FitPrefix(s.Committed, visible, width, len(rows)-budget)
		s.emit(ui, doc, s.Committed, cut, width)
		rows, images = doc.Render(s.Committed, visible, width)
	}
	var answer []string
	for _, cells := range rows {
		if index, _ := lineImageMarker(cells, len(images)); index >= 0 {
			continue
		}
		answer = append(answer, LineCellsOutput(cells, ui.Capabilities.LineColors()))
	}
	s.frame.write(ui.Writer, answer)
	if len(footer) > 0 {
		if len(answer) > 0 {
			fmt.Fprint(ui.ErrWriter, "\r\n")
		}
		s.frame.write(ui.ErrWriter, footer)
	}
	if needsSync {
		_, _ = io.WriteString(syncW, "\x1b[?2026l")
	}
	s.lastPaint, s.lastSource, s.lastFooter = time.Now(), src, footerText
	s.columns, s.height = columns, height
}

// A boundary commits the whole remaining segment before notices, approvals,
// typed-image receipts, details, or completion can take over the terminal.
func (s *lineStream) flush(ui *LineTurnUI) {
	columns, height := ui.answerSizeLocked()
	s.resync(ui, columns, height)
	src := ui.MarkdownBuffer.String()
	if ui.bufferSeparator {
		fmt.Fprintln(ui.Writer)
		ui.bufferSeparator = false
	}
	doc := markdown.NewDocument(src, ui.imageBaseDir, false, &s.cache)
	s.emit(ui, doc, s.Committed, len(src), max(1, columns-1))
	ui.MarkdownBuffer.Reset()
	s.Committed = 0
	s.cache = markdown.CodeCache{}
	s.lastSource = ""
	s.DisplayedImages = make(map[int]bool)
}
