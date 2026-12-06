package markdown

import (
	"strings"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/style"
	"github.com/yuin/goldmark/text"
)

const streamFreezeMinTail = 2048

// StreamState incrementally renders an append-only streaming Markdown source
// by freezing completed top-level blocks so long responses do not re-parse and
// re-render from byte zero on every paint frame. When a late link reference
// definition or raw HTML block appears, or settings change, it falls back
// cleanly to a full render so CommonMark/GFM semantics stay exact.
type StreamState struct {
	baseDir       string
	width         int
	cache         *CodeCache
	srcPrefix     string
	rendered      string
	hasBlocks     bool
	images        []style.Image
	codeBlocks    int
	scanLineStart int
	scanInFence   bool
	scanFenceChar byte
	scanFenceLen  int
	hasUnsafe     bool // saw a link reference definition or raw HTML block opener outside fences
}

// Reset discards all cached prefix state for a new stream.
func (s *StreamState) Reset() {
	*s = StreamState{}
}

// Invalidate drops the rendered prefix while keeping the next Render free to
// re-freeze.
func (s *StreamState) Invalidate() {
	s.srcPrefix = ""
	s.rendered = ""
	s.hasBlocks = false
	s.images = nil
	s.codeBlocks = 0
	s.scanLineStart = 0
	s.scanInFence = false
	s.scanFenceChar = 0
	s.scanFenceLen = 0
	s.hasUnsafe = false
}

func (s *StreamState) markUnsafe() {
	s.hasUnsafe = true
	s.srcPrefix = ""
	s.rendered = ""
	s.hasBlocks = false
	s.images = nil
	s.codeBlocks = 0
}

// Render renders visible in streaming mode, returning the complete styled text,
// sidecar images, and frozenPrefixLen — the byte length of a tag-balanced,
// newline-terminated prefix of rendered that is stable for incremental wrapping
// and typewriter updates (0 when nothing is frozen).
func (s *StreamState) Render(visible, baseDir string, cache *CodeCache, width int) (rendered string, images []style.Image, frozenPrefixLen int) {
	if s.baseDir != baseDir || s.width != width || s.cache != cache ||
		!strings.HasPrefix(visible, s.srcPrefix) || len(visible) < s.scanLineStart {
		s.Reset()
		s.baseDir = baseDir
		s.width = width
		s.cache = cache
	}

	// Incrementally scan newly arrived lines (tracking top-level fences) for
	// constructs that can affect earlier blocks (link reference definitions) or
	// span blank lines (raw HTML block openers).
	if !s.hasUnsafe && len(visible) > s.scanLineStart {
		offset := s.scanLineStart
		for offset < len(visible) {
			nl := strings.IndexByte(visible[offset:], '\n')
			if nl < 0 {
				// Inspect trailing incomplete line without advancing scanLineStart
				// or mutating fence state.
				if !s.scanInFence && isUnsafeLineOutsideFence(visible[offset:]) {
					s.markUnsafe()
				}
				break
			}
			line := visible[offset : offset+nl]
			offset += nl + 1
			s.scanLineStart = offset
			if s.scanInFence {
				if isClosingFence(line, s.scanFenceChar, s.scanFenceLen) {
					s.scanInFence = false
					s.scanFenceChar = 0
					s.scanFenceLen = 0
				}
				continue
			}
			if ch, n, ok := openingFence(line); ok {
				s.scanInFence = true
				s.scanFenceChar = ch
				s.scanFenceLen = n
				continue
			}
			if isUnsafeLineOutsideFence(line) {
				s.markUnsafe()
				break
			}
		}
	}

	if s.hasUnsafe {
		full, imgs, _, _ := RenderWithWidth(visible, baseDir, true, cache, width)
		return full, imgs, 0
	}

	tail := visible[len(s.srcPrefix):]
	if len(tail) >= streamFreezeMinTail {
		if cut := findSafeFreezeBoundary(tail); cut > 0 && cut < len(tail) {
			mid := tail[:cut]
			midState := &renderState{
				baseDir:      baseDir,
				streaming:    true,
				streamPrefix: true,
				codeCache:    cache,
				codeIndex:    s.codeBlocks,
				width:        width,
			}
			if len(s.images) > 0 {
				midState.images = append([]style.Image(nil), s.images...)
			}
			midLines := renderDocumentLines(mid, midState)
			// Only commit the frozen chunk if no newly parsed code block inside
			// mid still awaits background highlighting; otherwise keep it in
			// the live tail until the highlight pass completes.
			if !codeBlocksPending(cache, s.codeBlocks, midState.codeIndex) {
				s.srcPrefix = visible[:len(s.srcPrefix)+cut]
				if len(midLines) > 0 {
					midJoined := strings.Join(midLines, "\n")
					if s.hasBlocks {
						s.rendered += "\n\n" + midJoined
					} else {
						s.rendered = midJoined
						s.hasBlocks = true
					}
				}
				s.images = midState.images
				s.codeBlocks = midState.codeIndex
				tail = visible[len(s.srcPrefix):]
			}
		}
	}

	if len(s.srcPrefix) == 0 {
		full, imgs, _, _ := RenderWithWidth(visible, baseDir, true, cache, width)
		return full, imgs, 0
	}

	tailState := &renderState{
		baseDir:   baseDir,
		streaming: true,
		codeCache: cache,
		codeIndex: s.codeBlocks,
		width:     width,
	}
	if len(s.images) > 0 {
		tailState.images = append([]style.Image(nil), s.images...)
	}
	tailLines := renderDocumentLines(tail, tailState)
	if cache != nil {
		cache.blocks = cache.blocks[:tailState.codeIndex]
	}

	if len(tailLines) == 0 {
		return strings.TrimRight(s.rendered, "\n"), tailState.images, 0
	}
	tailJoined := strings.TrimRight(strings.Join(tailLines, "\n"), "\n")
	if !s.hasBlocks {
		return tailJoined, tailState.images, 0
	}
	if tailJoined == "" {
		return strings.TrimRight(s.rendered, "\n"), tailState.images, 0
	}
	combined := s.rendered + "\n\n" + tailJoined
	return combined, tailState.images, len(s.rendered) + 2
}

func renderDocumentLines(src string, state *renderState) []string {
	if strings.TrimSpace(src) == "" {
		return nil
	}
	source := []byte(src)
	doc := mdParser.Parser().Parse(text.NewReader(source))
	return renderBlocks(doc, source, "", state)
}

func codeBlocksPending(cache *CodeCache, start, end int) bool {
	if cache == nil {
		return false
	}
	end = min(end, len(cache.blocks))
	for i := start; i < end; i++ {
		if cache.blocks[i].highlighted != cache.blocks[i].code {
			return true
		}
	}
	return false
}

// isUnsafeLineOutsideFence conservatively reports whether a line outside a
// top-level fenced code block could begin a raw HTML block (which may span
// blank lines) or belong to a CommonMark link reference definition (including
// multi-line labels or definitions nested inside blockquotes/lists).
func isUnsafeLineOutsideFence(line string) bool {
	trimmed := trimUpTo3Spaces(line)
	if len(trimmed) == 0 {
		return false
	}
	if trimmed[0] == '<' {
		return true
	}
	return strings.Contains(trimmed, "]:")
}

func trimUpTo3Spaces(line string) string {
	i := 0
	for i < len(line) && i < 3 && line[i] == ' ' {
		i++
	}
	return line[i:]
}

// findSafeFreezeBoundary returns the latest byte offset within tail where a
// blank line outside any fenced code block is followed by a non-indented,
// independent top-level block opener (ATX heading, fence, or prose starting
// with a letter). Returns 0 when no safe boundary exists.
func findSafeFreezeBoundary(tail string) int {
	inFence := false
	var fenceChar byte
	fenceLen := 0
	prevBlank := false
	lastSafe := 0

	for offset := 0; offset < len(tail); {
		lineStart := offset
		nl := strings.IndexByte(tail[offset:], '\n')
		var line string
		if nl < 0 {
			line = tail[offset:]
			offset = len(tail)
		} else {
			line = tail[offset : offset+nl]
			offset += nl + 1
		}

		// Track CommonMark fenced code blocks (``` or ~~~, up to 3 leading spaces).
		if inFence {
			if isClosingFence(line, fenceChar, fenceLen) {
				inFence = false
				fenceChar = 0
				fenceLen = 0
			}
			prevBlank = false
			continue
		}
		if ch, n, ok := openingFence(line); ok {
			if prevBlank && lineStart > 0 && line[0] == ch {
				lastSafe = lineStart
			}
			inFence = true
			fenceChar = ch
			fenceLen = n
			prevBlank = false
			continue
		}

		if strings.TrimSpace(line) == "" {
			prevBlank = true
			continue
		}

		if prevBlank && lineStart > 0 && isIndependentBlockStart(line) {
			lastSafe = lineStart
		}
		prevBlank = false
	}
	return lastSafe
}

func openingFence(line string) (byte, int, bool) {
	trimmed := trimUpTo3Spaces(line)
	if len(trimmed) < 3 {
		return 0, 0, false
	}
	ch := trimmed[0]
	if ch != '`' && ch != '~' {
		return 0, 0, false
	}
	n := 0
	for n < len(trimmed) && trimmed[n] == ch {
		n++
	}
	if n < 3 {
		return 0, 0, false
	}
	// Backtick info strings cannot contain backticks in CommonMark.
	if ch == '`' && strings.IndexByte(trimmed[n:], '`') >= 0 {
		return 0, 0, false
	}
	return ch, n, true
}

func isClosingFence(line string, ch byte, minLen int) bool {
	trimmed := trimUpTo3Spaces(line)
	n := 0
	for n < len(trimmed) && trimmed[n] == ch {
		n++
	}
	if n < minLen {
		return false
	}
	for i := n; i < len(trimmed); i++ {
		if trimmed[i] != ' ' && trimmed[i] != '\t' && trimmed[i] != '\r' {
			return false
		}
	}
	return true
}

func isIndependentBlockStart(line string) bool {
	if len(line) == 0 {
		return false
	}
	c := line[0]
	// Reject indentation, lists, blockquotes, setext underlines, tables, ref defs, HTML.
	if c == '#' {
		return true
	}
	return (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z')
}
