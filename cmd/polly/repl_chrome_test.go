package main

import (
	"context"
	"fmt"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/turnui"
	"image"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/alexschlessinger/pollytool/artifacts"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/headlessscreen"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/style"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/termimg"
	"github.com/alexschlessinger/pollytool/messages"
	"github.com/gdamore/tcell/v3"
	ui "github.com/metaspartan/gotui/v5"
)

func chromeTestREPL(t *testing.T) (*managedREPL, *headlessscreen.Screen) {
	t.Helper()
	r, screen := affordanceTestREPL(t)
	t.Cleanup(func() { _ = r.work.close() })
	return r, screen
}

func screenGlyph(frame *headlessscreen.Frame, pt image.Point) string {
	glyph, _, _ := frame.Get(pt.X, pt.Y)
	return glyph
}

func TestChromeFrameGeometryAndEditor(t *testing.T) {
	withDisplayTTY(t)
	r, screen := chromeTestREPL(t)
	m := r.model
	m.appendNoticeLine(strings.Repeat("wrapped words ", 60))
	m.ed.SetText("first\n" + strings.Repeat("界", 80))
	for _, size := range []image.Point{{140, 40}, {120, 24}, {80, 24}, {24, 12}, {20, 8}, {80, 6}} {
		screen.SetSize(size.X, size.Y)
		r.render()
		l := r.frameLayoutFor(size.X, size.Y)
		if r.transcriptW.Inner.Dx() != m.visual.width || r.transcriptW.Inner.Dy() != l.transcriptHeight {
			t.Fatalf("%v: rendered content and wrapper disagree: %v width=%d layout=%+v", size, r.transcriptW.Inner, m.visual.width, l)
		}
		x, y, visible := screenSnapshot(t, screen).GetCursor()
		if !visible || !image.Pt(x, y).In(r.inputW.Inner) {
			t.Fatalf("%v cursor=(%d,%d,%v), input=%v", size, x, y, visible, r.inputW.Inner)
		}
		if !l.chrome.frame.Empty() || !r.chrome.frame.Empty() || r.inputW.Inner.Min.X != 0 || r.inputW.Inner.Dx() != size.X {
			t.Fatal("a closed inspector changed conversation/composer geometry")
		}
		for _, pt := range []image.Point{{0, 0}, {2, r.inputW.Inner.Min.Y}} {
			_, style, _ := screen.Get(pt.X, pt.Y)
			if style.GetBackground() != ui.ColorClear {
				t.Fatal("chrome colored the main canvas")
			}
		}
	}
	if m.ed.Text() != "first\n"+strings.Repeat("界", 80) {
		t.Fatal("render changed editor text")
	}
}

func TestChromeSplitResizeMaximizeAndControls(t *testing.T) {
	withDisplayTTY(t)
	r, screen := chromeTestREPL(t)
	screen.SetSize(140, 40)
	m := r.model
	m.ed.SetText("draft stays here")
	m.status.description = strings.Repeat("界 long title ", 30)
	call := messages.ChatMessageToolCall{ID: "one", Name: "read_file"}
	m.appendToolCallStart(call)
	m.appendLine(strings.Repeat("result line\n", 80))
	r.inspect(tabViewTarget(r.visibleTab()))
	for _, width := range []int{240, 140, 120, 80, 180} {
		screen.SetSize(width, 40)
		waitInspector(t, r, width)
		r.render()
		g := r.chrome
		if r.surface.body.Inner.Dx() != r.inspectorGeometry(width).width {
			t.Fatal("inspector wrapper differs from body")
		}
		if width == 240 && (g.main.Dx() != 143 || r.surface.body.Inner.Dx() != 95) {
			t.Fatalf("default split is not 60 percent conversation and 40 percent inspector: %v %v", g.main, r.surface.body.Inner)
		}
		if g.frame.Empty() {
			t.Fatalf("no frame at width %d", width)
		}
		if g.frame.Intersect(g.main).Dx() > 0 || r.inputW.Inner.Min.X != 0 || r.inputW.Inner.Dx() != width {
			t.Fatal("inspector chrome reached the conversation or composer")
		}
		if frame := screenSnapshot(t, screen); screenGlyph(frame, g.frame.Min) != "╭" || screenGlyph(frame, g.frame.Max.Sub(image.Pt(1, 1))) != "╯" {
			t.Fatalf("frame corners missing at width %d", width)
		}
		checkInspectorHeaderGeometry(t, r.inspectorHeader(r.surface.header.Inner.Dx(), r.chrome.inner.Dy(), r.surface.header.Inner.Min.X, r.surface.header.Inner.Min.Y), r.surface.header.Inner)
		if width >= splitThreshold {
			for _, ratio := range []float64{.01, .99, .5} {
				r.inspectorRatio = ratio
				r.render()
				if r.chrome.main.Dx() < inspectorMinWidth || r.surface.body.Inner.Dx() < inspectorMinWidth {
					t.Fatal("resize violated readable minimum")
				}
			}
		} else if !g.main.Empty() {
			t.Fatal("narrow inspector overlaps root")
		}
		if !headerButton(r.surface.buttons, "maximize").Empty() {
			t.Fatal("an item view has no header controls")
		}
		g = r.chrome
		frame := screenSnapshot(t, screen)
		if close := g.close; close != image.Rect(g.frame.Max.X-2, g.frame.Min.Y, g.frame.Max.X-1, g.frame.Min.Y+1) || screenGlyph(frame, close.Min) != "×" || screenGlyph(frame, close.Min.Add(image.Pt(1, 0))) != "╮" {
			t.Fatalf("close button %v is not on the top border beside the corner", g.close)
		}
		if r.surface.body.Inner.Min.Y != g.inner.Min.Y+r.surface.headerRows {
			t.Fatal("an item view's body does not start under the frame")
		}
	}
	r.inspectorAction("maximize")
	r.render()
	if !r.chrome.main.Empty() || r.surface.body.Inner.Min.X != 1 || r.chrome.frame.Min.X != 0 {
		t.Fatal("maximize failed")
	}
	r.handleEvent(mouseEvent("<MouseLeft>", r.chrome.close.Min))
	r.render()
	if r.workspace().inspector.open || r.transcriptW.Inner.Min.X != 0 || !r.chrome.frame.Empty() {
		t.Fatal("close failed")
	}
	if m.ed.Text() != "draft stays here" {
		t.Fatal("inspection changed composer")
	}
}

func TestChromeScrollbarsFollowAndModalMapping(t *testing.T) {
	withDisplayTTY(t)
	r, screen := chromeTestREPL(t)
	screen.SetSize(100, 32)
	m := r.model
	m.appendNoticeLine(strings.Repeat("line\n", 120))
	r.inspect(tabViewTarget(r.visibleTab()))
	waitInspector(t, r, 100)
	r.render()
	state := r.workspace().viewState(r.workspace().inspector.target)
	b := r.surface.scrollbar
	if b.thumb.Empty() {
		t.Fatal("missing scrollbar")
	}
	// The thumb rides the frame's right edge; content owns every column before it.
	if b.track.Min.X != 99 || r.surface.body.Inner.Max.X != 99 {
		t.Fatalf("scrollbar is not on the frame edge: track=%v inner=%v", b.track, r.surface.body.Inner)
	}
	frame := screenSnapshot(t, screen)
	if glyph := screenGlyph(frame, b.thumb.Min); glyph != "┃" {
		t.Fatalf("thumb glyph = %q", glyph)
	}
	if screenGlyph(frame, image.Pt(b.track.Min.X, b.track.Min.Y)) != "│" && b.thumb.Min.Y != b.track.Min.Y {
		t.Fatal("edge outside the thumb lost its border")
	}
	r.handleEvent(mouseEvent("<MouseLeft>", b.thumb.Min))
	r.handleEvent(mouseEvent("<MouseLeft>", b.track.Min))
	r.handleEvent(mouseEvent("<MouseRelease>", b.track.Min))
	r.render()
	if state.follow || state.top != 0 {
		t.Fatal("drag did not disengage follow")
	}
	m.appendNoticeLine("new streamed output")
	waitInspector(t, r, 100)
	r.render()
	if state.top != 0 || state.follow {
		t.Fatal("new content stole scroll anchor")
	}
	b = r.surface.scrollbar
	r.handleEvent(mouseEvent("<MouseLeft>", b.thumb.Min))
	r.handleEvent(mouseEvent("<MouseLeft>", image.Pt(b.track.Min.X, b.track.Max.Y-1)))
	r.handleEvent(mouseEvent("<MouseRelease>", b.track.Min))
	r.render()
	if !state.follow {
		t.Fatal("drag to bottom did not restore follow")
	}
	items := make([]replModalItem, 100)
	for n := range items {
		items[n] = replModalItem{label: fmt.Sprintf("item %03d", n), value: fmt.Sprint(n)}
	}
	chosen := ""
	r.openModal(&replModal{title: "Choose", items: items, selected: 55, onSubmit: func(v string) { chosen = v }})
	r.render()
	modal := m.modal
	if modal.top == 0 || !image.Pt(modal.listBounds.Min.X, modal.listBounds.Min.Y+modal.selected-modal.top).In(modal.listBounds) {
		t.Fatal("selection is not visible")
	}
	if r.modalScrollbar.thumb.Empty() || r.modalScrollbar.thumb.Min.X != r.modalW.Max.X-1 {
		t.Fatalf("dialog scrollbar is not on its border: %v dialog=%v", r.modalScrollbar.thumb, r.modalW.Rectangle)
	}
	want := fmt.Sprint(modal.top + 2)
	r.handleEvent(mouseEvent("<MouseLeft>", modal.listBounds.Min.Add(image.Pt(1, 2))))
	if chosen != want {
		t.Fatalf("clicked filtered row = %q, want %q", chosen, want)
	}
	r.openModal(&replModal{title: "Choose", items: items, selected: 99})
	r.render()
	r.handleEvent(ui.Event{Type: ui.KeyboardEvent, ID: "0"})
	r.render()
	if m.modal.top != 0 || m.modal.selected != 0 {
		t.Fatal("filter did not reset/clamp viewport")
	}
	r.handleEvent(ui.Event{Type: ui.KeyboardEvent, ID: "<End>"})
	r.render()
	if m.modal.selected != len(m.modal.filteredItems())-1 {
		t.Fatal("modal End failed")
	}
	r.handleEvent(ui.Event{Type: ui.KeyboardEvent, ID: "z"})
	r.render()
	if m.modal.top != 0 || m.modal.visible != 0 || !r.modalScrollbar.thumb.Empty() {
		t.Fatal("empty filter retained list geometry")
	}
}

func TestInspectorBorderStaysStaticWhileAgentRuns(t *testing.T) {
	withDisplayTTY(t)
	r, screen := chromeTestREPL(t)
	r.model.appendNoticeLine("Parent conversation")
	r.render()
	if len(r.border.cells) != 0 {
		t.Fatal("closed inspector has a border")
	}
	agent := newReplModel()
	agent.beginTurn("go")
	watchTestAgent(r, agent)
	for _, width := range []int{100, 140, 80} {
		screen.SetSize(width, 40)
		waitInspector(t, r, width)
		r.render()
		if r.chrome.frame.Empty() || len(r.border.cells) != 2*(r.chrome.frame.Dx()+r.chrome.frame.Dy())-4 {
			t.Fatalf("width %d: missing frame perimeter", width)
		}
		before := screenSnapshot(t, screen)
		rows := append([][]ui.Cell(nil), r.model.visual.rows...)
		canonical := strings.Join(transcriptTexts(agent), "\n")
		geometry := r.chrome
		now := time.Now()
		for tick := 1; tick <= 40; tick++ {
			r.tickAffordances(now.Add(time.Duration(tick) * 50 * time.Millisecond))
			if tick%10 == 0 {
				r.render()
			}
			after := screenSnapshot(t, screen)
			for _, cell := range r.border.cells {
				if r.border.masked(cell.point) {
					continue
				}
				glyph, style, cols := after.Get(cell.point.X, cell.point.Y)
				wantGlyph, wantStyle, wantCols := before.Get(cell.point.X, cell.point.Y)
				wantColor := chromeColor("muted")
				if r.chrome.joined && r.chrome.main.Empty() && cell.point.Y == r.chrome.frame.Max.Y-1 && cell.point.X < composerBoundaryAccentCols {
					wantColor = chromeColor("accent") // The composer cue is static too.
				}
				if glyph != wantGlyph || style != wantStyle || cols != wantCols || style.GetForeground() != wantColor {
					t.Fatalf("width %d tick %d: border changed or highlighted at %v", width, tick, cell.point)
				}
			}
		}
		if !reflect.DeepEqual(rows, r.model.visual.rows) {
			t.Fatalf("width %d: ticks changed transcript rows: before=%v after=%v", width, rows, r.model.visual.rows)
		}
		if canonical != strings.Join(transcriptTexts(agent), "\n") || geometry != r.chrome {
			t.Fatalf("width %d: ticks mutated content or hitboxes", width)
		}
	}
}

func TestInspectorBorderUsesPaletteSlotsAndSkipsThumb(t *testing.T) {
	withDisplayTTY(t)
	r, screen := chromeTestREPL(t)
	screen.SetSize(140, 40)
	m := r.model
	m.appendNoticeLine(strings.Repeat("line\n", 120))
	m.beginTurn("go")
	r.inspect(tabViewTarget(r.visibleTab()))
	waitInspector(t, r, 140)
	r.render()
	if r.chrome.frame.Empty() || r.surface.scrollbar.thumb.Empty() {
		t.Fatalf("fixture lacks a frame with a thumb: frame=%v thumb=%v", r.chrome.frame, r.surface.scrollbar.thumb)
	}
	for _, cell := range r.border.cells {
		if r.border.masked(cell.point) {
			continue
		}
		_, style, _ := screen.Get(cell.point.X, cell.point.Y)
		if style.GetForeground() != chromeColor("muted") || style.GetForeground().IsRGB() || style.GetBackground() != ui.ColorClear {
			t.Fatalf("border at %v lost the terminal palette: %v", cell.point, style)
		}
	}
	if screenGlyph(screenSnapshot(t, screen), r.surface.scrollbar.thumb.Min) != "┃" {
		t.Fatal("border painted over the scrollbar thumb")
	}
	// The drag grip appears only while the pointer is over the divider.
	grip := image.Pt(r.chrome.divider.Min.X, r.chrome.divider.Min.Y+r.chrome.divider.Dy()/2)
	if glyph := screenGlyph(screenSnapshot(t, screen), grip); glyph != "│" {
		t.Fatalf("grip shown without hover: %q", glyph)
	}
	r.handleEvent(mouseEvent("<MouseRelease>", grip))
	r.render()
	if glyph := screenGlyph(screenSnapshot(t, screen), grip); glyph != "⋮" {
		t.Fatalf("hovering the divider did not show the grip: %q", glyph)
	}
}

// Logical cells retain palette/default color tokens; decoded output resolves
// defaults to terminal colors, so these assertions deliberately use Get.
func TestChromeKeepsTerminalColors(t *testing.T) {
	withDisplayTTY(t)
	r, screen := chromeTestREPL(t)
	screen.SetSize(140, 40)
	m := r.model
	m.ed.SetText("draft")
	call := messages.ChatMessageToolCall{ID: "scope", Name: "read_file"}
	m.appendToolCallStart(call)
	m.appendLine(strings.Repeat("result\n", 80))
	r.inspect(tabViewTarget(r.visibleTab()))
	waitInspector(t, r, 140)
	r.render()
	check := func(pt image.Point, want ui.Color, what string) {
		t.Helper()
		_, style, _ := screen.Get(pt.X, pt.Y)
		fg, bg := style.GetForeground(), style.GetBackground()
		if fg != want || fg.IsRGB() || bg != ui.ColorClear {
			t.Fatalf("%s at %v: fg=%v bg=%v, want palette %v on the terminal background", what, pt, fg, bg, want)
		}
	}
	check(r.chrome.frame.Min, ui.ColorGrey, "frame")
	check(r.surface.scrollbar.thumb.Min, ui.ColorGrey, "thumb")
	check(r.chrome.close.Min, ui.ColorBlue, "close button")
	_, prompt, _ := screen.Get(2, r.inputW.Inner.Min.Y)
	if prompt.GetForeground() != ui.ColorClear || prompt.GetBackground() != ui.ColorClear {
		t.Fatalf("composer text lost terminal colors: %v", prompt)
	}
	r.openModal(&replModal{title: "Scoped dialog", items: []replModalItem{{label: "one"}}})
	r.render()
	check(r.modalW.Min, ui.ColorGrey, "dialog border")
	_, inside, _ := screen.Get(r.modalW.Inner.Min.X, r.modalW.Inner.Min.Y)
	if inside.GetBackground() != ui.ColorClear {
		t.Fatal("dialog painted its own background")
	}
	r.closeModal()
	r.closeInspector()
	r.render()
	if len(r.border.cells) != 0 || !r.chrome.frame.Empty() {
		t.Fatal("closing the inspector left chrome behind")
	}
}

func TestFullscreenInspectorKeepsComposerCursor(t *testing.T) {
	withDisplayTTY(t)
	r, screen := chromeTestREPL(t)
	screen.SetSize(80, 24)
	r.model.affordances.inputAt = time.Now().Add(-time.Second)
	r.inspect(tabViewTarget(r.visibleTab()))
	waitInspector(t, r, 80)
	r.render()
	found := false
	for _, cell := range r.affordanceW.cells {
		if cell.span.cursor && cell.point.In(r.inputW.Inner) {
			found = true
		}
	}
	if !found {
		t.Fatal("fullscreen inspector hid the composer's idle cursor")
	}
	r.inspectorAction("find")
	r.render()
	for _, cell := range r.affordanceW.cells {
		if cell.span.cursor {
			t.Fatal("inspector search left a composer cursor")
		}
	}
}

func TestChromeNativeMediaAndDisclosureOrigins(t *testing.T) {
	withDisplayTTY(t)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	r, screen := chromeTestREPL(t)
	screen.SetSize(140, 40)
	tty := &imageTestTTY{window: tcell.WindowSize{Width: 140, Height: 40, PixelWidth: 1400, PixelHeight: 800}}
	r.images = termimg.NewManagerFor(screen, tty, termimg.ProtocolKitty)
	t.Cleanup(func() { r.images.Shutdown() })
	m := r.model
	m.nativeImages = true
	m.artifactStore = testArtifactStore(t)
	path := filepath.Join(t.TempDir(), "image.png")
	writeImageFixture(t, path, 24, 12)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	ref, err := m.artifactStore.Put(context.Background(), artifacts.Blob{Kind: artifacts.KindImage, MIMEType: "image/png", Name: "image.png", Data: data})
	if err != nil {
		t.Fatal(err)
	}
	m.beginTurn("inspect image")
	call := messages.ChatMessageToolCall{ID: "image", Name: "view_image"}
	tui := &gotuiTurnUI{model: m, config: r.config, repl: r}
	tui.AppendToolStart([]messages.ChatMessageToolCall{call})
	tui.AppendToolEnd(call, "image ready", time.Second, nil)
	m.currentToolDisclosure().rows[0].inspectionImages = turnui.InspectionTranscriptImages(messages.ChatMessage{Role: messages.MessageRoleTool, Parts: []messages.ContentPart{{Type: "image_artifact", Artifact: &ref}}}, m.artifactStore)
	m.setLineOpenOf(m.currentToolDisclosure(), true)
	m.refreshToolDisclosure(m.currentToolDisclosure())
	r.endTurn(nil)
	m.toggleToolDisclosure(m.currentToolDisclosure().id)
	m.setLineOpenOf(m.currentToolDisclosure(), true)
	m.refreshToolDisclosure(m.currentToolDisclosure())
	agent := childDisplayCopy(m)
	m.setLineOpenOf(m.currentToolDisclosure(), false)
	m.refreshToolDisclosure(m.currentToolDisclosure())
	watchTestAgent(r, agent)
	r.workspace().viewState(r.workspace().inspector.target).depth = depthExpanded
	waitInspector(t, r, 140)
	for _, width := range []int{140, 80, 120, 180} {
		screen.SetSize(width, 40)
		waitInspector(t, r, width)
		r.render()
		placements := r.workspace().inspector.current.model.imagePlacements
		if len(placements) != 1 || r.images.ActiveCount() != 1 {
			t.Fatalf("width %d lost native image: %v", width, placements)
		}
		for _, p := range placements {
			if !image.Rect(p.X, p.Y, p.X+p.Cols, p.Y+p.Rows).In(r.surface.body.Inner) {
				t.Fatalf("image crosses frame: %+v inner=%v", p, r.surface.body.Inner)
			}
		}
		before := append([]termimg.Placement(nil), placements...)
		r.tickAffordances(time.Now().Add(time.Second))
		if !reflect.DeepEqual(before, r.workspace().inspector.current.model.imagePlacements) {
			t.Fatal("affordance tick re-placed media")
		}
	}
	r.closeInspector()
	r.render()
	if r.images.ActiveCount() != 0 {
		t.Fatal("closing inspector left native image displayed")
	}
	images := []style.Image{{Path: path, Width: 24, Height: 12, Inspection: true}}
	idx := m.appendTranscriptEntry(style.RenderInspectionImages(images))
	m.setTranscriptImages(idx, images)
	r.render()
	if len(m.imagePlacements) != 1 {
		t.Fatal("missing image in root conversation")
	}
	p := m.imagePlacements[0]
	if !image.Rect(p.X, p.Y, p.X+p.Cols, p.Y+p.Rows).In(r.chrome.main) {
		t.Fatalf("root image missed content origin: %+v", p)
	}
}

func TestPasteSearchAndApprovalFrame(t *testing.T) {
	withDisplayTTY(t)
	r, screen := chromeTestREPL(t)
	m := r.model
	screen.SetSize(80, 24)
	paste := "界界\nsecond line\nthird"
	r.handleEvent(ui.Event{Type: ui.KeyboardEvent, ID: pasteStartID})
	for _, ch := range paste {
		r.handleEvent(ui.Event{Type: ui.KeyboardEvent, ID: string(ch)})
	}
	r.handleEvent(ui.Event{Type: ui.KeyboardEvent, ID: pasteEndID})
	r.render()
	if !strings.Contains(m.ed.Text(), "界界") {
		t.Fatalf("paste lost unicode: %q", m.ed.Text())
	}
	glyph, _, _ := screenSnapshot(t, screen).Get(r.inputW.Inner.Min.X+2, r.inputW.Inner.Min.Y)
	if glyph != "界" {
		t.Fatalf("wide character was overwritten: %q", glyph)
	}
	m.hist.StartSearch()
	r.render()
	if _, _, visible := screenSnapshot(t, screen).GetCursor(); visible {
		t.Fatal("history search exposed composer cursor")
	}
	m.hist.EndSearch()
	m.busy = true
	r.inspect(tabViewTarget(r.visibleTab()))
	waitInspector(t, r, 80)
	m.approval = &approvalState{calls: []messages.ChatMessageToolCall{{Name: "read_file"}}}
	r.render()
	for _, c := range r.border.cells {
		if c.base.Style.Fg != chromeColor("active") {
			t.Fatal("approval frame is not the attention color")
		}
	}
	m.approval = nil
	m.busy = false
	m.quiet = true
	r.render()
	for _, c := range r.border.cells {
		if c.base.Style.Fg != chromeColor("muted") {
			t.Fatal("cleared approval retained the attention color")
		}
	}
	m.quiet = false
	m.ed.SetText("draft")
	r.closeInspector()
	r.render()
	if !r.frameLayoutFor(80, 24).chrome.frame.Empty() || r.inputW.Inner.Min.X != 0 {
		t.Fatal("closed inspector kept insets")
	}
	_, style, _ := screen.Get(2, r.inputW.Inner.Min.Y)
	if fg, bg := style.GetForeground(), style.GetBackground(); fg != ui.ColorClear || bg != ui.ColorClear {
		t.Fatalf("text lost terminal colors: %v", style)
	}
}

func TestScrollbarPagingKeepsUnseenOutputBaseline(t *testing.T) {
	r := newTabTestREPL(t, testOpenMemoryStore(t, nil), "root")
	r.inspect(tabViewTarget(r.visibleTab()))
	waitInspector(t, r, 140)
	s := r.workspace().viewState(r.workspace().inspector.target)
	r.surface.scrollbar = scrollbar{total: 100, visible: 20}
	s.follow, s.lastRows = false, 50
	r.setScrollTop("inspector", 10)
	if s.top != 10 || s.follow || s.lastRows != 50 {
		t.Fatalf("paging while scrolled up marked unseen output as seen: %+v", s)
	}
	r.setScrollTop("inspector", 90)
	if s.top != 80 || !s.follow || s.lastRows != 100 {
		t.Fatalf("paging to the end did not resume following: %+v", s)
	}
}

func TestModalWheelScrollsOutsideListRows(t *testing.T) {
	r := newTabTestREPL(t, testOpenMemoryStore(t, nil), "root")
	m := &replModal{title: "pick", listBounds: image.Rect(10, 10, 40, 15)}
	for n := 0; n < 10; n++ {
		m.items = append(m.items, replModalItem{label: fmt.Sprintf("item %d", n), value: fmt.Sprint(n)})
	}
	r.model.modal = m
	r.handleModalEvent(ui.Event{Type: ui.MouseEvent, ID: "<MouseWheelDown>", Payload: ui.Mouse{X: 0, Y: 0}})
	if m.selected != 3 {
		t.Fatalf("wheel over the dialog frame did not move the selection: %d", m.selected)
	}
	r.handleModalEvent(ui.Event{Type: ui.MouseEvent, ID: "<MouseLeft>", Payload: ui.Mouse{X: 0, Y: 0}})
	if r.model.modal != m || m.selected != 3 {
		t.Fatal("a click outside the rows selected or activated an item")
	}
}

func TestShortTranscriptUsesPlainInspector(t *testing.T) {
	withDisplayTTY(t)
	r, screen := chromeTestREPL(t)
	screen.SetSize(80, 12)
	call := messages.ChatMessageToolCall{ID: "a", Name: "a"}
	r.model.appendToolCallStart(call)
	r.model.appendLine(strings.Repeat("row\n", 40))
	r.inspect(tabViewTarget(r.visibleTab()))
	waitInspector(t, r, 80)
	r.model.turnDock.visible = true
	r.model.ed.SetText(strings.Repeat("line\n", maxInputRows-1) + "line")
	l := r.frameLayoutFor(80, 12)
	if !l.chrome.plain || l.transcriptHeight >= 3 {
		t.Fatalf("fixture did not squeeze the transcript under the frame minimum: %+v", l)
	}
	r.render()
	bottom := l.transcriptHeight
	if !r.chrome.frame.Empty() || !r.surface.scrollbar.track.Empty() || !r.surface.scrollbar.thumb.Empty() {
		t.Fatalf("a frame was laid out with no room for it: chrome=%+v scrollbar=%+v", r.chrome, r.surface.scrollbar)
	}
	if r.chrome.inner.Max.Y > bottom || r.chrome.inner.Min.X != 0 || r.chrome.inner.Dx() != 80 {
		t.Fatalf("plain inspector does not span the transcript region (%d): %v", bottom, r.chrome.inner)
	}
	frame := screenSnapshot(t, screen)
	for y := 0; y < 12; y++ {
		for x := 0; x < 80; x++ {
			if glyph, _, _ := frame.Get(x, y); glyph == "╭" || glyph == "╯" {
				t.Fatalf("frame glyph %q painted at (%d,%d) without a frame", glyph, x, y)
			}
		}
	}
}

// Every session draws the rule above the composer. When no dock sits between
// the transcript and the rule, the inspector frame's bottom border lands on
// the rule row and the conversation's rule meets its corner.
func TestComposerRuleInRootSession(t *testing.T) {
	withDisplayTTY(t)
	r, screen := chromeTestREPL(t)
	screen.SetSize(80, 24)
	m := r.model
	r.render()
	l := r.frameLayoutFor(80, 24)
	rule := l.composerRow(0) - 1
	if l.dividerRows != 1 || !m.parentLink.Empty() {
		t.Fatalf("root session lacks the rule: %+v link=%v", l, m.parentLink)
	}
	frame := screenSnapshot(t, screen)
	for x := 0; x < 80; x++ {
		if glyph, _, _ := frame.Get(x, rule); glyph != "─" {
			t.Fatalf("rule row cell %d = %q", x, glyph)
		}
	}
	screen.SetSize(140, 40)
	r.inspect(tabViewTarget(r.visibleTab()))
	waitInspector(t, r, 140)
	r.render()
	l = r.frameLayoutFor(140, 40)
	g := r.chrome
	if !g.joined || g.frame.Max.Y != l.composerRow(0) || g.inner.Max.Y != l.transcriptHeight {
		t.Fatalf("frame did not join the rule: %+v layout=%+v", g, l)
	}
	corner := image.Pt(g.frame.Min.X, g.frame.Max.Y-1)
	frame = screenSnapshot(t, screen)
	left, joint, right := screenGlyph(frame, image.Pt(0, corner.Y)), screenGlyph(frame, corner), screenGlyph(frame, image.Pt(139, corner.Y))
	if joint != "┴" || left != "─" || right != "╯" {
		t.Fatalf("joined corner row reads %q %q %q", left, joint, right)
	}
}

// Focus follows the pointer: over the inspector frame the inspector has the
// keys and its frame brightens; over the conversation the composer has them.
// Tab still hands the keys over by hand until the pointer moves again, and an
// inspector search holds focus where it is.
func TestInspectorFocusFollowsThePointer(t *testing.T) {
	withDisplayTTY(t)
	r, screen := chromeTestREPL(t)
	screen.SetSize(140, 40)
	m := r.model
	m.appendThinking("a thought")
	r.inspect(tabViewTarget(r.visibleTab()))
	waitInspector(t, r, 140)
	m.affordances.inputAt = time.Now()
	r.render()
	frameFg := func() ui.Color {
		_, style, _ := screen.Get(r.chrome.frame.Min.X, r.chrome.frame.Min.Y)
		return style.GetForeground()
	}
	inside := image.Pt(r.chrome.inner.Min.X+2, r.chrome.inner.Min.Y+1)
	outside := image.Pt(1, r.chrome.inner.Min.Y+1)
	if r.inspectorFocused() || !outside.In(r.chrome.main) || !inside.In(r.chrome.frame) {
		t.Fatalf("fixture: focused=%v main=%v frame=%v", r.inspectorFocused(), r.chrome.main, r.chrome.frame)
	}
	hoverAt(t, r, inside)
	if !r.inspectorFocused() || frameFg() != ui.ColorClear {
		t.Fatalf("pointer over the inspector did not focus it: focused=%v fg=%v", r.inspectorFocused(), frameFg())
	}
	hoverAt(t, r, outside)
	if r.inspectorFocused() || frameFg() != ui.ColorGrey {
		t.Fatalf("pointer over the conversation did not return the keys: focused=%v fg=%v", r.inspectorFocused(), frameFg())
	}
	r.handleEvent(ui.Event{Type: ui.KeyboardEvent, ID: "<Tab>"})
	if !r.inspectorFocused() {
		t.Fatal("Tab no longer focuses the inspector")
	}
	hoverAt(t, r, outside)
	if r.inspectorFocused() {
		t.Fatal("pointer motion over the conversation did not override Tab")
	}
	hoverAt(t, r, inside)
	r.workspace().inspector.searching = true
	hoverAt(t, r, outside)
	if !r.inspectorFocused() {
		t.Fatal("pointer motion moved focus away from an inspector search")
	}
	r.workspace().inspector.searching = false
}

// While the inspector has the keys its frame brightens to the text color and
// the composer cursor hides; a pending approval's color still wins.
func TestInspectorFocusBrightensFrameAndHidesCursor(t *testing.T) {
	withDisplayTTY(t)
	r, screen := chromeTestREPL(t)
	screen.SetSize(140, 40)
	m := r.model
	m.appendThinking("a thought")
	r.inspect(tabViewTarget(r.visibleTab()))
	waitInspector(t, r, 140)
	// Recent input keeps the idle affordance cursor off, so the hardware
	// cursor reports the composer's editability.
	m.affordances.inputAt = time.Now()
	r.render()
	frameFg := func() ui.Color {
		_, style, _ := screen.Get(r.chrome.frame.Min.X, r.chrome.frame.Min.Y)
		return style.GetForeground()
	}
	if frameFg() != ui.ColorGrey {
		t.Fatalf("resting frame color = %v", frameFg())
	}
	if _, _, visible := screenSnapshot(t, screen).GetCursor(); !visible {
		t.Fatal("composer cursor hidden at rest")
	}
	r.handleEvent(ui.Event{Type: ui.KeyboardEvent, ID: "<Tab>"})
	r.render()
	if !r.inspectorFocused() || frameFg() != ui.ColorClear {
		t.Fatalf("focused frame color = %v focused=%v", frameFg(), r.inspectorFocused())
	}
	if _, st, _ := screen.Get(r.chrome.frame.Min.X, r.chrome.frame.Min.Y+1); st.GetForeground() != ui.ColorClear {
		t.Fatal("focused frame retained a separate left-edge highlight")
	}
	if _, _, visible := screenSnapshot(t, screen).GetCursor(); visible {
		t.Fatal("composer cursor shown while the inspector has the keys")
	}
	m.approval = &approvalState{calls: []messages.ChatMessageToolCall{{Name: "read_file"}}}
	r.render()
	if frameFg() != ui.ColorYellow {
		t.Fatalf("approval did not win over focus: %v", frameFg())
	}
	m.approval = nil
	r.handleEvent(ui.Event{Type: ui.KeyboardEvent, ID: "<Escape>"})
	m.affordances.inputAt = time.Now()
	r.render()
	if _, _, visible := screenSnapshot(t, screen).GetCursor(); !visible {
		t.Fatal("composer cursor missing after focus returned")
	}
	if r.inspectorFocused() || !r.workspace().inspector.open || frameFg() != ui.ColorGrey {
		t.Fatalf("Escape did not return the keys: focused=%v open=%v fg=%v", r.inspectorFocused(), r.workspace().inspector.open, frameFg())
	}
}
