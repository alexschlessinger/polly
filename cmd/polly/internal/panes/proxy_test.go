package panes

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"slices"
	"testing"
)

func TestFrameRoundTripAndErrors(t *testing.T) {
	var buf bytes.Buffer
	if err := WriteFrame(&buf, FrameInput, []byte("hello")); err != nil {
		t.Fatalf("write input frame: %v", err)
	}
	if err := WriteFrame(&buf, FrameResize, nil); err != nil {
		t.Fatalf("write empty frame: %v", err)
	}

	kind, payload, err := ReadFrame(&buf)
	if err != nil || kind != FrameInput || string(payload) != "hello" {
		t.Fatalf("first frame = (%q, %q, %v), want (%q, %q, nil)", kind, payload, err, FrameInput, "hello")
	}
	kind, payload, err = ReadFrame(&buf)
	if err != nil || kind != FrameResize || len(payload) != 0 {
		t.Fatalf("empty frame = (%q, %q, %v), want (%q, empty, nil)", kind, payload, err, FrameResize)
	}
	if _, _, err := ReadFrame(&buf); !errors.Is(err, io.EOF) {
		t.Fatalf("EOF at boundary = %v, want io.EOF", err)
	}

	// Truncated header.
	if _, _, err := ReadFrame(bytes.NewReader([]byte{'i', 0, 0})); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("truncated header = %v, want io.ErrUnexpectedEOF", err)
	}

	// Truncated 0-byte payload when header announces n > 0 must not look like clean EOF.
	var head [5]byte
	head[0] = FrameInput
	binary.BigEndian.PutUint32(head[1:], 4)
	if _, _, err := ReadFrame(bytes.NewReader(head[:])); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("truncated 0-byte payload = %v, want io.ErrUnexpectedEOF", err)
	}

	// Truncated partial payload.
	partial := append(head[:], 'a', 'b')
	if _, _, err := ReadFrame(bytes.NewReader(partial)); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("truncated partial payload = %v, want io.ErrUnexpectedEOF", err)
	}

	// Oversized frame rejected on write and read.
	huge := make([]byte, FrameLimit+1)
	if err := WriteFrame(&buf, FrameInput, huge); err == nil {
		t.Fatal("WriteFrame accepted oversized payload")
	}
	binary.BigEndian.PutUint32(head[1:], FrameLimit+1)
	if _, _, err := ReadFrame(bytes.NewReader(head[:])); err == nil {
		t.Fatal("ReadFrame accepted oversized length")
	}
}

func TestSizeEncodeDecode(t *testing.T) {
	want := Size{Cols: 132, Rows: 43, PixelW: 1920, PixelH: 1080}
	got, ok := DecodeSize(want.Encode())
	if !ok || got != want {
		t.Fatalf("DecodeSize = (%+v, %v), want (%+v, true)", got, ok, want)
	}
	if _, ok := DecodeSize([]byte{1, 2, 3}); ok {
		t.Fatal("DecodeSize accepted truncated buffer")
	}
}

func TestExecEnvForwardsTerminalVars(t *testing.T) {
	owner := []string{
		"HOME=/owner",
		"POLLYTOOL_MODEL=openai/gpt-5",
		"TERM=xterm-256color",
		"COLORTERM=truecolor",
		"TERM_PROGRAM=old",
		"TMUX=/tmp/old,1,0",
		"TMUX_PANE=%0",
		"REX_BLOCK=owner-block",
		"ZELLIJ_PANE_ID=1",
		"KITTY_WINDOW_ID=1",
		"WEZTERM_PANE=1",
		"GHOSTTY_RESOURCES_DIR=/old",
		"ITERM_SESSION_ID=old",
		"TERM_SESSION_ID=old",
		"LC_TERMINAL=iTerm2",
		"LC_TERMINAL_VERSION=3.5",
	}
	pane := []string{
		"HOME=/pane",
		"TERM=xterm-ghostty",
		"TMUX=/tmp/new,2,0",
		"TMUX_PANE=%9",
		"REX_BLOCK=pane-block",
		"ZELLIJ_PANE_ID=7",
		"KITTY_WINDOW_ID=42",
		"WEZTERM_PANE=99",
		"GHOSTTY_RESOURCES_DIR=/pane/ghostty",
		"ITERM_SESSION_ID=pane-iterm",
		"TERM_SESSION_ID=pane-term",
		"LC_TERMINAL=WezTerm",
		"LC_TERMINAL_VERSION=2025",
	}
	got := ExecEnv(owner, pane)
	want := []string{
		"HOME=/owner",
		"POLLYTOOL_MODEL=openai/gpt-5",
		"TERM=xterm-ghostty",
		"TMUX=/tmp/new,2,0",
		"TMUX_PANE=%9",
		"REX_BLOCK=pane-block",
		"ZELLIJ_PANE_ID=7",
		"KITTY_WINDOW_ID=42",
		"WEZTERM_PANE=99",
		"GHOSTTY_RESOURCES_DIR=/pane/ghostty",
		"ITERM_SESSION_ID=pane-iterm",
		"TERM_SESSION_ID=pane-term",
		"LC_TERMINAL=WezTerm",
		"LC_TERMINAL_VERSION=2025",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("ExecEnv =\n%q\nwant\n%q", got, want)
	}
}
