package main

import (
	"fmt"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/appconfig"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/turnui"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/style"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/turnfmt"
	"github.com/alexschlessinger/pollytool/messages"
	"github.com/alexschlessinger/pollytool/swarm"
	"github.com/alexschlessinger/pollytool/tools"
	ui "github.com/metaspartan/gotui/v5"
)

func buildScalingTestModel(turns int) *replModel {
	m := newReplModel()
	for i := range turns {
		m.activityTurn++
		m.appendUserPrompt(fmt.Sprintf("Inspect component %d and explain the change.", i))
		m.markTurnPrompt()
		thought := m.newReasoningRecord(true)
		m.appendReasoningTail(thought, fmt.Sprintf("Check component %d implementation details and verify edge cases.", i), false)
		thought.elapsed = time.Second
		m.refreshReasoningRecord(thought, 120)
		call := messages.ChatMessageToolCall{
			ID:        fmt.Sprintf("scale-c-%d", i),
			Name:      "read_file",
			Arguments: fmt.Sprintf(`{"path":"pkg/file_%d.go"}`, i),
		}
		row := toolDisclosureRow{callID: call.ID, label: turnui.ToolLabel(call), settled: true, step: 0}
		row.setCall(call)
		row.setPresentation(turnui.NewToolPresentation(turnui.ToolPresentationInput{
			Call:     call,
			Result:   messages.ChatMessage{Role: messages.MessageRoleTool, ToolCallID: call.ID, ToolName: call.Name, Content: "package pkg\n"},
			Complete: true,
		}))
		m.appendCompletedToolDisclosure([]toolDisclosureRow{row})
		// Include a Markdown table so markdownSource is retained for width-dependent re-rendering.
		md := fmt.Sprintf("Turn %d summary for `pkg/file_%d.go`.\nanchor-target-turn-%d\n\n| File | Status | Notes |\n| --- | --- | --- |\n| `pkg/file_%d.go` | verified | detailed notes for turn %d that wrap cleanly at narrower widths |\n", i, i, i, i, i)
		m.appendAssistant(md)
		m.finishAssistantBlock("")
		m.renderPendingMarkdown()
		m.turnDock = turnDockState{visible: true, settled: true, elapsed: 2 * time.Second, elapsedKnown: true, outcome: turnfmt.OutcomeDone}
		m.attachTurnDockTrailer()
		m.appendTurnSeparator()
	}
	return m
}

func TestViewportMatchesEagerRowsAcrossTransitions(t *testing.T) {
	restoreStyleEpochTestTheme(t)
	now := time.Now()
	const vpHeight = 24

	assertMatches := func(label string, m *replModel, width int) {
		t.Helper()
		gotRows, _, gotTop, gotPin := m.paintTranscriptViewport(width, vpHeight, now)
		gotText := transcriptRowsText(gotRows)

		// Compare against a freshly invalidated eager full-transcript build.
		eager := childDisplayCopy(m)
		eager.visual.invalidate()
		all := eager.paintTranscriptRows(width)
		var wantStart, wantEnd int
		if gotPin {
			wantStart, wantEnd = viewportRowBounds(len(all), vpHeight, gotTop, true)
		} else {
			// When off-screen blocks above the viewport are still using prior-width
			// height estimates, map the top visible block + intra-block offset to
			// its exact position in the eagerly laid-out transcript.
			startIdx, _ := m.visual.blockRangeForRows(gotTop, gotTop+1)
			if startIdx >= len(m.visual.blocks) {
				t.Fatalf("%s: no block at gotTop=%d", label, gotTop)
			}
			topBlock := &m.visual.blocks[startIdx]
			intraOffset := gotTop - topBlock.startRow
			eagerStart := -1
			for i := range eager.visual.blocks {
				if eager.visual.blocks[i].key == topBlock.key {
					eagerStart = eager.visual.blocks[i].startRow + intraOffset
					break
				}
			}
			if eagerStart < 0 {
				t.Fatalf("%s: eager transcript missing block %q", label, topBlock.key)
			}
			wantStart = eagerStart
			wantEnd = min(len(all), eagerStart+len(gotRows))
		}
		wantSlice := all[wantStart:wantEnd]
		wantText := transcriptRowsText(wantSlice)
		if !reflect.DeepEqual(gotText, wantText) {
			t.Fatalf("%s (width=%d pin=%v top=%d): visible text mismatch:\ngot:\n%s\nwant:\n%s",
				label, width, gotPin, gotTop, strings.Join(gotText, "\n"), strings.Join(wantText, "\n"))
		}
		if !reflect.DeepEqual(gotRows, wantSlice) {
			for r := range min(len(gotRows), len(wantSlice)) {
				if !reflect.DeepEqual(gotRows[r], wantSlice[r]) {
					t.Fatalf("%s (width=%d): row %d cell mismatch:\ngot:  %#v\nwant: %#v", label, width, r, gotRows[r], wantSlice[r])
				}
			}
			t.Fatalf("%s (width=%d): visible cell styles diverged from eager render", label, width)
		}
	}

	m := buildScalingTestModel(30)
	assertMatches("initial bottom", m, 120)
	assertMatches("docked narrow width", m, 72)
	assertMatches("undocked wide width", m, 120)

	// Theme switch preserves caches and updates visible styles.
	r := newManagedREPL(&appconfig.Config{}, "ctx", 0, 0)
	r.model = m
	t.Cleanup(func() { _ = r.work.close() })
	applyEpochTestTheme(t, r)
	assertMatches("after theme switch", m, 120)

	// Ctrl-O expand and collapse.
	if !m.toggleAllDisclosures(120) {
		t.Fatal("Ctrl-O did not expand")
	}
	assertMatches("after Ctrl-O expand", m, 120)
	if !m.toggleAllDisclosures(120) {
		t.Fatal("Ctrl-O did not collapse")
	}
	assertMatches("after Ctrl-O collapse", m, 120)

	// Tail append after history.
	m.activityTurn++
	m.appendUserPrompt("Follow-up question")
	m.markTurnPrompt()
	m.appendAssistant("Short follow-up answer.")
	m.finishAssistantBlock("")
	m.renderPendingMarkdown()
	assertMatches("after tail append", m, 120)

	// Scrolled to top and middle.
	m.followBottom = false
	m.scrollAnchor = 0
	assertMatches("scrolled to top", m, 120)
	m.scrollAnchor = 40
	assertMatches("scrolled to middle narrow", m, 72)
}

func TestLazyViewportAvoidsOffscreenMaterialization(t *testing.T) {
	restoreStyleEpochTestTheme(t)
	now := time.Now()
	const turns = 250
	const vpHeight = 32

	m := buildScalingTestModel(turns)
	r := newManagedREPL(&appconfig.Config{}, "ctx", 0, 0)
	r.model = m
	t.Cleanup(func() { _ = r.work.close() })

	countFreshAt := func(width int, epoch uint64, depth disclosureDepth) int {
		n := 0
		for i := range m.visual.blocks {
			b := &m.visual.blocks[i]
			if b.isFresh(width, epoch, depth, m.nativeImages, m.imageCellWidth, m.imageCellHeight, m.visual.layoutGen) {
				n++
			}
		}
		return n
	}

	// 1. Initial viewport render materializes only a bounded window near the bottom.
	m.paintTranscriptViewport(120, vpHeight, now)
	totalBlocks := len(m.visual.blocks)
	if totalBlocks < turns*2 {
		t.Fatalf("expected at least %d blocks, got %d", turns*2, totalBlocks)
	}
	initialFresh := countFreshAt(120, style.Epoch(), m.depth)
	if initialFresh >= totalBlocks/2 {
		t.Fatalf("initial viewport materialized %d/%d blocks, want bounded window", initialFresh, totalBlocks)
	}
	if m.visual.blocks[0].renderedWidth != 0 {
		t.Fatalf("off-screen block 0 was eagerly materialized on initial bottom paint (renderedWidth=%d)", m.visual.blocks[0].renderedWidth)
	}

	// 2. Width toggle (Alt-P dock) re-materializes only the visible window and
	// leaves off-screen markdownSource entries untouched.
	m.paintTranscriptViewport(76, vpHeight, now)
	narrowFresh := countFreshAt(76, style.Epoch(), m.depth)
	if narrowFresh >= totalBlocks/2 {
		t.Fatalf("width change materialized %d/%d blocks, want bounded window", narrowFresh, totalBlocks)
	}
	for i := 0; i < 20; i++ {
		if m.transcript[i].markdownSource != "" && m.transcript[i].markdownWidth == 76 {
			t.Fatalf("off-screen entry %d eagerly re-rendered Markdown at width 76", i)
		}
	}

	// 3. Theme switch keeps activityCache and chunksCache warm and re-parses
	// only visible blocks for the new epoch.
	if len(m.visual.chunksCache) == 0 {
		t.Fatal("expected chunksCache populated before theme switch")
	}
	applyEpochTestTheme(t, r)
	m.paintTranscriptViewport(76, vpHeight, now)
	if len(m.visual.chunksCache) == 0 || len(m.visual.activityCache[m.depth]) == 0 {
		t.Fatal("theme switch wiped role-named activity/chunk caches")
	}
	themeFresh := countFreshAt(76, style.Epoch(), m.depth)
	if themeFresh >= totalBlocks/2 {
		t.Fatalf("theme switch materialized %d/%d blocks, want bounded window", themeFresh, totalBlocks)
	}

	// 4. Ctrl-O depth toggle only re-lays out visible activity blocks.
	if !m.toggleAllDisclosures(76) {
		t.Fatal("Ctrl-O did not expand")
	}
	m.paintTranscriptViewport(76, vpHeight, now)
	expandedFresh := 0
	for i := range m.visual.blocks {
		b := &m.visual.blocks[i]
		if b.isActivity() && b.renderedDepth == depthExpanded {
			expandedFresh++
		}
	}
	if expandedFresh >= turns/2 {
		t.Fatalf("Ctrl-O expanded %d/%d activity blocks, want bounded window", expandedFresh, turns)
	}

	// 5. ScrollByWidth does not materialize the top of history.
	m.scrollByWidth(-5, vpHeight, 76)
	if m.visual.blocks[0].renderedWidth != 0 {
		t.Fatalf("scrollByWidth eagerly materialized off-screen block 0 (renderedWidth=%d)", m.visual.blocks[0].renderedWidth)
	}
}

func TestLazyViewportScrollUpNoJumpAfterResize(t *testing.T) {
	restoreStyleEpochTestTheme(t)
	now := time.Now()
	const vpHeight = 20

	m := buildScalingTestModel(40)
	// Start at wide width and materialize the full transcript once so we can
	// scroll to a known target line in the middle.
	allWide := transcriptRowsText(m.paintTranscriptRows(120))
	targetRow := -1
	for i, line := range allWide {
		if strings.Contains(line, "anchor-target-turn-25") {
			targetRow = i
			break
		}
	}
	if targetRow < 0 {
		t.Fatal("anchor target line missing from fixture")
	}

	m.followBottom = false
	m.scrollAnchor = targetRow
	rows, _, _, _ := m.paintTranscriptViewport(120, vpHeight, now)
	if len(rows) == 0 || !strings.Contains(transcriptRowsText(rows)[0], "anchor-target-turn-25") {
		t.Fatalf("expected anchor target at top of viewport, got %q", transcriptRowsText(rows)[0])
	}

	// Resize to a much narrower width so blocks above and inside the viewport
	// grow taller when materialized.
	rows, _, _, _ = m.paintTranscriptViewport(44, vpHeight, now)
	foundInView := false
	for _, line := range transcriptRowsText(rows) {
		if strings.Contains(line, "anchor-target-turn-25") {
			foundInView = true
			break
		}
	}
	if !foundInView {
		t.Fatalf("anchor target jumped out of viewport after resize:\n%s", strings.Join(transcriptRowsText(rows), "\n"))
	}

	// Now scroll up through stale blocks above the viewport: every single-row
	// upward scroll should shift the previously top visible row down by 1 row
	// (no sudden jumps when off-screen blocks expand during materialization).
	prevTop := transcriptRowsText(rows)[0]
	for step := range 30 {
		if m.scrollAnchor == 0 {
			break
		}
		m.scrollAnchor--
		rows, _, _, _ = m.paintTranscriptViewport(44, vpHeight, now)
		texts := transcriptRowsText(rows)
		if len(texts) < 2 || texts[1] != prevTop {
			t.Fatalf("step %d: scrolling up by 1 jumped (row 1 = %q, want previous row 0 = %q)", step, texts[1], prevTop)
		}
		prevTop = texts[0]
	}
}

func TestViewportEvictsDistantMaterializedBlocks(t *testing.T) {
	restoreStyleEpochTestTheme(t)
	now := time.Now()
	const vpHeight = 24

	m := buildScalingTestModel(180)
	// Walk through the transcript in viewport jumps so more than
	// maxMaterializedBlocks are visited.
	_, total, _, _ := m.paintTranscriptViewport(120, vpHeight, now)
	m.followBottom = false
	for row := 0; row < total; row += vpHeight * 4 {
		m.scrollAnchor = row
		m.paintTranscriptViewport(120, vpHeight, now)
	}
	m.followBottom = true
	m.paintTranscriptViewport(120, vpHeight, now)

	materialized := 0
	for i := range m.visual.blocks {
		if len(m.visual.blocks[i].rows) > 0 {
			materialized++
		}
	}
	if materialized > maxMaterializedBlocks {
		t.Fatalf("expected materialized blocks <= %d after eviction, got %d", maxMaterializedBlocks, materialized)
	}
	if len(m.visual.blocks[0].rows) != 0 {
		t.Fatal("expected distant top block 0 to be evicted while pinned at bottom")
	}

	// Scrolling back to the evicted top must re-materialize identically to eager rendering.
	m.followBottom = false
	m.scrollAnchor = 0
	gotRows, _, _, _ := m.paintTranscriptViewport(120, vpHeight, now)
	eager := childDisplayCopy(m)
	eager.visual.invalidate()
	all := eager.paintTranscriptRows(120)
	if !reflect.DeepEqual(gotRows, all[:len(gotRows)]) {
		t.Fatal("re-materialized evicted top blocks diverged from eager render")
	}
}

func TestDisplayCatalogChangeStatsIncremental(t *testing.T) {
	m := newReplModel()
	// Prime statsValid before live tool completions.
	if a, d, f := m.changeStats(); a != 0 || d != 0 || f != 0 {
		t.Fatalf("initial changeStats = (%d, %d, %d), want zeros", a, d, f)
	}
	checkMatchesFull := func(step string) {
		t.Helper()
		gotA, gotD, gotF := m.changeStats()
		wantA, wantD, wantF := sessionChangeStats(m.displayCatalog.tools)
		if gotA != wantA || gotD != wantD || gotF != wantF {
			t.Fatalf("%s: incremental (%d, %d, %d) != full (%d, %d, %d)", step, gotA, gotD, gotF, wantA, wantD, wantF)
		}
	}

	c1 := messages.ChatMessageToolCall{ID: "call-1", Name: "edit_file"}
	m.displayCatalog.startTool(c1)
	checkMatchesFull("after start c1")
	m.displayCatalog.finishTool(c1, "ok", time.Millisecond, nil)
	m.displayCatalog.setResult(c1, toolDataResult(t, c1, "ok", tools.FileChanges{
		Root:    "/w",
		Tracked: true,
		Changes: []tools.FileChange{{Path: "a.go", Kind: "modified", Additions: 10, Deletions: 3}},
	}))
	checkMatchesFull("after setResult c1")

	c2 := messages.ChatMessageToolCall{ID: "call-2", Name: "edit_file"}
	m.displayCatalog.startTool(c2)
	m.displayCatalog.setResult(c2, toolDataResult(t, c2, "ok", tools.FileChanges{
		Root:    "/w",
		Tracked: true,
		Changes: []tools.FileChange{
			{Path: "a.go", Kind: "modified", Additions: 4, Deletions: 1},
			{Path: "b.go", Kind: "created", Additions: 20},
		},
	}))
	checkMatchesFull("after setResult c2")
	if a, d, f := m.changeStats(); a != 34 || d != 4 || f != 2 {
		t.Fatalf("final changeStats = (%d, %d, %d), want (34, 4, 2)", a, d, f)
	}
}

func TestCachedAgentCountsMatchesLiveScan(t *testing.T) {
	r, _ := affordanceTestREPL(t)
	tab := r.visibleTab()
	snap := &swarm.State{
		Members: map[string]*swarm.Member{
			"m-run-1":  {ID: "m-run-1", Execution: "e-run-1"},
			"m-run-2":  {ID: "m-run-2", Execution: "e-run-2"},
			"m-done-1": {ID: "m-done-1", Execution: "e-done-1"},
		},
		Executions: map[string]*swarm.Execution{
			"e-run-1":  {ID: "e-run-1", Member: "m-run-1", Status: "running"},
			"e-run-2":  {ID: "e-run-2", Member: "m-run-2", Status: "running"},
			"e-done-1": {ID: "e-done-1", Member: "m-done-1", Status: "completed"},
		},
	}
	tab.setSwarmSnapshot(snap)

	r.model.mu.Lock()
	run, app, dec, fin := r.agentCounts(tab, true)
	r.model.mu.Unlock()
	if run != 2 || app != 0 || dec != 0 || fin != 1 {
		t.Fatalf("without approvals: got (%d, %d, %d, %d), want (2, 0, 0, 1)", run, app, dec, fin)
	}

	// Add approvals for one running and one finished member (plus duplicate).
	r.model.mu.Lock()
	r.model.approval = &approvalState{requester: "m-run-1"}
	r.model.approvalQueue = []*approvalState{
		{requester: "m-done-1"},
		{requester: "m-run-1"},
	}
	run, app, dec, fin = r.agentCounts(tab, true)
	r.model.mu.Unlock()
	if run != 1 || app != 2 || dec != 0 || fin != 0 {
		t.Fatalf("with approvals: got (%d, %d, %d, %d), want (1, 2, 0, 0)", run, app, dec, fin)
	}
}

func TestStreamingIncrementalRenderAndWrapMatchesFullRebuild(t *testing.T) {
	restoreStyleEpochTestTheme(t)
	var doc strings.Builder
	doc.WriteString("# Streaming Report\n\n")
	for i := range 60 {
		fmt.Fprintf(&doc, "Paragraph %d summarizes **key metric %d** and `component_%d.go` with enough words to wrap across multiple rows at narrow and standard terminal widths.\n\n", i, i, i)
		if i%15 == 5 {
			fmt.Fprintf(&doc, "```go\nfunc step%d(x int) int {\n\t// <html> and [not-ref]: stay inside fence\n\treturn x + %d\n}\n```\n\n", i, i)
		}
		if i%20 == 10 {
			fmt.Fprintf(&doc, "| Metric | Value |\n| --- | ---: |\n| pass-%d | %dms |\n\n", i, i*2)
		}
	}
	raw := doc.String()

	for _, withTypewriter := range []bool{false, true} {
		name := "instant"
		if withTypewriter {
			name = "typewriter"
		}
		t.Run(name, func(t *testing.T) {
			if withTypewriter {
				withDisplayTTY(t)
			}
			m := buildScalingTestModel(4)
			m.affordances.enabled = withTypewriter
			m.busy = true
			m.state = turnfmt.StateStreaming
			now := time.Now()
			m.turnStarted = now
			m.activityTurn++
			m.appendUserPrompt("Generate the streaming report")
			m.markTurnPrompt()

			const width = 88
			const vpHeight = 28
			caretOn := style.Styled(streamCursorGlyph, "accent", "bold")
			sawFrozen := false

			for pos := 0; pos < len(raw); pos += 640 {
				end := min(pos+640, len(raw))
				now = now.Add(40 * time.Millisecond)
				if withTypewriter {
					m.streamTypewriter.Received(now, true)
				}
				m.appendAssistant(raw[pos:end])
				if pos%1280 == 0 {
					m.streamCursorFrame = caretOn
				} else {
					m.streamCursorFrame = ""
				}
				m.renderPendingMarkdownAt(now)
				vpRows, _, _, _ := m.paintTranscriptViewport(width, vpHeight, now)

				if m.visual.streamBlockValid && m.visual.streamBlockIdx < len(m.visual.blocks) {
					sb := &m.visual.blocks[m.visual.streamBlockIdx]
					if sb.streamFrozenPrefix != "" && sb.streamFrozenRows > 0 {
						sawFrozen = true
					}
				}

				// Compare viewport rows against a freshly invalidated full render
				// using the exact same streaming state snapshot.
				allInc := m.transcriptRowsAt(width, now)
				if len(allInc) < len(vpRows) {
					t.Fatalf("at pos=%d: eager len %d < viewport len %d", pos, len(allInc), len(vpRows))
				}
				wantVP := allInc[len(allInc)-len(vpRows):]
				if !reflect.DeepEqual(vpRows, wantVP) {
					t.Fatalf("at pos=%d: viewport incremental rows diverged from transcriptRows", pos)
				}

				// Force a cold full wrap with both streamFrozenRenderedLen and
				// typewriter frozen-cell splitting bypassed, and verify
				// cell-for-cell + lineStarts identity.
				var savedLineStarts []int
				if m.visual.streamBlockValid {
					savedLineStarts = append([]int(nil), m.visual.blocks[m.visual.streamBlockIdx].lineStarts...)
				}
				if prefix := m.streamTypewriter.Prefix(); prefix != nil && m.visual.streamBlockValid {
					sb := &m.visual.blocks[m.visual.streamBlockIdx]
					fullCells := append([]ui.Cell(nil), prefix...)
					if m.streamCursorFrame != "" {
						fullCells = append(fullCells, style.ParseCells(m.streamCursorFrame, ui.StyleClear)...)
					}
					wantRows, wantStarts := style.WrapCellRows(fullCells, width)
					if !reflect.DeepEqual(sb.rows, wantRows) {
						t.Fatalf("at pos=%d: typewriter incremental rows diverged from direct WrapCellRows(Prefix)", pos)
					}
					if !reflect.DeepEqual(sb.lineStarts, wantStarts) {
						t.Fatalf("at pos=%d: typewriter incremental lineStarts %v != direct %v", pos, sb.lineStarts, wantStarts)
					}
				}
				savedAll := append([][]ui.Cell(nil), allInc...)
				m.visual.invalidate()
				savedFrozen := m.streamFrozenRenderedLen
				m.streamFrozenRenderedLen = 0
				coldAll := m.transcriptRowsAt(width, now)
				m.streamFrozenRenderedLen = savedFrozen
				if !reflect.DeepEqual(savedAll, coldAll) {
					t.Fatalf("at pos=%d: incremental wrap rows diverged from cold full wrap", pos)
				}
				if len(savedLineStarts) > 0 && m.visual.streamBlockValid {
					coldStarts := m.visual.blocks[m.visual.streamBlockIdx].lineStarts
					if !reflect.DeepEqual(savedLineStarts, coldStarts) {
						t.Fatalf("at pos=%d: incremental lineStarts %v != cold %v", pos, savedLineStarts, coldStarts)
					}
				}
			}
			if !withTypewriter && !sawFrozen {
				t.Fatal("expected incremental frozen prefix wrapping to engage during long stream")
			}

			// Width resize mid-stream must re-wrap cleanly and match cold rebuild.
			now = now.Add(200 * time.Millisecond)
			m.renderPendingMarkdownAt(now)
			resized, _, _, _ := m.paintTranscriptViewport(52, vpHeight, now)
			m.visual.invalidate()
			coldResized := m.transcriptRowsAt(52, now)
			if !reflect.DeepEqual(resized, coldResized[len(coldResized)-len(resized):]) {
				t.Fatal("mid-stream width resize diverged from cold rebuild")
			}

			// Finalizing clears streaming wrap cache cleanly.
			m.finishAssistantBlock("")
			m.renderPendingMarkdownAt(now)
			if m.streamFrozenRenderedLen != 0 {
				t.Fatalf("streamFrozenRenderedLen not reset after finish: %d", m.streamFrozenRenderedLen)
			}
		})
	}
}

func TestIndexedNativeImageRefreshThrottleAndDelete(t *testing.T) {
	dir := t.TempDir()
	imgPath := filepath.Join(dir, "sample.png")
	writeImageFixture(t, imgPath, 8, 4)

	m := newReplModel()
	m.imageBaseDir = dir
	m.nativeImages = true

	// Empty image sets return immediately without touching lastImageRefresh.
	t0 := time.Unix(100, 0)
	if m.refreshTranscriptImageSourcesAt(80, t0) {
		t.Fatal("expected false with no tracked images")
	}
	if !m.lastImageRefresh.IsZero() {
		t.Fatal("expected zero lastImageRefresh when no images are tracked")
	}

	m.appendLine("plain line 0")
	m.appendAssistant("See:\n\n![sample](sample.png)\n")
	m.finishAssistantBlock("")
	m.renderPendingMarkdown()
	if len(m.imageTranscriptEntries) != 1 {
		t.Fatalf("expected 1 tracked image transcript entry, got %v", m.imageTranscriptEntries)
	}
	if _, ok := m.imageTranscriptEntries[1]; !ok {
		t.Fatalf("expected entry 1 tracked, got %v", m.imageTranscriptEntries)
	}

	// Deleting an entry before index 1 shifts the tracked index down to 0.
	m.deleteTranscriptEntry(0)
	if _, ok := m.imageTranscriptEntries[0]; !ok || len(m.imageTranscriptEntries) != 1 {
		t.Fatalf("expected shifted tracked entry at 0, got %v", m.imageTranscriptEntries)
	}

	// First check records lastImageRefresh; unchanged file returns false.
	if m.refreshTranscriptImageSourcesAt(80, t0) {
		t.Fatal("unchanged image unexpectedly refreshed")
	}
	// Replace image with different dimensions on disk; within 250ms it is throttled.
	writeImageFixture(t, imgPath, 16, 12)
	if m.refreshTranscriptImageSourcesAt(80, t0.Add(100*time.Millisecond)) {
		t.Fatal("image refresh ran inside 250ms throttle window")
	}
	// After 250ms, the indexed refresh detects the updated dimensions.
	if !m.refreshTranscriptImageSourcesAt(80, t0.Add(300*time.Millisecond)) {
		t.Fatal("expected indexed image refresh after throttle interval")
	}
	if got := m.transcript[0].images[0]; got.Width != 16 || got.Height != 12 {
		t.Fatalf("image dimensions not updated: got %dx%d, want 16x12", got.Width, got.Height)
	}
}
