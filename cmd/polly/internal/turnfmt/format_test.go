package turnfmt

import (
	"strings"
	"testing"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/style"
	ui "github.com/metaspartan/gotui/v5"
)

func TestFormatTokPerSecBoundaries(t *testing.T) {
	for _, tc := range []struct {
		tp   Throughput
		want string
	}{
		{Throughput{TokensPerSec: 50, Known: false}, ""},
		{Throughput{TokensPerSec: 0, Known: true}, ""},
		{Throughput{TokensPerSec: -1, Known: true}, ""},
		{Throughput{TokensPerSec: 0.5, Known: true}, "0.5 tok/s"},
		{Throughput{TokensPerSec: 9.94, Known: true}, "9.9 tok/s"},
		{Throughput{TokensPerSec: 9.95, Known: true}, "10 tok/s"},
		{Throughput{TokensPerSec: 10.0, Known: true}, "10 tok/s"},
		{Throughput{TokensPerSec: 84.4, Known: true}, "84 tok/s"},
		{Throughput{TokensPerSec: 999.4, Known: true}, "999 tok/s"},
		{Throughput{TokensPerSec: 999.5, Known: true}, "1.0k tok/s"},
		{Throughput{TokensPerSec: 999.9, Known: true}, "1.0k tok/s"},
		{Throughput{TokensPerSec: 1000, Known: true}, "1.0k tok/s"},
		{Throughput{TokensPerSec: 1500, Known: true}, "1.5k tok/s"},
		{Throughput{TokensPerSec: 9.94, Known: true, Estimated: true}, "~9.9 tok/s"},
		{Throughput{TokensPerSec: 9.95, Known: true, Estimated: true}, "~10 tok/s"},
		{Throughput{TokensPerSec: 999.4, Known: true, Estimated: true}, "~999 tok/s"},
		{Throughput{TokensPerSec: 999.5, Known: true, Estimated: true}, "~1.0k tok/s"},
		{Throughput{TokensPerSec: 1000, Known: true, Estimated: true}, "~1.0k tok/s"},
	} {
		if got := FormatTokPerSec(tc.tp); got != tc.want {
			t.Fatalf("FormatTokPerSec(%+v) = %q, want %q", tc.tp, got, tc.want)
		}
	}

	// Verify rendered width stays monotone across the 1000 tok/s transition
	// and never emits "1000 tok/s" or "~1000 tok/s".
	for _, est := range []bool{false, true} {
		prevWidth := 0
		for _, rate := range []float64{10, 99, 100, 999, 999.4, 999.49, 999.5, 999.9, 1000, 1000.5, 1500, 9999} {
			got := FormatTokPerSec(Throughput{TokensPerSec: rate, Known: true, Estimated: est})
			if strings.Contains(got, "1000 tok/s") {
				t.Fatalf("rate %v (est=%v) emitted %q instead of k-scaled rate", rate, est, got)
			}
			w := style.StringWidth(got)
			if w < prevWidth {
				t.Fatalf("rate %v (est=%v) width %d (%q) shrank below %d", rate, est, w, got, prevWidth)
			}
			prevWidth = w
		}
	}
}

func TestDockFieldsWidth(t *testing.T) {
	if got := DockFieldsWidth(nil); got != 0 {
		t.Fatalf("DockFieldsWidth(nil) = %d, want 0", got)
	}
	one := []DockField{{Raw: "✓ 1.2s"}}
	// 2-col indent + 6-col field = 8.
	if got := DockFieldsWidth(one); got != 8 {
		t.Fatalf("DockFieldsWidth(one) = %d, want 8", got)
	}
	three := []DockField{
		{Raw: "✓ 1.2s"},
		{Raw: "▸ 3 tools"},
		{Raw: "界界"},
	}
	// 2 (indent) + 6 + 3 (" · ") + 9 + 3 (" · ") + 4 = 27.
	if got := DockFieldsWidth(three); got != 27 {
		t.Fatalf("DockFieldsWidth(three) = %d, want 27", got)
	}
}

func plainRow(rendered string) string {
	return ui.CellsToString(style.ParseCells(rendered, ui.StyleClear))
}

func TestRenderActivityRowShrinkAndTruncation(t *testing.T) {
	if rendered, placements := RenderActivityRow([]DockField{{Raw: "✓ 1s"}}, 0); rendered != "" || placements != nil {
		t.Fatalf("width 0 = (%q, %v), want empty", rendered, placements)
	}
	if rendered, placements := RenderActivityRow([]DockField{{Raw: "✓ 1s"}}, -4); rendered != "" || placements != nil {
		t.Fatalf("width -4 = (%q, %v), want empty", rendered, placements)
	}

	outcome := OutcomeField(OutcomeDone, "1.2s")
	tools := DockField{
		Raw:      "▸ 4 tools",
		Rendered: style.Styled("▸ 4 tools", "accent", ""),
		Kind:     ActivityTools,
	}
	tokens, ok := TokenField(1200, 300, false)
	if !ok {
		t.Fatal("expected TokenField")
	}
	cost, ok := CostField(Cost{USD: 0.05, Known: true})
	if !ok {
		t.Fatal("expected CostField")
	}
	fields := []DockField{outcome, tools, tokens, cost}

	// Full width keeps every field and exact clickable placement.
	fullWidth := DockFieldsWidth(fields)
	rendered, placements := RenderActivityRow(fields, fullWidth)
	plain := plainRow(rendered)
	if !strings.Contains(plain, outcome.Raw) || !strings.Contains(plain, tools.Raw) || !strings.Contains(plain, tokens.Raw) || !strings.Contains(plain, cost.Raw) {
		t.Fatalf("full row missing fields: %q", plain)
	}
	wantX := style.StringWidth("  " + outcome.Raw + " · ")
	if len(placements) != 1 || placements[0].Kind != ActivityTools || placements[0].X != wantX || placements[0].Cols != style.StringWidth(tools.Raw) {
		t.Fatalf("full placements = %+v, want X=%d Cols=%d", placements, wantX, style.StringWidth(tools.Raw))
	}

	// Narrowing drops optional fields right-to-left (cost first, then tokens)
	// while keeping the activity control clickable.
	withoutCost := DockFieldsWidth(fields[:3])
	rendered, placements = RenderActivityRow(fields, withoutCost)
	plain = plainRow(rendered)
	if strings.Contains(plain, cost.Raw) || !strings.Contains(plain, tokens.Raw) || !strings.Contains(plain, tools.Raw) {
		t.Fatalf("expected cost dropped first: %q", plain)
	}
	if len(placements) != 1 || placements[0].Kind != ActivityTools {
		t.Fatalf("expected tools placement preserved: %+v", placements)
	}

	withoutOptionals := DockFieldsWidth(fields[:2])
	rendered, placements = RenderActivityRow(fields, withoutOptionals)
	plain = plainRow(rendered)
	if strings.Contains(plain, cost.Raw) || strings.Contains(plain, tokens.Raw) || !strings.Contains(plain, tools.Raw) {
		t.Fatalf("expected optional fields dropped: %q", plain)
	}
	if len(placements) != 1 || placements[0].Kind != ActivityTools {
		t.Fatalf("expected tools placement preserved: %+v", placements)
	}

	// Below optional fields, the unprotected activity field truncates with "…"
	// (and loses its clickable placement) while keeping the protected outcome.
	shrinkWidth := withoutOptionals - 3
	rendered, placements = RenderActivityRow(fields, shrinkWidth)
	plain = plainRow(rendered)
	if !strings.Contains(plain, outcome.Raw) || !strings.Contains(plain, "…") {
		t.Fatalf("expected protected outcome + truncated tools at width %d: %q", shrinkWidth, plain)
	}
	if len(placements) != 0 {
		t.Fatalf("truncated control should drop placement, got %+v", placements)
	}
	if got := style.CellsWidth(style.ParseCells(rendered, ui.StyleClear)); got > shrinkWidth {
		t.Fatalf("shrunk row width %d > %d: %q", got, shrinkWidth, plain)
	}

	// When remaining room for the unprotected field is < 3, it drops completely
	// so the protected outcome stays intact.
	outcomeOnlyWidth := DockFieldsWidth([]DockField{outcome})
	rendered, placements = RenderActivityRow(fields, outcomeOnlyWidth+4)
	plain = plainRow(rendered)
	if plain != "  "+outcome.Raw {
		t.Fatalf("expected unprotected field dropped when available < 3, got %q", plain)
	}
	if len(placements) != 0 {
		t.Fatalf("expected no placements, got %+v", placements)
	}

	// Unprotected controls clipped at the right edge keep wholly visible
	// placements and drop placements overlapping the trailing ellipsis.
	twoControls := []DockField{
		{Raw: "thought", Rendered: style.Styled("thought", "accent", ""), Kind: ActivityThought},
		{Raw: "4 tools", Rendered: style.Styled("4 tools", "accent", ""), Kind: ActivityTools},
	}
	// "  thought · 4 tools" = 19 cols; at width 14, "  thought · 4…" keeps
	// "thought" (cols 2..9 <= 13) and clips "4 tools".
	rendered, placements = RenderActivityRow(twoControls, 14)
	if len(placements) != 1 || placements[0].Kind != ActivityThought {
		t.Fatalf("clipped placements = %+v, want only ActivityThought", placements)
	}
	if got := style.CellsWidth(style.ParseCells(rendered, ui.StyleClear)); got > 14 {
		t.Fatalf("clipped row width %d > 14: %q", got, plainRow(rendered))
	}

	// Across every width from 1 up to fullWidth, rendered cells never overflow.
	for width := 1; width <= fullWidth+5; width++ {
		rendered, placements := RenderActivityRow(fields, width)
		cells := style.ParseCells(rendered, ui.StyleClear)
		if got := style.CellsWidth(cells); got > width {
			t.Fatalf("width %d: rendered width %d overflows: %q", width, got, ui.CellsToString(cells))
		}
		for _, p := range placements {
			if p.X < 0 || p.X+p.Cols > width {
				t.Fatalf("width %d: placement %+v out of bounds", width, p)
			}
		}
	}
}
