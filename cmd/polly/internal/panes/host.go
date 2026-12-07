package panes

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/alexschlessinger/pollytool/rex"
)

const (
	// WriteTimeout bounds a write to a pane whose terminal stopped reading,
	// so a stuck pane is dropped instead of freezing the main screen.
	WriteTimeout = 2 * time.Second
	HelloTimeout = 5 * time.Second
	OpenTimeout  = 10 * time.Second
	// ProbeTime is how long a command has to show that it is a terminal
	// program; editors do within a tenth of a second.
	ProbeTime  = 2 * time.Second
	ProbeEvery = 100 * time.Millisecond
	// AskTime is how long a host question stays up unanswered.
	AskTime = 5 * time.Minute
	// TabLabel is what a tab of polly's is called until its session has a
	// title to name it with.
	TabLabel = "polly"
)

// ConnectTimeout bounds how long a newly opened host terminal has for its
// proxy to connect before polly retires the block and falls back.
var ConnectTimeout = 3 * time.Second

// WriteBufferMax bounds how many unwritten bytes a satellite pane may queue
// before polly treats it as stalled and drops the connection asynchronously.
var WriteBufferMax = 256 << 10

// CloseFlushTimeout bounds how long Close waits for buffered restore bytes
// (such as tcell Fini output) to flush to a healthy pane before closing.
var CloseFlushTimeout = 200 * time.Millisecond

// ExecTimeout bounds how long an unclaimed Exec entry (which carries the
// owner's environment) remains redeemable before expiring.
var ExecTimeout = OpenTimeout + ConnectTimeout

// AskUnconfiguredBackoff controls how long askHost backs off when the host's
// ask action is not installed.
var AskUnconfiguredBackoff = 30 * time.Second

// ErrConnectTimeout is reported when a pane proxy does not connect before
// ConnectTimeout elapses.
var ErrConnectTimeout = errors.New("pane proxy did not connect in time")

// ErrAskLater is a host that cannot ask right now but may the next time: it
// is showing another question, or has not been set up to.
var ErrAskLater = errors.New("the host has no way to ask now")

// ErrAskUnconfigured marks the specific case where the host's ask action
// (e.g. Rex's polly_ask) is not installed; askHost backs off briefly so
// every command does not pay a redundant IPC round-trip before falling back.
var ErrAskUnconfigured = fmt.Errorf("host ask action not configured: %w", ErrAskLater)

// Place says where a host puts a new terminal.
type Place int

const (
	// PlaceTab is a tab of its own, in front: another session.
	PlaceTab Place = iota
	// PlaceIfTerminal is a split beside polly that takes the keys, but only
	// if the command takes over its terminal: an editor, which may equally
	// be a window of its own that wants no pane.
	PlaceIfTerminal
)

// Opener is the core terminal-host contract: open a terminal running argv,
// close it, bring a terminal to the front, and name the tab polly is in.
// Optional capabilities—floating/docked windows (WindowHost), tiled agent
// walls (WallHost), and host command-palette prompts (PromptHost)—are
// discovered by interface assertion on the host.
//
// A terminal that is meant to be in front (a tab, the wall, one focused) and
// that the host has but would not show is reported with a *BehindError: the
// call did what it could, and the user has to be told where to look.
type Opener interface {
	// Words is what the host and its tabs are called, for the notices that
	// say what it could not do.
	Words() Words
	// Open runs argv at place and reports the terminal's id, empty when the
	// command came and went, or kept running without wanting a terminal.
	Open(ctx context.Context, argv []string, place Place, label string) (id string, err error)
	Close(ctx context.Context, id string) error
	// Focus brings a terminal to the front with the keys, whichever polly
	// opened it.
	Focus(ctx context.Context, id string) error
	// Title names the tab polly is in, unless someone else named it: the
	// name it has must be the host's own, polly's placeholder, or was. An
	// empty now gives the tab back the host's name.
	Title(ctx context.Context, was, now string) error
}

// DockState reports where a host currently holds a panel terminal: absent or
// unreadable (DockUnknown), floating over the tab (DockFloating), or docked
// into the tab's layout (DockDocked).
type DockState int

const (
	DockUnknown DockState = iota
	DockFloating
	DockDocked
)

// WindowHost is implemented by hosts that can float and dock panel terminals
// alongside polly's own pane.
type WindowHost interface {
	// Float runs argv in a window that floats over polly's own pane without
	// taking keyboard focus. spot is its top left corner and its size, each as
	// a share of that pane's width and height.
	Float(ctx context.Context, argv []string, label string, spot [4]float64) (id string, err error)
	// Arrange moves floating windows to new spots over polly's pane, and
	// reports for each whether it was moved or left alone: one that is no
	// longer floating where polly put it, because the user moved, resized or
	// docked it, stays where it is.
	Arrange(ctx context.Context, moves []Move) ([]bool, error)
	// Dock runs argv in a pane of the tab's own, without the keys: under the
	// terminal named, or with none beside polly, taking share of its width.
	Dock(ctx context.Context, argv []string, label, under string, share float64) (id string, err error)
	// Docked reports whether each terminal is docked, floating, or absent
	// (DockUnknown) so a closed pane is not mistaken for one the user floated.
	Docked(ctx context.Context, ids []string) ([]DockState, error)
}

// Fronter is a Host whose Focus on polly's own terminal moves the keys there
// and leaves the tab on screen alone, which is right when polly's tab is the
// one showing. Front is for a caller that knows the user is looking at
// another of polly's tabs, such as the wall: it brings polly's tab forward
// too.
type Fronter interface {
	Front(ctx context.Context) error
}

// WallHost is implemented by hosts that can tile multiple agent panes in a
// dedicated tab and split existing panes as new agents start.
type WallHost interface {
	// Tile opens a tab in front holding a terminal per argv, in a grid, and
	// reports their ids in the same order.
	Tile(ctx context.Context, label string, argvs [][]string) (ids []string, err error)
	// Grow splits the terminal beside for one more: under it when stacked,
	// to its right otherwise.
	Grow(ctx context.Context, beside string, stacked bool, argv []string) (id string, err error)
}

// PromptHost is implemented by hosts that can present a pick list or input
// prompt in their own UI (such as Rex's command palette).
type PromptHost interface {
	// Ask puts a question to the user in the host's own list and reports the
	// answer, which is not given when they closed the question or ctx ended.
	// An error means the host could not ask: ErrAskLater when that is nothing
	// to tell the user about.
	Ask(ctx context.Context, q Question) (Answer, error)
}

// Words names a host and what it calls a tab: Rex has tabs, and tmux has
// windows.
type Words struct {
	Name, Tab string
}

// Move takes the floating window ID to another spot over polly's pane.
type Move struct {
	ID string
	To [4]float64
}

// Question is something the host asks the user for polly: which of Choices,
// or with Text set a line to type, starting from Value.
type Question struct {
	Title, Hint string
	Choices     []Choice
	// Typed lets what the user types answer in place of a choice.
	Typed bool
	Text  bool
	// Value is the line the user starts from, and Confirm what submitting it
	// is called.
	Value, Confirm string
	// Wait is how long the question stays up unanswered: AskTime unless set.
	Wait time.Duration
}

// Answer is the choice's ID, or the text typed. It is not given when the
// user closed the question or let it lapse.
type Answer struct {
	Given    bool
	ID, Text string
}

// Choice is one row of a list the host shows: Detail is short and sits at
// the row's far end, and Icon is one of the Icon* names.
type Choice struct {
	ID, Title, Subtitle, Detail, Icon string
}

// The icons a row can carry. The names are Rex's; a host draws the ones it
// has.
const (
	IconLive    = "terminal" // running now
	IconPast    = "clock"    // saved, and not open anywhere
	IconCommand = "code"
	IconSkill   = "star"
	IconPage    = "document"
	IconSetup   = "gear"
)

// BehindError is a terminal the host opened or focused but would not bring
// to the front. Its text is the host's reason, for the user to act on.
type BehindError struct {
	Reason string
	Cause  error
}

func (e *BehindError) Error() string {
	if e.Reason != "" {
		return e.Reason
	}
	return e.Cause.Error()
}

func (e *BehindError) Unwrap() error { return e.Cause }

// IsBehind reports whether err is only that: the terminal is there.
func IsBehind(err error) bool {
	var behind *BehindError
	return errors.As(err, &behind)
}

// IsGone reports whether err means the target pane or block no longer exists
// on the host (for example, Rex 404 or tmux/Zellij missing pane errors).
func IsGone(err error) bool {
	if err == nil || IsBehind(err) {
		return false
	}
	var api *rex.APIError
	if errors.As(err, &api) {
		if api.Status == 404 {
			return true
		}
		switch api.Code {
		case "session_not_found", "block_not_found", "not_found":
			return true
		}
	}
	msg := strings.ToLower(err.Error())
	for _, sub := range []string{
		"no open block",
		"can't find pane",
		"can't find window",
		"zellij lists no pane",
		"pane not found",
	} {
		if strings.Contains(msg, sub) {
			return true
		}
	}
	return false
}

// NearSpot reports whether two spots are the same place, as near as a host
// that rounds to cells keeps them.
func NearSpot(a, b [4]float64) bool {
	for n := range a {
		if d := a[n] - b[n]; d > 0.004 || d < -0.004 {
			return false
		}
	}
	return true
}

// Over is a spot over the pane at rect, in the tab's terms.
func Over(rect rex.Rect, spot [4]float64) rex.Rect {
	return rex.Rect{rect[0] + spot[0]*rect[2], rect[1] + spot[1]*rect[3], spot[2] * rect[2], spot[3] * rect[3]}
}

// Probe detects the innermost terminal multiplexer host around polly: tmux
// or Zellij, whose pane polly's terminal is even when they run inside Rex
// themselves, or else Rex.
func Probe(ctx context.Context, tmuxPane, tmuxServer, zellijPane, zellijSession, rexAnchor string) (opener Opener, block string, floatless bool) {
	if tmuxPane != "" && tmuxServer != "" {
		if host := NewTmux(tmuxPane, tmuxServer); host.Mine(ctx) {
			return host, host.Block(), !host.Floats(ctx)
		}
	}
	if zellijPane != "" && zellijSession != "" {
		host := NewZellij(zellijPane, zellijSession)
		// Everything asked of Zellij starts from its list of panes; if Zellij
		// is unreachable (stale env) or too old to list panes, fall through to
		// an outer host such as Rex, or polly's own screen if none.
		if _, _, err := host.Home(ctx); err == nil {
			return host, host.Block(), false
		}
	}
	if rexAnchor != "" {
		return NewRex(rexAnchor), rexAnchor, false
	}
	return nil, "", false
}

// HostScope identifies the multiplexer server/session a block ID belongs to
// so cross-host peer probes do not try to focus or activate an unreachable
// polly.
func HostScope(block string) string {
	switch {
	case block == "":
		return ""
	case strings.HasPrefix(block, TmuxBlockPrefix):
		named := strings.TrimPrefix(block, TmuxBlockPrefix)
		socket, _, _ := cutLast(named, ":")
		return TmuxBlockPrefix + socket
	case strings.HasPrefix(block, ZellijBlockPrefix):
		named := strings.TrimPrefix(block, ZellijBlockPrefix)
		session, _, _ := cutLast(named, ":")
		return ZellijBlockPrefix + session
	default:
		return "rex"
	}
}

// SweepStaleSockets dials pane-*.sock files under root (skipping ownSocket)
// and unlinks any dead ones.
func SweepStaleSockets(ctx context.Context, root, ownSocket string) {
	stale, _ := filepath.Glob(filepath.Join(root, "pane-*.sock"))
	dialer := net.Dialer{Timeout: time.Second}
	for _, path := range stale {
		if path == ownSocket || ctx.Err() != nil {
			continue
		}
		conn, err := dialer.DialContext(ctx, "unix", path)
		if err != nil {
			if ctx.Err() == nil {
				_ = os.Remove(path)
			}
			continue
		}
		_ = conn.Close()
	}
}
