package main

import (
	"fmt"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/appconfig"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/turnui"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/markdown"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/style"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/turnfmt"
	"github.com/alexschlessinger/pollytool/messages"
)

func TestAssistantMarkdownWaitsForPaint(t *testing.T) {
	for _, hidden := range []bool{false, true} {
		m := newReplModel()
		m.hidden = hidden
		m.appendAssistant("## Result\n\n```go\nvar value = 1\n```\n")
		if m.streamShown != 0 || m.transcript[0].text != "" {
			t.Fatal("provider callback rendered Markdown")
		}
		m.finishAssistantBlock("")
		if m.transcript[0].text != "" || m.transcript[0].markdown == "" {
			t.Fatal("finalization rendered or lost the hidden result")
		}
		m.hidden = false
		m.renderPendingMarkdown()
		if !strings.Contains(plainStyledText(m.transcript[0].text), "var value = 1") {
			t.Fatal("paint lost the finalized text")
		}
		if m.markdownPending || m.transcript[0].markdown != "" {
			t.Fatal("paint retained pending Markdown")
		}
	}
}

func TestMarkdownCacheReusesCodeAndHonorsLateDefinitions(t *testing.T) {
	m := newReplModel()
	m.appendAssistant("```go\nvar value = 1\n```\n\nSee [docs][ref].\n")
	m.renderPendingMarkdown()
	_, lines := m.streamCodeCache.Block(0)
	first := &lines[0]
	m.appendAssistant("\n[ref]: https://example.com\n")
	m.renderPendingMarkdown()
	if _, lines := m.streamCodeCache.Block(0); &lines[0] != first {
		t.Fatal("unchanged code was highlighted again")
	}
	m.finishAssistantBlock("")
	m.renderPendingMarkdown()
	if !strings.Contains(plainStyledText(m.transcript[0].text), "docs (https://example.com)") {
		t.Fatal("cached code prevented late reference resolution")
	}
}

func TestLongStreamingCodeHighlightsOffTheLoop(t *testing.T) {
	r, _ := affordanceTestREPL(t)
	m := r.model
	var src strings.Builder
	src.WriteString("```go\n")
	for i := range 200 {
		fmt.Fprintf(&src, "var v%d = %d\n", i, i)
	}
	m.appendAssistant(src.String())
	r.render()
	idx := m.currentAssistant
	exact, _, _, _ := markdown.RenderWithWidth(src.String(), m.imageBaseDir, true, nil, m.markdownWidth)
	if m.transcript[idx].text == exact || !r.codeHighlightPending() {
		t.Fatal("the paint highlighted a long block on the loop")
	}
	runUITask(t, r)
	r.render()
	if m.transcript[idx].text != exact || r.codeHighlightPending() {
		t.Fatal("the landed pass did not repaint the stream")
	}

	// The message settles while a pass is out; the pass lands on nothing.
	m.appendAssistant("var tail = 1\n")
	r.render()
	m.finishAssistantBlock("")
	r.render()
	settled := m.transcript[idx].text
	want, _, _, _ := markdown.RenderWithWidth(src.String()+"var tail = 1", m.imageBaseDir, false, nil, m.markdownWidth)
	if settled != want {
		t.Fatal("the settled message is not highlighted whole")
	}
	runUITask(t, r)
	r.render()
	if m.transcript[idx].text != settled || r.codeHighlightPending() {
		t.Fatal("a pass from before the settle changed the settled message")
	}
}

func TestHiddenModelLockDoesNotBlockVisibleNotifications(t *testing.T) {
	r := newManagedREPL(&appconfig.Config{}, "visible", 0, 0)
	defer r.closeTabs()
	hidden := newReplModel()
	hidden.hidden = true
	hidden.signalHiddenLocked(signalApprovalNeeded, "read file")
	hidden.pushNotice("done")
	r.tabs = append(r.tabs, &replTab{name: "child", model: hidden})
	hidden.mu.Lock()
	done := make(chan struct{})
	go func() {
		r.relayTabSignals()
		r.takeHiddenNotices(true, false)
		close(done)
	}()
	select {
	case <-done:
		hidden.mu.Unlock()
	case <-time.After(time.Second):
		hidden.mu.Unlock()
		<-done
		t.Fatal("visible paint waited for a hidden transcript lock")
	}
}

func BenchmarkAssistantStreaming(b *testing.B) {
	raw := strings.Repeat("Review **results** for `worker.go`: the task finished normally.\n\n", 1024)
	b.ReportAllocs()
	for b.Loop() {
		m := newReplModel()
		for i := 0; i < len(raw); i += 128 {
			m.appendAssistant(raw[i:min(i+128, len(raw))])
			// Several provider chunks may arrive within one 50 ms frame.
			if (i+128)%4096 == 0 {
				m.renderPendingMarkdown()
			}
		}
		m.finishAssistantBlock("")
		m.renderPendingMarkdown()
	}
}

func BenchmarkHiddenAssistantFinalization(b *testing.B) {
	raw := "```go\n" + strings.Repeat("if value > 0 { fmt.Println(value) }\n", 4096) + "```\n"
	b.ReportAllocs()
	for b.Loop() {
		m := newReplModel()
		m.hidden = true
		m.appendAssistant(raw)
		m.finishAssistantBlock("")
	}
}

func buildHistoryModelForStreamBench(turns int) *replModel {
	return buildHistoryModelWithCallIDs(turns, func(i int) string { return fmt.Sprintf("c-%d", i) })
}

func buildHistoryModelWithCallIDs(turns int, callID func(int) string) *replModel {
	m := newReplModel()
	for i := range turns {
		m.activityTurn++
		m.appendUserPrompt(fmt.Sprintf("Inspect component %d and explain the change.", i))
		m.markTurnPrompt()
		thought := m.newReasoningRecord(true)
		m.appendReasoningTail(thought, "Check the implementation details and verify edge cases.", false)
		thought.elapsed = time.Second
		m.refreshReasoningRecord(thought, 100)
		call := messages.ChatMessageToolCall{ID: callID(i), Name: "read_file", Arguments: fmt.Sprintf(`{"path":"pkg/file_%d.go"}`, i)}
		row := toolDisclosureRow{callID: call.ID, label: turnui.ToolLabel(call), settled: true, step: 0}
		row.setCall(call)
		row.setPresentation(turnui.NewToolPresentation(turnui.ToolPresentationInput{
			Call:     call,
			Result:   messages.ChatMessage{Role: messages.MessageRoleTool, ToolCallID: call.ID, ToolName: call.Name, Content: "package pkg\n"},
			Complete: true,
		}))
		m.appendCompletedToolDisclosure([]toolDisclosureRow{row})
		m.appendAssistant(fmt.Sprintf("Reviewed `pkg/file_%d.go` and verified behavior.\n", i))
		m.finishAssistantBlock("")
		m.renderPendingMarkdown()
		m.turnDock = turnDockState{visible: true, settled: true, elapsed: 2 * time.Second, elapsedKnown: true, outcome: turnfmt.OutcomeDone}
		m.attachTurnDockTrailer()
		m.appendTurnSeparator()
	}
	return m
}

func TestStreamingFastPathMatchesFullRebuild(t *testing.T) {
	m := buildHistoryModelForStreamBench(8)
	// Expand the last historical activity block so the activity boundary check
	// immediately above the streaming block is exercised alongside expanded rows.
	m.depth = depthExpanded
	m.busy = true
	m.state = turnfmt.StateStreaming
	m.turnStarted = time.Now()
	m.activityTurn++
	m.appendUserPrompt("Explain streaming")
	m.markTurnPrompt()
	m.transcriptRows(100)

	chunks := []string{"Hello ", "**world**", "\n\nSecond paragraph ", "with `code`."}
	for _, chunk := range chunks {
		m.appendAssistant(chunk)
		m.renderPendingMarkdown()
		m.refreshStreamCursor()
		fast := m.transcriptRows(100)
		fastText := transcriptRowsText(fast)

		m.visual.invalidate()
		full := m.transcriptRows(100)
		if !reflect.DeepEqual(fastText, transcriptRowsText(full)) {
			t.Fatalf("after chunk %q: streamOnly fast path differed from full rebuild", chunk)
		}
		// Toggle caret frame (empty vs glyph) to exercise same-height patching.
		if m.streamCursorFrame == "" {
			m.streamCursorFrame = style.Styled(streamCursorGlyph, "accent", "bold")
		} else {
			m.streamCursorFrame = ""
		}
		m.visual.invalidateStream(m.currentAssistant)
		fastBlink := transcriptRowsText(m.transcriptRows(100))
		m.visual.invalidate()
		fullBlink := transcriptRowsText(m.transcriptRows(100))
		if !reflect.DeepEqual(fastBlink, fullBlink) {
			t.Fatalf("after caret blink on %q: streamOnly fast path differed from full rebuild", chunk)
		}
	}
}

func TestActivityCacheMatchesFullRebuild(t *testing.T) {
	m := buildHistoryModelForStreamBench(10)
	_ = m.transcriptRows(100)

	// Toggle one historical chunk header via setChunkOpen (uses invalidateRecords).
	var target disclosurePlacement
	for _, p := range m.disclosurePlacements[turnfmt.ActivityAll] {
		target = p
		break
	}
	if target.key == "" {
		// Place disclosures first so we have a real chunk header key.
		m.placeDisclosures(fullViewport(len(m.transcriptRows(100)), 100))
		if len(m.disclosurePlacements[turnfmt.ActivityAll]) == 0 {
			t.Fatal("expected at least one activity chunk placement")
		}
		target = m.disclosurePlacements[turnfmt.ActivityAll][0]
	}
	m.setChunkOpen(target.key, target.thoughtIDs, target.recordIDs, 100, true)
	cached := transcriptRowsText(m.transcriptRows(100))
	m.visual.invalidate()
	full := transcriptRowsText(m.transcriptRows(100))
	if !reflect.DeepEqual(cached, full) {
		t.Fatal("partial activity cache differed from full rebuild after chunk toggle")
	}

	// Bulk Ctrl-O toggle uses invalidateLayout (reuses chunksCache).
	m.toggleAllDisclosures(100)
	bulkCached := transcriptRowsText(m.transcriptRows(100))
	m.visual.invalidate()
	bulkFull := transcriptRowsText(m.transcriptRows(100))
	if !reflect.DeepEqual(bulkCached, bulkFull) {
		t.Fatal("layout-only rebuild differed from full rebuild after Ctrl-O")
	}
}

// A provider that reuses call IDs gives chunks of two lines one fold key, so
// a fold set on one line is the other line's fold too.
func TestChunkToggleReachesEveryLineSharingItsKey(t *testing.T) {
	m := buildHistoryModelWithCallIDs(3, func(int) string { return "call_0" })
	m.placeDisclosures(fullViewport(len(m.transcriptRows(100)), 100))
	placements := m.disclosurePlacements[turnfmt.ActivityAll]
	if len(placements) < 2 || placements[0].key != placements[1].key {
		t.Fatalf("expected the lines' chunks to share one fold key, got %+v", placements)
	}
	for _, open := range []bool{true, false} {
		target := placements[0]
		m.setChunkOpen(target.key, target.thoughtIDs, target.recordIDs, 100, open)
		cached := transcriptRowsText(m.transcriptRows(100))
		m.visual.invalidate()
		if full := transcriptRowsText(m.transcriptRows(100)); !reflect.DeepEqual(cached, full) {
			t.Fatalf("open=%v: lines sharing the fold key differed from a full rebuild\ncached: %q\nfull:   %q", open, cached, full)
		}
	}
}

// cachedRebuildCheck returns a check that the invalidation just made left the
// settled activity lines cached, and that the rebuild from them paints what a
// full rebuild does.
func cachedRebuildCheck(t *testing.T, m *replModel) func(step string) {
	t.Helper()
	m.transcriptRows(100)
	settled := len(m.visual.activityCache[m.depth])
	if settled == 0 {
		t.Fatal("expected settled activity lines in the cache")
	}
	return func(step string) {
		t.Helper()
		if m.visual.dirtyAll {
			t.Fatalf("%s: marked the whole transcript dirty", step)
		}
		cached := transcriptRowsText(m.transcriptRows(100))
		if got := len(m.visual.activityCache[m.depth]); got < settled {
			t.Fatalf("%s: activity cache fell from %d lines to %d", step, settled, got)
		}
		m.visual.invalidate()
		if full := transcriptRowsText(m.transcriptRows(100)); !reflect.DeepEqual(cached, full) {
			t.Fatalf("%s: cached rebuild differed from a full rebuild\ncached: %q\nfull:   %q", step, cached, full)
		}
	}
}

// A new entry, or one rewritten in place, changes no settled activity line:
// a prompt, a notice, a block of prose starting and settling, a new run of
// calls.
func TestTranscriptWritesKeepActivityCaches(t *testing.T) {
	m := buildHistoryModelForStreamBench(6)
	check := cachedRebuildCheck(t, m)

	m.busy = true
	m.state = turnfmt.StateStreaming
	m.turnStarted = time.Now()
	m.activityTurn++
	m.appendUserPrompt("Explain streaming")
	m.markTurnPrompt()
	check("user prompt")
	m.appendNoticeLine("context compacted")
	check("notice")
	m.appendAssistant("First words of the **answer**.")
	m.renderPendingMarkdown()
	check("first chunk of a new assistant block")
	m.finishAssistantBlock("")
	m.renderPendingMarkdown()
	check("assistant block settled")
	call := messages.ChatMessageToolCall{ID: "c-new", Name: "read_file", Arguments: `{"path":"pkg/new.go"}`}
	row := toolDisclosureRow{callID: call.ID, label: turnui.ToolLabel(call), settled: true}
	row.setCall(call)
	m.appendCompletedToolDisclosure([]toolDisclosureRow{row})
	check("new run of calls")
	m.appendAssistant("Closing words.")
	m.renderPendingMarkdown()
	check("prose after the run")
}

// Thinking deltas and a caret pulse over a still-empty stream entry change no
// settled activity line, so neither may drop the activity caches.
func TestStreamAndThinkingKeepActivityCaches(t *testing.T) {
	m := buildHistoryModelForStreamBench(6)
	m.busy = true
	m.state = turnfmt.StateStreaming
	m.turnStarted = time.Now()
	m.activityTurn++
	m.appendUserPrompt("Explain streaming")
	m.markTurnPrompt()
	m.transcriptRows(100)
	check := cachedRebuildCheck(t, m)

	thought := m.newReasoningRecord(false)
	m.turnReasoningID = thought.id
	m.turnReasoningIDs = append(m.turnReasoningIDs, thought.id)
	m.transcriptRows(100)
	for _, delta := range []string{"Weigh the options. ", "Then check the edge cases.\n", "Settle on the fast path."} {
		m.appendReasoningTail(thought, delta, false)
		m.refreshReasoningRecord(thought, 100)
		check("thinking delta " + delta)
	}

	// No stream entry yet, then one that is still empty.
	m.streamCursorFrame = style.Styled(streamCursorGlyph, "accent", "bold")
	m.visual.invalidateStream(m.currentAssistant)
	check("caret pulse with no stream entry")
	// An unclosed emphasis run is held back, so the entry exists with no
	// visible text and there is no stream block to patch.
	m.appendAssistant("**Held")
	m.renderPendingMarkdown()
	m.transcriptRows(100)
	if m.currentAssistant < 0 || m.transcript[m.currentAssistant].text != "" || m.visual.streamBlockValid {
		t.Fatalf("expected an empty stream entry with no stream block, got %q", m.transcript[m.currentAssistant].text)
	}
	m.streamCursorFrame = ""
	m.visual.invalidateStream(m.currentAssistant)
	check("caret pulse over an empty stream entry")
	m.appendAssistant(" back** and then shown.")
	m.renderPendingMarkdown()
	check("first visible chunk of the stream")
}

func TestVisualCacheReachesNoRecord(t *testing.T) {
	records := map[reflect.Type]bool{
		reflect.TypeFor[toolDisclosureRecord](): true,
		reflect.TypeFor[reasoningRecord]():      true,
	}
	seen := map[reflect.Type]bool{}
	var walk func(typ reflect.Type, path string)
	walk = func(typ reflect.Type, path string) {
		if records[typ] {
			t.Fatalf("transcriptVisualCache reaches %s through %s", typ, path)
		}
		if seen[typ] {
			return
		}
		seen[typ] = true
		switch typ.Kind() {
		case reflect.Pointer, reflect.Slice, reflect.Array:
			walk(typ.Elem(), path)
		case reflect.Map:
			walk(typ.Key(), path)
			walk(typ.Elem(), path)
		case reflect.Struct:
			for i := range typ.NumField() {
				walk(typ.Field(i).Type, path+"."+typ.Field(i).Name)
			}
		}
	}
	walk(reflect.TypeFor[transcriptVisualCache](), "transcriptVisualCache")
}

func TestModalDetailsAndHelpCacheInvalidation(t *testing.T) {
	// Details modal caches wrapped items across paints at same width, and
	// refreshes on width change, content mutation, or theme epoch bump.
	detailsModal := &replModal{title: "Details", details: []string{"first line of details", "second line of details"}}
	_ = detailsModal.text(10, 40)
	if len(detailsModal.items) == 0 {
		t.Fatal("expected wrapped detail items")
	}
	firstItemPtr := &detailsModal.items[0]
	_ = detailsModal.text(10, 40)
	if &detailsModal.items[0] != firstItemPtr {
		t.Fatal("details modal re-wrapped unchanged items at identical width")
	}
	detailsModal.details[0] = "mutated line of details"
	_ = detailsModal.text(10, 40)
	if !strings.Contains(detailsModal.items[0].label, "mutated") {
		t.Fatalf("details modal did not invalidate on content mutation: %q", detailsModal.items[0].label)
	}
	_ = detailsModal.text(10, 14)
	if detailsModal.detailsCacheWidth != 14 {
		t.Fatalf("detailsCacheWidth = %d, want 14", detailsModal.detailsCacheWidth)
	}

	// Help modal caches wrapped items across unchanged paints and refreshes
	// when the filter needle or width changes.
	helpModal := &replModal{title: "Help", helpLines: []string{"Commands", "  /help  Show help", "  /quit  Quit polly"}}
	_ = helpModal.text(10, 60)
	helpPtr := &helpModal.items[0]
	_ = helpModal.text(10, 60)
	if &helpModal.items[0] != helpPtr {
		t.Fatal("help modal re-wrapped unchanged lines at identical width and filter")
	}
	helpModal.input.SetText("quit")
	_ = helpModal.text(10, 60)
	if len(helpModal.items) != 1 || !strings.Contains(helpModal.items[0].label, "/quit") {
		t.Fatalf("help filter did not invalidate cache: %+v", helpModal.items)
	}
}

func BenchmarkStreamingOverHistory(b *testing.B) {
	m := buildHistoryModelForStreamBench(100)
	m.busy = true
	m.state = turnfmt.StateStreaming
	m.turnStarted = time.Now()
	m.activityTurn++
	m.appendUserPrompt("Stream a response over long history")
	m.markTurnPrompt()
	m.appendAssistant("Initial streamed sentence. ")
	m.renderPendingMarkdown()
	m.transcriptRows(100)

	b.Run("caret-blink", func(b *testing.B) {
		b.ReportAllocs()
		caretOn := style.Styled(streamCursorGlyph, "accent", "bold")
		for b.Loop() {
			if m.streamCursorFrame == "" {
				m.streamCursorFrame = caretOn
			} else {
				m.streamCursorFrame = ""
			}
			m.visual.invalidateStream(m.currentAssistant)
			m.transcriptRows(100)
		}
	})

	b.Run("chunk-tick", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			m.streamRaw.Reset()
			m.streamRaw.WriteString("Streaming token chunk with `inline code` and **bold** text.")
			m.streamShown = -1
			m.renderAssistantStream(time.Now())
			m.transcriptRows(100)
		}
	})
}

func BenchmarkHydrateLargeTurnWithToolOrder(b *testing.B) {
	const calls = 300
	history := readFileHistory(1, calls, "package main\n")
	order := make([]map[string]any, 0, calls)
	for i := range calls {
		order = append(order, map[string]any{
			"id":       fmt.Sprintf("call-%d", calls-1-i),
			"name":     "read_file",
			"response": 1,
		})
	}
	history = append(history, messages.ChatMessage{
		Role:     messages.MessageRoleInternal,
		Metadata: map[string]any{messages.MetadataKeyDisplayToolCalls: order},
	})
	b.ReportAllocs()
	for b.Loop() {
		newReplModel().hydrateHistory(history, "ctx")
	}
}

func BenchmarkModalHelpRepaint(b *testing.B) {
	lines := make([]string, 0, 80)
	for i := range 80 {
		lines = append(lines, fmt.Sprintf("  /cmd-%02d   Describe command %d with enough text to wrap at narrow widths", i, i))
	}
	m := &replModal{title: "Help", helpLines: lines}
	_ = m.text(24, 60)
	b.ReportAllocs()
	for b.Loop() {
		_ = m.text(24, 60)
	}
}

func BenchmarkStreamingLongReplyFrame(b *testing.B) {
	para := "Review **results** for `worker.go`: the task finished normally with verified invariants across all subsystems and edge cases.\n\n"
	for _, sizeKB := range []int{10, 40, 80} {
		b.Run(fmt.Sprintf("%dKiB", sizeKB), func(b *testing.B) {
			repeats := (sizeKB * 1024) / len(para)
			prefix := strings.Repeat(para, repeats)
			m := newReplModel()
			m.busy = true
			m.state = turnfmt.StateStreaming
			now := time.Now()
			m.turnStarted = now
			m.appendAssistant(prefix)
			m.renderPendingMarkdownAt(now)
			m.paintTranscriptViewport(120, 40, now)

			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; b.Loop(); i++ {
				now = now.Add(50 * time.Millisecond)
				m.appendAssistant(fmt.Sprintf("Chunk %d arrived. ", i))
				if i%16 == 15 {
					m.appendAssistant("\n\nNext section heading.\n\n")
				}
				m.renderPendingMarkdownAt(now)
				m.paintTranscriptViewport(120, 40, now)
			}
		})
	}
}
