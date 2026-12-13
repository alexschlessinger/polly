package tui

import (
	"errors"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/appconfig"
	"strings"
	"testing"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/headlessscreen"
	ui "github.com/metaspartan/gotui/v5"
)

// userDocks plays the user docking p's window into the tab, or floating it
// again: the host has it there, and its terminal reports its new size.
func userDocks(t *testing.T, r *managedREPL, fake *fakePanes, p *satellitePane, docked bool) {
	t.Helper()
	fake.redock(p.blockID, docked)
	r.handlePaneEvent(paneEvent{pane: p, ev: ui.Event{Type: ui.ResizeEvent, ID: "<Resize>"}})
	pumpUI(t, r, func() bool { return !r.panes.locating && p.docked == docked })
}

func TestAPanelTheUserDockedOpensDocked(t *testing.T) {
	r, fake, _ := paneTestREPL(t)
	t.Cleanup(func() { _ = saveDockedPanels(nil) })
	plan, todos := progressFixture()
	r.model.setPlanProgress(plan, todos)
	todo := func() {
		r.model.mu.Lock()
		r.OpenTodoPanel()
		r.model.mu.Unlock()
	}
	saved := func() string {
		value, _ := appconfig.UserConfigValue(envVarPanes)
		return value
	}

	// It floats until the user docks it.
	todo()
	p, _ := floatScreen(t, r, floatChecklist, 44, 10)
	if p.docked || fake.floated() != 1 || len(fake.docksOpened()) != 0 || saved() != "" {
		t.Fatalf("the checklist first opened docked=%v, with %q saved", p.docked, saved())
	}
	userDocks(t, r, fake, p, true)
	if !r.panes.docks[floatChecklist] || saved() != "todo" || !loadDockedPanels()[floatChecklist] {
		t.Fatalf("docking the checklist saved %q", saved())
	}
	// Polly no longer places it, and the others no longer plan around it.
	if len(r.panes.floatWindows()) != 0 {
		t.Fatal("a docked window is still polly's to place")
	}

	// From then on it opens as a pane beside polly, and nothing else does.
	todo()
	todo()
	p, _ = floatScreen(t, r, floatChecklist, 44, 10)
	docks := fake.docksOpened()
	if fake.floated() != 1 || len(docks) != 1 || docks[0].under != "" || docks[0].share < dockLeast || docks[0].share > dockMost || !p.docked {
		t.Fatalf("the checklist reopened in %d floating windows and panes %+v", fake.floated(), docks)
	}
	r.openAttention()
	r.render()
	if r.panes.panelOf(floatView) == nil || r.panes.panelOf(floatView).docked {
		t.Fatal("the view opened docked, or asked for no window")
	}
	// The host opens the window off the event loop: count it once it answered.
	pumpUI(t, r, func() bool { return r.panes.panelOf(floatView).blockID != "" })
	if fake.floated() != 2 {
		t.Fatalf("the view opened in no window of its own (%d floating)", fake.floated())
	}
	screen, err := headlessscreen.New(60, 20)
	if err != nil {
		t.Fatal(err)
	}
	r.attachPane(r.panes.panelOf(floatView).token, screen, nil)

	// A second docked panel goes under the first.
	userDocks(t, r, fake, r.panes.panelOf(floatView), true)
	if saved() != "agents,todo" {
		t.Fatalf("docking the view saved %q", saved())
	}
	r.closeInspector()
	r.render()
	r.openAttention()
	r.render()
	pumpUI(t, r, func() bool { return r.panes.panelOf(floatView).blockID != "" })
	if docks := fake.docksOpened(); len(docks) != 2 || docks[1].under != p.blockID || !r.panes.panelOf(floatView).docked {
		t.Fatalf("the view reopened in panes %+v, want under the checklist's %s", docks, p.blockID)
	}

	// Floated again, it floats from then on, where the user put it.
	userDocks(t, r, fake, p, false)
	if r.panes.docks[floatChecklist] || saved() != "agents" || !p.loose {
		t.Fatalf("floating the checklist saved %q, loose=%v", saved(), p.loose)
	}
	todo()
	todo()
	floatScreen(t, r, floatChecklist, 44, 10)
	if fake.floated() != 3 || len(fake.docksOpened()) != 2 || r.panes.floatOf(floatChecklist).docked {
		t.Fatalf("the checklist reopened in %d floating windows and %d panes", fake.floated(), len(fake.docksOpened()))
	}
}

func TestDockedPanelsAreReadFromTheEnvironmentFirst(t *testing.T) {
	t.Cleanup(func() { _ = saveDockedPanels(nil) })
	if err := saveDockedPanels(map[floatKind]bool{floatContext: true, floatView: true}); err != nil {
		t.Fatal(err)
	}
	if docks := loadDockedPanels(); len(docks) != 2 || !docks[floatContext] || !docks[floatView] {
		t.Fatalf("saved panels read back as %v", docks)
	}
	t.Setenv(envVarPanes, "todo, nonsense")
	if docks := loadDockedPanels(); len(docks) != 1 || !docks[floatChecklist] {
		t.Fatalf("the environment's panels read as %v", docks)
	}
	t.Setenv(envVarPanes, "")
	if docks := loadDockedPanels(); len(docks) != 0 {
		t.Fatalf("an empty variable docks %v", docks)
	}
}

// A pane closed in the host widens polly's own terminal before the pane's end
// reaches polly, so polly asks where a window is that the host no longer has.
// That is not the user floating it: the panel stays docked, for this run and
// the launches after it.
func TestAPaneClosedInTheHostIsNotOneTheUserFloated(t *testing.T) {
	r, fake, _ := paneTestREPL(t)
	t.Cleanup(func() { _ = saveDockedPanels(nil) })
	plan, todos := progressFixture()
	r.model.setPlanProgress(plan, todos)
	todo := func() {
		r.model.mu.Lock()
		r.OpenTodoPanel()
		r.model.mu.Unlock()
	}
	saved := func() string {
		value, _ := appconfig.UserConfigValue(envVarPanes)
		return value
	}
	todo()
	p, _ := floatScreen(t, r, floatChecklist, 44, 10)
	userDocks(t, r, fake, p, true)
	if saved() != "todo" {
		t.Fatalf("docking the checklist saved %q", saved())
	}

	// The user closes the pane: the host has it no more, and polly's own
	// terminal reports its new size first.
	fake.vanish(p.blockID)
	r.handleEvent(ui.Event{Type: ui.ResizeEvent, ID: "<Resize>"})
	pumpUI(t, r, func() bool { return !r.panes.locating })
	if !p.docked || !r.panes.docks[floatChecklist] || saved() != "todo" {
		t.Fatalf("a pane the host no longer has was taken for one floated: docked=%v, %q saved", p.docked, saved())
	}

	// Then the pane's end arrives, and the next one opens docked as before.
	if !r.handlePaneEvent(paneEvent{pane: p, lost: true}) || r.panes.floatOf(floatChecklist) != nil || saved() != "todo" {
		t.Fatalf("the closed pane was not let go, or %q was saved", saved())
	}
	todo()
	if again, _ := floatScreen(t, r, floatChecklist, 44, 10); !again.docked || fake.floated() != 1 || len(fake.docksOpened()) != 1 {
		t.Fatalf("the checklist reopened in %d floating windows and %d panes", fake.floated(), len(fake.docksOpened()))
	}
}

// When a panel is marked docked (POLLYTOOL_PANES) and docking fails or is
// unavailable (dockless) while floating windows still work, both TODOs and
// Agents fall back to floating windows instead of dropping straight into
// polly's own TUI chrome.
func TestDockedPanelsFallBackToFloatWhenDockless(t *testing.T) {
	t.Run("checklist", func(t *testing.T) {
		r, fake, _ := paneTestREPL(t)
		plan, todos := progressFixture()
		r.model.setPlanProgress(plan, todos)
		r.panes.docks = map[floatKind]bool{floatChecklist: true}
		fake.setDockErr(errors.New("dock unsupported"))

		openTodo := func() {
			r.model.mu.Lock()
			r.OpenTodoPanel()
			r.model.mu.Unlock()
		}

		// Dock fails -> failFloat marks dockless and retries as Float without
		// dropping to polly's own screen.
		openTodo()
		p := r.panes.floatOf(floatChecklist)
		if p == nil {
			t.Fatal("checklist did not start opening")
		}
		pumpUI(t, r, func() bool { return r.panes.dockless && p.blockID != "" && !p.docked })
		if p.isOwn() || p.docked || fake.floated() != 1 || len(fake.docksOpened()) != 1 {
			t.Fatalf("dock failure did not fall back to Float: own=%v docked=%v floats=%d docks=%d", p.isOwn(), p.docked, fake.floated(), len(fake.docksOpened()))
		}
		if strings.Contains(notices(r), "showing it here") {
			t.Fatalf("unexpected own-screen fallback notice: %s", notices(r))
		}
		_, screen := floatScreen(t, r, floatChecklist, 44, 10)
		if !strings.Contains(screenText(t, screen), "TODO") {
			t.Fatalf("fallback floating checklist did not render:\n%s", screenText(t, screen))
		}

		// Closing and reopening while dockless goes directly to Float without
		// retrying Dock.
		openTodo()
		openTodo()
		p2, _ := floatScreen(t, r, floatChecklist, 44, 10)
		if p2.isOwn() || p2.docked || fake.floated() != 2 || len(fake.docksOpened()) != 1 {
			t.Fatalf("dockless reopen did not use Float directly: own=%v docked=%v floats=%d docks=%d", p2.isOwn(), p2.docked, fake.floated(), len(fake.docksOpened()))
		}

		// When Float also fails, it degrades cleanly to polly's own screen.
		openTodo()
		fake.setErr(errors.New("no floats either"))
		openTodo()
		pumpUI(t, r, func() bool { return r.panes.floatless })
		if own := r.panes.floatOf(floatChecklist); own == nil || !own.isOwn() {
			t.Fatalf("checklist did not fall back to own screen after both Dock and Float failed: %+v", own)
		}
	})

	t.Run("view", func(t *testing.T) {
		r, fake, _ := paneTestREPL(t)
		r.panes.docks = map[floatKind]bool{floatView: true}
		fake.setDockErr(errors.New("dock unsupported"))

		// Dock fails -> failPane marks dockless and retries as Float without
		// flashing polly's own frame.
		r.openAttention()
		r.render()
		if r.framed() || !r.chrome.frame.Empty() {
			t.Fatalf("docked view flashed own frame while opening: framed=%v chrome=%+v", r.framed(), r.chrome)
		}
		pumpUI(t, r, func() bool {
			return r.panes.dockless && r.panes.panelOf(floatView) != nil && !r.panes.panelOf(floatView).docked && r.panes.panelOf(floatView).blockID != ""
		})
		r.render()
		p := r.panes.panelOf(floatView)
		if p == nil || p.docked || fake.floated() != 1 || len(fake.docksOpened()) != 1 || r.framed() || !r.chrome.frame.Empty() {
			t.Fatalf("view dock failure did not fall back cleanly to Float: pane=%+v floats=%d docks=%d framed=%v", p, fake.floated(), len(fake.docksOpened()), r.framed())
		}
		if strings.Contains(notices(r), "showing the view here") {
			t.Fatalf("unexpected own-screen fallback notice: %s", notices(r))
		}
		screen, err := headlessscreen.New(60, 20)
		if err != nil {
			t.Fatal(err)
		}
		r.attachPane(p.token, screen, nil)
		r.render()
		if !r.viewDetached || r.framed() {
			t.Fatalf("fallback floating view did not attach cleanly: detached=%v framed=%v", r.viewDetached, r.framed())
		}

		// Reopening while dockless goes directly to Float without trying Dock.
		r.closeInspector()
		r.render()
		r.openAttention()
		r.render()
		pumpUI(t, r, func() bool { return r.panes.panelOf(floatView) != nil && r.panes.panelOf(floatView).blockID != "" })
		if r.panes.panelOf(floatView).docked || fake.floated() != 2 || len(fake.docksOpened()) != 1 || r.framed() {
			t.Fatalf("dockless view reopen did not go directly to Float: docked=%v floats=%d docks=%d framed=%v", r.panes.panelOf(floatView).docked, fake.floated(), len(fake.docksOpened()), r.framed())
		}

		// When Float also fails, it falls back cleanly to polly's own frame.
		r.closeInspector()
		r.render()
		fake.setErr(errors.New("no floats either"))
		r.openAttention()
		r.render()
		pumpUI(t, r, func() bool { return r.panes.floatless })
		r.render()
		if !r.framed() || r.chrome.frame.Empty() || r.panes.panelOf(floatView) != nil {
			t.Fatalf("view did not fall back to own frame after both Dock and Float failed: framed=%v pane=%v", r.framed(), r.panes.panelOf(floatView) != nil)
		}
	})
}
