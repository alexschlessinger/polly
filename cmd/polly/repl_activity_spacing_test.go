package main

import (
	"fmt"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/appconfig"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/turnfmt"
	"github.com/alexschlessinger/pollytool/messages"
)

func TestActivityCaretStaysFlushBelowUserPrompt(t *testing.T) {
	withDisplayTTY(t)
	for _, width := range []int{24, 100} {
		for _, prompt := range []string{"check branch", "check\nbranch"} {
			t.Run(fmt.Sprintf("width=%d/prompt=%q", width, prompt), func(t *testing.T) {
				r := newManagedREPL(&appconfig.Config{}, "ctx", 0, 0)
				m := r.model
				m.beginTurn(prompt)
				tui := &gotuiTurnUI{repl: r, model: m, config: r.config, turnID: m.turnID}
				tui.ShowThinking("Checking the diff.")
				call := messages.ChatMessageToolCall{ID: "read", Name: "read_file", Arguments: `{"path":"AGENTS.md"}`}
				tui.AppendToolStart([]messages.ChatMessageToolCall{call})
				tui.AppendToolEnd(call, "instructions", time.Millisecond, nil)
				headerRow := strings.Count(prompt, "\n") + 1

				for _, settled := range []bool{false, true} {
					if settled {
						tui.AppendAssistantText("Done.")
						r.endTurn(nil)
					}
					for _, open := range []bool{false, true} {
						rows := m.paintTranscriptRows(width)
						text := transcriptRowsText(rows)
						want := "▸ Read AGENTS.md"
						if open {
							want = "▾ Read AGENTS.md"
						}
						if len(text) <= headerRow || !strings.HasPrefix(text[headerRow], want) {
							t.Fatalf("settled=%v open=%v: activity is not flush below the prompt: %q", settled, open, text)
						}
						if open && (len(text) <= headerRow+1 || !strings.HasPrefix(text[headerRow+1], "  "+thoughtGlyph+" thought")) {
							t.Fatalf("first evidence row should be the indented thought row below the header: %q", text)
						}
						hits := m.visibleDisclosurePlacements(fullViewport(len(rows), width), turnfmt.ActivityAll)
						if len(hits) == 0 || hits[0].X != 0 || hits[0].Y != headerRow {
							t.Fatalf("caret hitbox is not flush below the prompt: %#v", hits)
						}
						m.disclosurePlacements[turnfmt.ActivityAll] = hits
						// Click the caret itself, not a label farther along the row.
						if !m.toggleDisclosureAt(0, headerRow, width) {
							t.Fatal("flush-left caret did not toggle the activity")
						}
					}
				}
			})
		}
	}
}

func TestOpeningFoldedActivityAfterProseKeepsHeaderRow(t *testing.T) {
	withDisplayTTY(t)
	const width = 100
	r := newManagedREPL(&appconfig.Config{}, "ctx", 0, 0)
	m := r.model
	m.beginTurn("inspect the repo")
	tui := &gotuiTurnUI{repl: r, model: m, config: r.config, turnID: m.turnID}
	tui.AppendAssistantText("Checking the files.")
	m.renderPendingMarkdown()
	var batch []messages.ChatMessageToolCall
	for i := range 4 {
		batch = append(batch, messages.ChatMessageToolCall{
			ID:   fmt.Sprintf("tool-%d", i),
			Name: fmt.Sprintf("tool_%d", i),
		})
	}
	tui.AppendToolStart(batch)
	for _, call := range batch {
		tui.AppendToolEnd(call, "ok", time.Millisecond, nil)
	}
	tui.AppendAssistantText("All done.")
	m.renderPendingMarkdown()

	for _, settled := range []bool{false, true} {
		if settled {
			r.endTurn(nil)
		}
		foldedRows := m.transcriptRows(width)
		foldedText := transcriptRowsText(foldedRows)
		foldedHits := m.visibleDisclosurePlacements(fullViewport(len(foldedRows), width), turnfmt.ActivityAll)
		if len(foldedHits) != 1 {
			t.Fatalf("settled=%v: expected 1 folded activity header, got %#v (%q)", settled, foldedHits, foldedText)
		}
		headerRow := foldedHits[0].Y
		if headerRow < 2 || foldedText[headerRow-2] != "Checking the files." || foldedText[headerRow-1] != "" || foldedText[headerRow] != "▸ Used 4 tools" {
			t.Fatalf("settled=%v: folded header did not sit after a single blank line: headerRow=%d text=%q", settled, headerRow, foldedText)
		}
		if headerRow+2 >= len(foldedText) || foldedText[headerRow+1] != "" || foldedText[headerRow+2] != "All done." {
			t.Fatalf("settled=%v: following prose was not separated by one blank line: headerRow=%d text=%q", settled, headerRow, foldedText)
		}

		// Clicking the folded header opens it in place without shifting its row.
		m.disclosurePlacements[turnfmt.ActivityAll] = foldedHits
		if !m.toggleDisclosureAt(foldedHits[0].X, headerRow, width) {
			t.Fatalf("settled=%v: clicking folded header at row %d did not open it", settled, headerRow)
		}
		openRows := m.transcriptRows(width)
		openText := transcriptRowsText(openRows)
		openHits := m.visibleDisclosurePlacements(fullViewport(len(openRows), width), turnfmt.ActivityAll)
		if len(openHits) != 1 || openHits[0].Y != headerRow {
			t.Fatalf("settled=%v: opening folded header shifted hitbox row from %d to %#v (%q)", settled, headerRow, openHits, openText)
		}
		if openText[headerRow-2] != "Checking the files." || openText[headerRow-1] != "" || openText[headerRow] != "▾ Used 4 tools" {
			t.Fatalf("settled=%v: opening folded header shifted its display row: headerRow=%d text=%q", settled, headerRow, openText)
		}
		if len(openText) < 2 || openText[len(openText)-2] != "" || openText[len(openText)-1] != "All done." {
			t.Fatalf("settled=%v: open block lost trailing blank line before prose: %q", settled, openText)
		}

		// Clicking the same row folds it back to the exact prior rows.
		m.disclosurePlacements[turnfmt.ActivityAll] = openHits
		if !m.toggleDisclosureAt(openHits[0].X, headerRow, width) {
			t.Fatalf("settled=%v: clicking open header at row %d did not fold it", settled, headerRow)
		}
		refoldedText := transcriptRowsText(m.transcriptRows(width))
		if !reflect.DeepEqual(refoldedText, foldedText) {
			t.Fatalf("settled=%v: refolded transcript differed:\n got: %q\nwant: %q", settled, refoldedText, foldedText)
		}
	}
}

func TestTailActivityPatchPreservesLeadingSpaceAfterProse(t *testing.T) {
	withDisplayTTY(t)
	const width = 100
	r := newManagedREPL(&appconfig.Config{}, "ctx", 0, 0)
	m := r.model
	m.beginTurn("check")
	tui := &gotuiTurnUI{repl: r, model: m, config: r.config, turnID: m.turnID}
	tui.AppendAssistantText("Starting work.")
	m.renderPendingMarkdown()
	call := messages.ChatMessageToolCall{ID: "c1", Name: "bash", Arguments: `{"command":"sleep 30"}`}
	tui.AppendToolStart([]messages.ChatMessageToolCall{call})
	m.renderPendingMarkdown()

	initial := transcriptRowsText(m.transcriptRows(width))
	wantInitial := []string{"▎ check", "", "Starting work.", "", "▸ Running sleep 30"}
	if !reflect.DeepEqual(initial, wantInitial) {
		t.Fatalf("initial rows = %q, want %q", initial, wantInitial)
	}
	if last := m.visual.blocks[len(m.visual.blocks)-1]; last.activityShift != 1 {
		t.Fatalf("initial tail activityShift = %d, want 1", last.activityShift)
	}

	// Mutate the tail activity record in place so transcriptRows takes the
	// recordOnly patchTailActivityBlock fast path.
	tui.AppendToolEnd(call, "ok", time.Millisecond, nil)
	if !m.visual.recordOnly {
		t.Fatal("expected recordOnly fast path to be armed after tail tool completion")
	}
	fastRows := m.transcriptRows(width)
	fastText := transcriptRowsText(fastRows)
	fastHits := m.visibleDisclosurePlacements(fullViewport(len(fastRows), width), turnfmt.ActivityAll)
	if last := m.visual.blocks[len(m.visual.blocks)-1]; last.activityShift != 1 {
		t.Fatalf("patched tail activityShift = %d, want 1", last.activityShift)
	}

	m.visual.invalidate()
	fullRows := m.transcriptRows(width)
	fullText := transcriptRowsText(fullRows)
	fullHits := m.visibleDisclosurePlacements(fullViewport(len(fullRows), width), turnfmt.ActivityAll)
	if !reflect.DeepEqual(fastText, fullText) {
		t.Fatalf("patchTailActivityBlock rows differed from full rebuild:\nfast: %q\nfull: %q", fastText, fullText)
	}
	if !reflect.DeepEqual(fastHits, fullHits) {
		t.Fatalf("patchTailActivityBlock hitboxes differed from full rebuild:\nfast: %#v\nfull: %#v", fastHits, fullHits)
	}
	if len(fastHits) != 1 || fastHits[0].Y != 4 {
		t.Fatalf("expected patched header hitbox on row 4, got %#v (%q)", fastHits, fastText)
	}
}
