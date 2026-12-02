package editor

import (
	"slices"
	"unicode"
)

// Line is a rune buffer with a cursor and readline-style editing operations.
// It owns no terminal state and performs no rendering — the REPL feeds it
// discrete key events and reads back text/cursor for display. Its zero value
// is ready for use.
type Line struct {
	revision uint64
	buf      []rune
	cursor   int
	// goalCol is the rune column that vertical movement (Up/Down) tries to
	// keep as the cursor crosses lines of differing length; hasGoalCol false
	// means "unset — recompute from the cursor on the next vertical move".
	// Every horizontal move or edit resets it, so each fresh up/down run
	// starts from the column the cursor is on, while a run of consecutive
	// up/downs holds its column.
	hasGoalCol bool
	goalCol    int
}

func (e *Line) Text() string     { return string(e.buf) }
func (e *Line) Empty() bool      { return len(e.buf) == 0 }
func (e *Line) Len() int         { return len(e.buf) }
func (e *Line) Runes() []rune    { return e.buf }
func (e *Line) Cursor() int      { return e.cursor }
func (e *Line) Revision() uint64 { return e.revision }

func (e *Line) SetCursor(pos int) {
	e.cursor = max(0, min(pos, len(e.buf)))
	e.hasGoalCol = false
}

func (e *Line) SetText(s string) {
	e.revision++
	e.buf = []rune(s)
	e.cursor = len(e.buf)
	e.hasGoalCol = false
}

func (e *Line) Clear() {
	e.revision++
	e.buf = nil
	e.cursor = 0
	e.hasGoalCol = false
}

// Zero scrubs the underlying rune buffer in place before clearing it, for
// sensitive inputs such as API keys.
func (e *Line) Zero() {
	clear(e.buf)
	e.Clear()
}

func (e *Line) Insert(r rune) {
	e.revision++
	e.buf = slices.Insert(e.buf, e.cursor, r)
	e.cursor++
	e.hasGoalCol = false
}

func (e *Line) Backspace() {
	e.revision++
	if e.cursor > 0 {
		e.buf = slices.Delete(e.buf, e.cursor-1, e.cursor)
		e.cursor--
	}
	e.hasGoalCol = false
}

func (e *Line) DeleteForward() {
	e.revision++
	if e.cursor < len(e.buf) {
		e.buf = slices.Delete(e.buf, e.cursor, e.cursor+1)
	}
	e.hasGoalCol = false
}

func (e *Line) Left() {
	if e.cursor > 0 {
		e.cursor--
	}
	e.hasGoalCol = false
}

func (e *Line) Right() {
	if e.cursor < len(e.buf) {
		e.cursor++
	}
	e.hasGoalCol = false
}

func (e *Line) Home() { e.cursor = e.LineStartAt(e.cursor); e.hasGoalCol = false }
func (e *Line) End()  { e.cursor = e.LineEndAt(e.cursor); e.hasGoalCol = false }

func (e *Line) KillToStart() {
	e.revision++
	e.buf = append([]rune(nil), e.buf[e.cursor:]...)
	e.cursor = 0
	e.hasGoalCol = false
}

func (e *Line) KillToEnd() {
	e.revision++
	e.buf = append([]rune(nil), e.buf[:e.cursor]...)
	e.hasGoalCol = false
}

// prevWordStart is the index where the word before the cursor begins: skip any
// whitespace to the left, then skip the run of non-whitespace.
func (e *Line) prevWordStart() int {
	i := e.cursor
	for i > 0 && unicode.IsSpace(e.buf[i-1]) {
		i--
	}
	for i > 0 && !unicode.IsSpace(e.buf[i-1]) {
		i--
	}
	return i
}

// nextWordEnd is the index just past the word after the cursor: skip any
// whitespace to the right, then skip the run of non-whitespace.
func (e *Line) nextWordEnd() int {
	i, n := e.cursor, len(e.buf)
	for i < n && unicode.IsSpace(e.buf[i]) {
		i++
	}
	for i < n && !unicode.IsSpace(e.buf[i]) {
		i++
	}
	return i
}

func (e *Line) WordLeft()  { e.cursor = e.prevWordStart(); e.hasGoalCol = false }
func (e *Line) WordRight() { e.cursor = e.nextWordEnd(); e.hasGoalCol = false }

func (e *Line) DeleteWordBackward() {
	e.revision++
	e.hasGoalCol = false
	start := e.prevWordStart()
	e.buf = slices.Delete(e.buf, start, e.cursor)
	e.cursor = start
}

func (e *Line) DeleteWordForward() {
	e.revision++
	e.hasGoalCol = false
	e.buf = slices.Delete(e.buf, e.cursor, e.nextWordEnd())
}

// LineStartAt returns the index of the first rune on the logical line that
// contains position pos (0, or one past the preceding '\n').
func (e *Line) LineStartAt(pos int) int {
	i := pos
	for i > 0 && e.buf[i-1] != '\n' {
		i--
	}
	return i
}

// LineEndAt returns the index just past the last rune on the logical line that
// contains pos (the index of the next '\n', or len(buf)).
func (e *Line) LineEndAt(pos int) int {
	i := pos
	for i < len(e.buf) && e.buf[i] != '\n' {
		i++
	}
	return i
}

// Up moves the cursor to the same column on the previous logical line, holding
// the goal column across shorter lines. It returns false when the cursor is
// already on the first line, so the caller can fall through to history recall.
func (e *Line) Up() bool {
	start := e.LineStartAt(e.cursor)
	if start == 0 {
		return false // already on the first line
	}
	if !e.hasGoalCol {
		e.goalCol = e.cursor - start
		e.hasGoalCol = true
	}
	prevStart := e.LineStartAt(start - 1)
	prevLen := (start - 1) - prevStart // runes before the '\n' that ends it
	col := min(e.goalCol, prevLen)
	e.cursor = prevStart + col
	return true
}

// Down mirrors Up onto the next logical line. It returns false when the cursor
// is already on the last line.
func (e *Line) Down() bool {
	end := e.LineEndAt(e.cursor)
	if end >= len(e.buf) {
		return false // already on the last line
	}
	if !e.hasGoalCol {
		e.goalCol = e.cursor - e.LineStartAt(e.cursor)
		e.hasGoalCol = true
	}
	nextStart := end + 1
	nextLen := e.LineEndAt(nextStart) - nextStart
	col := min(e.goalCol, nextLen)
	e.cursor = nextStart + col
	return true
}

func (e *Line) Replace(start, end int, text string) {
	runes := []rune(text)
	e.buf = slices.Replace(e.buf, start, end, runes...)
	e.cursor = start + len(runes)
	e.hasGoalCol = false
	e.revision++
}
