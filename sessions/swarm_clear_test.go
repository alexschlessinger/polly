package sessions

import (
	"errors"
	"testing"

	"github.com/alexschlessinger/pollytool/artifacts"
	"github.com/alexschlessinger/pollytool/messages"
)

func TestClearWithSwarm(t *testing.T) {
	for _, mode := range []StoreMode{ModeMemory, ModeDisk} {
		t.Run(modeName(mode, "disk"), func(t *testing.T) {
			ctx := t.Context()
			store, path := openTestStore(t, mode, nil, 0)
			root := acquireNamed(t, store, "project")
			create := func(name string, options AcquireOptions) Session {
				t.Helper()
				s, err := store.Create(ctx, name, options, nil)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = s.Close() })
				return s
			}
			chat := create("chat", AcquireOptions{})
			linked := create("linked", AcquireOptions{Parent: "project"})
			worker := create("worker", AcquireOptions{Parent: "project", Member: true})
			sibling := create("editor", AcquireOptions{Parent: "chat", Member: true})
			coord := root.(CoordinationSession)
			clearer := root.(SwarmClearer)
			chatID := chat.(ViewIdentity).ViewID()
			if err := chat.(CoordinationSession).UpdateCoordination(ctx, setRecord("task", "review", `"sibling"`)); err != nil {
				t.Fatal(err)
			}
			blob, err := worker.ArtifactStore().Put(ctx, artifacts.Blob{Kind: artifacts.KindText, Data: []byte("pending review")})
			if err != nil {
				t.Fatal(err)
			}
			if err := worker.(CoordinationSession).UpdateCoordination(ctx, func(c *CoordinationState) error {
				c.Pins = []string{blob.ID}
				return setRecord("task", "review", `"mine"`)(c)
			}); err != nil {
				t.Fatal(err)
			}
			if err := coord.UpdateCoordination(ctx, func(c *CoordinationState) error {
				c.Append = messages.User("before")
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			check := func(store *SQLiteStore, expect bool) {
				t.Helper()
				v, err := store.ReadCoordinationView(ctx, coord.ViewID())
				if err != nil || (len(v.Records["task"]) != 0) != expect {
					t.Fatalf("records: %+v %v", v, err)
				}
				view, err := store.ReadView(ctx, ViewTarget{ID: coord.ViewID()}, "")
				if err != nil || (len(view.History) != 0) != expect {
					t.Fatalf("history: %+v %v", view, err)
				}
				other, err := store.ReadCoordinationView(ctx, chatID)
				if err != nil || string(other.Records["task"]["review"]) != `"sibling"` {
					t.Fatalf("sibling state: %+v %v", other, err)
				}
				for name, want := range map[string]bool{"worker": expect, "chat": true, "editor": true, "linked": true} {
					if exists, err := store.Exists(ctx, name); err != nil || exists != want {
						t.Fatalf("session %s: %v %v", name, exists, err)
					}
				}
			}
			check(store, true)
			if err := worker.(SwarmClearer).ClearWithSwarm(ctx); err == nil {
				t.Fatal("worker cleared its own family")
			}
			if err := clearer.ClearWithSwarm(ctx); !errors.Is(err, ErrSessionInUse) {
				t.Fatalf("reset with a live worker: %v", err)
			}
			check(store, true)
			if h, err := HistorySnapshot(ctx, root); err != nil || len(h) != 1 || h[0].Content != "before" {
				t.Fatalf("history before reset: %v %v", h, err)
			}
			if err := worker.Close(); err != nil {
				t.Fatal(err)
			}
			// With no live workers, only the root check prevents a linked
			// conversation from clearing its parent's coordination records.
			if err := linked.(SwarmClearer).ClearWithSwarm(ctx); err == nil {
				t.Fatal("linked chat cleared its parent's swarm")
			}
			check(store, true)
			if err := clearer.ClearWithSwarm(ctx); err != nil {
				t.Fatal(err)
			}
			check(store, false)
			if _, r, err := coord.OpenPublishedArtifact(ctx, blob.ID); err == nil || r != nil {
				t.Fatal("publication survived reset")
			}
			if h, err := HistorySnapshot(ctx, root); err != nil || len(h) != 0 {
				t.Fatalf("cached history after reset: %v %v", h, err)
			}
			if err := clearer.ClearWithSwarm(ctx); err != nil {
				t.Fatal(err)
			}
			if err := sibling.Close(); err != nil {
				t.Fatal(err)
			}
			if err := chat.Close(); err != nil {
				t.Fatal(err)
			}
			if err := root.Close(); err != nil {
				t.Fatal(err)
			}
			if mode == ModeDisk {
				if err := store.Close(); err != nil {
					t.Fatal(err)
				}
				store, err = OpenStore(StoreConfig{Mode: ModeDisk, Path: path})
				if err != nil {
					t.Fatal(err)
				}
				defer store.Close()
			}
			check(store, false)
			reopened := acquireNamed(t, store, "project")
			if err := reopened.(CoordinationSession).UpdateCoordination(ctx, setRecord("task", "review", `"new"`)); err != nil {
				t.Fatal(err)
			}
			if err := reopened.Clear(ctx); err != nil {
				t.Fatal(err)
			}
			state, err := reopened.(CoordinationSession).ReadCoordination(ctx)
			if err != nil || string(state.Records["task"]["review"]) != `"new"` {
				t.Fatalf("ordinary Clear changed records: %+v %v", state, err)
			}
		})
	}
}

func TestClearWithSwarmRefusesNestedWorker(t *testing.T) {
	ctx := t.Context()
	store, _ := openTestStore(t, ModeMemory, nil, 0)
	root := acquireNamed(t, store, "parent")
	if err := root.AddMessages(ctx, messages.User("before")); err != nil {
		t.Fatal(err)
	}
	worker, err := store.Create(ctx, "worker", AcquireOptions{Parent: "parent", Member: true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	child, err := store.Create(ctx, "nested", AcquireOptions{Parent: "worker"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := child.Close(); err != nil {
		t.Fatal(err)
	}
	if err := worker.Close(); err != nil {
		t.Fatal(err)
	}
	if err := root.(SwarmClearer).ClearWithSwarm(ctx); err == nil || errors.Is(err, ErrSessionInUse) {
		t.Fatalf("reset with nested worker: %v", err)
	}
	for _, name := range []string{"worker", "nested"} {
		if exists, err := store.Exists(ctx, name); err != nil || !exists {
			t.Fatalf("lost %s: %v", name, err)
		}
	}
	if h, err := HistorySnapshot(ctx, root); err != nil || len(h) != 1 {
		t.Fatalf("lost root history: %v %v", h, err)
	}
}
