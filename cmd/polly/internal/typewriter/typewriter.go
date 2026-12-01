package typewriter

import (
	"strings"
	"time"
	"unicode/utf8"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/style"
	ui "github.com/metaspartan/gotui/v5"
	"github.com/rivo/uniseg"
)

const (
	Rate  = 90 // graphemes per second; larger bursts catch up faster
	Delay = 120 * time.Millisecond
)

type arrival struct {
	end int
	at  time.Time
}

// Stream paces only the visible prefix. Arrivals retain a deadline so a fast
// provider cannot build up an animation backlog. The raw response, tool
// execution, and turn completion never wait for this presentation state.
type Stream struct {
	shown    int
	arrivals []arrival
	frameAt  time.Time
	credit   float64
}

func (s *Stream) Snap(end int) {
	*s = Stream{shown: end}
}

func (s *Stream) Append(end int, now time.Time) {
	if len(s.arrivals) == 0 {
		// Idle time must not turn into a bank of characters to reveal at once.
		s.frameAt, s.credit = now, 0
	}
	s.arrivals = append(s.arrivals, arrival{end: end, at: now})
}

func (s *Stream) Pending() bool {
	return len(s.arrivals) > 0
}

func (s *Stream) VisibleLen(raw string, now time.Time) int {
	if s.shown >= len(raw) || len(s.arrivals) == 0 {
		s.Snap(len(raw))
		return s.shown
	}
	// Work on the small pending tail, never rescan the already revealed text.
	// Grapheme boundaries keep accented letters and multi-codepoint emoji
	// together instead of briefly painting half a character.
	tail := raw[s.shown:]
	count := uniseg.GraphemeClusterCount(tail)
	rate := max(float64(Rate), float64(count)/Delay.Seconds())
	s.credit += max(0, now.Sub(s.frameAt).Seconds()) * rate
	s.frameAt = now
	steps := int(s.credit)
	s.credit -= float64(steps)
	if s.shown == 0 {
		steps = max(1, steps)
	}
	due := s.shown
	for _, a := range s.arrivals {
		if now.Sub(a.at) < Delay {
			break
		}
		due = a.end
	}
	base := s.shown
	g := uniseg.NewGraphemes(tail)
	for (steps > 0 || s.shown < due) && g.Next() {
		_, end := g.Positions()
		s.shown = base + end
		steps--
	}
	for len(s.arrivals) > 0 && s.arrivals[0].end <= s.shown {
		s.arrivals = s.arrivals[1:]
	}
	if len(s.arrivals) == 0 {
		s.Snap(s.shown)
	}
	return s.shown
}

// Assistant reveals formatted cells, not raw Markdown delimiters. Its optional
// cell prefix is a transcript projection; entry.text continues to hold the
// complete formatted output and images keep their real markers.
type Assistant struct {
	Stream
	receivedAt time.Time
	instant    bool
	// epoch is the style epoch cells were parsed under. They hold resolved
	// colors and are re-parsed only when the source string changes, so without
	// this a theme change mid-stream would leave the visible prefix in the
	// previous theme until the next chunk arrived.
	epoch  uint64
	source string
	text   string
	cells  []ui.Cell
	count  int
}

// SnapNext forces the next Update to reveal all pending text immediately.
func (s *Assistant) SnapNext() {
	s.instant = true
}

func (s *Assistant) ReceivedAt() time.Time {
	return s.receivedAt
}

func (s *Assistant) CellCount() int {
	return len(s.cells)
}

func (s *Assistant) Received(now time.Time, animate bool) {
	if s.receivedAt.IsZero() {
		s.receivedAt = now
	}
	if !animate {
		s.instant = true
	}
}

func (s *Assistant) Update(source string, now time.Time, animate bool) bool {
	if !animate {
		changed := s.Prefix() != nil
		*s = Assistant{instant: true}
		return changed
	}
	previous := s.count
	// A theme change re-parses the same source: the cells hold resolved
	// colors, and the source string alone cannot tell us they are stale.
	if epoch := style.Epoch(); source != s.source || s.epoch != epoch {
		s.epoch = epoch
		s.cells = style.ParseCells(strings.TrimRight(source, "\r\n"), ui.StyleClear)
		text := ui.CellsToString(s.cells)
		// Late link definitions or completed tables can rewrite earlier text.
		// Show those corrections immediately instead of replaying the block.
		if !strings.HasPrefix(text, s.text) {
			s.instant = true
		}
		if len(text) != len(s.text) {
			at := s.receivedAt
			if at.IsZero() {
				at = now
			}
			s.Append(len(text), at)
		}
		s.source, s.text = source, text
	}
	s.receivedAt = time.Time{}
	if s.instant {
		s.Snap(len(s.text))
		s.instant = false
	}
	n := s.VisibleLen(s.text, now)
	s.count = len(s.cells)
	if n < len(s.text) {
		s.count = utf8.RuneCountInString(s.text[:n])
	}
	return previous != s.count
}

func (s *Assistant) Prefix() []ui.Cell {
	if s.count >= len(s.cells) {
		return nil
	}
	return s.cells[:s.count]
}
