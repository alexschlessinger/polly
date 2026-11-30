package sessions

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alexschlessinger/pollytool/messages"
)

// A live named-session TTL governs named sessions with no TTL of their own, wherever
// expiry is checked, and a change needs no session to be opened.
func TestNamedSessionTTLIsReadLive(t *testing.T) {
	ctx := context.Background()
	var live atomic.Int64
	store, err := OpenStore(StoreConfig{
		Mode:            ModeMemory,
		AutoSessionTTL:  24 * time.Hour,
		NamedSessionTTL: func() time.Duration { return time.Duration(live.Load()) },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })

	// Idle for an hour: a plain named session, one with its own TTL, and an auto one.
	seed := func(name string, options AcquireOptions, ownTTL time.Duration) {
		t.Helper()
		session, err := store.Acquire(ctx, name, options)
		if err != nil {
			t.Fatal(err)
		}
		if err := session.AddMessage(ctx, messages.ChatMessage{Role: messages.MessageRoleUser, Content: "hello"}); err != nil {
			t.Fatal(err)
		}
		if ownTTL > 0 {
			metadata, err := session.GetMetadata(ctx)
			if err != nil {
				t.Fatal(err)
			}
			metadata.TTL = ownTTL
			if err := session.SetMetadata(ctx, metadata); err != nil {
				t.Fatal(err)
			}
		}
		id := session.(*sqliteSession).id
		if err := session.Close(); err != nil {
			t.Fatal(err)
		}
		backdateSession(t, store, id)
	}
	seed("plain", AcquireOptions{}, 0)
	seed("own", AcquireOptions{}, 24*time.Hour)
	seed("auto", AcquireOptions{Auto: true}, 0)

	visible := func(name string) bool {
		t.Helper()
		_, err := store.ReadView(ctx, ViewTarget{Name: name}, "")
		if err != nil && !errors.Is(err, ErrSessionNotFound) {
			t.Fatal(err)
		}
		return err == nil
	}
	exists := func(name string) bool {
		t.Helper()
		ok, err := store.Exists(ctx, name)
		if err != nil {
			t.Fatal(err)
		}
		return ok
	}
	history := func(name string) int {
		t.Helper()
		session, err := store.Acquire(ctx, name, AcquireOptions{})
		if err != nil {
			t.Fatal(err)
		}
		defer session.Close()
		msgs, err := session.GetHistory(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return len(msgs)
	}

	// Zero never expires.
	if err := store.Expire(ctx); err != nil {
		t.Fatal(err)
	}
	if !visible("plain") || !exists("plain") {
		t.Fatal("a named session expired with no TTL in force")
	}

	// A TTL longer than the idle time keeps it; nothing was opened to apply it.
	live.Store(int64(2 * time.Hour))
	if err := store.Expire(ctx); err != nil {
		t.Fatal(err)
	}
	if !visible("plain") {
		t.Fatal("a named session expired before the live TTL passed")
	}

	// A shorter one hides it from views at once, and leaves the others alone.
	live.Store(int64(10 * time.Minute))
	if visible("plain") {
		t.Fatal("a view still showed a session idle past the live TTL")
	}
	if !visible("own") || !visible("auto") {
		t.Fatal("the live TTL reached a session with a TTL of its own")
	}

	// Lengthening it again rescues the session: it was never opened in between.
	live.Store(int64(2 * time.Hour))
	if got := history("plain"); got != 1 {
		t.Fatalf("history after the TTL was lengthened = %d messages, want 1", got)
	}
	// history's Acquire leaves the idle clock alone only if it wrote nothing; backdate again.
	plain, err := store.Acquire(ctx, "plain", AcquireOptions{})
	if err != nil {
		t.Fatal(err)
	}
	plainID := plain.(*sqliteSession).id
	if err := plain.Close(); err != nil {
		t.Fatal(err)
	}
	backdateSession(t, store, plainID)

	// Acquire retires it under the shorter TTL, and the sweep deletes only it.
	live.Store(int64(10 * time.Minute))
	if got := history("plain"); got != 0 {
		t.Fatalf("Acquire served %d stale messages past the live TTL", got)
	}
	seed("swept", AcquireOptions{}, 0)
	if err := store.Expire(ctx); err != nil {
		t.Fatal(err)
	}
	if exists("swept") {
		t.Fatal("the sweep kept a session idle past the live TTL")
	}
	if !exists("own") || !exists("auto") {
		t.Fatal("the sweep deleted a session the live TTL does not govern")
	}
}
