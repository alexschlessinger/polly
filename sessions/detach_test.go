package sessions

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/alexschlessinger/pollytool/artifacts"
	"github.com/alexschlessinger/pollytool/messages"
)

func TestDetachFromParent(t *testing.T) {
	for _, mode := range []StoreMode{ModeMemory, ModeDisk} {
		t.Run(modeName(mode, "disk"), func(t *testing.T) {
			ctx := t.Context()
			check := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			s, path := openTestStore(t, mode, nil, 0)
			p := acquireNamed(t, s, "project")
			parent := p.(ViewIdentity).ViewID()
			c, err := s.Create(ctx, "chat", AcquireOptions{Parent: "project"}, func(md *Metadata) {
				md.Title, md.TitleSource = "Level design", TitleSourceAgent
				md.Model = "example"
			})
			check(err)
			id := c.(ViewIdentity).ViewID()
			child, err := s.Create(ctx, "agent", AcquireOptions{Parent: "chat"}, func(md *Metadata) { md.SpawnCallID = "delegate" })
			check(err)
			childID := child.(ViewIdentity).ViewID()
			check(child.AddMessages(ctx, messages.User("child")))
			check(child.Close())
			if err := s.DetachFromParent(ctx, childID, id, ""); err == nil {
				t.Fatal("detached a spawned child")
			}
			managed, err := s.Create(ctx, "managed", AcquireOptions{Parent: "project"}, func(md *Metadata) { md.ExecutionContext = "private" })
			check(err)
			managedID := managed.(ViewIdentity).ViewID()
			check(managed.Close())
			if err := s.DetachFromParent(ctx, managedID, parent, ""); err == nil {
				t.Fatal("detached a managed execution context")
			}
			check(c.AddMessages(ctx, messages.User("original")))
			check(c.(TodoSession).AddTodo(ctx, "playtest"))
			ref, err := c.ArtifactStore().Put(ctx, artifacts.Blob{Kind: artifacts.KindText, Data: []byte("evidence")})
			check(err)
			md, err := c.GetMetadata(ctx)
			check(err)
			state, err := c.(CoordinationSession).ReadCoordination(ctx)
			check(err)
			if state.ParentID != parent {
				t.Fatal("expected linked family")
			}
			if err := s.DetachFromParent(ctx, id, parent, "root"); !errors.Is(err, ErrSessionInUse) {
				t.Fatalf("open handle: %v", err)
			}
			check(c.Close())
			if err := s.DetachFromParent(ctx, id, childID, "root"); !errors.Is(err, ErrSessionNotFound) {
				t.Fatalf("wrong parent: %v", err)
			}
			if err := s.DetachFromParent(ctx, id, parent, "project"); !errors.Is(err, ErrSessionExists) {
				t.Fatalf("name collision: %v", err)
			}
			before, err := s.ReadView(ctx, ViewTarget{Name: "chat"}, "")
			check(err)
			if before.ParentID != parent || before.ID != id {
				t.Fatal("failed migration broke the link")
			}
			check(s.DetachFromParent(ctx, id, parent, "root"))
			if err := s.DetachFromParent(ctx, id, parent, "second"); !errors.Is(err, ErrSessionNotFound) {
				t.Fatalf("replayed detach: %v", err)
			}
			check(p.Close())
			check(s.Delete(ctx, "project"))
			if mode == ModeDisk {
				check(s.Close())
				s, err = OpenStore(StoreConfig{Mode: ModeDisk, Path: path})
				check(err)
				defer s.Close()
			}
			after, err := s.ReadView(ctx, ViewTarget{ID: id}, before.Revision)
			check(err)
			if after.Unchanged || after.ParentID != "" || after.Metadata.Parent != "" || after.Metadata.Name != "root" || after.Metadata.Title != md.Title || after.Metadata.Model != md.Model || !after.Metadata.Created.Equal(md.Created) || !after.Metadata.LastUsed.Equal(md.LastUsed) || len(after.History) != 1 || after.History[0].Content != "original" {
				t.Fatalf("identity or history changed: %+v", after)
			}
			if got := string(readArtifact(t, after.Artifacts, ref.ID)); got != "evidence" {
				t.Fatalf("lost artifact: %q", got)
			}
			agent, err := s.ReadView(ctx, ViewTarget{Parent: "root", SpawnCallID: "delegate"}, "")
			check(err)
			if agent.ID != childID || agent.ParentID != id || agent.Metadata.Parent != "root" || len(agent.History) != 1 {
				t.Fatalf("lost child: %+v", agent)
			}
			root, err := s.Acquire(ctx, "root", AcquireOptions{ExpectedID: id})
			check(err)
			defer root.Close()
			todos, err := root.(TodoSession).GetTodos(ctx)
			check(err)
			if len(todos) != 1 || todos[0].Text != "playtest" {
				t.Fatal("lost checklist")
			}
			state, err = root.(CoordinationSession).ReadCoordination(ctx)
			check(err)
			if state.ActorID != id || state.ParentID != id {
				t.Fatalf("stale family: %+v", state)
			}
			worker, err := s.Create(ctx, "tester", AcquireOptions{Parent: "root", Member: true}, nil)
			check(err)
			workerID := worker.(ViewIdentity).ViewID()
			check(worker.Close())
			if err := s.DetachFromParent(ctx, workerID, id, ""); err == nil {
				t.Fatal("detached a retained member")
			}
		})
	}
}

// The writer is still alive when detachment starts. It dies with a durable
// transcript append before the detacher can inspect the lease in SQLite.
func TestDetachFromParentRecoversCrashedWriter(t *testing.T) {
	ctx := t.Context()
	writing, path, root := drivenFamily(t)
	other, err := OpenStore(StoreConfig{Mode: ModeDisk, Path: path})
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	child := pendingChild(t, writing)
	id, parent := child.(ViewIdentity).ViewID(), root.(ViewIdentity).ViewID()
	if n := storedMessages(t, writing); n != 0 {
		t.Fatalf("already checkpointed %d messages", n)
	}
	conn, err := other.db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	done := make(chan error, 1)
	go func() { done <- other.DetachFromParent(ctx, id, parent, "") }()
	eventually(t, "detach did not reach the blocked connection", func() bool { return len(other.turn) != 0 })
	crashStore(t, writing)
	// The last checkpoint also looks expired. Only replaying the durable
	// append brings the child back inside its retention window.
	if _, err := conn.ExecContext(ctx, "UPDATE sessions SET updated_ns=?,ttl_ns=?,ttl_explicit=1 WHERE name='child'", time.Now().Add(-2*time.Hour).UnixNano(), int64(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.ExecContext(ctx, "UPDATE session_leases SET expires_ns=0"); err != nil {
		t.Fatal(err)
	}
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if err := other.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := OpenStore(StoreConfig{Mode: ModeDisk, Path: path})
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	v, err := reopened.ReadView(ctx, ViewTarget{Name: "child"}, "")
	if err != nil {
		t.Fatal(err)
	}
	if v.ID != id || v.ParentID != "" || len(v.History) != 1 || v.History[0].Content != "one" {
		t.Fatalf("recovered id %s parent %q history %v", v.ID, v.ParentID, v.History)
	}
	if record := storedRecord(t, reopened, "task", "a"); record != `{"n":2}` {
		t.Fatalf("former parent's record %q", record)
	}
}

func TestCanceledChangeReleasesKeptLease(t *testing.T) {
	for _, op := range []string{"detach", "clear"} {
		t.Run(op, func(t *testing.T) {
			store, _, root := drivenFamily(t)
			// Only retained members block clear if their lease leaks.
			child, err := store.Create(t.Context(), "child", AcquireOptions{Parent: "parent", Member: op == "clear"}, nil)
			if err != nil {
				t.Fatal(err)
			}
			updateFrom(t, child.(CoordinationSession), changeRecord("task", "a", `{"n":2}`, "one"))
			if err := child.Close(); err != nil {
				t.Fatal(err)
			}
			if err := store.Sync(t.Context()); err != nil {
				t.Fatal(err)
			}
			id, parent := child.(ViewIdentity).ViewID(), root.(ViewIdentity).ViewID()
			change := func(ctx context.Context) error {
				if op == "clear" {
					return root.(SwarmClearer).ClearWithSwarm(ctx)
				}
				return store.DetachFromParent(ctx, id, parent, "")
			}
			kept := func() bool { store.mu.Lock(); defer store.mu.Unlock(); return len(store.kept) != 0 }
			if !kept() {
				t.Fatal("missing kept lease")
			}
			conn, err := store.db.Conn(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			cause := errors.New("change canceled during lease release")
			ctx, cancel := context.WithCancelCause(t.Context())
			defer cancel(nil)
			done := make(chan error, 1)
			go func() { done <- change(ctx) }()
			eventually(t, "lease release did not start", func() bool { return !kept() })
			cancel(cause)
			if err := conn.Close(); err != nil {
				t.Fatal(err)
			}
			if err := <-done; !errors.Is(err, cause) {
				t.Errorf("canceled change: %v", err)
			}
			if err := change(t.Context()); err != nil {
				t.Fatalf("immediate retry: %v", err)
			}
		})
	}
}
