package sessions

import (
	"errors"
	"testing"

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
