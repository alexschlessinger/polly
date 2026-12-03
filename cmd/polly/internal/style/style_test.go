package style

import (
	"strings"
	"testing"
	"unicode/utf8"

	ui "github.com/metaspartan/gotui/v5"
)

func TestEscapeRoundTripThroughParseCells(t *testing.T) {
	defaultStyle := ui.Style{Fg: ui.ColorRed, Modifier: ui.ModifierItalic}
	inputs := []string{
		"",
		"plain text",
		"[",
		"]",
		"[[",
		"]]",
		"[unmatched",
		"unmatched]",
		"[balanced]",
		"[literal](fg:blue)",
		"[outer [inner](fg:green) tail",
		"before [a](fg:err) middle ] after [",
		"日本語 [界](fg:accent) 🦜",
	}
	for _, input := range inputs {
		escaped := Escape(input)
		if strings.ContainsAny(escaped, "[]") {
			t.Fatalf("Escape(%q) left raw brackets: %q", input, escaped)
		}
		cells := ParseCells(escaped, defaultStyle)
		if got := ui.CellsToString(cells); got != input {
			t.Fatalf("ParseCells(Escape(%q)) text = %q, want %q", input, got, input)
		}
		for i, cell := range cells {
			if cell.Style != defaultStyle {
				t.Fatalf("ParseCells(Escape(%q)) cell %d style = %+v, want %+v", input, i, cell.Style, defaultStyle)
			}
		}

		styled := Styled(input, "accent", "bold")
		styledCells := ParseCells(styled, ui.StyleClear)
		if got := ui.CellsToString(styledCells); got != input {
			t.Fatalf("ParseCells(Styled(%q)) text = %q, want %q", input, got, input)
		}
		wantFg, _ := Color("accent")
		for i, cell := range styledCells {
			if cell.Style.Fg != wantFg || cell.Style.Modifier != ui.ModifierBold {
				t.Fatalf("ParseCells(Styled(%q)) cell %d style = %+v, want fg=%v bold", input, i, cell.Style, wantFg)
			}
		}
	}
}

func TestRuneWidthAndStringWidthPinnedModel(t *testing.T) {
	// Box-drawing, ellipsis, em-dash, middle dot, multiplication sign,
	// styled bracket placeholders, and PUA image markers must always measure
	// as 1 cell regardless of RUNEWIDTH_EASTASIAN.
	singleCell := []rune{
		' ', 'a', 'Z', '│', '─', '▎', '▏', '…', '—', '·', '×',
		styledLiteralOpenBracket, styledLiteralCloseBracket,
		ImageMarker(0), ImageMarker(1), ImageMarker(MaxImagesPerBlock - 1),
	}
	for _, r := range singleCell {
		if got := RuneWidth(r); got != 1 {
			t.Fatalf("RuneWidth(%q / U+%04X) = %d, want 1", r, r, got)
		}
		if got := StringWidth(string(r)); got != 1 {
			t.Fatalf("StringWidth(%q / U+%04X) = %d, want 1", r, r, got)
		}
	}

	for _, r := range []rune{'\x00', '\n', '\t', '\u200b', '\u0301'} {
		if got := RuneWidth(r); got != 0 {
			t.Fatalf("RuneWidth(U+%04X) = %d, want 0", r, got)
		}
	}

	for _, r := range []rune{'界', '日', '本', '語'} {
		if got := RuneWidth(r); got != 2 {
			t.Fatalf("RuneWidth(%q) = %d, want 2", r, got)
		}
	}

	for _, tc := range []struct {
		s    string
		want int
	}{
		{"", 0},
		{"│ ───  ─", 8},
		{"▎ alpha…—·", 10},
		{"e\u0301", 1},
		{"ab界", 4},
		{"x" + string(ImageMarker(0)) + "y" + string(ImageMarker(MaxImagesPerBlock-1)), 4},
	} {
		if got := StringWidth(tc.s); got != tc.want {
			t.Fatalf("StringWidth(%q) = %d, want %d", tc.s, got, tc.want)
		}
	}
}

func TestTruncateBudgetAndEdgeCases(t *testing.T) {
	for _, tc := range []struct {
		name  string
		s     string
		width int
		tail  []string
		want  string
	}{
		{"zero width", "abcdef", 0, nil, ""},
		{"negative width", "abcdef", -3, []string{"…"}, ""},
		{"fits exactly", "abcdef", 6, nil, "abcdef"},
		{"first line only", "abc\ndefghij", 10, nil, "abc"},
		{"default ellipsis", "abcdefghij", 6, nil, "abc..."},
		{"custom ellipsis", "abcdefghij", 6, []string{"…"}, "abcde…"},
		{"width 1 single-col ellipsis", "abcdef", 1, []string{"…"}, "…"},
		{"width narrower than default tail", "abcdef", 2, nil, "ab"},
		{"width 1 narrower than default tail", "abcdef", 1, nil, "a"},
		{"width 1 wide rune narrower than default tail", "界界", 1, nil, ""},
		{"width narrower than custom multi-col tail", "abcdef", 1, []string{"——"}, "a"},
		{"empty tail", "abcdef", 3, []string{""}, "abc"},
		{"image marker fits", "a" + string(ImageMarker(0)) + "b", 3, []string{"…"}, "a" + string(ImageMarker(0)) + "b"},
		{"image marker truncated", "a" + string(ImageMarker(0)) + "bcde", 3, []string{"…"}, "a" + string(ImageMarker(0)) + "…"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := Truncate(tc.s, tc.width, tc.tail...)
			if got != tc.want {
				t.Fatalf("Truncate(%q, %d, %q) = %q, want %q", tc.s, tc.width, tc.tail, got, tc.want)
			}
			if tc.width >= 0 && StringWidth(got) > tc.width {
				t.Fatalf("Truncate(%q, %d, %q) width = %d, exceeds %d", tc.s, tc.width, tc.tail, StringWidth(got), tc.width)
			}
		})
	}

	samples := []string{
		"abcdefghijkl",
		"│─▎▏…—·×",
		"ab界界界cd",
		"e\u0301e\u0301e\u0301e\u0301",
		"x" + string(ImageMarker(0)) + string(ImageMarker(255)) + "yz",
	}
	tails := [][]string{nil, {"…"}, {""}, {"..."}}
	for _, s := range samples {
		for _, tail := range tails {
			for width := 0; width <= 16; width++ {
				got := Truncate(s, width, tail...)
				if !utf8.ValidString(got) {
					t.Fatalf("Truncate(%q, %d, %q) produced invalid UTF-8: %q", s, width, tail, got)
				}
				if w := StringWidth(got); w > width {
					t.Fatalf("Truncate(%q, %d, %q) = %q (width %d > %d)", s, width, tail, got, w, width)
				}
			}
		}
	}
}
