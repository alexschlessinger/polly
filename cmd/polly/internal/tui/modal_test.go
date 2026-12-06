package tui

import (
	"context"
	"fmt"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/appconfig"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/engine"
	"strings"
	"testing"
	"time"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/turnfmt"
	"github.com/alexschlessinger/pollytool/llm"
	"github.com/alexschlessinger/pollytool/messages"
	"github.com/alexschlessinger/pollytool/sessions"
	ui "github.com/metaspartan/gotui/v5"
)

func TestNewModalParagraphUsesValidGotuiStyleArguments(t *testing.T) {
	if got := newModalParagraph(); got == nil {
		t.Fatal("newModalParagraph() returned nil")
	}
}

func TestModalInputPlaceholderRendersAsStyledText(t *testing.T) {
	m := &replModal{inputMode: true, helper: "Enter save"}
	got := plainStyledText(m.text(10, 60))
	if strings.Contains(got, "fg:muted") || !strings.Contains(got, "type a value") {
		t.Fatalf("placeholder = %q", got)
	}
	lines := strings.Split(got, "\n")
	if helper := lines[len(lines)-1]; helper != strings.Repeat(" ", 24)+"Enter save" {
		t.Fatalf("centered input helper = %q", helper)
	}
}

func TestModelCommandRoutesThroughSetup(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	cfg := &appconfig.Config{Launch: appconfig.Settings{Model: "anthropic/claude-sonnet-4-6", MaxHistoryTokens: 256_000}}
	r := newManagedREPL(cfg, "ctx", 0, 0)
	r.state = &engine.ConversationState{Settings: cfg.Launch}
	settings := &r.state.Settings
	r.model.status.recordContextUsage(50_000, 156_000)

	if handled, quit := r.runCommand("/model"); !handled || quit || r.model.modal == nil || r.model.modal.title != "Setup" {
		t.Fatalf("/model handled=%v quit=%v modal=%#v", handled, quit, r.model.modal)
	}
	f := r.model.modal.modelForm
	f.provider = "openai"
	f.model.SetText("gpt-5.4")
	r.applyModelForm(f)

	if settings.Model != "openai/gpt-5.4" || r.model.status.modelName != settings.Model {
		t.Fatalf("selected model settings=%q status=%q", settings.Model, r.model.status.modelName)
	}
	if cfg.Launch.Model != "openai/gpt-5.4" {
		t.Fatalf("setup did not update launch settings: %q", cfg.Launch.Model)
	}
	// The conversation is as large as it was, though only estimated in the
	// new model's count, against a budget no metadata gives yet.
	if s := r.model.status; s.contextUsed != 50_000 || !s.contextEstimated || s.contextLimit != 0 || s.contextBudget != nil {
		t.Fatalf("model switch context usage = %d/%d (estimated %v, budget %+v)", s.contextUsed, s.contextLimit, s.contextEstimated, s.contextBudget)
	}
	if got := r.model.status.recentModels; len(got) == 0 || got[0] != "openai/gpt-5.4" {
		t.Fatalf("recent models after setup = %v, want the selection first", got)
	}
}

// Every model-change entry point shares one apply path, so /set model must
// feed the recent list without touching launch defaults.
func TestSetModelRemembersRecentModel(t *testing.T) {
	cfg := &appconfig.Config{Launch: appconfig.Settings{Model: "anthropic/claude-sonnet-4-6", MaxHistoryTokens: 256_000}}
	r := newManagedREPL(cfg, "ctx", 0, 0)
	r.state = &engine.ConversationState{Settings: cfg.Launch}
	settings := &r.state.Settings

	if handled, quit := r.runCommand("/set model openai/gpt-5.4"); !handled || quit {
		t.Fatalf("/set model handled=%v quit=%v", handled, quit)
	}
	if settings.Model != "openai/gpt-5.4" || r.model.status.modelName != settings.Model {
		t.Fatalf("set model settings=%q status=%q", settings.Model, r.model.status.modelName)
	}
	if cfg.Launch.Model != "anthropic/claude-sonnet-4-6" {
		t.Fatalf("/set model rewrote launch settings: %q", cfg.Launch.Model)
	}
	if got := r.model.status.recentModels; len(got) != 2 || got[0] != "openai/gpt-5.4" || got[1] != "anthropic/claude-sonnet-4-6" {
		t.Fatalf("recent models after /set model = %v, want the new model ahead of the launch model", got)
	}
	r.runCommand("/set model openai/gpt-5.4")
	if got := r.model.status.recentModels; len(got) != 2 {
		t.Fatalf("re-setting the same model duplicated the recent list: %v", got)
	}
}

func TestKeyModalMasksAndInstallsSessionCredential(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	agent := llm.NewAgent(llm.NewMultiPass(map[string]string{"openai": "environment-key"}), nil, llm.AgentConfig{})
	t.Cleanup(func() { agent.Close() })
	r := newManagedREPL(&appconfig.Config{}, "ctx", 0, 0)
	r.work.close()
	r.work = nil
	r.state = &engine.ConversationState{Agent: agent, Settings: appconfig.Settings{Model: "openai/manual"}}
	r.openKeyManager()

	for _, ch := range "super-secret" {
		r.handleModalEvent(ui.Event{Type: ui.KeyboardEvent, ID: string(ch)})
	}
	if rendered := plainStyledText(r.model.modal.text(10, 60)); strings.Contains(rendered, "super-secret") {
		t.Fatalf("masked modal exposed key: %q", rendered)
	}
	r.handleModalEvent(ui.Event{Type: ui.KeyboardEvent, ID: "<Enter>"})
	r.handleModalEvent(ui.Event{Type: ui.KeyboardEvent, ID: "<Enter>"})
	r.handleModalEvent(ui.Event{Type: ui.KeyboardEvent, ID: "<Enter>"})
	if source := agent.ProviderAPIKeySource("openai"); source != "session" {
		t.Fatalf("key source = %q, want session", source)
	}
}

func TestResumePickerListsRecentSessionsAndOpensThemInTabs(t *testing.T) {
	store := testOpenMemoryStore(t, nil)
	target := testAcquireSession(t, store, "older-work")
	targetMetadata, err := target.GetMetadata(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	targetMetadata.Model = "openai/gpt-5.4"
	if err := target.SetMetadata(context.Background(), targetMetadata); err != nil {
		t.Fatal(err)
	}
	testAddMessages(t, target, []messages.ChatMessage{
		{Role: messages.MessageRoleUser, Content: "question"},
		{Role: messages.MessageRoleAssistant, Content: "answer"},
	})
	if err := target.Close(); err != nil {
		t.Fatal(err)
	}
	r := newTabTestREPL(t, store, "current-work")
	current := r.tabs[0].state.Session
	status := r.model.statusRow(80)
	if !strings.Contains(status, "[current-work](fg:accent)") {
		t.Fatalf("clickable session was not accented: %q", status)
	}
	if plain := plainStyledText(status); strings.Contains(plain, "tab 1/1") {
		t.Fatalf("a lone tab was placed in the status row: %q", plain)
	}
	placement := r.model.status.sessionField
	if !placement.hit(placement.X, 23, 24) || placement.hit(placement.X-1, 23, 24) {
		t.Fatalf("status session placement = %#v", placement)
	}
	r.handleEvent(ui.Event{Type: ui.MouseEvent, ID: "<MouseLeft>", Payload: ui.Mouse{X: placement.X, Y: 23}})
	if r.model.modal == nil {
		t.Fatal("clicking the status session did not open the sessions picker")
	}
	if r.model.modal.title != "Sessions" {
		t.Fatalf("modal title = %q", r.model.modal.title)
	}
	if r.model.modal.width != 96 {
		t.Fatalf("modal width = %d, want 96", r.model.modal.width)
	}
	if r.model.modal.maxRows != 0 || !r.model.modal.hideHelp {
		t.Fatalf("modal window = %d rows, count=%v", r.model.modal.maxRows, r.model.modal.showCount)
	}
	if got := modalWidthForTerminal(140, r.model.modal.width); got != 96 {
		t.Fatalf("rendered modal width = %d, want 96", got)
	}
	if footer := plainStyledText(r.model.modal.text(40, 64)); strings.Contains(footer, "F2 edit title") {
		t.Fatalf("resume modal still shows help: %q", footer)
	}
	for _, item := range r.model.modal.items {
		if strings.Contains(item.label, "openai/") {
			t.Fatalf("resume row exposed model/provider: %q", item.label)
		}
		if strings.Contains(item.label, "ago") {
			t.Fatalf("resume row used verbose age: %q", item.label)
		}
		if item.value == "older-work" && !strings.Contains(item.label, "2 msgs") {
			t.Fatalf("resume row lacks durable session length: %q", item.label)
		}
	}
	selectedItem := r.model.modal.items[r.model.modal.selected]
	if !strings.Contains(selectedItem.selectedDisplay, "fg:accent") || !strings.Contains(selectedItem.selectedDisplay, "fg:code") {
		t.Fatalf("selected row does not split current accent and bright fields: %q", selectedItem.selectedDisplay)
	}
	if got := r.model.modal.items[r.model.modal.selected].value; got != "current-work" {
		t.Fatalf("selected session = %q, want current-work", got)
	}

	for i, item := range r.model.modal.items {
		if item.value == "older-work" {
			r.model.modal.selected = i
			break
		}
	}
	r.handleModalEvent(ui.Event{Type: ui.KeyboardEvent, ID: "<Enter>"})
	if r.opening != "older-work" {
		t.Fatalf("selection did not start opening the session: opening=%q", r.opening)
	}
	select {
	case <-r.quit:
		t.Fatal("session selection tore the managed REPL down instead of opening a tab")
	default:
	}
	r.finishOpen(<-r.openDone)
	if r.opening != "" {
		t.Fatalf("open did not settle: opening=%q", r.opening)
	}
	if len(r.tabs) != 2 || r.visibleTabIndex() != 1 {
		t.Fatalf("tabs after open = %d, visible %d; want 2 with the new tab visible", len(r.tabs), r.visibleTabIndex())
	}
	if name, err := r.state.Session.GetName(context.Background()); err != nil || name != "older-work" {
		t.Fatalf("live session = %q, %v; want older-work", name, err)
	}
	if r.model.status.contextName != "older-work" {
		t.Fatalf("status context = %q, want older-work", r.model.status.contextName)
	}
	transcript := r.model.fullTranscript()
	if !strings.Contains(transcript, "question") || !strings.Contains(transcript, "answer") {
		t.Fatalf("opened transcript was not hydrated: %q", transcript)
	}
	if strings.Contains(transcript, "opened older-work in tab 2") {
		t.Fatalf("routine opened notice remains: %q", transcript)
	}
	// The session left behind stays open in its tab, still leased here.
	if current.Context().Err() != nil {
		t.Fatal("previous session was closed by opening another tab")
	}
	if !sessionInUse(t, store, "current-work") {
		t.Fatal("previous session dropped its lease")
	}

	// Picking it again shows its tab instead of opening a second copy.
	r.openSessionsPicker()
	for i, item := range r.model.modal.items {
		if item.value == "current-work" {
			if strings.Contains(item.label, "workspace 1") {
				t.Fatalf("unexpected workspace status in session row: %q", item.label)
			}
			r.model.modal.selected = i
		}
	}
	r.handleModalEvent(ui.Event{Type: ui.KeyboardEvent, ID: "<Enter>"})
	if r.opening != "" || r.showTabRequest != 0 {
		t.Fatalf("picking an open session did not request its tab: opening=%q request=%d", r.opening, r.showTabRequest)
	}
	r.applyTabRequests()
	if r.state.Session != current || r.visibleTabIndex() != 0 {
		t.Fatal("picking an open session did not show its tab")
	}
}

func TestResumePickerTitlesSavedAndCurrentSessions(t *testing.T) {
	store := testOpenMemoryStore(t, nil)
	saved := testAcquireSession(t, store, "saved-work")
	if err := saved.Close(); err != nil {
		t.Fatal(err)
	}
	current := testAcquireSession(t, store, "current-work")
	r := newManagedREPL(&appconfig.Config{}, "current-work", 0, 0)
	if err := r.addTab(&engine.ConversationState{SessionStore: store, Session: current}); err != nil {
		t.Fatal(err)
	}

	r.openSessionsPicker()
	for i, item := range r.model.modal.items {
		if item.value == "saved-work" {
			r.model.modal.selected = i
		}
	}
	r.handleModalEvent(ui.Event{Type: ui.KeyboardEvent, ID: "<F2>"})
	if r.model.modal == nil || r.model.modal.title != "Edit title" || r.model.modal.input.Text() != "saved-work" {
		t.Fatalf("saved rename modal = %#v", r.model.modal)
	}
	r.model.modal.input.SetText("renamed-work")
	r.handleModalEvent(ui.Event{Type: ui.KeyboardEvent, ID: "<Enter>"})
	if exists, err := store.Exists(context.Background(), "renamed-work"); err != nil || exists {
		t.Fatalf("renamed saved session exists=%v, err=%v", exists, err)
	}
	if exists, err := store.Exists(context.Background(), "saved-work"); err != nil || !exists {
		t.Fatalf("old saved session exists=%v, err=%v", exists, err)
	}
	if r.model.modal == nil || r.model.modal.items[r.model.modal.selected].value != "saved-work" {
		t.Fatalf("picker did not retain renamed selection: %#v", r.model.modal)
	}
	metadata, err := store.GetAllMetadata(context.Background())
	if err != nil || metadata["saved-work"].Title != "renamed-work" || metadata["saved-work"].TitleSource != sessions.TitleSourceUser {
		t.Fatalf("saved title metadata = %+v, %v", metadata, err)
	}

	for i, item := range r.model.modal.items {
		if item.value == "current-work" {
			r.model.modal.selected = i
		}
	}
	r.handleModalEvent(ui.Event{Type: ui.KeyboardEvent, ID: "<F2>"})
	r.model.modal.input.SetText("renamed-current")
	r.handleModalEvent(ui.Event{Type: ui.KeyboardEvent, ID: "<Enter>"})
	if got := r.model.status.displayLabel(); got != "renamed-current" {
		t.Fatalf("status session after rename = %q", got)
	}
	if got, err := current.GetName(context.Background()); err != nil || got != "current-work" {
		t.Fatalf("current session after rename = %q, %v", got, err)
	}
	select {
	case <-r.quit:
		t.Fatal("renaming a session requested a resume restart")
	default:
	}
}

func TestResumeModalBoundsRowsAndReportsVisibleRange(t *testing.T) {
	items := make([]replModalItem, 20)
	for i := range items {
		items[i] = replModalItem{label: fmt.Sprintf("session-%02d", i+1)}
	}
	m := &replModal{items: items, maxRows: 14, showCount: true}
	first := plainStyledText(m.text(40, 60))
	if !strings.Contains(first, "session-14") || strings.Contains(first, "session-15") || !strings.Contains(first, "1–14 of 20") {
		t.Fatalf("first modal window = %q", first)
	}
	lines := strings.Split(first, "\n")
	if footer := lines[len(lines)-1]; footer != "     1–14 of 20 · type filter · ↑↓ · Enter open · Esc" {
		t.Fatalf("centered footer = %q", footer)
	}
	m.selected = 15
	scrolled := plainStyledText(m.text(40, 60))
	if !strings.Contains(scrolled, "session-16") || !strings.Contains(scrolled, "3–16 of 20") {
		t.Fatalf("scrolled modal window = %q", scrolled)
	}
	m.input.SetText("session-1")
	filtered := plainStyledText(m.text(40, 60))
	if !strings.Contains(filtered, "10 matches") || !strings.Contains(filtered, "/session-1") {
		t.Fatalf("filtered modal window = %q", filtered)
	}
}

func TestFormatCompactDuration(t *testing.T) {
	for _, tc := range []struct {
		duration time.Duration
		want     string
	}{
		{30 * time.Second, "now"},
		{10 * time.Minute, "10m"},
		{8 * time.Hour, "8h"},
		{49 * time.Hour, "2d"},
	} {
		if got := formatCompactDuration(tc.duration); got != tc.want {
			t.Errorf("formatCompactDuration(%s) = %q, want %q", tc.duration, got, tc.want)
		}
	}
}

func TestContextUsageStatusIsProviderVisibleAndCompact(t *testing.T) {
	m := newReplModel()
	m.status.modelName = "openai/gpt-5.4"
	m.status.contextName = "work"
	m.status.recordContextUsage(41_200, 156_000)
	wide := plainStyledText(m.statusRow(120))
	if !strings.Contains(wide, "41.2k/156k") {
		t.Fatalf("status = %q", wide)
	}
	m.status.recordContextUsage(12_300, 156_000)
	if got := plainStyledText(m.statusRow(120)); !strings.Contains(got, "12.3k/156k") {
		t.Fatalf("updated status = %q", got)
	}
}

func TestResumePickerOmitsAgents(t *testing.T) {
	store := testOpenMemoryStore(t, nil)
	ctx := context.Background()
	spawn := func(name, parent, description string) {
		session, err := store.Acquire(ctx, name, sessions.AcquireOptions{Parent: parent})
		if err != nil {
			t.Fatal(err)
		}
		metadata, err := session.GetMetadata(ctx)
		if err != nil {
			t.Fatal(err)
		}
		metadata.Description = description
		if err := session.SetMetadata(ctx, metadata); err != nil {
			t.Fatal(err)
		}
		if err := session.Close(); err != nil {
			t.Fatal(err)
		}
	}
	if err := testAcquireSession(t, store, "gamma").Close(); err != nil {
		t.Fatal(err)
	}
	spawn("epsilon", "gamma", "")
	spawn("delta", "gamma", "count files")
	r := newTabTestREPL(t, store, "current-work")

	values := func() []string {
		var out []string
		for _, item := range r.model.modal.filteredItems() {
			out = append(out, item.value)
		}
		return out
	}
	r.openSessionsPicker()
	m := r.model.modal
	if m == nil || m.width != 96 || m.nested() {
		t.Fatalf("expected compact flat picker: %#v", m)
	}
	if got := strings.Join(values(), " "); got != "current-work gamma" {
		t.Fatalf("root sessions = %q", got)
	}
	r.handleModalEvent(ui.Event{Type: ui.KeyboardEvent, ID: "<Right>"})
	if got := strings.Join(values(), " "); got != "current-work gamma" {
		t.Fatalf("Right exposed agents: %q", got)
	}
	text := plainStyledText(m.text(40, m.width))
	if strings.Contains(text, "agents") || strings.Contains(text, "count files") {
		t.Fatalf("agent content in picker: %q", text)
	}
	m.input.SetText("count")
	if len(m.filteredItems()) != 0 {
		t.Fatal("search exposed child session")
	}
}

// The picker lists the open workspaces first, in tab order, with what each
// is doing; a workspace with a live agent starts expanded and the agent that
// needs an approval leads. Saved sessions follow.
func TestSessionsPickerListsOpenWorkspacesFirstWithAgents(t *testing.T) {
	store := testOpenMemoryStore(t, nil)
	ctx := context.Background()
	for _, name := range []string{"older-saved", "newer-saved", "root"} {
		if err := testAcquireSession(t, store, name).Close(); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"idle-agent", "waiting-agent"} {
		child, err := store.Acquire(ctx, name, sessions.AcquireOptions{Parent: "root"})
		if err != nil {
			t.Fatal(err)
		}
		if err := child.Close(); err != nil {
			t.Fatal(err)
		}
	}
	r := newTabTestREPL(t, store, "root", "second")
	root := r.tabs[0]
	// Live agent tabs report to root without holding the screen.
	for _, name := range []string{"idle-agent", "waiting-agent"} {
		info, err := store.(sessions.ViewStore).ReadView(ctx, sessions.ViewTarget{Name: name}, "")
		if err != nil {
			t.Fatal(err)
		}
		r.tabs = append(r.tabs, &replTab{name: name, viewTarget: sessions.ViewTarget{ID: info.ID}, parent: root, parentName: root.name, model: newReplModel()})
	}
	r.showTab(0)
	r.tabs[1].model.busy = true
	r.tabs[1].model.state = turnfmt.StateStreaming
	r.tabs[3].model.approval = &approvalState{reply: make(chan []bool, 1)}
	r.openSessionsPicker()
	m := r.model.modal
	if m == nil || m.title != "Sessions" {
		t.Fatalf("picker = %#v", m)
	}
	var order []string
	for _, item := range m.filteredItems() {
		order = append(order, item.value)
	}
	if got := strings.Join(order, " "); got != "root second newer-saved older-saved" {
		t.Fatalf("picker order = %q", got)
	}
	labels := make(map[string]string)
	for _, item := range m.items {
		labels[item.value] = item.label
		if item.value == "second" && !strings.Contains(item.display, "fg:code") {
			t.Fatalf("open session is not bright: %q", item.display)
		}
		if strings.HasSuffix(item.value, "-saved") && (!strings.Contains(item.display, "fg:muted") || !strings.Contains(item.selectedDisplay, "fg:muted")) {
			t.Fatalf("closed session is not dim: %q", item.display)
		}
		if got := strings.Contains(item.display, "fg:accent"); got != (item.value == "root") {
			t.Fatalf("current highlight for %s = %t", item.value, got)
		}
		if item.nestDetail != "" {
			t.Fatalf("unexpected session details: %q", item.nestDetail)
		}
	}
	for value, want := range map[string]string{
		"root":          "current",
		"second":        "workspace 2 · streaming",
		"waiting-agent": "approval needed",
	} {
		if strings.Contains(labels[value], want) {
			t.Fatalf("%s row = %q, unexpected status %q", value, labels[value], want)
		}
	}
	if m.nested() {
		t.Fatal("agent nesting remains")
	}
}

func TestCtrlGShowsSessionsEvenWhenAgentNeedsApproval(t *testing.T) {
	store := testOpenMemoryStore(t, nil)
	if err := testAcquireSession(t, store, "root").Close(); err != nil {
		t.Fatal(err)
	}
	child, err := store.Acquire(context.Background(), "agent", sessions.AcquireOptions{Parent: "root"})
	if err != nil {
		t.Fatal(err)
	}
	if err := child.Close(); err != nil {
		t.Fatal(err)
	}
	r := newTabTestREPL(t, store, "root")
	root := r.tabs[0]
	tab := &replTab{name: "agent", parent: root, parentName: root.name, model: newReplModel()}
	r.tabs = append(r.tabs, tab)
	r.model.ed.SetText("draft")
	r.handleEvent(ui.Event{Type: ui.KeyboardEvent, ID: "<C-g>"})
	m := r.model.modal
	if m == nil || m.filteredItems()[m.selected].value != "root" {
		t.Fatalf("Ctrl-G without attention did not open on the current session: %#v", m)
	}
	r.closeModal()
	tab.model.approval = &approvalState{reply: make(chan []bool, 1)}
	r.handleEvent(ui.Event{Type: ui.KeyboardEvent, ID: "<C-g>"})
	m = r.model.modal
	if m == nil || m.filteredItems()[m.selected].value != "root" {
		t.Fatalf("Ctrl-G did not stay on the current session: %#v", m)
	}
	if r.model.ed.Text() != "draft" {
		t.Fatal("opening the picker changed the composer")
	}
}
