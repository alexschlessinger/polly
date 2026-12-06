package tui

import (
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/appconfig"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/engine"
	"os"
	"time"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/style"
	tcell "github.com/gdamore/tcell/v3"
	ui "github.com/metaspartan/gotui/v5"
)

// Theme reload: the one apply path, the file watcher behind the event loop's
// tick, and the /theme command.
//
// style.Apply rewrites ui.StyleParserColorMap, the process-global table every
// call site resolves through, and gotui reads that map lock-free on the draw
// path, so an apply may only happen on the TUI event loop. applyTheme is the
// single place that happens after startup; the watcher, /theme, and the
// set_theme tool (through the task it posts) all reach it.
//
// A theme change is not visible until the screen is repainted, and the caches
// holding resolved cells have to be dropped by applyStyleEpoch
// (below, in this file). applyTheme deliberately does not render
// itself: /theme is dispatched with the model lock held (a slash command comes
// from the composer's locked key handler) and render() takes that same lock, so
// a render there would self-deadlock. Every caller repaints — the ticker arm
// for the watcher, the uiTasks arm for a posted task, and the event arm that
// handled the command — which is also why the watcher reports a change instead
// of painting.

// themePollInterval is the reload watcher's own throttle. The event loop ticks
// every 50ms and a look is a couple of stats plus, at most, one small read, but
// polling the filesystem 20 times a second for an idle prompt is pointless;
// once a second never delays a save the user just made by more than a second.
// The spec's "~1s tick" is not a tick that exists (the closest thing is the
// inspector's refresh throttle), so the gate lives here.
const themePollInterval = time.Second

// themeFileStamp is one version of a theme file: the size and modification time
// a stat reports. Both are part of it, because an editor can rewrite a file
// within a single timestamp resolution tick.
type themeFileStamp struct {
	modTime time.Time
	size    int64
}

// themeWatchState is the reload watcher's memory. It belongs to the managed
// REPL rather than to the config, because a picker preview and a failed load
// change what is on screen without changing what the session follows.
type themeWatchState struct {
	// requested is the theme the session follows: the config file's
	// POLLYTOOL_THEME when it has one, otherwise the flag or environment value
	// the process started with. /theme replaces it for the session.
	requested string
	// stamp is the version of the followed file the watcher last looked at. A
	// failed load deliberately does not advance it: that is what retries a
	// half-written file on the next tick.
	stamp themeFileStamp
	// noticed is the warning already printed for the failure in progress, so a
	// retry does not repeat it once a second. A successful apply clears it.
	noticed string
	// configName and configSet are the POLLYTOOL_THEME value last seen in
	// ~/.pollytool/config, and configStamp the version of the file it came
	// from. Only a *change* is followed: that keeps a hand edit visible even
	// though userConfigValue caches the file for the life of the process,
	// without letting the file override the --theme flag at startup.
	configName  string
	configSet   bool
	configStamp themeFileStamp
	// primed records that the first look has happened. It only baselines the
	// config value, the followed name, and a selection set without a stamp.
	primed bool
	// polledAt is when the watcher last looked.
	polledAt time.Time
}

// applyTheme applies theme on the event loop and returns the new
// style epoch. It is the one apply path for the watcher, /theme, and the
// set_theme tool, and it must run there: the parser map it rewrites is read
// lock-free by gotui while other goroutines parse cells.
//
// The caller repaints; see the file comment for why rendering here would
// deadlock.
func (r *managedREPL) applyTheme(theme style.Theme) uint64 {
	epoch := style.Apply(theme)
	r.applyStyleEpoch(epoch)
	return epoch
}

// restoreActiveTheme puts the theme the session follows back after a preview:
// the selection the startup apply recorded, or the built-in default when the
// launch resolved none.
func (r *managedREPL) restoreActiveTheme() {
	theme := style.DefaultTheme()
	if r.config != nil && r.config.ActiveTheme.Theme.Name != "" {
		theme = r.config.ActiveTheme.Theme
	}
	r.applyTheme(theme)
}

// resolveAndApplyTheme resolves a theme by the value --theme accepts, applies
// it, and records what the session now follows.
func (r *managedREPL) resolveAndApplyTheme(name string) (appconfig.ThemeSelection, uint64, error) {
	selection, err := appconfig.ResolveThemeSelection(name)
	if err != nil {
		return appconfig.ThemeSelection{}, style.Epoch(), err
	}
	epoch := r.applyTheme(selection.Theme)
	r.setActiveTheme(name, selection)
	return selection, epoch, nil
}

// applyThemeByName resolves and applies a theme by name or path. On a load
// error the previous theme stays in effect and the reason goes to the
// transcript: after runManagedREPL the TUI owns the screen, so a raw stderr
// write would be wiped by the alternate screen and stdout is the only place
// left to say what happened.
func (r *managedREPL) applyThemeByName(name string) (uint64, error) {
	_, epoch, err := r.resolveAndApplyTheme(name)
	if err != nil {
		r.model.appendNoticeLine("Warning: " + err.Error())
		return epoch, err
	}
	return epoch, nil
}

// setActiveTheme records the theme the session follows: the selection on the
// config the reload watcher reads, the name it resolves next time, and the
// version of the file to compare against.
//
// A selection that came from a built-in preset has no file of its own, but the
// watcher still follows the user file the name would shadow, so creating one is
// picked up like any other edit.
func (r *managedREPL) setActiveTheme(name string, selection appconfig.ThemeSelection) {
	if r.config != nil {
		r.config.ActiveTheme = selection
	}
	w := &r.themeWatch
	w.requested = name
	w.noticed = ""
	w.stamp = themeFileStamp{}
	if path, ok := r.activeThemeSource(); ok {
		if stamp, err := statThemeFile(path); err == nil {
			w.stamp = stamp
		}
	}
}

// activeThemeSource is the theme file the reload watcher follows: the file the
// selection in effect came from, or — when a load failure left a built-in
// preset on screen — the file the followed name would be, so a half-written
// theme is still picked up once it is complete. ok is false for a built-in
// preset, which has no file to edit.
func (r *managedREPL) activeThemeSource() (string, bool) {
	if r == nil {
		return "", false
	}
	if r.config != nil && r.config.ActiveTheme.Path != "" {
		return r.config.ActiveTheme.Path, true
	}
	path := themeWatchPath(r.activeThemeName())
	return path, path != ""
}

// activeThemeName is the theme the session follows, as /theme names it: the
// value the watcher resolves, falling back to the --theme value for a REPL
// that has not looked yet.
func (r *managedREPL) activeThemeName() string {
	if r == nil {
		return appconfig.ThemeNameDefault
	}
	if name := r.themeWatch.requested; name != "" {
		return name
	}
	return appconfig.ThemeFollowFlag(r.config)
}

// themeWatchPath is the file to stat for a --theme value: the path itself, or
// the user theme file a plain name resolves to before it falls back to a
// compiled-in preset. Empty for the reserved default name, which has no user
// file shadow (resolveThemeSelection ignores one) and no editable preset.
func themeWatchPath(name string) string {
	if name == "" || name == appconfig.ThemeNameDefault {
		return ""
	}
	if appconfig.IsThemePath(name) {
		return name
	}
	path, err := appconfig.ThemeUserPath(name)
	if err != nil {
		return ""
	}
	return path
}

// statThemeFile stamps a theme file's current version.
func statThemeFile(path string) (themeFileStamp, error) {
	info, err := os.Stat(path)
	if err != nil {
		return themeFileStamp{}, err
	}
	return themeFileStamp{modTime: info.ModTime(), size: info.Size()}, nil
}

// configThemeStamp stamps ~/.pollytool/config, the file the watcher re-reads for
// POLLYTOOL_THEME. A path that cannot be resolved stamps zero, which reads as
// "unchanged" until it can be.
func configThemeStamp() (themeFileStamp, error) {
	path, err := appconfig.UserConfigPath()
	if err != nil {
		return themeFileStamp{}, err
	}
	return statThemeFile(path)
}

// pollTheme is the hot-reload watcher, called from the event loop's 50ms tick.
// It reports whether the theme changed, and the caller then repaints — the TUI
// would otherwise sit on the old colors forever, because needsTick() is true
// only for a busy model, a live picker, swarm activity, or an inspector retry,
// so an idle REPL never repaints by itself.
//
// A load error keeps the previous theme and prints one notice per failure
// streak, so a half-written file is retried on the next tick rather than
// reported once per second. The model lock is taken here, because the tick
// holds none while /theme reaches applyTheme with it already held.
func (r *managedREPL) pollTheme(now time.Time) bool {
	if r == nil || r.model == nil {
		return false
	}
	w := &r.themeWatch
	if !w.polledAt.IsZero() && now.Sub(w.polledAt) < themePollInterval {
		return false
	}
	w.polledAt = now
	if !w.primed {
		// The first look only records what is already there, so a theme can
		// never be applied twice for the same content.
		w.primed = true
		w.configName, w.configSet = appconfig.ThemeSelectionFromConfig()
		w.configStamp, _ = configThemeStamp()
		if w.requested == "" {
			w.requested = appconfig.ThemeFollowFlag(r.config)
		}
		if w.stamp == (themeFileStamp{}) {
			if path, ok := r.activeThemeSource(); ok {
				if stamp, err := statThemeFile(path); err == nil {
					w.stamp = stamp
				}
			}
		}
		return false
	}
	if stamp, _ := configThemeStamp(); stamp != w.configStamp {
		// ~/.pollytool/config changed under us. Reading it here instead of
		// through userConfigValue is the point: that cache is keyed on the path
		// and cleared only by writeUserConfig, so a hand edit would be
		// invisible.
		name, ok := appconfig.ThemeSelectionFromConfig()
		if name == w.configName && ok == w.configSet {
			// The edit did not touch the theme selection.
			w.configStamp = stamp
		} else {
			effective := name
			if !ok {
				// The selection was removed, so the flag or environment value
				// the process started with is in effect again.
				effective = appconfig.ThemeFollowFlag(r.config)
			}
			if !r.reloadThemeOnLoop(effective) {
				// Leave the baseline alone so the next tick retries: a theme
				// file that does not exist yet becomes live as soon as it does.
				return false
			}
			w.configName, w.configSet, w.configStamp = name, ok, stamp
			return true
		}
	}
	path, ok := r.activeThemeSource()
	if !ok {
		return false
	}
	stamp, err := statThemeFile(path)
	if err != nil || stamp == w.stamp {
		// A file that is gone or unreadable is not a theme change, and the
		// stamp comparison is the whole "did the user save?" test.
		return false
	}
	return r.reloadThemeOnLoop(w.requested)
}

// reloadThemeOnLoop re-resolves and applies name, taking the model lock the
// tick does not hold. It reports whether a new theme was applied.
func (r *managedREPL) reloadThemeOnLoop(name string) bool {
	r.model.mu.Lock()
	defer r.model.mu.Unlock()
	return r.reloadTheme(name)
}

// reloadTheme re-applies the followed theme after its file or the config
// selection changed. A load error leaves the previous theme in effect and
// reports the reason once per failure streak.
func (r *managedREPL) reloadTheme(name string) bool {
	if _, _, err := r.resolveAndApplyTheme(name); err != nil {
		body := err.Error()
		if body != r.themeWatch.noticed {
			r.themeWatch.noticed = body
			r.model.appendNoticeLine("Warning: " + body)
		}
		return false
	}
	return true
}

// ThemeChanged runs on the tool goroutine that called set_theme.
//
// ui.StyleParserColorMap is process-global and read lock-free by gotui on the
// draw path, so the apply is handed to the event loop rather than performed
// here. This mirrors SessionTitleChanged in repl_session_title.go.
//
// The apply also records the selection as the theme the session follows, as
// /theme does: the picker's Escape restores it rather than the theme the tool
// replaced, and the reload watcher follows the file this name would load.
func (t *gotuiTurnUI) ThemeChanged(selection appconfig.ThemeSelection) {
	if t == nil || t.repl == nil {
		return
	}
	r := t.repl
	// The task runs in the loop's uiTasks arm, which holds no lock, while
	// applyTheme drops the model's resolved-color caches (applyStyleEpoch), so
	// the model lock is taken here the way reloadThemeOnLoop takes it for the
	// reload watcher. A slash command reaches the same apply with the lock
	// already held, which is why the apply never takes it itself.
	r.postUI(r.work.ctx, func() {
		if r.model == nil {
			return
		}
		r.model.mu.Lock()
		defer r.model.mu.Unlock()
		r.applyTheme(selection.Theme)
		r.setActiveTheme(selection.Theme.Name, selection)
	})
}

// activeThemeLine names the theme in effect and the file it came from: the line
// /theme answers a switch with.
func (r *managedREPL) activeThemeLine() string {
	active := r.activeThemeName()
	path, ok := r.activeThemeSource()
	switch {
	case ok && path != active:
		return "active theme: " + active + " · " + path
	case ok:
		return "active theme: " + active
	default:
		return "active theme: " + active + " (builtin preset)"
	}
}

// replThemeCommand handles /theme: with no argument it opens the picker of available
// themes, with a name it switches this session's theme, and "default" returns
// to the built-in preset. The choice is saved as the launch default (switchTheme);
// set_theme is what writes a theme file.
func replThemeCommand(ctx *ReplCommandContext, args []string) replCommandResult {
	if len(args) > 2 {
		return replCommandResult{err: ctx.replyLine("usage: /theme [name]")}
	}
	if ctx == nil || ctx.managed == nil {
		// The line frontend has no color table of its own and no tick to
		// reload on, so it must not silently apply a theme it cannot keep.
		return replCommandResult{err: ctx.replyLine("theme switching unavailable")}
	}
	name := ""
	if len(args) == 2 {
		name = args[1]
	}
	return replCommandResult{err: ctx.replyLines(ctx.managed.themeCommand(name))}
}

// completeThemeCommand offers the names /theme accepts: the built-in presets
// and the user theme files. A path is typed by hand — completing it would mean
// walking the filesystem — and only the first argument completes.
func completeThemeCommand(_ *ReplCommandContext, fields []string, prefix string) []string {
	if completionArgPos(fields, prefix) != 1 {
		return nil
	}
	names := appconfig.AllThemeNames()
	return matchingWords(names, prefix)
}

// themedScreen paints the theme's surface: the "background" and "foreground"
// roles stand in wherever a cell leaves its background or foreground at the
// terminal default. Nearly every cell polly builds does (ui.ColorClear), so the
// substitution happens once, at the screen, instead of at each call site — the
// buffers, the link hit test, and the wrap gutter detector keep comparing the
// unsubstituted styles. With both roles at inherit the wrapper changes nothing.
//
// Every writer reaches the screen through ui.DefaultBackend.Screen (gotui's
// render, screenCell, the hover underline), all on the event loop, which is
// also where style.Apply rewrites the roles Surface reads.
type themedScreen struct {
	tcell.Screen
}

func (s themedScreen) UnwrapScreen() tcell.Screen { return s.Screen }

func (s themedScreen) surface(st tcell.Style) tcell.Style {
	fg, bg := style.Surface()
	if fg != ui.ColorClear && st.GetForeground() == tcell.ColorDefault {
		st = st.Foreground(fg)
	}
	if bg != ui.ColorClear && st.GetBackground() == tcell.ColorDefault {
		st = st.Background(bg)
	}
	return st
}

func (s themedScreen) SetContent(x, y int, primary rune, combining []rune, st tcell.Style) {
	s.Screen.SetContent(x, y, primary, combining, s.surface(st))
}

func (s themedScreen) Put(x, y int, str string, st tcell.Style) (string, int) {
	return s.Screen.Put(x, y, str, s.surface(st))
}

func (s themedScreen) PutStrStyled(x, y int, str string, st tcell.Style) {
	s.Screen.PutStrStyled(x, y, str, s.surface(st))
}

func (s themedScreen) Fill(r rune, st tcell.Style) {
	s.Screen.Fill(r, s.surface(st))
}

// syncSurface sets the screen's default style before each paint, including
// the surface used by cells that inherit their colors from the terminal.
func (s themedScreen) syncSurface() {
	s.Screen.SetStyle(s.surface(tcell.StyleDefault))
}

// syncThemeSurface is syncSurface on the live screen; a no-op before Run
// installs the wrapper (tests render without one).
func syncThemeSurface() {
	if s, ok := ui.DefaultBackend.Screen.(themedScreen); ok {
		s.syncSurface()
	}
}

func (s themedScreen) FillArea(x, y, w, h int, r rune, st tcell.Style) {
	s.Screen.FillArea(x, y, w, h, r, s.surface(st))
}

// The style epoch: what a theme change must drop, and what it must leave alone.
//
// style.Apply re-registers every role in ui.StyleParserColorMap and bumps the
// process-wide epoch (cmd/polly/internal/style/theme.go). Caches built from the
// previous table keep painting the previous theme until they are dropped or
// re-validated, and the invalidate() calls that already exist are not enough:
// the transcript's row rebuild reuses any block whose key, text, cells, and
// images are unchanged (repl_transcript.go), so a cache that was merely marked
// stale comes straight back. The epoch therefore enters each cache's *reuse*
// decision, and the caches that hold markup naming roles rather than resolved
// cells are left alone on purpose.

// applyStyleEpoch drops the resolved-color caches of the model on screen after
// style.Apply bumped the style epoch. It is the single entry point for a theme
// change (the reload watcher, /theme, and the set_theme tool all reach it
// through applyTheme in repl_theme.go).
//
// It must run on the TUI event loop with r.model.mu held.
// ui.StyleParserColorMap is an unsynchronized global that gotui reads lock-free
// on the draw path while other goroutines parse cells, so an apply — and
// therefore this call — may never run off the loop.
//
// Only r.model and this REPL's image layer are written here. Every other
// model that holds resolved cells (the tabs in the background, the inspector's
// open view, the cached child and main projections) is painted under its own
// lock and must not have its caches written from this one: a background tab's
// turn is appending to its model at the same time. Those need no write,
// because each re-parses on its own next paint:
//
//   - transcriptVisualCache.fits compares c.epoch against style.Epoch()
//     (repl_transcript.go), which covers every model that reaches
//     transcriptRows — a promoted child or main projection included.
//   - typewriter.Assistant.Update re-parses its cells when the epoch it
//     recorded changed (internal/typewriter), so a mid-stream theme change
//     shows on the next frame instead of waiting for another provider chunk.
//   - agentLinkStyle resolves on every call (repl_agents.go): agentDetail finds
//     clickable cells by exact style equality, so a cached accent would silently
//     stop matching freshly parsed links.
//   - The inspector frame needs nothing either: refreshChrome re-resolves every
//     perimeter cell's base style from chromeColor on each paint
//     (repl_chrome.go), and the scrollbar thumb does the same in its own Draw.
//
// epoch is the value style.Apply returned, the pinned cross-task signature of
// the apply path. The caches compare it against style.Epoch() themselves, so it
// is not stored here.
func (r *managedREPL) applyStyleEpoch(epoch uint64) {
	if r == nil || r.model == nil {
		return
	}
	m := r.model
	// invalidateTheme() also advances the revision, so a retired main
	// projection cannot be restored onto this tab as an unchanged revision,
	// while preserving role-named activity, chunk, and code-highlight caches.
	m.visual.invalidateTheme()
	// Terminal images are drawn over cells the manager locks for as long as
	// they stay put, so an unchanged frame never repaints the background a
	// transparent image shows through: the masthead logo would keep the
	// previous theme's background around it. Dropping the placements makes
	// the next frame repaint those cells and draw the images over them again.
	r.images.Invalidate()
}

// openThemePicker is /theme with no argument: every theme /theme accepts by
// name, the active one selected. Moving the selection previews a theme on the
// whole screen without following it; Enter applies it to the UI and saves it
// as the launch default, like "/theme name". Escape restores the active theme.
//
// It runs where /theme does — on the event loop with the model lock held — so
// the preview may apply directly and rides the frame the key already paints.
func (r *managedREPL) openThemePicker() {
	if p := r.panes.floatOf(floatTheme); p != nil && !p.own {
		if !p.popup && p.blockID != "" {
			r.focusHostPane(p.blockID)
		}
		return
	}
	active := r.activeThemeName()
	names := appconfig.AllThemeNames()
	items := make([]replModalItem, 0, len(names))
	selected := 0
	for i, name := range names {
		item := replModalItem{label: name, value: name}
		if name == active {
			item.label += " (active)"
			selected = i
		}
		items = append(items, item)
	}
	m := &replModal{
		title:    "Theme · UI + launch default",
		width:    64,
		hideHelp: true,
		body: []string{
			"Enter: apply to the UI now and save as the default",
			"for later launches. ↑↓ previews · Esc cancels.",
		},
		items:    items,
		selected: selected,
		onSelect: func(name string) {
			// A file that does not load previews as nothing; choosing it
			// reports why.
			if selection, err := appconfig.ResolveThemeSelection(name); err == nil {
				r.applyTheme(selection.Theme)
			}
		},
		onSubmit: func(name string) {
			lines := r.switchTheme(name)
			if lines == nil {
				r.restoreActiveTheme()
			}
			for _, line := range lines {
				r.model.appendNoticeLine(line)
			}
		},
		onCancel: r.restoreActiveTheme,
	}
	if !r.openDialogPanel(floatTheme, m, "polly theme", themeWant) {
		r.openModal(m)
	}
}

// switchTheme is a deliberate choice of theme — "/theme name" or Enter in the
// picker: it switches the session and saves the name as the launch default in
// ~/.pollytool/config, the line set_theme's persist writes, so the choice
// survives a restart. It returns the lines to report, nil when the theme did
// not load (applyThemeByName already said why).
func (r *managedREPL) switchTheme(name string) []string {
	if _, err := r.applyThemeByName(name); err != nil {
		return nil
	}
	lines := []string{r.activeThemeLine() + " · applied to UI now"}
	if err := engine.SaveThemeSelection(name); err != nil {
		return append(lines, "Warning: theme not saved for later launches: "+err.Error())
	}
	lines[0] += " · saved as default for later launches"
	if warning := appconfig.ThemeShadowedWarning(name); warning != "" {
		lines = append(lines, "Warning: "+warning)
	}
	return lines
}
