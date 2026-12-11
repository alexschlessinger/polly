package tui

import (
	"context"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/commands"
	"path/filepath"
	"strings"
	"testing"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/appconfig"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/engine"
)

func TestReplRenameCommand(t *testing.T) {
	store := testOpenDiskStore(t, filepath.Join(t.TempDir(), "polly.db"), nil)
	session := testAcquireAutoSession(t, store, "misty-vole")

	var replies []string
	var uiName string
	ctx := &commands.ReplCommandContext{
		Config:   &appconfig.Config{},
		State:    &engine.ConversationState{Session: session},
		Registry: commands.DefaultReplCommands,
		Reply:    func(line string) error { replies = append(replies, line); return nil },
		Managed:  &testManagedCommandUI{onSetContextName: func(name string) { uiName = name }},
	}

	handled, quit, err := commands.DefaultReplCommands.Dispatch("/rename my-project", ctx)
	if !handled || quit || err != nil {
		t.Fatalf("dispatch: handled=%v quit=%v err=%v", handled, quit, err)
	}
	name, err := session.GetName(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if name != "my-project" {
		t.Fatalf("session name = %q, want my-project", name)
	}
	if uiName != "my-project" {
		t.Fatalf("UI name = %q, want my-project", uiName)
	}
	if !testStoreExists(t, store, "my-project") || testStoreExists(t, store, "misty-vole") {
		t.Fatal("rename should update the SQLite catalog")
	}
	if len(replies) == 0 || !strings.Contains(replies[len(replies)-1], "my-project") {
		t.Fatalf("expected a confirmation reply, got %v", replies)
	}

	// Memory and disk sessions share the same rename behavior.
	memStore := testOpenMemoryStore(t, nil)
	memSession := testAcquireAutoSession(t, memStore, "default")
	ctx.State = &engine.ConversationState{Session: memSession}
	replies = nil
	if handled, _, err := commands.DefaultReplCommands.Dispatch("/rename memory-name", ctx); !handled || err != nil {
		t.Fatalf("mem dispatch: handled=%v err=%v", handled, err)
	}
	if !testStoreExists(t, memStore, "memory-name") || testStoreExists(t, memStore, "default") {
		t.Fatal("memory rename should update the same SQLite catalog")
	}
	if len(replies) == 0 || !strings.Contains(replies[0], "memory-name") {
		t.Fatalf("expected rename confirmation, got %v", replies)
	}
}
