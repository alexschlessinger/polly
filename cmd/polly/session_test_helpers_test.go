package main

import (
	"testing"

	"github.com/alexschlessinger/pollytool/artifacts"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/testutil"
	"github.com/alexschlessinger/pollytool/messages"
	"github.com/alexschlessinger/pollytool/sessions"
)

func testArtifactStore(t *testing.T) artifacts.Store { t.Helper(); return testutil.ArtifactStore(t) }
func testOpenMemoryStore(t *testing.T, m *sessions.Metadata) sessions.SessionStore {
	t.Helper()
	return testutil.OpenMemoryStore(t, m)
}
func testOpenDiskStore(t *testing.T, p string, m *sessions.Metadata) sessions.SessionStore {
	t.Helper()
	return testutil.OpenDiskStore(t, p, m)
}
func testAcquireSession(t *testing.T, s sessions.SessionStore, n string) sessions.Session {
	t.Helper()
	return testutil.AcquireSession(t, s, n)
}
func testAcquireAutoSession(t *testing.T, s sessions.SessionStore, n string) sessions.Session {
	t.Helper()
	return testutil.AcquireAutoSession(t, s, n)
}
func testSessionHistory(t *testing.T, s sessions.Session) []messages.ChatMessage {
	t.Helper()
	return testutil.SessionHistory(t, s)
}
func testAddMessage(t *testing.T, s sessions.Session, m messages.ChatMessage) {
	t.Helper()
	testutil.AddMessage(t, s, m)
}
func testAddMessages(t *testing.T, s sessions.Session, m []messages.ChatMessage) {
	t.Helper()
	testutil.AddMessages(t, s, m)
}
func testStoreExists(t *testing.T, s sessions.SessionStore, n string) bool {
	t.Helper()
	return testutil.StoreExists(t, s, n)
}
