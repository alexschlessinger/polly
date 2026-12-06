package tui

import (
	"context"
	"fmt"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/appconfig"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/engine"
	"image"
	"strings"
	"testing"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/turnfmt"
	"github.com/alexschlessinger/pollytool/llm"
	"github.com/alexschlessinger/pollytool/messages"
	"github.com/alexschlessinger/pollytool/tools"
	"github.com/alexschlessinger/pollytool/tools/sandbox"
	rw "github.com/mattn/go-runewidth"
	ui "github.com/metaspartan/gotui/v5"
)

func TestContextStatusPopoverShowsMessageCountsWithoutChangingConversation(t *testing.T) {
	withDisplayTTY(t)
	r, screen := affordanceTestREPL(t)
	store := testOpenMemoryStore(t, nil)
	session := testAcquireSession(t, store, "ctx")
	testAddMessages(t, session, []messages.ChatMessage{
		{Role: messages.MessageRoleUser, Content: "question"},
		{Role: messages.MessageRoleAssistant, Content: "answer"},
	})
	r.state = &engine.ConversationState{Session: session, Settings: appconfig.Settings{Model: "openai/test", MaxHistoryTokens: 256_000}}
	m := r.model
	m.status.recordContextUsage(12_300, 1_000_000)
	m.status.contextBudget = &turnfmt.BudgetDetails{Window: 1_000_000, Input: 936_000, Response: 64_000}
	m.appendLine("existing transcript")
	m.ed.SetText("unfinished draft")
	m.busy = true // Inspecting usage must also work during a turn.
	before := m.fullTranscript()
	r.render()
	f := m.status.contextField
	_, height := screen.Size()
	point := image.Pt(f.X, height-1)
	hoverAt(t, r, point)
	if m.modal != nil || strings.TrimSpace(underlinedRun(t, screen, height-1)) != "12.3k/1.0M" {
		t.Fatal("context hover did not expose the readout as a click target")
	}
	click := mouseEvent("<MouseLeft>", point)
	r.handleEvent(click)
	r.render()
	modal := r.focusedPanelModal()
	if modal == nil || modal.title != "Context" || m.modal != nil {
		t.Fatal("context click did not open its popover")
	}
	if got := strings.Join(strings.Fields(strings.Join(modal.details, "\n")), " "); !strings.Contains(got, "user 1 · ~") || !strings.Contains(got, "system 1 · ~") || !strings.Contains(got, "session cache: unknown") {
		t.Fatalf("popover message counts = %q", got)
	}
	for _, want := range []string{"window: 1.0M", "input budget: 936k", "compacts at: 842k (90%)", "output limit: 64.0k", "compaction model: session model", "request: 12.3k (provider count)", "requests carry:", "transcript: 2 msgs"} {
		if !strings.Contains(strings.Join(modal.details, "\n"), want) {
			t.Fatalf("missing %q in %v", want, modal.details)
		}
	}
	if modal.bounds.Max != image.Pt(100, r.frameLayoutFor(100, height).transcriptHeight) {
		t.Fatalf("popover is not anchored above the composer: %v", modal.bounds)
	}
	// It stands beside the conversation: typing goes on in the composer, and
	// a click on the popover brings the keys back to it.
	r.handleEvent(ui.Event{Type: ui.KeyboardEvent, ID: "x"})
	if r.focusedPanelModal() != nil || r.panes.floatOf(floatContext) == nil || m.ed.Text() != "unfinished draftx" {
		t.Fatalf("typing did not go on in the composer beside the popover: focused %v, draft %q", r.focusedPanelModal(), m.ed.Text())
	}
	r.handleEvent(ui.Event{Type: ui.KeyboardEvent, ID: "<Backspace>"})
	r.handleEvent(mouseEvent("<MouseLeft>", modal.listBounds.Min))
	if r.focusedPanelModal() != modal {
		t.Fatal("clicking detail text did not give the popover the keys")
	}
	r.handleEvent(ui.Event{Type: ui.KeyboardEvent, ID: "<Escape>"})
	if r.focusedPanelModal() != nil || r.panes.floatOf(floatContext) != nil {
		t.Fatal("Escape did not close the popover")
	}
	r.handleEvent(click)
	r.render()
	// A click elsewhere is for what is clicked, and leaves the popover up.
	r.handleEvent(mouseEvent("<MouseLeft>", image.Pt(0, 0)))
	if r.panes.floatOf(floatContext) == nil || r.focusedPanelModal() != nil {
		t.Fatalf("a click on the conversation closed the popover or left it the keys: %v", r.focusedPanelModal())
	}
	r.handleEvent(click)
	if r.panes.floatOf(floatContext) != nil {
		t.Fatal("clicking the readout again did not close the popover")
	}
	if m.ed.Text() != "unfinished draft" || m.fullTranscript() != before || !m.busy || len(testSessionHistory(t, session)) != 2 {
		t.Fatalf("popover changed the draft (%q), transcript (%t), active turn (%t), or durable conversation", m.ed.Text(), m.fullTranscript() == before, m.busy)
	}
	m.statusRow(8)
	if m.status.contextField.Cols != 0 {
		t.Fatal("hidden context readout retained a click target")
	}
}

func TestContextPopoverScrollsOnShortTerminal(t *testing.T) {
	withDisplayTTY(t)
	r, screen := affordanceTestREPL(t)
	store := testOpenMemoryStore(t, nil)
	session := testAcquireSession(t, store, "ctx")
	r.state = &engine.ConversationState{Session: session, Settings: appconfig.Settings{MaxHistoryTokens: 256_000}}
	r.OpenContextPopover()
	r.render()
	screen.SetSize(28, 10)
	r.render()
	m := r.focusedPanelModal()
	if !m.bounds.In(image.Rect(0, 0, 28, 9)) || r.panelScrollbar.thumb.Empty() {
		t.Fatalf("resized popover bounds=%v scrollbar=%v", m.bounds, r.panelScrollbar)
	}
	for _, item := range m.items {
		if rw.StringWidth(item.label) > m.bounds.Dx()-2 {
			t.Fatalf("detail exceeded the popover width: %q", item.label)
		}
	}
	r.handleEvent(ui.Event{Type: ui.KeyboardEvent, ID: "<End>"})
	r.render()
	if m.top == 0 || !strings.Contains(plainStyledText(panelPage(r, floatContext).Text), "stored") {
		t.Fatalf("cannot scroll to the final detail: %q", panelPage(r, floatContext).Text)
	}
	r.handleEvent(ui.Event{Type: ui.KeyboardEvent, ID: "<Enter>"})
	if r.focusedPanelModal() != nil || r.panes.floatOf(floatContext) != nil {
		t.Fatal("Enter did not dismiss the popover")
	}
}

func TestContextStatsIncludesComposedSystemAndSessionCache(t *testing.T) {
	r := newManagedREPL(&appconfig.Config{}, "ctx", 0, 0)
	store := testOpenMemoryStore(t, nil)
	session := testAcquireSession(t, store, "ctx")
	first := cacheMessage(100, 0, true)
	second := cacheMessage(300, 300, true)
	history := []messages.ChatMessage{
		{Role: messages.MessageRoleSystem, Content: "custom persona"},
		{Role: messages.MessageRoleUser, Content: "one"}, first,
		{Role: messages.MessageRoleUser, Content: "two"}, second,
	}
	testAddMessages(t, session, history)
	r.state = &engine.ConversationState{Session: session, Settings: appconfig.Settings{SystemPrompt: "custom persona"}}
	details, err := engine.ContextStats(context.Background(), r.config, r.state, testSessionHistory(t, r.state.Session))
	if err != nil {
		t.Fatal(err)
	}
	got := strings.Join(details, "\n")
	for _, want := range []string{"user       2 · ~", "assistant  2 · ~", "tool       0 · ~0 tokens", "system     1 · ~", "session cache: 75% cache hit"} {
		if !strings.Contains(got, want) {
			t.Fatalf("missing %q: %s", want, got)
		}
	}
	if strings.Contains(details[4], "~0 tokens") {
		t.Fatal("system estimate is empty")
	}
	stored := testSessionHistory(t, session)
	if len(stored) != len(history) || stored[0].Content != "custom persona" {
		t.Fatal("inspector modified durable history")
	}
	r.config.SchemaPath = "schema.json"
	details, err = engine.ContextStats(context.Background(), r.config, r.state, testSessionHistory(t, r.state.Session))
	if err != nil {
		t.Fatal(err)
	}
	if details[4] == strings.Split(got, "\n")[4] {
		t.Fatal("system estimate did not include generated guidance")
	}
}

func TestContextStatsCountsSandboxContextWithStructuredOutput(t *testing.T) {
	r := newManagedREPL(&appconfig.Config{SchemaPath: "schema.json"}, "ctx", 0, 0)
	store := testOpenMemoryStore(t, nil)
	session := testAcquireSession(t, store, "ctx")
	history := []messages.ChatMessage{{Role: messages.MessageRoleSystem, Content: "custom persona"}, {Role: messages.MessageRoleUser, Content: "hello"}}
	testAddMessages(t, session, history)
	registry := tools.NewToolRegistry(nil, tools.WithSandboxFactory(sandbox.New, sandbox.Config{}))
	defer registry.Close()
	r.state = &engine.ConversationState{Session: session, ToolRegistry: registry, Settings: appconfig.Settings{SystemPrompt: "custom persona"}}
	model := &captureCompletionLLM{response: messages.ChatMessage{Role: messages.MessageRoleAssistant, Content: "{}", StopReason: messages.StopReasonEndTurn}}
	agent := llm.NewAgent(model, registry, llm.AgentConfig{})
	defer agent.Close()
	if _, err := agent.Run(context.Background(), &llm.CompletionRequest{Messages: history, ResponseSchema: &llm.Schema{Raw: map[string]any{"type": "object"}}}, nil); err != nil {
		t.Fatal(err)
	}
	details, err := engine.ContextStats(context.Background(), r.config, r.state, testSessionHistory(t, r.state.Session))
	if err != nil {
		t.Fatal(err)
	}
	want := fmt.Sprintf("system     1 · ~%s tokens", turnfmt.HumanizeTokens(llm.EstimateMessageTokens(model.request[0])))
	if details[4] != want {
		t.Fatalf("inspector = %q, actual request = %q", details[4], want)
	}
	if got := testSessionHistory(t, session); len(got) != 2 || got[0].Content != "custom persona" {
		t.Fatal("inspector persisted runtime context")
	}
}
