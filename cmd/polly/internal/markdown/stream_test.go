package markdown

import (
	"fmt"
	"image"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/style"
)

func writeTestPNG(t *testing.T, path string) {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatalf("create png: %v", err)
	}
	defer f.Close()
	if err := png.Encode(f, image.NewRGBA(image.Rect(0, 0, 8, 4))); err != nil {
		t.Fatalf("encode png: %v", err)
	}
}

func buildRichStreamingMarkdown(imageFile string) string {
	var b strings.Builder
	b.WriteString("# Architecture Overview\n\n")
	for i := range 12 {
		fmt.Fprintf(&b, "Paragraph %d explains **bold**, *italic*, ~~strike~~, and `inline_code_%d` across several sentences so the document crosses multiple freeze thresholds cleanly.\n\n", i, i)
	}
	// Code fence containing raw HTML and link-ref-like syntax: must NOT trip hasUnsafe.
	b.WriteString("```html\n<div class=\"box\">\n  <script>var x = 1;</script>\n  [not-a-ref]: https://example.com\n</div>\n```\n\n")
	b.WriteString("## Lists and Indented Code\n\n")
	b.WriteString("- First bullet item\n\n  Continuation paragraph inside list item.\n\n      ```go\n      func nested() {}\n      ```\n\n- Second bullet item\n\n")
	b.WriteString("1. Ordered one\n\n2. Ordered two\n\n")
	b.WriteString("> Quoted line one\n>\n> Quoted line two\n\n")
	b.WriteString("A prose transition after the blockquote.\n\n")
	b.WriteString("#\n\n") // empty heading edge case
	b.WriteString("After an empty heading.\n\n")
	b.WriteString("| Component | Latency | Notes |\n| --- | ---: | --- |\n| parser | 0.12ms | incremental |\n| wrapper | 0.08ms | tail only |\n\n")
	if imageFile != "" {
		fmt.Fprintf(&b, "Local chart:\n\n![chart](%s)\n\n", imageFile)
	}
	b.WriteString("---\n\n")
	for i := range 12 {
		fmt.Fprintf(&b, "Closing paragraph %d confirms [inline link](https://example.com/%d) and escaped \\[brackets\\] render identically.\n\n", i, i)
	}
	return b.String()
}

func TestStreamStateMatchesFullRender(t *testing.T) {
	dir := t.TempDir()
	writeTestPNG(t, filepath.Join(dir, "chart.png"))
	doc := buildRichStreamingMarkdown("chart.png")

	for _, width := range []int{0, 80} {
		for _, step := range []int{97, 513} {
			t.Run(fmt.Sprintf("w%d_step%d", width, step), func(t *testing.T) {
				var state StreamState
				streamCache := &CodeCache{}
				maxFrozen := 0
				for pos := step; pos <= len(doc)+step-1; pos += step {
					end := min(pos, len(doc))
					visible := doc[:SafeVisibleLen(doc[:end])]
					got, gotImgs, frozenLen := state.Render(visible, dir, streamCache, width)

					fullCache := &CodeCache{}
					want, wantImgs, _, _ := RenderWithWidth(visible, dir, true, fullCache, width)
					if got != want {
						t.Fatalf("at end=%d (visible=%d, frozenLen=%d): rendered mismatch\nlen(got)=%d len(want)=%d", end, len(visible), frozenLen, len(got), len(want))
					}
					if !style.ImagesEqual(gotImgs, wantImgs) {
						t.Fatalf("at end=%d: images mismatch: got=%+v want=%+v", end, gotImgs, wantImgs)
					}
					if frozenLen > 0 {
						if frozenLen > len(got) || !strings.HasSuffix(got[:frozenLen], "\n") {
							t.Fatalf("at end=%d: invalid frozenLen=%d for len(got)=%d", end, frozenLen, len(got))
						}
						if frozenLen > maxFrozen {
							maxFrozen = frozenLen
						}
					}
				}
				if maxFrozen == 0 {
					t.Fatal("expected StreamState to freeze completed top-level blocks")
				}
				if state.hasUnsafe {
					t.Fatal("HTML/link-ref text inside fenced code block falsely tripped hasUnsafe")
				}
			})
		}
	}
}

func TestStreamStateLateLinkRefDefAndHTMLFallback(t *testing.T) {
	prefix := "See [docs][ref] and [multi][ml].\n\n" +
		strings.Repeat("Padding paragraph to ensure the prefix crosses the streaming freeze threshold cleanly.\n\n", 40)

	cases := []struct {
		name   string
		suffix string
		check  string
	}{
		{
			name:   "top-level link ref",
			suffix: "[ref]: https://example.com/top\n",
			check:  "docs (https://example.com/top)",
		},
		{
			name:   "blockquote link ref",
			suffix: "> [ref]: https://example.com/quote\n",
			check:  "docs (https://example.com/quote)",
		},
		{
			name:   "multiline link ref",
			suffix: "[m\nl]: https://example.com/ml\n",
		},
		{
			name:   "raw html block",
			suffix: "<div>\n\nparagraph inside html\n</div>\n",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var state StreamState
			cache := &CodeCache{}
			_, _, frozen := state.Render(prefix, "", cache, 80)
			if frozen == 0 {
				t.Fatal("expected prefix to freeze before late construct arrived")
			}

			fullSrc := prefix + tc.suffix
			got, gotImgs, frozenAfter := state.Render(fullSrc, "", cache, 80)
			want, wantImgs, _, _ := RenderWithWidth(fullSrc, "", true, nil, 80)
			if got != want {
				t.Fatalf("fallback mismatch:\ngot:  %q\nwant: %q", got, want)
			}
			if !style.ImagesEqual(gotImgs, wantImgs) {
				t.Fatalf("fallback images mismatch: got=%+v want=%+v", gotImgs, wantImgs)
			}
			if frozenAfter != 0 {
				t.Fatalf("expected frozenLen=0 after unsafe fallback, got %d", frozenAfter)
			}
			if tc.check != "" && !strings.Contains(plainStyledText(got), tc.check) {
				t.Fatalf("expected resolved link %q in output", tc.check)
			}
		})
	}
}

func TestStreamStateBackgroundCodeHighlight(t *testing.T) {
	var b strings.Builder
	for i := range 35 {
		fmt.Fprintf(&b, "Intro paragraph %d with enough text to push past the initial freeze threshold.\n\n", i)
	}
	b.WriteString("```go\n")
	for i := range 120 {
		fmt.Fprintf(&b, "var value%d = %d\n", i, i)
	}
	b.WriteString("```\n\n")
	for i := range 35 {
		fmt.Fprintf(&b, "Trailing paragraph %d after the large code block so a safe freeze boundary exists.\n\n", i)
	}
	doc := b.String()

	var state StreamState
	cache := &CodeCache{Background: true}
	got1, _, frozen1 := state.Render(doc, "", cache, 80)
	if !cache.HighlightPending() {
		t.Fatal("expected long code block to wait for background highlighting")
	}
	// Frozen prefix must stop before the unhighlighted code block.
	if state.codeBlocks != 0 {
		t.Fatalf("froze past unhighlighted code block: codeBlocks=%d", state.codeBlocks)
	}
	_ = frozen1

	pass := cache.NextHighlight()
	if pass == nil {
		t.Fatal("expected pending highlight pass")
	}
	pass.Run()
	if !cache.Install(pass) {
		t.Fatal("failed to install background highlight pass")
	}

	got2, _, frozen2 := state.Render(doc, "", cache, 80)
	want, _, _, _ := RenderWithWidth(doc, "", true, nil, 80)
	if got2 != want {
		t.Fatal("rendered output after background highlight did not match full highlight render")
	}
	if got1 == got2 {
		t.Fatal("background highlight pass did not change rendered output")
	}
	if frozen2 == 0 || state.codeBlocks != 1 {
		t.Fatalf("expected code block to freeze after highlight landed: frozen=%d codeBlocks=%d", frozen2, state.codeBlocks)
	}
}

func TestStreamStateWidthChangeResetsCleanly(t *testing.T) {
	doc := buildRichStreamingMarkdown("")
	var state StreamState
	cache := &CodeCache{}

	gotWide, _, frozenWide := state.Render(doc, "", cache, 100)
	wantWide, _, _, _ := RenderWithWidth(doc, "", true, nil, 100)
	if gotWide != wantWide || frozenWide == 0 {
		t.Fatalf("wide render mismatch or did not freeze (frozen=%d)", frozenWide)
	}

	gotNarrow, _, _ := state.Render(doc, "", cache, 36)
	wantNarrow, _, _, _ := RenderWithWidth(doc, "", true, nil, 36)
	if gotNarrow != wantNarrow {
		t.Fatal("narrow render after width change diverged from full render")
	}
}
