package main

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/markdown"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/style"
	"github.com/alexschlessinger/pollytool/messages"
	ui "github.com/metaspartan/gotui/v5"
)

func TestTypewriterPreservesMarkdownAndFlushesAtBoundaries(t *testing.T) {
	withDisplayTTY(t)
	for _, boundary := range []string{"finished", "tool", "canceled"} {
		t.Run(boundary, func(t *testing.T) {
			r, _ := affordanceTestREPL(t)
			m := r.model
			m.beginTurn("show a response")
			tui := &gotuiTurnUI{repl: r, model: m, config: r.config, turnID: m.turnID}
			raw := "Here is **bold text** and `code` with 界.\n\n```go\nfmt.Println(42)\n```\n"
			tui.AppendAssistantText(raw)
			index := m.currentAssistant
			at := m.streamTypewriter.ReceivedAt()
			m.renderPendingMarkdownAt(at)
			if m.streamRaw.String() != raw || m.streamTypewriter.Prefix() == nil {
				t.Fatal("reveal changed incoming content or showed the whole burst at once")
			}
			// The revealed prefix, not the settled entry, is what the viewer
			// sees mid-reveal: it must already be formatted output.
			m.renderPendingMarkdownAt(at.Add(40 * time.Millisecond))
			shown := ui.CellsToString(m.streamTypewriter.Prefix())
			if full := plainStyledText(m.transcript[index].text); !strings.Contains(shown, "bold") || !strings.HasPrefix(full, shown) {
				t.Fatalf("typewriter did not reveal formatted text past the emphasis: %q", shown)
			}
			switch boundary {
			case "finished":
				tui.FinishTextTurn()
			case "tool":
				tui.AppendToolStart([]messages.ChatMessageToolCall{{ID: "read", Name: "read_file"}})
			case "canceled":
				r.endTurn(context.Canceled)
			}
			m.renderPendingMarkdownAt(at.Add(41 * time.Millisecond))
			want, _, _ := markdown.RenderWithCache(strings.TrimRight(raw, "\n"), m.imageBaseDir, false, nil)
			if m.transcript[index].text != want || m.currentAssistant != -1 || m.streamTypewriter.Pending() {
				t.Fatal("semantic boundary failed to flush the exact complete Markdown")
			}
		})
	}
}

func TestTypewriterSkipsUnseenTextAndRespectsDisplayPreferences(t *testing.T) {
	for _, mode := range []string{"quiet", "no color", "hidden", "unfocused", "scrollback"} {
		t.Run(mode, func(t *testing.T) {
			m := newReplModel()
			m.affordances.enabled = true
			m.beginTurn("inspect")
			switch mode {
			case "quiet":
				m.quiet = true
			case "no color":
				m.affordances.enabled = false
			case "hidden":
				m.hidden = true
			case "unfocused":
				m.focusKnown, m.focused = true, false
			case "scrollback":
				m.followBottom = false
			}
			m.appendAssistant("already received text")
			m.quiet, m.hidden = false, false
			m.affordances.enabled, m.focused, m.followBottom = true, true, true
			m.renderPendingMarkdown()
			if m.streamShown != m.streamRaw.Len() || m.streamTypewriter.Prefix() != nil {
				t.Fatal("returning to the response replayed unseen typing")
			}
		})
	}
	// Losing focus during a reveal flushes its transient state before return.
	r, _ := affordanceTestREPL(t)
	m := r.model
	m.beginTurn("inspect")
	m.appendAssistant("a response still catching up")
	r.handleEvent(ui.Event{Type: ui.KeyboardEvent, ID: focusLostID})
	r.handleEvent(ui.Event{Type: ui.KeyboardEvent, ID: focusGainedID})
	m.renderPendingMarkdown()
	if m.streamShown != m.streamRaw.Len() || m.streamTypewriter.Prefix() != nil {
		t.Fatal("focus return replayed pending typing")
	}
}

func TestTypewriterRevealsFinalStylesWithoutMarkdownFlicker(t *testing.T) {
	withDisplayTTY(t)
	for _, raw := range []string{
		"# A heading",
		"**A bold sentence** and `code`.",
		"1. A numbered item",
		"```go\nvar x = []int{1, 2}\n```",
		"[A link](https://example.com) and literal \\[brackets\\]",
	} {
		t.Run(raw, func(t *testing.T) {
			m := newReplModel()
			m.affordances.enabled = true
			m.beginTurn("render")
			m.appendAssistant(raw)
			at := m.streamTypewriter.ReceivedAt()
			m.renderPendingMarkdownAt(at)
			canonical := m.transcript[m.currentAssistant].text
			full := style.ParseCells(strings.TrimRight(canonical, "\r\n"), ui.StyleClear)
			for frame := 0; frame <= 6; frame++ {
				m.renderPendingMarkdownAt(at.Add(time.Duration(frame) * 20 * time.Millisecond))
				prefix := m.streamTypewriter.Prefix()
				if prefix != nil && !slices.Equal(prefix, full[:len(prefix)]) {
					t.Fatalf("frame %d changed the revealed text's final styles", frame)
				}
				if m.transcript[m.currentAssistant].text != canonical {
					t.Fatal("typing reparsed a synthetic Markdown prefix")
				}
				// Exercise the real projection and wrapping, including escaped
				// brackets inside code or ordinary text.
				for _, width := range []int{8, 80} {
					m.transcriptRows(width)
					// Width changes re-render using the live clock and may advance
					// the reveal. Compare the projection to that current prefix.
					projectedPrefix := m.streamTypewriter.Prefix()
					for _, block := range m.visual.blocks {
						if block.cells != nil && !slices.Equal(block.cells, projectedPrefix) {
							t.Fatal("wrapped projection lost its formatted prefix")
						}
					}
				}
			}
			if m.streamTypewriter.Prefix() != nil {
				t.Fatal("formatted text did not finish revealing")
			}
		})
	}
}

func TestTypewriterKeepsImageSlotsWhole(t *testing.T) {
	dir := t.TempDir()
	writeImageFixture(t, filepath.Join(dir, "chart.png"), 8, 4)
	m := newReplModel()
	m.affordances.enabled = true
	m.imageBaseDir = dir
	m.beginTurn("show an image")
	m.appendAssistant("The chart:\n\n![chart](chart.png)\n\nIts caption follows.")
	m.renderPendingMarkdownAt(m.streamTypewriter.ReceivedAt())
	entry := m.transcript[m.currentAssistant]
	if len(entry.images) != 1 || m.streamTypewriter.Prefix() != nil {
		t.Fatal("image response retained a partial typing projection")
	}
	for _, block := range m.transcriptDisplayEntries(80) {
		if len(block.images) > 0 && strings.Count(block.text, string(style.ImageMarker(0))) != style.ThumbnailRows {
			t.Fatal("typing split the reserved image slot")
		}
	}
}
