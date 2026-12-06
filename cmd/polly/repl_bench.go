package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/appconfig"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/host"
	"io"
	"math/rand/v2"
	"os"
	"runtime"
	"runtime/pprof"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/style"
	"github.com/alexschlessinger/pollytool/llm/bench"
	"github.com/alexschlessinger/pollytool/sessions"
	"github.com/gdamore/tcell/v3"
	rw "github.com/mattn/go-runewidth"
	ui "github.com/metaspartan/gotui/v5"
	"github.com/urfave/cli/v3"
)

const (
	benchMinSpeed        = 1
	benchMaxSpeed        = 64
	benchMaxFPS          = 1000
	benchDefaultTurns    = 25
	benchReservoirCap    = 8192
	benchRollingCap      = 64
	benchWarmupFrames    = 16
	benchEarlyLateWindow = 64
)

var benchModelSeq atomic.Int64

type benchOptions struct {
	Duration      time.Duration
	Turns         int
	Frames        int
	Speed         int
	FPS           int
	Expanded      bool
	NoAutopilot   bool
	Headless      bool
	Size          string
	Width         int
	Height        int
	Seed          int64
	JSON          bool
	Theme         string
	CPUProfile    string
	MemProfile    string
	Out           string
	contextTokens int // test-only override for compaction testing
}

func benchCommand() *cli.Command {
	tracker := appconfig.NewFlagTracker()
	flags := append([]cli.Flag{
		&cli.DurationFlag{
			Name:    "duration",
			Aliases: []string{"d"},
			Usage:   "Stop after this duration (0 = run until quit)",
		},
		&cli.IntFlag{
			Name:    "turns",
			Aliases: []string{"n"},
			Usage:   "Stop after N simulated turns (0 = unlimited; defaults to 25 with --headless if no duration/frames given)",
		},
		&cli.IntFlag{
			Name:  "frames",
			Usage: "Stop after N rendered frames (0 = unlimited)",
		},
		&cli.IntFlag{
			Name:    "speed",
			Aliases: []string{"s"},
			Value:   1,
			Usage:   "Simulation pacing multiplier (1-64)",
		},
		&cli.IntFlag{
			Name:  "fps",
			Value: 0,
			Usage: "Target frame rate cap in frames per second (0 = uncapped warp speed, max 1000)",
		},
		&cli.BoolFlag{
			Name:  "expanded",
			Usage: "Start with activity disclosures expanded",
		},
		&cli.BoolFlag{
			Name:  "no-autopilot",
			Usage: "Disable simulated UI choreography (modals, inspector, scrollback, expansions) and only submit prompts",
		},
		&cli.BoolFlag{
			Name:  "headless",
			Usage: "Render off-screen through tcell's terminfo encoder into a byte-counting null TTY",
		},
		&cli.StringFlag{
			Name:  "size",
			Value: "120x40",
			Usage: "Virtual terminal dimensions WxH for --headless",
		},
		&cli.Int64Flag{
			Name:  "seed",
			Value: 1,
			Usage: "RNG seed for the deterministic simulated session",
		},
		&cli.BoolFlag{
			Name:  "json",
			Usage: "Print the final benchmark summary as JSON",
		},
		&cli.StringFlag{
			Name:  "cpuprofile",
			Usage: "Write CPU profile to file",
		},
		&cli.StringFlag{
			Name:  "memprofile",
			Usage: "Write heap memory profile to file",
		},
		&cli.StringFlag{
			Name:    "out",
			Aliases: []string{"o"},
			Usage:   "Also write the final benchmark summary to a file",
		},
		&cli.IntFlag{
			Name:  "context-tokens",
			Value: 0,
			Usage: "Override simulated model context window in tokens (0 = default 48000; e.g. 1000000 for 1M-context testing)",
		},
	}, appconfig.ThemeConfigFlags(tracker)...)

	return &cli.Command{
		Name:   "bench",
		Usage:  "Spam a simulated Polly session through the full TUI and agent stack at warp speed",
		Flags:  flags,
		Action: runBenchCLI,
	}
}

func parseBenchOptions(cmd *cli.Command) (benchOptions, error) {
	opts := benchOptions{
		Duration:      cmd.Duration("duration"),
		Turns:         int(cmd.Int("turns")),
		Frames:        int(cmd.Int("frames")),
		Speed:         int(cmd.Int("speed")),
		FPS:           int(cmd.Int("fps")),
		Expanded:      cmd.Bool("expanded"),
		NoAutopilot:   cmd.Bool("no-autopilot"),
		Headless:      cmd.Bool("headless"),
		Size:          cmd.String("size"),
		Seed:          cmd.Int64("seed"),
		JSON:          cmd.Bool("json"),
		Theme:         cmd.String("theme"),
		CPUProfile:    cmd.String("cpuprofile"),
		MemProfile:    cmd.String("memprofile"),
		Out:           cmd.String("out"),
		contextTokens: int(cmd.Int("context-tokens")),
	}
	if err := opts.validate(); err != nil {
		return benchOptions{}, err
	}
	return opts, nil
}

func (o *benchOptions) validate() error {
	if o.Duration < 0 {
		return fmt.Errorf("--duration must be non-negative")
	}
	if o.Turns < 0 {
		return fmt.Errorf("--turns must be non-negative")
	}
	if o.Frames < 0 {
		return fmt.Errorf("--frames must be non-negative")
	}
	if o.Speed == 0 {
		o.Speed = benchMinSpeed
	}
	if o.Speed < benchMinSpeed || o.Speed > benchMaxSpeed {
		return fmt.Errorf("--speed must be between %d and %d", benchMinSpeed, benchMaxSpeed)
	}
	if o.FPS < 0 || o.FPS > benchMaxFPS {
		return fmt.Errorf("--fps must be between 0 and %d", benchMaxFPS)
	}
	if o.contextTokens < 0 {
		return fmt.Errorf("--context-tokens must be non-negative")
	}
	if o.Size == "" {
		o.Size = "120x40"
	}
	w, h, err := parseHeadlessSize(o.Size)
	if err != nil {
		return err
	}
	o.Width, o.Height = w, h
	if o.Headless && o.Turns == 0 && o.Duration == 0 && o.Frames == 0 {
		o.Turns = benchDefaultTurns
	}
	return nil
}

func runBenchCLI(ctx context.Context, cmd *cli.Command) error {
	opts, err := parseBenchOptions(cmd)
	if err != nil {
		return err
	}
	if !opts.Headless && !supportsManagedREPL() {
		return errors.New("polly bench requires a terminal (or pass --headless to benchmark off-screen)")
	}
	signalCtx, cancelSignal := host.SetupSignalHandling(ctx)
	defer cancelSignal()
	report, err := runBench(signalCtx, opts)
	if err != nil && !isSignalCancel(err) {
		return err
	}
	var summary string
	if opts.JSON {
		out, encErr := json.MarshalIndent(report, "", "  ")
		if encErr != nil {
			return fmt.Errorf("encode benchmark report: %w", encErr)
		}
		summary = string(out) + "\n"
	} else {
		summary = report.formatText()
	}
	fmt.Print(summary)
	if opts.Out != "" {
		if writeErr := os.WriteFile(opts.Out, []byte(summary), 0o644); writeErr != nil && err == nil {
			return fmt.Errorf("write benchmark summary: %w", writeErr)
		}
	}
	return err
}

func isSignalCancel(err error) bool {
	var shutdown *host.ShutdownSignal
	return errors.As(err, &shutdown)
}

// benchNullTTY implements tcell.Tty for --headless benchmarks so tcell's real
// terminfo encoder formats and flushes ANSI output without touching a real PTY.
type benchNullTTY struct {
	w, h  int
	done  chan struct{}
	once  sync.Once
	bytes atomic.Int64
}

func newBenchNullTTY(w, h int) *benchNullTTY {
	return &benchNullTTY{w: w, h: h, done: make(chan struct{})}
}

func (t *benchNullTTY) Start() error { return nil }
func (t *benchNullTTY) Stop() error  { return t.Close() }
func (t *benchNullTTY) Drain() error { return t.Close() }
func (t *benchNullTTY) Close() error {
	t.once.Do(func() { close(t.done) })
	return nil
}
func (t *benchNullTTY) Read([]byte) (int, error) {
	<-t.done
	return 0, io.EOF
}
func (t *benchNullTTY) Write(p []byte) (int, error) {
	t.bytes.Add(int64(len(p)))
	return len(p), nil
}
func (t *benchNullTTY) NotifyResize(chan<- bool) {}
func (t *benchNullTTY) WindowSize() (tcell.WindowSize, error) {
	return tcell.WindowSize{Width: t.w, Height: t.h}, nil
}

type benchRun struct {
	opts          benchOptions
	ctrl          *bench.Controller
	user          *benchUserInput
	tty           *benchNullTTY
	stats         *benchStats
	handlingSim   bool
	autopilot     atomic.Bool
	humanCooldown atomic.Int64
	turnsDone     atomic.Int64
	measuringFlag atomic.Bool
	stoppedFlag   atomic.Bool

	pauseMu   sync.Mutex
	pauseCh   chan struct{}
	paused    atomic.Bool
	pauseAt   time.Time
	pausedDur time.Duration
	started   time.Time

	idleMu sync.Mutex
	idleCh chan struct{}

	hudCache struct {
		at      time.Time
		width   int
		epoch   uint64
		paused  bool
		speed   int
		modeTag string
		text    string
	}

	stopOnce sync.Once
	stopCh   chan struct{}
}

func newBenchRun(opts benchOptions, ctrl *bench.Controller, tty *benchNullTTY) *benchRun {
	b := &benchRun{
		opts:    opts,
		ctrl:    ctrl,
		user:    newBenchUserInput(opts.Seed),
		tty:     tty,
		stats:   newBenchStats(opts.Seed),
		pauseCh: make(chan struct{}),
		idleCh:  make(chan struct{}),
		stopCh:  make(chan struct{}),
	}
	b.autopilot.Store(!opts.NoAutopilot)
	return b
}

func (b *benchRun) measuring() bool {
	return b.measuringFlag.Load()
}

func (b *benchRun) beginMeasurement() {
	b.resetMeasurement()
	b.measuringFlag.Store(true)
}

func (b *benchRun) resetMeasurement() {
	now := time.Now()
	b.pauseMu.Lock()
	b.started = now
	b.pausedDur = 0
	if b.paused.Load() {
		b.pauseAt = now
	} else {
		b.pauseAt = time.Time{}
	}
	b.pauseMu.Unlock()

	var bytesNow int64
	if b.tty != nil {
		bytesNow = b.tty.bytes.Load()
	}
	b.stats.reset(bytesNow, b.ctrl, b.user, int(b.turnsDone.Load()))
	b.hudCache.text = ""
}

func (b *benchRun) activeElapsed(now time.Time) time.Duration {
	b.pauseMu.Lock()
	defer b.pauseMu.Unlock()
	if b.started.IsZero() {
		return 0
	}
	total := now.Sub(b.started) - b.pausedDur
	if b.paused.Load() && !b.pauseAt.IsZero() {
		total -= now.Sub(b.pauseAt)
	}
	return max(0, total)
}

func (b *benchRun) isPaused() bool {
	return b.paused.Load()
}

func (b *benchRun) togglePause(now time.Time) {
	b.pauseMu.Lock()
	was := b.paused.Load()
	if was {
		if !b.pauseAt.IsZero() {
			b.pausedDur += now.Sub(b.pauseAt)
			b.pauseAt = time.Time{}
		}
		b.paused.Store(false)
		close(b.pauseCh)
		b.pauseCh = make(chan struct{})
		b.pauseMu.Unlock()
		if b.ctrl != nil {
			b.ctrl.SetPaused(false)
		}
		return
	}
	b.paused.Store(true)
	b.pauseAt = now
	b.pauseMu.Unlock()
	if b.ctrl != nil {
		b.ctrl.SetPaused(true)
	}
}

func (b *benchRun) currentSpeed() int {
	if b.ctrl != nil {
		return b.ctrl.Speed()
	}
	return max(benchMinSpeed, b.opts.Speed)
}

func (b *benchRun) setSpeed(speed int) {
	if speed < benchMinSpeed {
		speed = benchMinSpeed
	} else if speed > benchMaxSpeed {
		speed = benchMaxSpeed
	}
	if b.ctrl != nil {
		b.ctrl.SetSpeed(speed)
	}
}

func (b *benchRun) autopilotEnabled() bool {
	return b.autopilot.Load()
}

func (b *benchRun) toggleAutopilot() {
	b.autopilot.Store(!b.autopilot.Load())
}

func (b *benchRun) noteHumanInput(ev ui.Event) {
	if b.opts.Headless {
		return
	}
	if ev.Type == ui.KeyboardEvent || (ev.Type == ui.MouseEvent && (ev.ID == "<MouseLeft>" || ev.ID == "<MouseWheelUp>" || ev.ID == "<MouseWheelDown>")) {
		b.humanCooldown.Store(time.Now().Add(4 * time.Second).UnixNano())
	}
}

func (b *benchRun) waitPlayable(ctx context.Context) error {
	for {
		if b.paused.Load() {
			b.pauseMu.Lock()
			ch := b.pauseCh
			still := b.paused.Load()
			b.pauseMu.Unlock()
			if still {
				select {
				case <-ch:
				case <-b.stopCh:
					return context.Canceled
				case <-ctx.Done():
					return context.Cause(ctx)
				}
				continue
			}
		}
		if !b.opts.Headless {
			until := b.humanCooldown.Load()
			if rem := time.Until(time.Unix(0, until)); rem > 0 {
				timer := time.NewTimer(min(rem, 250*time.Millisecond))
				select {
				case <-timer.C:
				case <-b.stopCh:
					timer.Stop()
					return context.Canceled
				case <-ctx.Done():
					timer.Stop()
					return context.Cause(ctx)
				}
				continue
			}
		}
		return nil
	}
}

func (b *benchRun) idleWaitCh() <-chan struct{} {
	b.idleMu.Lock()
	ch := b.idleCh
	b.idleMu.Unlock()
	return ch
}

func (b *benchRun) notifyIdle() {
	b.idleMu.Lock()
	close(b.idleCh)
	b.idleCh = make(chan struct{})
	b.idleMu.Unlock()
}

func (b *benchRun) stop() {
	b.stopOnce.Do(func() {
		b.stoppedFlag.Store(true)
		close(b.stopCh)
		b.notifyIdle()
		b.pauseMu.Lock()
		b.paused.Store(false)
		close(b.pauseCh)
		b.pauseCh = make(chan struct{})
		b.pauseMu.Unlock()
		if b.ctrl != nil {
			b.ctrl.SetPaused(false)
			b.ctrl.Stop()
		}
	})
}

func (b *benchRun) recordTurnCompleted() bool {
	n := int(b.turnsDone.Add(1))
	return b.opts.Turns > 0 && n >= b.opts.Turns
}

func (b *benchRun) recordRenderedFrame(at time.Time, dur time.Duration, entries, rows, w, h int) bool {
	if b.opts.Frames > 0 && b.stats.frames >= b.opts.Frames {
		return false
	}
	b.stats.recordFrame(at, dur, entries, rows, w, h)
	return b.opts.Frames > 0 && b.stats.frames >= b.opts.Frames
}

func runBench(ctx context.Context, opts benchOptions) (benchReport, error) {
	if opts.Width == 0 || opts.Height == 0 {
		if err := opts.validate(); err != nil {
			return benchReport{}, err
		}
	}

	outputTokens := 8000
	if opts.contextTokens > 0 && opts.contextTokens < 16000 {
		outputTokens = 512
	}
	benchID := fmt.Sprintf("warp-%d", benchModelSeq.Add(1))
	ctrl := bench.Install(benchID, bench.Config{
		Seed:          opts.Seed,
		Headless:      opts.Headless,
		Speed:         opts.Speed,
		ContextTokens: opts.contextTokens,
		OutputTokens:  outputTokens,
	})
	defer bench.Uninstall(benchID)

	selection, _ := appconfig.ResolveStartupTheme(opts.Theme)
	config := &appconfig.Config{
		NoSandbox:   true,
		Theme:       opts.Theme,
		ActiveTheme: selection,
		Launch: appconfig.Settings{
			Model:          "bench/" + benchID,
			SystemPrompt:   "You are Polly running in benchmark mode.",
			MaxTokens:      outputTokens,
			AutoMaxContext: true,
			MaxIterations:  64,
			ThinkingEffort: "high",
		},
	}

	state, cleanupState, err := openBenchConversation(ctx, config, ctrl, opts.Headless)
	if err != nil {
		return benchReport{}, err
	}
	defer func() { _ = cleanupState() }()

	var tty *benchNullTTY
	oldScreen := ui.DefaultBackend.Screen
	if opts.Headless {
		tty = newBenchNullTTY(opts.Width, opts.Height)
		screen, err := tcell.NewTerminfoScreenFromTty(
			tty,
			tcell.OptTerm("xterm-256color"),
			tcell.OptColors(1<<24),
			tcell.OptNegotiation(false),
		)
		if err != nil {
			_ = tty.Close()
			return benchReport{}, fmt.Errorf("init headless tcell screen: %w", err)
		}
		ui.DefaultBackend.Screen = screen
		defer func() {
			ui.DefaultBackend.Screen = oldScreen
		}()
	}

	repl := newManagedREPL(config, "-", 0, 0)
	benchState := newBenchRun(opts, ctrl, tty)
	repl.bench = benchState
	if err := repl.addTab(state); err != nil {
		return benchReport{}, err
	}

	if opts.CPUProfile != "" {
		f, cpuErr := os.Create(opts.CPUProfile)
		if cpuErr != nil {
			return benchReport{}, fmt.Errorf("create cpuprofile: %w", cpuErr)
		}
		if startErr := pprof.StartCPUProfile(f); startErr != nil {
			_ = f.Close()
			return benchReport{}, fmt.Errorf("start cpuprofile: %w", startErr)
		}
		defer func() {
			pprof.StopCPUProfile()
			_ = f.Close()
		}()
	}

	err = repl.Run(ctx, managedTurnRunner(config))
	benchState.stop()
	if opts.CPUProfile != "" {
		pprof.StopCPUProfile()
	}
	if opts.MemProfile != "" {
		f, memErr := os.Create(opts.MemProfile)
		if memErr != nil {
			return benchReport{}, fmt.Errorf("create memprofile: %w", memErr)
		}
		runtime.GC()
		writeErr := pprof.WriteHeapProfile(f)
		closeMemErr := f.Close()
		if err == nil {
			err = errors.Join(writeErr, closeMemErr)
		}
	}

	var historyCount int
	var sessionTitle string
	if hist, hErr := sessions.HistorySnapshot(context.Background(), state.session); hErr == nil {
		historyCount = len(hist)
	}
	if md, mErr := state.session.GetMetadata(context.Background()); mErr == nil && md != nil {
		sessionTitle = md.Title
	}

	closeErr := repl.closeTabs()
	if err == nil {
		err = closeErr
	}

	w, h := opts.Width, opts.Height
	if !opts.Headless && benchState.stats.lastWidth > 0 && benchState.stats.lastHeight > 0 {
		w, h = benchState.stats.lastWidth, benchState.stats.lastHeight
	}
	var totalBytes int64
	if tty != nil {
		totalBytes = tty.bytes.Load()
	}
	opts.Speed = benchState.currentSpeed()
	report := benchState.stats.report(
		opts,
		benchState.activeElapsed(time.Now()),
		ctrl,
		benchState.user,
		int(benchState.turnsDone.Load()),
		w,
		h,
		totalBytes,
		historyCount,
		sessionTitle,
	)
	return report, err
}

// handleBenchEventLocked handles benchmark-only hotkeys on the UI loop while
// ignoring events injected by BenchmarkUserInput. Caller holds r.model.mu.
func (r *managedREPL) handleBenchEventLocked(e ui.Event) (handled, quit bool) {
	if r.bench != nil && r.bench.handlingSim {
		return false, false
	}
	if e.ID == "<C-c>" {
		r.bench.stop()
		r.requestQuit()
		return true, true
	}
	if e.Type != ui.KeyboardEvent {
		return false, false
	}
	m := r.model
	if !m.ed.Empty() {
		if e.ID == "<Escape>" {
			m.ed.Clear()
			return true, false
		}
		return false, false
	}
	switch e.ID {
	case "q", "Q":
		r.bench.stop()
		r.requestQuit()
		return true, true
	case "<Space>", " ":
		r.bench.togglePause(time.Now())
		return true, false
	case "+", "=":
		r.bench.setSpeed(min(benchMaxSpeed, r.bench.currentSpeed()*2))
		return true, false
	case "-", "_":
		r.bench.setSpeed(max(benchMinSpeed, r.bench.currentSpeed()/2))
		return true, false
	case "0":
		r.bench.setSpeed(benchMinSpeed)
		return true, false
	case "a", "A":
		r.bench.toggleAutopilot()
		return true, false
	case "r", "R":
		r.bench.resetMeasurement()
		return true, false
	case "c", "C":
		m.clearScreen()
		return true, false
	}
	return false, false
}

// hudRow formats the live FPS/latency HUD rendered in place of the empty
// composer during polly bench.
func (b *benchRun) hudRow(width int) string {
	if width <= 0 {
		return ""
	}
	now := time.Now()
	paused := b.isPaused()
	speed := b.currentSpeed()
	modeTag := "AUTO"
	if !b.autopilotEnabled() {
		modeTag = "MAN"
	} else if !b.opts.Headless && now.UnixNano() < b.humanCooldown.Load() {
		modeTag = "USER"
	}
	epoch := style.Epoch()
	if b.hudCache.text != "" &&
		b.hudCache.width == width &&
		b.hudCache.epoch == epoch &&
		b.hudCache.paused == paused &&
		b.hudCache.speed == speed &&
		b.hudCache.modeTag == modeTag &&
		now.Sub(b.hudCache.at) < 50*time.Millisecond {
		return b.hudCache.text
	}

	fps, avgMS, p95MS := b.stats.rollingMetrics()

	badge := style.Styled("BENCH", "accent", "bold")
	badgeRaw := "BENCH"
	if paused {
		badge = style.Styled("PAUSED", "active", "bold")
		badgeRaw = "PAUSED"
	}

	turns := b.turnsDone.Load()
	summary := fmt.Sprintf("%.0f fps · %.2fms avg · %.2fms p95 · %d turns · %d rows · %dx · %s",
		fps, avgMS, p95MS, turns, b.stats.lastRows, speed, modeTag)
	leftRaw := badgeRaw + "  " + summary
	leftStyled := badge + "  " + style.Styled(summary, "muted", "")

	rightRaw := "Space pause · +/- speed · a auto · ^O fold · q quit"
	if paused {
		rightRaw = "Space resume · +/- speed · r reset · q quit"
	}
	rightStyled := style.Styled(rightRaw, "muted", "")

	leftW := rw.StringWidth(leftRaw)
	rightW := rw.StringWidth(rightRaw)
	var rendered string
	if leftW+rightW+2 <= width {
		rendered = leftStyled + strings.Repeat(" ", width-leftW-rightW) + rightStyled
	} else if leftW <= width {
		rendered = leftStyled
	} else {
		rendered = style.Styled(rw.Truncate(leftRaw, width, "…"), "muted", "")
	}
	b.hudCache.at = now
	b.hudCache.width = width
	b.hudCache.epoch = epoch
	b.hudCache.paused = paused
	b.hudCache.speed = speed
	b.hudCache.modeTag = modeTag
	b.hudCache.text = rendered
	return rendered
}

type benchStats struct {
	frames       int
	renderSum    time.Duration
	renderMin    time.Duration
	renderMax    time.Duration
	reservoir    []time.Duration
	rng          *rand.Rand
	early        [benchEarlyLateWindow]time.Duration
	earlyCount   int
	late         [benchEarlyLateWindow]time.Duration
	latePos      int
	lateCount    int
	ringDur      [benchRollingCap]time.Duration
	ringAt       [benchRollingCap]time.Time
	ringPos      int
	ringCount    int
	bytesBefore  int64
	turnsBefore  int
	snapBefore   bench.Stats
	modalsBefore int64
	scrollBefore int64
	expandBefore int64
	queuedBefore int64
	memBefore    runtime.MemStats
	lastEntries  int
	lastRows     int
	maxRows      int
	lastWidth    int
	lastHeight   int
}

func newBenchStats(seed int64) *benchStats {
	s := uint64(seed) ^ 0x517cc1b727220a95
	return &benchStats{
		reservoir: make([]time.Duration, 0, benchReservoirCap),
		rng:       rand.New(rand.NewPCG(s, s^0x9e3779b97f4a7c15)),
	}
}

func (s *benchStats) reset(bytesNow int64, ctrl *bench.Controller, user *benchUserInput, turnsNow int) {
	s.frames = 0
	s.renderSum = 0
	s.renderMin = 0
	s.renderMax = 0
	s.reservoir = s.reservoir[:0]
	s.earlyCount = 0
	s.latePos = 0
	s.lateCount = 0
	s.ringPos = 0
	s.ringCount = 0
	s.maxRows = 0
	s.bytesBefore = bytesNow
	s.turnsBefore = turnsNow
	if ctrl != nil {
		s.snapBefore = ctrl.Snapshot()
	} else {
		s.snapBefore = bench.Stats{}
	}
	if user != nil {
		s.modalsBefore = user.modalsOpened.Load()
		s.scrollBefore = user.scrollActions.Load()
		s.expandBefore = user.expansions.Load()
		s.queuedBefore = user.queuedPrompts.Load()
	}
	runtime.ReadMemStats(&s.memBefore)
}

func (s *benchStats) recordFrame(at time.Time, dur time.Duration, entries, rows, w, h int) {
	s.frames++
	s.renderSum += dur
	if s.frames == 1 || dur < s.renderMin {
		s.renderMin = dur
	}
	if dur > s.renderMax {
		s.renderMax = dur
	}

	if len(s.reservoir) < benchReservoirCap {
		s.reservoir = append(s.reservoir, dur)
	} else if j := s.rng.IntN(s.frames); j < benchReservoirCap {
		s.reservoir[j] = dur
	}

	if s.frames > benchWarmupFrames && s.earlyCount < benchEarlyLateWindow {
		s.early[s.earlyCount] = dur
		s.earlyCount++
	}
	s.late[s.latePos] = dur
	s.latePos = (s.latePos + 1) % benchEarlyLateWindow
	if s.lateCount < benchEarlyLateWindow {
		s.lateCount++
	}

	s.ringDur[s.ringPos] = dur
	s.ringAt[s.ringPos] = at
	s.ringPos = (s.ringPos + 1) % benchRollingCap
	if s.ringCount < benchRollingCap {
		s.ringCount++
	}

	s.lastEntries = entries
	s.lastRows = rows
	if rows > s.maxRows {
		s.maxRows = rows
	}
	s.lastWidth = w
	s.lastHeight = h
}

func (s *benchStats) rollingMetrics() (fps, avgMS, p95MS float64) {
	if s.ringCount == 0 {
		return 0, 0, 0
	}
	var sum time.Duration
	var oldest, newest time.Time
	var buf [benchRollingCap]time.Duration
	for i := range s.ringCount {
		idx := (s.ringPos - s.ringCount + i + benchRollingCap) % benchRollingCap
		d := s.ringDur[idx]
		at := s.ringAt[idx]
		buf[i] = d
		sum += d
		if i == 0 || at.Before(oldest) {
			oldest = at
		}
		if i == 0 || at.After(newest) {
			newest = at
		}
	}
	avgMS = float64(sum.Nanoseconds()) / float64(s.ringCount) / 1e6
	slices.Sort(buf[:s.ringCount])
	p95Idx := min(s.ringCount-1, (s.ringCount*95)/100)
	p95MS = float64(buf[p95Idx].Nanoseconds()) / 1e6
	if s.ringCount >= 2 {
		span := newest.Sub(oldest) + s.ringDur[(s.ringPos-1+benchRollingCap)%benchRollingCap]
		if span > 0 {
			fps = float64(s.ringCount) / span.Seconds()
		}
	} else if sum > 0 {
		fps = 1.0 / sum.Seconds()
	}
	return fps, avgMS, p95MS
}

type benchReport struct {
	Mode              string  `json:"mode"`
	Size              string  `json:"size"`
	Seed              int64   `json:"seed"`
	Speed             int     `json:"speed"`
	Expanded          bool    `json:"expanded"`
	Autopilot         bool    `json:"autopilot"`
	ElapsedSeconds    float64 `json:"elapsed_seconds"`
	Frames            int     `json:"frames"`
	FPS               float64 `json:"fps"`
	RenderAvgMS       float64 `json:"render_avg_ms"`
	RenderP50MS       float64 `json:"render_p50_ms"`
	RenderP95MS       float64 `json:"render_p95_ms"`
	RenderP99MS       float64 `json:"render_p99_ms"`
	RenderMinMS       float64 `json:"render_min_ms"`
	RenderMaxMS       float64 `json:"render_max_ms"`
	EarlyAvgMS        float64 `json:"early_avg_ms,omitempty"`
	LateAvgMS         float64 `json:"late_avg_ms,omitempty"`
	Turns             int     `json:"turns"`
	ChildAgents       int64   `json:"child_agents"`
	Compactions       int64   `json:"compactions"`
	ToolCalls         int64   `json:"tool_calls"`
	TokensIn          int64   `json:"tokens_in"`
	TokensOut         int64   `json:"tokens_out"`
	SimTokPerSec      float64 `json:"sim_tok_per_sec"`
	ModalsOpened      int64   `json:"modals_opened"`
	ScrollActions     int64   `json:"scroll_actions"`
	Expansions        int64   `json:"expansions"`
	QueuedPrompts     int64   `json:"queued_prompts"`
	HistoryMessages   int     `json:"history_messages"`
	SessionTitle      string  `json:"session_title,omitempty"`
	TranscriptEntries int     `json:"transcript_entries"`
	VisualRows        int     `json:"visual_rows"`
	MaxVisualRows     int     `json:"max_visual_rows"`
	AllocBytes        uint64  `json:"alloc_bytes"`
	AllocsPerFrame    uint64  `json:"allocs_per_frame"`
	HeapInuseBytes    uint64  `json:"heap_inuse_bytes"`
	GCCycles          uint32  `json:"gc_cycles"`
	OutputBytes       int64   `json:"output_bytes,omitempty"`
	OutputBytesFrame  int64   `json:"output_bytes_per_frame,omitempty"`
}

func (s *benchStats) report(opts benchOptions, elapsed time.Duration, ctrl *bench.Controller, user *benchUserInput, turnsNow, w, h int, totalBytes int64, historyMessages int, sessionTitle string) benchReport {
	var memAfter runtime.MemStats
	runtime.ReadMemStats(&memAfter)

	mode := "tty"
	if opts.Headless {
		mode = "headless"
	}
	var snap bench.Stats
	if ctrl != nil {
		snap = ctrl.Snapshot()
	}
	var modals, scrolls, expansions, queued int64
	if user != nil {
		modals = max(0, user.modalsOpened.Load()-s.modalsBefore)
		scrolls = max(0, user.scrollActions.Load()-s.scrollBefore)
		expansions = max(0, user.expansions.Load()-s.expandBefore)
		queued = max(0, user.queuedPrompts.Load()-s.queuedBefore)
	}

	turns := max(0, turnsNow-s.turnsBefore)
	tokIn := max(0, snap.InputTokens-s.snapBefore.InputTokens)
	tokOut := max(0, snap.OutputTokens-s.snapBefore.OutputTokens)

	rep := benchReport{
		Mode:              mode,
		Size:              fmt.Sprintf("%dx%d", w, h),
		Seed:              opts.Seed,
		Speed:             opts.Speed,
		Expanded:          opts.Expanded,
		Autopilot:         !opts.NoAutopilot,
		ElapsedSeconds:    elapsed.Seconds(),
		Frames:            s.frames,
		Turns:             turns,
		ChildAgents:       max(0, snap.SwarmSpawns-s.snapBefore.SwarmSpawns),
		Compactions:       max(0, snap.Compactions-s.snapBefore.Compactions),
		ToolCalls:         max(0, snap.ToolCalls-s.snapBefore.ToolCalls),
		TokensIn:          tokIn,
		TokensOut:         tokOut,
		ModalsOpened:      modals,
		ScrollActions:     scrolls,
		Expansions:        expansions,
		QueuedPrompts:     queued,
		HistoryMessages:   historyMessages,
		SessionTitle:      sessionTitle,
		TranscriptEntries: s.lastEntries,
		VisualRows:        s.lastRows,
		MaxVisualRows:     s.maxRows,
		AllocBytes:        memAfter.TotalAlloc - s.memBefore.TotalAlloc,
		HeapInuseBytes:    memAfter.HeapInuse,
		GCCycles:          memAfter.NumGC - s.memBefore.NumGC,
	}
	if elapsed > 0 {
		rep.FPS = float64(s.frames) / elapsed.Seconds()
		rep.SimTokPerSec = float64(tokOut) / elapsed.Seconds()
	}
	if s.frames > 0 {
		rep.RenderAvgMS = float64(s.renderSum.Nanoseconds()) / float64(s.frames) / 1e6
		rep.RenderMinMS = float64(s.renderMin.Nanoseconds()) / 1e6
		rep.RenderMaxMS = float64(s.renderMax.Nanoseconds()) / 1e6
		rep.AllocsPerFrame = (memAfter.Mallocs - s.memBefore.Mallocs) / uint64(s.frames)
	}
	if len(s.reservoir) > 0 {
		sorted := slices.Clone(s.reservoir)
		slices.Sort(sorted)
		percentile := func(p int) float64 {
			idx := min(len(sorted)-1, (len(sorted)*p)/100)
			return float64(sorted[idx].Nanoseconds()) / 1e6
		}
		rep.RenderP50MS = percentile(50)
		rep.RenderP95MS = percentile(95)
		rep.RenderP99MS = percentile(99)
	}
	if s.earlyCount > 0 && s.lateCount > 0 {
		var earlySum, lateSum time.Duration
		for i := range s.earlyCount {
			earlySum += s.early[i]
		}
		for i := range s.lateCount {
			lateSum += s.late[i]
		}
		rep.EarlyAvgMS = float64(earlySum.Nanoseconds()) / float64(s.earlyCount) / 1e6
		rep.LateAvgMS = float64(lateSum.Nanoseconds()) / float64(s.lateCount) / 1e6
	}
	if opts.Headless {
		rep.OutputBytes = max(0, totalBytes-s.bytesBefore)
		if s.frames > 0 {
			rep.OutputBytesFrame = rep.OutputBytes / int64(s.frames)
		}
	}
	return rep
}

func (r benchReport) formatText() string {
	var b strings.Builder
	fmt.Fprintf(&b, "polly bench (%s · %s · seed %d · %dx)\n", r.Mode, r.Size, r.Seed, r.Speed)
	fmt.Fprintf(&b, "  elapsed:    %.2fs\n", r.ElapsedSeconds)
	fmt.Fprintf(&b, "  frames:     %d (%.1f fps)\n", r.Frames, r.FPS)
	fmt.Fprintf(&b, "  render:     avg %.2fms · p50 %.2fms · p95 %.2fms · p99 %.2fms · max %.2fms\n",
		r.RenderAvgMS, r.RenderP50MS, r.RenderP95MS, r.RenderP99MS, r.RenderMaxMS)
	if r.EarlyAvgMS > 0 && r.LateAvgMS > 0 {
		fmt.Fprintf(&b, "  scaling:    early %.2fms -> late %.2fms\n", r.EarlyAvgMS, r.LateAvgMS)
	}
	fmt.Fprintf(&b, "  session:    %d turns · %d agents · %d tools · %d compactions · %s out tok (%.0f tok/s)\n",
		r.Turns, r.ChildAgents, r.ToolCalls, r.Compactions, humanizeCount(r.TokensOut), r.SimTokPerSec)
	fmt.Fprintf(&b, "  ui input:   %d modals · %d scrolls · %d expansions · %d queued · %d history msgs\n",
		r.ModalsOpened, r.ScrollActions, r.Expansions, r.QueuedPrompts, r.HistoryMessages)
	fmt.Fprintf(&b, "  transcript: %d entries · %d visual rows (peak %d)\n", r.TranscriptEntries, r.VisualRows, r.MaxVisualRows)
	fmt.Fprintf(&b, "  memory:     %s alloc (%d allocs/frame) · %s heap · %d GC cycles\n",
		humanizeBytes(r.AllocBytes), r.AllocsPerFrame, humanizeBytes(r.HeapInuseBytes), r.GCCycles)
	if r.Mode == "headless" {
		fmt.Fprintf(&b, "  tty output: %s (%d B/frame)\n", humanizeBytes(uint64(r.OutputBytes)), r.OutputBytesFrame)
	}
	return b.String()
}

func humanizeCount(n int64) string {
	if n < 1000 {
		return fmt.Sprintf("%d", n)
	}
	if n < 1000000 {
		return fmt.Sprintf("%.1fk", float64(n)/1000)
	}
	return fmt.Sprintf("%.2fM", float64(n)/1000000)
}

func humanizeBytes(n uint64) string {
	const (
		kiB = 1024
		miB = 1024 * kiB
		giB = 1024 * miB
	)
	switch {
	case n >= giB:
		return fmt.Sprintf("%.2f GiB", float64(n)/float64(giB))
	case n >= miB:
		return fmt.Sprintf("%.2f MiB", float64(n)/float64(miB))
	case n >= kiB:
		return fmt.Sprintf("%.1f KiB", float64(n)/float64(kiB))
	default:
		return fmt.Sprintf("%d B", n)
	}
}
