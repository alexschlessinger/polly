package tui

import (
	"bytes"
	"fmt"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/appconfig"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/commands"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/engine"
	"strings"
	"testing"

	"github.com/alexschlessinger/pollytool/messages"
)

func TestContextCommandOpensPopupWithoutTranscriptOutput(t *testing.T) {
	for _, busy := range []bool{false, true} {
		t.Run(fmt.Sprintf("busy=%t", busy), func(t *testing.T) {
			store := testOpenMemoryStore(t, nil)
			session := testAcquireSession(t, store, "context-command")
			testAddMessage(t, session, messages.ChatMessage{Role: messages.MessageRoleUser, Content: "question"})
			r := newManagedREPL(&appconfig.Config{}, "context-command", 0, 0)
			r.state = &engine.ConversationState{Session: session, Settings: appconfig.Settings{SystemPrompt: "test persona"}}
			m := r.model
			m.busy = busy
			m.appendLine("existing transcript")
			before := m.fullTranscript()
			m.ed.SetText("/context")
			m.mu.Lock()
			quit := r.submitComposerLocked()
			m.mu.Unlock()
			panel := r.focusedPanelModal()
			if quit || m.modal != nil || panel == nil || panel.title != "Context" || panel.context == nil {
				t.Fatalf("/context did not open the live popup: quit=%t modal=%+v panel=%+v", quit, m.modal, panel)
			}
			t.Cleanup(r.closePanels)
			if m.fullTranscript() != before || len(testSessionHistory(t, session)) != 1 {
				t.Fatal("opening Context added output or changed durable history")
			}
			if m.ed.Text() != "" || m.busy != busy || len(m.queue) != 0 {
				t.Fatal("Context did not run immediately without affecting the active turn")
			}
		})
	}
}

func TestContextCommandTextAndLineFallback(t *testing.T) {
	store := testOpenMemoryStore(t, nil)
	session := testAcquireSession(t, store, "context-report")
	testAddMessage(t, session, messages.ChatMessage{Role: messages.MessageRoleUser, Content: "question"})
	state := &engine.ConversationState{
		Session: session, DisplayContract: "terminal markdown",
		Settings: appconfig.Settings{Model: "openai/test", MaxHistoryTokens: 100_000, SystemPrompt: "test persona"},
	}
	for _, managed := range []bool{false, true} {
		for _, command := range []string{"/context", "/context text", "/context other", "/context text extra"} {
			t.Run(fmt.Sprintf("managed=%t/%s", managed, command), func(t *testing.T) {
				var output bytes.Buffer
				ctx := commands.NewWriterReplCommandContext(&appconfig.Config{}, state, &output)
				opened := false
				if managed {
					ctx.Managed = &testManagedCommandUI{
						onOpenContextPopover: func() { opened = true },
						onLastTurnSummary:    func() string { return "1.0s · 100 in / 20 out · $0.01" },
					}
				}
				want := strings.Join(commands.ContextDetails(ctx), "\n") + "\n"
				handled, quit, err := commands.DefaultReplCommands.Dispatch(command, ctx)
				if !handled || quit || err != nil {
					t.Fatalf("dispatch = %t, %t, %v", handled, quit, err)
				}
				wantPopup := managed && command == "/context"
				if opened != wantPopup {
					t.Fatalf("opened popup = %t, want %t", opened, wantPopup)
				}
				switch {
				case wantPopup:
					want = ""
				case command != "/context" && command != "/context text":
					want = "usage: /context [text]\n"
				default:
					fields := []string{"context: context-report", "display: terminal markdown", "model: test", "requests carry:", "transcript: 1 msg", "tool calls: 0"}
					if managed {
						fields = append(fields, "last turn: 1.0s · 100 in / 20 out · $0.01")
					}
					for _, field := range fields {
						if !strings.Contains(output.String(), field) {
							t.Fatalf("report missing %q: %s", field, output.String())
						}
					}
				}
				if output.String() != want {
					t.Fatalf("output = %q, want %q", output.String(), want)
				}
			})
		}
	}
}

func TestContextCommandHelpAndCompletion(t *testing.T) {
	for _, input := range []string{"/context ", "/context t", "/context text"} {
		got, matches, ok := commands.DefaultReplCommands.Complete(input, nil)
		if !ok || got != "/context text" || len(matches) != 1 || matches[0] != got {
			t.Fatalf("complete %q = %q, %v, %t", input, got, matches, ok)
		}
	}
	for _, input := range []string{"/context other", "/context text "} {
		if _, _, ok := commands.DefaultReplCommands.Complete(input, nil); ok {
			t.Fatalf("offered unsupported completion for %q", input)
		}
	}
	help := strings.Join(commands.DefaultReplCommands.HelpFor("/context"), "\n")
	for _, want := range []string{"usage: /context [text]", "popup", "full report", "line mode"} {
		if !strings.Contains(help, want) {
			t.Fatalf("help missing %q: %s", want, help)
		}
	}
	for _, command := range []string{"/context", "/context text"} {
		if !commands.DefaultReplCommands.BusySafeCommand(command) {
			t.Fatalf("%s is not available during a turn", command)
		}
	}
}
