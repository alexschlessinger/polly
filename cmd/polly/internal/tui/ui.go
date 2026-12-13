package tui

import (
	"context"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/appconfig"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/engine"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/host"
	"image"
	"os"
	"sync"
	"time"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/style"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/termfx"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/termimg"
	ui "github.com/metaspartan/gotui/v5"
)

type managedREPL struct {
	config *appconfig.Config

	// themeWatch is the theme reload watcher's memory (see repl_theme.go): the
	// theme name this session follows, the version of its file the watcher last
	// looked at, and its own ~1s throttle.
	themeWatch themeWatchState

	// state backs the session slash commands (/clear, /context, /tools,
	// /skills). Nil in unit tests that exercise only the editor/event layer;
	// command handlers guard against that.
	state *engine.ConversationState

	model *replModel

	// headless is a shot-script run: the screen is off-screen and this script
	// supplies the input (see repl_headless.go). Nil for an interactive run.
	headless *HeadlessRun

	// bench is a warp-speed simulated session run (see repl_bench.go).
	bench *benchRun

	transcriptW       *transcriptParagraph
	dividerW          *style.LiteralParagraph
	inputW            *style.LiteralParagraph
	statusW           *style.LiteralParagraph
	modalW            *modalParagraph
	dockW             *modalParagraph
	rootFlex          ui.Drawable
	rootGroup         *frameGroup
	agentsStatusCache struct {
		valid         bool
		epoch         uint64
		running       int
		approvals     int
		finished      int
		pausedDisplay string
		text          string
		styled        string
	}
	painter    framePainter
	lastCursor struct {
		known   bool
		visible bool
		x, y    int
	}
	wheelPaintTimer    *time.Timer
	wheelPaintC        <-chan time.Time
	chrome             chromeGeometry
	border             inspectorBorder
	modalScrollbar     scrollbar
	panelScrollbar     scrollbar
	scrollDrag         scrollDragState
	chromeHoverChanged bool
	// shotPath is where a /screenshot parked for the next painted frame goes;
	// empty when none is parked (see repl_screenshot.go).
	shotPath string

	quit    chan struct{}
	suspend chan struct{}
	pending chan pendingTurn
	// tabEvents wakes the loop when a tab's turn settles, its lease ends, or
	// a cancel grace expires; the loop then scans every tab (settleTabs).
	tabEvents chan struct{}

	// Leaving. quitting is set once every turn has been told to stop;
	// quitDeadline then bounds how long the loop waits for them to settle
	// before returning anyway. quitWarned records the idle Ctrl-C that
	// reported turns running in other tabs, so the next one quits.
	quitting            bool
	quitDeadline        <-chan time.Time
	quitTimedOut        bool
	quitWarned          bool
	turnWG              sync.WaitGroup
	turnShutdownTimeout time.Duration

	// suspendProcess stops polly's foreground process group after tcell has
	// restored the terminal. The shell resumes the group with SIGCONT on `fg`.
	// It is replaceable in tests so event handling never stops the test process.
	suspendProcess func() error

	// openImage launches the OS viewer for a clicked transcript thumbnail,
	// openURL the browser for a sign-in page, and captureClipboard reads an
	// image from the clipboard; all swappable in tests.
	openImage        func(path string) error
	openURL          func(url string) error
	captureClipboard func(ctx context.Context, dir string) (string, error)

	// uiTasks carries deferred UI mutations (e.g. a finished clipboard read)
	// onto the event loop, which repaints after running each one. Tasks take
	// the model lock themselves.
	uiTasks          chan func()
	work             *replWork
	childViews       childViewCache
	childViewRequest *childViewNavigation
	// replacingTab is the last workspace a /close is replacing; finishOpen
	// closes it once the fresh session holds the screen.
	replacingTab   *replTab
	inspectorRatio float64
	// surface is where the inspected view paints and takes its clicks.
	// viewDetached says something other than the main screen's frame shows
	// it (see framed in repl_chrome.go).
	viewDetached bool
	surface      viewSurface
	// scoped is the wall pane whose view is the inspected one right now, nil
	// for the visible workspace's (see within).
	scoped             *satellitePane
	wallRequested      bool
	inspectorDragging  bool
	mousePosition      image.Point
	mousePositionKnown bool
	// hover is the target under the pointer as of the last paint, and
	// hoverCells the screen cells its underline occupies; see repl_hover.go.
	hover            hoverTarget
	hoverCells       []image.Point
	workspaceActions []func()

	// fx drives window-level terminal effects (title, taskbar progress,
	// desktop notifications); nil outside a managed-screen Run (unit tests).
	fx          *termfx.ScreenFX
	affordanceW *affordanceLayer
	// images owns native Kitty/Sixel placements. Nil means captions/paths only.
	images *termimg.Manager

	// histFile is the append handle for persistent input history; nil when
	// history couldn't be opened (best-effort — never fatal).
	histFile *os.File

	// runTurn executes interactive tab turns. Swarm members run independently.
	runTurn turnRunner
	// spawnRequests are the /spawn commands recorded by handlers for the
	// event loop to apply.
	spawnRequests []spawnRequest
	// sessionsPicker is the most recently opened sessions picker; it is live
	// while its modal is the visible model's.
	sessionsPicker *sessionsPicker

	// runCtx is the Run loop's context, kept for work that event handlers
	// start (opening sessions). Background outside Run.
	runCtx context.Context

	// Tabs (see repl_tabs.go). Every open session is a tab with its own
	// screen model and turn; r.model and r.state mirror the visible one.
	// showTabRequest (-1 when none) and closeTabRequest are recorded by
	// handlers and applied by the event loop.
	tabs            []*replTab
	showTabRequest  int
	closeTabRequest bool

	// Opening sessions (/resume, /new). opener builds the runtime; nil in
	// unit tests, where a selection only records itself. opening names the
	// session being opened until it lands or fails; while set, the composer
	// holds new turns. openDone hands the opened runtime to the event loop.
	opener     *engine.SessionOpener
	opening    string
	openCancel context.CancelFunc
	openDone   chan OpenResult

	// panes hosts the view shown in a Rex pane (see repl_panes.go).
	panes paneHost
	// keyAt is when a key was last pressed in polly's own terminal, and
	// paneInputAt when the user last interacted with one of polly's detached
	// panes (see repl_pane_approve.go).
	keyAt       time.Time
	paneInputAt time.Time
}

// sessionSettings returns the live session's settings, or nil when no
// session is attached (unit tests of the screen alone).
func (r *managedREPL) sessionSettings() *appconfig.Settings {
	if r.state == nil {
		return nil
	}
	return &r.state.Settings
}

// currentModel is the live session's model, or "" without a session.
func (r *managedREPL) currentModel() string {
	if settings := r.sessionSettings(); settings != nil {
		return settings.Model
	}
	return ""
}

func newManagedREPL(config *appconfig.Config, contextName string, toolCount, skillCount int) *managedREPL {
	m := newReplModel()
	if contextName == "" {
		contextName = "-"
	}
	m.status = newSessionStatus(&config.Launch, contextName, toolCount, skillCount)
	m.quiet = config.Quiet
	return &managedREPL{
		config: config,
		model:  m,
		// The screen starts on a tab with no session behind it; the first
		// session to land (addTab) takes its place.
		tabs:           []*replTab{{name: contextName, model: m, workspaceRoot: true}},
		quit:           make(chan struct{}, 1),
		suspend:        make(chan struct{}, 1),
		pending:        make(chan pendingTurn, 1),
		uiTasks:        make(chan func(), 8),
		work:           newREPLWork(),
		openDone:       make(chan OpenResult, 1),
		tabEvents:      make(chan struct{}, 1),
		showTabRequest: -1,
		runCtx:         context.Background(),
		openImage:      openImageInViewer,
		openURL:        host.OpenURL,
		suspendProcess: suspendCurrentProcessGroup,
		panes:          paneHost{events: make(chan paneEvent)},
	}
}

// supportsManagedREPL returns true when stdin/stdout are TTYs and gotui's
// tcell backend is likely to initialize cleanly.
func SupportsManagedREPL() bool {
	if os.Getenv("TERM") == "dumb" {
		return false
	}
	if !host.TerminalFD(int(os.Stdin.Fd())) || !host.TerminalFD(int(os.Stdout.Fd())) {
		return false
	}
	return true
}
