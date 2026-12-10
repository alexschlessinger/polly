package tui

import (
	"context"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/appconfig"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/panes"
	ui "github.com/metaspartan/gotui/v5"
)

// Docked panels. A floating window (see repl_pane_float.go) is an ordinary
// terminal of the host's, so the user can dock it into the tab as a pane, and
// float a pane again. Polly remembers which they did, panel by panel: a panel
// left docked opens as a pane the next time, in this run and later ones, and
// one floated again opens floating. Nothing has to be set.
//
// The host does not say when a window is docked, but docking changes its
// size and often polly's, and both terminals report that: each report has
// polly ask the host where its windows are. So does a window that was not
// where polly left it when it came to be moved.

// envVarPanes names the panels that open as panes, in the user's
// configuration file: polly writes it as the user docks and floats them.
const envVarPanes = "POLLYTOOL_PANES"

// The share of polly's own width a panel docked beside it takes.
const (
	dockLeast = 0.2
	dockMost  = 0.5
)

// kindOf says which panel p shows.
func (h *paneHost) kindOf(p *satellitePane) floatKind {
	return p.kind
}

// panelWindows returns every open panel's window in canonical order, docked or
// floating.
func (h *paneHost) panelWindows() []*satellitePane {
	var windows []*satellitePane
	for _, kind := range panelOrder {
		if p := h.panelOf(kind); p != nil {
			windows = append(windows, p)
		}
	}
	return windows
}

// loadDockedPanels reads the panels the user keeps docked: from the
// environment, or else from the configuration file.
func loadDockedPanels() map[floatKind]bool {
	value, ok := os.LookupEnv(envVarPanes)
	if !ok {
		value, _ = appconfig.UserConfigValue(envVarPanes)
	}
	docks := map[floatKind]bool{}
	for _, name := range strings.Split(value, ",") {
		trimmed := strings.TrimSpace(name)
		for kind, spec := range panelSpecs {
			if trimmed == spec.name {
				docks[kind] = true
			}
		}
	}
	return docks
}

// saveDockedPanels writes them to the configuration file, beside the other
// defaults saved there.
func saveDockedPanels(docks map[floatKind]bool) error {
	var names []string
	for kind, spec := range panelSpecs {
		if docks[kind] {
			names = append(names, spec.name)
		}
	}
	slices.Sort(names)
	path, err := appconfig.UserConfigPath()
	if err != nil {
		return err
	}
	return appconfig.WriteUserConfig(path, map[string]string{envVarPanes: strings.Join(names, ",")})
}

// hostWindow asks the host for p's window, running argv: a pane of the tab
// where the user keeps that panel docked, and a floating window otherwise.
// done hears the outcome on the event loop. False means the work could not
// be started, and done never runs.
func (r *managedREPL) hostWindow(p *satellitePane, argv []string, label string, done func(id string, err error)) bool {
	h := &r.panes
	opener, ok := h.windows()
	if !ok {
		return false
	}
	baseOpener := h.opener
	closeOrphan := func(id string) {
		if id == "" || baseOpener == nil {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), closePanesTimeout)
		_ = baseOpener.Close(ctx, id)
		cancel()
	}
	runHost := func(open func(ctx context.Context) (string, error)) bool {
		opCtx, opCancel, ok := r.beginPaneOp()
		if !ok {
			return false
		}
		if !r.background(func() {
			defer h.inFlight.Done()
			defer opCancel()
			id, err := open(opCtx)
			created := id != "" && (err == nil || panes.IsBehind(err))
			if created && !h.notePendingBlock(id) {
				closeOrphan(id)
				return
			}
			if !r.postUI(opCtx, func() {
				if created {
					h.unnotePendingBlock(id)
				}
				done(id, err)
			}) && created {
				h.unnotePendingBlock(id)
				closeOrphan(id)
			}
		}) {
			opCancel()
			h.inFlight.Done()
			return false
		}
		return true
	}
	kind := p.kind
	if h.docks[kind] && !h.dockless {
		// Beside polly, or under the closest preceding docked panel in
		// canonical order (falling back to any docked panel to stay in one
		// right-hand column).
		targetOrder := slices.Index(panelOrder, kind)
		under := ""
		for _, other := range h.panelWindows() {
			if other == p || !other.docked || other.blockID == "" {
				continue
			}
			otherOrder := slices.Index(panelOrder, other.kind)
			if otherOrder < targetOrder {
				under = other.blockID
			} else if under == "" {
				under = other.blockID
			}
		}
		columns, _ := ui.TerminalDimensions()
		share := min(dockMost, max(dockLeast, float64(p.want.columns)/float64(max(1, columns))))
		p.docked = true
		return runHost(func(ctx context.Context) (string, error) {
			return opener.Dock(ctx, argv, label, under, share)
		})
	}
	if h.floatless {
		return false
	}
	p.docked = false
	spot := h.spotFor(p, max(floatFooterRows, h.footerRows))
	return runHost(func(ctx context.Context) (string, error) {
		return opener.Float(ctx, argv, label, spot)
	})
}

// locateWindows asks the host which of the panels' windows are docked, and
// remembers what the user changed: a window's terminal changed size, which
// docking and floating do. One check runs at a time; a report that arrives
// meanwhile has it run once more.
func (r *managedREPL) locateWindows() {
	h := &r.panes
	opener, ok := h.windows()
	if !ok || r.work == nil {
		return
	}
	if h.locating {
		h.relocate = true
		return
	}
	var windows []*satellitePane
	var ids []string
	for _, p := range h.panelWindows() {
		if p.blockID != "" {
			windows, ids = append(windows, p), append(ids, p.blockID)
		}
	}
	if len(ids) == 0 {
		return
	}
	h.locating = true
	if !r.background(func() {
		ctx, cancel := context.WithTimeout(r.work.ctx, panes.OpenTimeout)
		defer cancel()
		states, err := opener.Docked(ctx, ids)
		r.postUI(r.work.ctx, func() {
			h.locating = false
			changed := false
			for n, p := range windows {
				if err != nil || n >= len(states) || !h.has(p) || states[n] == panes.DockUnknown {
					continue
				}
				docked := states[n] == panes.DockDocked
				if docked == p.docked {
					continue
				}
				// The user docked it, or floated it where they want it: either
				// way it is theirs to place now, and where it opens next.
				p.docked, p.loose = docked, true
				if kind := h.kindOf(p); h.docks[kind] != p.docked {
					if h.docks == nil {
						h.docks = map[floatKind]bool{}
					}
					h.docks[kind], changed = p.docked, true
				}
			}
			if changed {
				if err := saveDockedPanels(h.docks); err != nil {
					r.model.mu.Lock()
					r.model.appendNoticeLine("Docked panels not saved for later launches · " + err.Error())
					r.model.mu.Unlock()
				}
			}
			if h.relocate {
				h.relocate = false
				r.locateWindows()
			}
		})
	}) {
		h.locating = false
	}
}

// The tab polly runs in is named after its session, where a pane host has
// tabs to name: a row of pollys is told apart by what each is working on. A
// name someone else gave the tab is left alone (see panes.Opener.Title), and
// the host's own name comes back when polly leaves.

// titlePane names polly's tab label, the visible session's title, once per
// change. name is the session's name, which a tab polly was launched into
// already carries.
func (r *managedREPL) titlePane(label, name string) {
	h := &r.panes
	if label == "-" {
		label = ""
	}
	if h.opener == nil || h.titling || label == "" || label == h.titled {
		return
	}
	was := h.titled
	if was == "" {
		was = name
	}
	opener := h.opener
	h.titling = true
	if !r.background(func() {
		ctx, cancel := context.WithTimeout(r.work.ctx, panes.OpenTimeout)
		defer cancel()
		// A host that cannot name the tab is not asked again for this title.
		_ = opener.Title(ctx, was, label)
		r.postUI(r.work.ctx, func() { h.titling, h.titled = false, label })
	}) {
		h.titling = false
	}
}

// untitlePane gives the tab back its own name as the run ends. The loop has
// stopped by now, so this waits for the host, briefly.
func (r *managedREPL) untitlePane() {
	h := &r.panes
	if h.opener == nil || h.titled == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = h.opener.Title(ctx, h.titled, "")
	h.titled = ""
}
