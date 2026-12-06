package main

import (
	"fmt"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/appconfig"
	"sync"
	"testing"
	"time"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/style"
	"github.com/alexschlessinger/pollytool/messages"
	"github.com/alexschlessinger/pollytool/sessions"
)

// TestThemeApplyConcurrentWithTurnAndChildViews exercises the two off-event-loop
// paths that parse styled cells while the event loop applies theme updates:
//   - scrolled-up gotuiTurnUI.AppendToolEnd -> mutateAnchored -> transcriptRows
//   - background prepareChildDisplay -> renderPendingMarkdown + transcriptRows
func TestThemeApplyConcurrentWithTurnAndChildViews(t *testing.T) {
	t.Cleanup(func() { style.Apply(style.DefaultTheme()) })

	alt, err := style.ParseTheme("race-alt", []byte(`{"colors":{"accent":"#336699","muted":"#667788","ok":"#228844","err":"#cc3333","code":"#dddddd"}}`))
	if err != nil {
		t.Fatal(err)
	}
	def := style.DefaultTheme()

	cfg := &appconfig.Config{Launch: appconfig.Settings{Model: "openai/gpt-4o"}}
	m := newReplModel()
	m.followBottom = false
	m.scrollAnchor = 0
	m.appendUserPrompt("inspect this")
	for i := range 6 {
		m.appendNoticeLine(fmt.Sprintf("history line %d", i))
	}
	tui := &gotuiTurnUI{model: m, config: cfg, turnID: 1}
	m.turnID = 1
	m.busy = true

	childView := &sessions.SessionView{
		ID:       "child-1",
		Revision: "rev-1",
		Metadata: &sessions.Metadata{Name: "child-1", Parent: "root", Model: "openai/gpt-4o"},
		History: []messages.ChatMessage{
			{Role: messages.MessageRoleUser, Content: "check table"},
			{Role: messages.MessageRoleAssistant, Content: "| ColA | ColB |\n| --- | --- |\n| `val1` | **val2** |\n"},
		},
	}

	stop := make(chan struct{})
	var wg sync.WaitGroup

	// Turn goroutine: scrolled-up tool starts/ends trigger mutateAnchored -> transcriptRows.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			call := messages.ChatMessageToolCall{
				ID:        fmt.Sprintf("call-%d", i),
				Name:      "read_file",
				Arguments: `{"path":"main.go"}`,
			}
			tui.AppendToolStart([]messages.ChatMessageToolCall{call})
			tui.AppendToolEnd(call, "package main\nfunc main() {}\n", 10*time.Millisecond, nil)
		}
	}()

	// Background child-view loader: prepareChildDisplay -> markdown table + transcriptRows.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			_ = prepareChildDisplay(childView, cfg, 60)
		}
	}()

	// Event loop applying themes concurrently.
	for i := range 60 {
		if i%2 == 0 {
			style.Apply(alt)
		} else {
			style.Apply(def)
		}
	}
	close(stop)
	wg.Wait()
}
