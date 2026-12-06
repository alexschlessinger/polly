package main

import (
	"fmt"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/appconfig"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/turnui"
	"strings"
	"testing"
	"time"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/headlessscreen"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/style"
	"github.com/alexschlessinger/pollytool/messages"
	ui "github.com/metaspartan/gotui/v5"
)

// BenchmarkREPLDisclosureCycle measures four Ctrl-O events per operation:
// folded -> open -> detailed -> folded. toggle-render paints after EVERY event;
// toggle measures only event handling (including any held-viewport re-layout).
// Both start with a warmed, folded transcript. Fixtures and the warm-up cycle
// are outside the timer. Rendering uses the real REPL with a headless screen,
// excluding terminal I/O, native images, providers, and artifact disk reads.
//
// groups has one completed thought and one completed tool per prose-delimited
// group. dense has one thought and a single batch of tools, exercising layout
// of many output links within one activity block and catching repeated-prefix
// layout regressions.
// Each tool has twelve distinct, multiline output rows already loaded.
//
// A bounded baseline run (ns/op and B/op are per THREE-event cycle):
//
//	go test ./cmd/polly -run '^$' -bench '^BenchmarkREPLDisclosureCycle$' -benchtime=1x -benchmem -count=1
//
// Select one leaf for profiling; keep the binary and profiles outside the tree:
//
//	go test ./cmd/polly -run '^$' -bench '^BenchmarkREPLDisclosureCycle/dense/250/held/toggle-render$' -benchtime=3x -cpuprofile "$TMPDIR/disclosure.cpu" -memprofile "$TMPDIR/disclosure.mem" -o "$TMPDIR/disclosure.test"
func BenchmarkREPLDisclosureCycle(b *testing.B) {
	for _, shape := range []struct {
		name  string
		sizes []int
	}{
		{"groups", []int{100, 1000}},
		{"dense", []int{100, 250, 1000}},
	} {
		b.Run(shape.name, func(b *testing.B) {
			for _, count := range shape.sizes {
				b.Run(fmt.Sprint(count), func(b *testing.B) {
					for _, viewport := range []string{"following", "held"} {
						b.Run(viewport, func(b *testing.B) {
							for _, mode := range []string{"toggle", "toggle-render"} {
								b.Run(mode, func(b *testing.B) {
									r := newDisclosureBenchmarkREPL(b, count, shape.name == "dense", viewport == "held")
									event := ui.Event{Type: ui.KeyboardEvent, ID: "<C-o>"}
									initialRows := len(r.transcriptW.Rows)
									anchor := r.model.scrollAnchor
									r.handleEvent(event)
									r.render()
									if r.model.depth != depthExpanded {
										b.Fatalf("Ctrl-O state = %s, want expanded", r.model.depth.label())
									}
									expandedRows := len(r.transcriptW.Rows)
									r.handleEvent(event)
									r.render()
									if r.model.depth != depthCollapsed || expandedRows <= initialRows || len(r.transcriptW.Rows) != initialRows {
										b.Fatalf("cycle row counts: initial=%d expanded=%d final=%d", initialRows, expandedRows, len(r.transcriptW.Rows))
									}
									if viewport == "held" && (r.model.followBottom || r.model.scrollAnchor != anchor) {
										b.Fatalf("held viewport moved: follow=%v anchor=%d, want %d", r.model.followBottom, r.model.scrollAnchor, anchor)
									}
									paint := mode == "toggle-render"
									b.ReportAllocs()
									for b.Loop() {
										for range 2 {
											r.handleEvent(event)
											if paint {
												r.render()
											}
										}
									}
									b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(2*b.N), "ns/toggle")
									b.ReportMetric(float64(expandedRows), "expanded-rows")
								})
							}
						})
					}
				})
			}
		})
	}
}

// BenchmarkExpandedChunkMediaLayout measures an expanded activity line with
// many alternating image and agent batches, after an invalidate at the same
// width. This used to rescan the line's whole tool record for every header
// and rewrap all the text before each agent section to place its links.
func BenchmarkExpandedChunkMediaLayout(b *testing.B) {
	const width = 100
	for _, pairs := range []int{64, 256} {
		b.Run(fmt.Sprintf("%d-chunks", 2*pairs), func(b *testing.B) {
			m := newReplModel()
			m.depth = depthExpanded
			m.appendUserPrompt("Review the images and agents")
			rows := make([]toolDisclosureRow, 0, 2*pairs)
			for i := range pairs {
				rows = append(rows,
					toolDisclosureRow{
						callID: fmt.Sprintf("image-%d", i), toolName: "view_image", label: "view image", step: 2 * i, settled: true,
						inspectionImages: []style.Image{{Path: "frame.png", Width: 640, Height: 480, Inspection: true}},
					},
					toolDisclosureRow{
						callID: fmt.Sprintf("agent-%d", i), step: 2*i + 1, settled: true,
						agent: &agentActivity{label: "review task", session: fmt.Sprintf("worker-%d", i)},
					},
				)
			}
			m.appendCompletedToolDisclosure(rows)
			laidOut := m.transcriptRows(width)
			if links := m.visibleAgentLinks(fullViewport(len(laidOut), width)); len(links) != pairs {
				b.Fatalf("agent links = %d, want %d", len(links), pairs)
			}
			b.ReportAllocs()
			for b.Loop() {
				m.visual.invalidate()
				m.transcriptRows(width)
			}
		})
	}
}

func newDisclosureBenchmarkREPL(b *testing.B, count int, dense, held bool) *managedREPL {
	b.Helper()
	screen, err := headlessscreen.New(140, 40)
	if err != nil {
		b.Fatal(err)
	}
	old := ui.DefaultBackend.Screen
	ui.DefaultBackend.Screen = themedScreen{screen}
	b.Cleanup(func() {
		ui.DefaultBackend.Screen = old
		screen.Fini()
	})
	r := newManagedREPL(&appconfig.Config{}, "disclosure-benchmark", 0, 0)
	b.Cleanup(func() {
		r.cancelWheelPaint()
		if err := r.closeTabs(); err != nil {
			b.Error(err)
		}
	})
	r.setupWidgets()
	r.affordanceW = &affordanceLayer{}
	m := r.model
	var batch []toolDisclosureRow
	anchorText := fmt.Sprintf("Completed group %06d", count/2)
	for group := range count {
		if !dense || group == 0 {
			m.appendLine(fmt.Sprintf("Inspect package %06d and verify its tests.", group))
			thought := m.newReasoningRecord(true)
			m.appendReasoningTail(thought, strings.Repeat("Inspect the implementation, compare the callers, and check the multiline test output before summarizing the result.\n", 8), false)
			thought.elapsed = 2 * time.Second
			m.refreshReasoningRecord(thought, 140)
		}
		call := messages.ChatMessageToolCall{
			ID:        fmt.Sprintf("tool-%06d", group),
			Name:      "bash",
			Arguments: fmt.Sprintf(`{"command":"go test -v ./internal/package%06d"}`, group),
		}
		var output strings.Builder
		for line := range 12 {
			fmt.Fprintf(&output, "ok package%06d TestTranscriptCase%02d: completed multiline output validation; preserved the viewport and checked the expected result.\n", group, line)
		}
		row := toolDisclosureRow{callID: call.ID, label: turnui.ToolLabel(call), settled: true}
		row.setCall(call)
		row.sectionKey = m.displayCatalog.ensureTool(call).key
		row.setLine(inlineToolLine{glyph: "✓", tone: "ok", modifier: "bold", meta: "12 lines", duration: "23ms"})
		row.output = newInlineToolOutput(call, messages.ChatMessage{Content: output.String()})
		if dense {
			batch = append(batch, row)
		} else {
			m.appendCompletedToolDisclosure([]toolDisclosureRow{row})
			m.appendLine(fmt.Sprintf("Completed group %06d; all checks passed.\nThe next package can now be inspected.", group))
		}
	}
	if dense {
		m.appendCompletedToolDisclosure(batch)
		// Hold below the dense batch so expansion must preserve a stable
		// prose anchor even though the expanded output is entirely offscreen.
		anchorText = "Review completed; preserve this held viewport."
		m.appendLine(anchorText + "\n" + strings.Repeat("Additional review notes remain below the viewport.\n", 80))
	}
	r.render() // Warm the initial folded layout and frame, outside the timer.
	if held {
		anchor := -1
		for i, row := range r.transcriptW.Rows {
			if strings.Contains(ui.CellsToString(row), anchorText) {
				anchor = i
				break
			}
		}
		if anchor < 0 {
			b.Fatal("held viewport anchor missing from fixture")
		}
		m.followBottom, m.scrollAnchor = false, anchor
		r.render()
	}
	return r
}
