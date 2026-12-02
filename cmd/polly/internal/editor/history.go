package editor

import (
	"fmt"
	"strings"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/style"
)

// History is the composer's recall state: the accepted inputs, the ↑/↓ cursor
// with the draft it displaced, and the reverse-incremental search. Its zero
// value is ready for use.
type History struct {
	entries   []string
	recalling bool
	idx       int    // entry being recalled when recalling is true
	draft     string // composer text displaced by the first ↑

	searching bool
	query     string
	hasMatch  bool
	match     int // entry of the current search hit when hasMatch is true
}

func (h *History) Entries() []string           { return h.entries }
func (h *History) SetEntries(entries []string) { h.entries = entries }
func (h *History) Searching() bool             { return h.searching }
func (h *History) Query() string               { return h.query }

// Index returns the index of the entry currently recalled, or -1 while editing
// the live draft.
func (h *History) Index() int {
	if !h.recalling {
		return -1
	}
	return h.idx
}

// Match returns the entry index of the current reverse-i-search hit, or -1
// when nothing matches.
func (h *History) Match() int {
	if !h.hasMatch {
		return -1
	}
	return h.match
}

// Record appends one accepted input and returns recall to the live draft.
func (h *History) Record(input string) {
	h.recalling = false
	h.idx = 0
	h.draft = ""
	h.entries = append(h.entries, input)
}

// Rewrite replaces the newest entry equal to old, so a prompt whose display
// text changed after acceptance recalls in its final form.
func (h *History) Rewrite(old, text string) {
	for i := len(h.entries) - 1; i >= 0; i-- {
		if h.entries[i] == old {
			h.entries[i] = text
			return
		}
	}
}

func (h *History) Up(ed *Line) {
	if len(h.entries) == 0 {
		return
	}
	if !h.recalling {
		h.draft = ed.Text()
		h.recalling = true
		h.idx = len(h.entries) - 1
	} else if h.idx > 0 {
		h.idx--
	}
	ed.SetText(h.entries[h.idx])
}

func (h *History) Down(ed *Line) {
	if !h.recalling {
		return
	}
	if h.idx < len(h.entries)-1 {
		h.idx++
		ed.SetText(h.entries[h.idx])
	} else {
		h.recalling = false
		h.idx = 0
		ed.SetText(h.draft)
	}
}

// StartSearch enters reverse-incremental search with an empty query.
func (h *History) StartSearch() {
	h.searching = true
	h.query = ""
	h.hasMatch = false
	h.match = 0
}

func (h *History) EndSearch() {
	h.searching = false
	h.query = ""
	h.hasMatch = false
	h.match = 0
}

// searchFrom scans backward from index from, returning the newest entry
// containing query, or -1.
func (h *History) searchFrom(from int, query string) int {
	if query == "" || from >= len(h.entries) {
		return -1
	}
	for i := from; i >= 0; i-- {
		if strings.Contains(h.entries[i], query) {
			return i
		}
	}
	return -1
}

func (h *History) setMatch(idx int) {
	if idx < 0 {
		h.hasMatch = false
		h.match = 0
		return
	}
	h.hasMatch = true
	h.match = idx
}

// SearchType extends the query by one rune and re-matches from the newest entry.
func (h *History) SearchType(r rune) {
	h.query += string(r)
	h.setMatch(h.searchFrom(len(h.entries)-1, h.query))
}

// SearchBackspace shortens the query by one rune and re-matches.
func (h *History) SearchBackspace() {
	if h.query == "" {
		return
	}
	q := []rune(h.query)
	h.query = string(q[:len(q)-1])
	h.setMatch(h.searchFrom(len(h.entries)-1, h.query))
}

// SearchNext steps to the next older match (repeated Ctrl-R). Stays put when
// there's no earlier hit.
func (h *History) SearchNext() {
	start := len(h.entries) - 1
	if h.hasMatch {
		start = h.match - 1
	}
	if next := h.searchFrom(start, h.query); next >= 0 {
		h.setMatch(next)
	}
}

// AcceptSearch places the current match into the editor and leaves search
// mode. The text is not submitted; the user can edit it and press Enter.
func (h *History) AcceptSearch(ed *Line) {
	if h.hasMatch && h.match >= 0 && h.match < len(h.entries) {
		ed.SetText(h.entries[h.match])
	}
	h.EndSearch()
}

// SearchDisplay renders the reverse-i-search prompt and the current match.
func (h *History) SearchDisplay() string {
	matched := ""
	if h.hasMatch && h.match >= 0 && h.match < len(h.entries) {
		matched = h.entries[h.match]
	}
	prompt := fmt.Sprintf("(reverse-i-search)`%s`: ", h.query)
	return style.Styled(prompt, "accent", "bold") + style.Escape(matched)
}
