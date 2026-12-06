package lineui

import (
	"fmt"
	"strings"
	"testing"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/style"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/testutil"
	"github.com/alexschlessinger/pollytool/messages"
	"github.com/alexschlessinger/pollytool/sessions"
	ui "github.com/metaspartan/gotui/v5"
)

func bashCall(id, command string) messages.ChatMessageToolCall {
	return messages.ChatMessageToolCall{ID: id, Name: "bash", Arguments: fmt.Sprintf(`{"command":%q}`, command)}
}

func plainStyledText(s string) string {
	var rendered strings.Builder
	for _, c := range style.ParseCells(s, ui.NewStyle(ui.ColorWhite)) {
		if c.Rune != '\u200b' {
			rendered.WriteRune(c.Rune)
		}
	}
	return rendered.String()
}

func writeImageFixture(t *testing.T, path string, width, height int) {
	t.Helper()
	testutil.WriteImageFixture(t, path, width, height)
}

func portablePNGBase64Size(t *testing.T, encodedSize int) string {
	t.Helper()
	return testutil.PortablePNGBase64Size(t, encodedSize)
}

func testOpenDiskStore(t *testing.T, path string, metadata *sessions.Metadata) sessions.SessionStore {
	t.Helper()
	return testutil.OpenDiskStore(t, path, metadata)
}

func testAcquireSession(t *testing.T, store sessions.SessionStore, name string) sessions.Session {
	t.Helper()
	return testutil.AcquireSession(t, store, name)
}

func testAddMessages(t *testing.T, session sessions.Session, msgs []messages.ChatMessage) {
	t.Helper()
	testutil.AddMessages(t, session, msgs)
}

func testSessionHistory(t *testing.T, session sessions.Session) []messages.ChatMessage {
	t.Helper()
	return testutil.SessionHistory(t, session)
}

func carries(msgs []messages.ChatMessage, marker string) bool {
	for _, msg := range msgs {
		if strings.Contains(msg.Content, marker) {
			return true
		}
		for _, part := range msg.Parts {
			if strings.Contains(part.Text, marker) {
				return true
			}
		}
	}
	return false
}
