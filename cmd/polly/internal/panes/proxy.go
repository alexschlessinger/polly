package panes

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
)

// A pane is another terminal that a running polly put there. The polly that
// owns the session listens on a Unix socket; `polly pane` runs in the other
// terminal, says hello, and is told what the pane is for.
//
// A relayed pane is one the owner paints: its keys and size go to the owner
// in frames, and the owner's screen output comes back as raw bytes. All state
// stays in the owner, so the pane shows live turns and needs no session lease
// of its own.
//
// A pane that runs a command becomes that command, with the owner's
// environment and directory handed over the socket rather than on a command
// line or through a shell's startup files: another polly on another session,
// or the user's editor.

// Frames the proxy sends: one kind byte, a big-endian uint32 length, then the
// payload.
const (
	// FrameHello opens the connection: the terminal size, then the pane's
	// token and the proxy's TERM separated by a NUL.
	FrameHello byte = 'h'
	// FrameInput carries bytes read from the terminal.
	FrameInput byte = 'i'
	// FrameResize carries the terminal's new size.
	FrameResize byte = 'r'
	// FrameWho is not a pane's but another polly's, sent in place of hello:
	// it asks whether a session is open here without mutating state.
	FrameWho byte = 'w'
	// FrameActivate asks a polly that holds a session to show that session's
	// workspace, sent only after host compatibility is confirmed.
	FrameActivate byte = 'a'

	FrameLimit = 64 << 10
	// ExecLimit bounds the JSON command payload the owner sends to a pane
	// proxy becoming another command.
	ExecLimit = 1 << 20
)

// The owner's answer to hello starts with what the pane is for.
const (
	// ModeRelay: the owner paints this terminal, and its screen follows.
	ModeRelay byte = 'r'
	// ModeExec: an Exec follows as JSON, and then the owner hangs up.
	ModeExec byte = 'x'
)

// SignalError reports that the pane proxy exited because it received Signal.
type SignalError struct {
	Signal os.Signal
}

func (e *SignalError) Error() string {
	return "received signal " + e.Signal.String()
}

// Exec is a command for a pane to become. Argv[0] is an absolute path.
type Exec struct {
	Argv []string `json:"argv"`
	Env  []string `json:"env"`
	Dir  string   `json:"dir"`
}

// ExecEnv is the environment a pane's command runs with: the owner's, except
// for what describes the terminal, which is the pane's own. The owner sits
// in a different terminal, and its REX_BLOCK, TMUX_PANE or ZELLIJ_PANE_ID
// names the wrong pane.
func ExecEnv(owner, pane []string) []string {
	terminal := func(entry string) bool {
		key, _, _ := strings.Cut(entry, "=")
		switch key {
		case "TERM", "COLORTERM", "TERM_PROGRAM", "TERM_PROGRAM_VERSION",
			"TMUX", "TMUX_PANE",
			"GHOSTTY_RESOURCES_DIR", "ITERM_SESSION_ID", "TERM_SESSION_ID":
			return true
		}
		return strings.HasPrefix(key, "REX_") ||
			strings.HasPrefix(key, "ZELLIJ") ||
			strings.HasPrefix(key, "KITTY_") ||
			strings.HasPrefix(key, "WEZTERM_") ||
			strings.HasPrefix(key, "LC_TERMINAL")
	}
	env := make([]string, 0, len(owner))
	for _, entry := range owner {
		if !terminal(entry) {
			env = append(env, entry)
		}
	}
	for _, entry := range pane {
		if terminal(entry) {
			env = append(env, entry)
		}
	}
	return env
}

// Size is a terminal's size in cells and in pixels (zero when unknown).
type Size struct {
	Cols, Rows, PixelW, PixelH uint16
}

// SizeBytes is the encoded byte width of Size.
const SizeBytes = 8

// Encode serializes s into SizeBytes big-endian bytes.
func (s Size) Encode() []byte {
	b := make([]byte, SizeBytes)
	binary.BigEndian.PutUint16(b[0:], s.Cols)
	binary.BigEndian.PutUint16(b[2:], s.Rows)
	binary.BigEndian.PutUint16(b[4:], s.PixelW)
	binary.BigEndian.PutUint16(b[6:], s.PixelH)
	return b
}

// DecodeSize parses a Size from the first SizeBytes bytes of b.
func DecodeSize(b []byte) (Size, bool) {
	if len(b) < SizeBytes {
		return Size{}, false
	}
	return Size{
		Cols:   binary.BigEndian.Uint16(b[0:]),
		Rows:   binary.BigEndian.Uint16(b[2:]),
		PixelW: binary.BigEndian.Uint16(b[4:]),
		PixelH: binary.BigEndian.Uint16(b[6:]),
	}, true
}

// WriteFrame sends one frame in a single Write so the header and payload go
// out together under the caller's lock.
func WriteFrame(w io.Writer, kind byte, payload []byte) error {
	if len(payload) > FrameLimit {
		return fmt.Errorf("pane frame of %d bytes exceeds %d", len(payload), FrameLimit)
	}
	frame := make([]byte, 5+len(payload))
	frame[0] = kind
	binary.BigEndian.PutUint32(frame[1:], uint32(len(payload)))
	copy(frame[5:], payload)
	_, err := w.Write(frame)
	return err
}

// ReadFrame reads one length-prefixed frame from r.
func ReadFrame(r io.Reader) (kind byte, payload []byte, err error) {
	var head [5]byte
	if _, err := io.ReadFull(r, head[:]); err != nil {
		return 0, nil, err
	}
	n := binary.BigEndian.Uint32(head[1:])
	if n > FrameLimit {
		return 0, nil, fmt.Errorf("pane frame of %d bytes exceeds %d", n, FrameLimit)
	}
	payload = make([]byte, n)
	if n > 0 {
		if _, err := io.ReadFull(r, payload); err != nil {
			if errors.Is(err, io.EOF) {
				return 0, nil, io.ErrUnexpectedEOF
			}
			return 0, nil, err
		}
	}
	return head[0], payload, nil
}
