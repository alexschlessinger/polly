package editor

import "testing"

func TestLineEditingAndGoalColumn(t *testing.T) {
	var ed Line
	ed.SetText("abcdef\nxy\n123456")
	ed.SetCursor(len([]rune("abcdef\nxy\n1234"))) // col 4 on line 3
	if !ed.Up() {
		t.Fatal("Up from line 3 returned false")
	}
	if ed.Cursor() != len([]rune("abcdef\nxy")) {
		t.Fatalf("cursor after first Up = %d, want end of short middle line", ed.Cursor())
	}
	if !ed.Up() {
		t.Fatal("Up from line 2 returned false")
	}
	if ed.Cursor() != 4 {
		t.Fatalf("cursor after second Up = %d, want preserved goalCol 4", ed.Cursor())
	}
	if ed.Up() {
		t.Fatal("Up on first line returned true")
	}
	ed.DeleteWordForward()
	if ed.Text() != "abcd\nxy\n123456" {
		t.Fatalf("after DeleteWordForward = %q", ed.Text())
	}
	ed.Zero()
	if !ed.Empty() || ed.Cursor() != 0 {
		t.Fatalf("after Zero: text=%q cursor=%d", ed.Text(), ed.Cursor())
	}
}

func TestHistoryRecallAndReverseSearch(t *testing.T) {
	var h History
	var ed Line
	h.Record("git status")
	h.Record("go test")
	h.Record("git commit")
	ed.SetText("draft")

	h.Up(&ed)
	if ed.Text() != "git commit" || h.Index() != 2 {
		t.Fatalf("Up = %q (idx=%d)", ed.Text(), h.Index())
	}
	h.Down(&ed)
	if ed.Text() != "draft" || h.Index() != -1 {
		t.Fatalf("Down to draft = %q (idx=%d)", ed.Text(), h.Index())
	}

	h.StartSearch()
	for _, r := range "git" {
		h.SearchType(r)
	}
	if h.Match() != 2 {
		t.Fatalf("first match = %d, want 2", h.Match())
	}
	h.SearchNext()
	if h.Match() != 0 {
		t.Fatalf("second match = %d, want 0", h.Match())
	}
	h.AcceptSearch(&ed)
	if h.Searching() || ed.Text() != "git status" {
		t.Fatalf("after AcceptSearch: searching=%v text=%q", h.Searching(), ed.Text())
	}
}
