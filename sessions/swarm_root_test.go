package sessions

import (
	"encoding/json"
	"errors"
	"io"
	"path/filepath"
	"testing"

	"github.com/alexschlessinger/pollytool/artifacts"
)

func TestLinkedConversationOwnsSwarm(t *testing.T) {
	ctx := t.Context()
	store, _ := openTestStore(t, ModeMemory, nil, 0)
	project := acquireNamed(t, store, "project").(CoordinationSession)
	if err := project.UpdateCoordination(ctx, func(s *CoordinationState) error {
		s.Records["mail"] = map[string]json.RawMessage{"id": json.RawMessage(`"project"`)}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	chat, err := store.Create(ctx, "chat", AcquireOptions{Parent: "project"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	id := chat.(ViewIdentity).ViewID()
	initial, err := chat.(CoordinationSession).ReadCoordination(ctx)
	if err != nil || initial.ParentID != project.ViewID() {
		t.Fatalf("default family: %+v, %v", initial, err)
	}
	if err := chat.Close(); err != nil {
		t.Fatal(err)
	}
	chat, err = store.Acquire(ctx, "chat", AcquireOptions{ExpectedID: id, SwarmRoot: true})
	if err != nil {
		t.Fatal(err)
	}
	coord := chat.(CoordinationSession)
	if err := coord.UpdateCoordination(ctx, func(s *CoordinationState) error {
		if s.ActorID != id || s.ParentID != id || len(s.Records) != 0 {
			t.Errorf("inherited project records: %+v", s)
		}
		s.Records["mail"] = map[string]json.RawMessage{"id": json.RawMessage(`"chat"`)}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := project.UpdateCoordination(ctx, func(s *CoordinationState) error {
		s.Members = []string{id}
		return nil
	}); err == nil {
		t.Fatal("a linked swarm root became a member of the outer swarm")
	}
	worker, err := store.Create(ctx, "worker", AcquireOptions{Parent: "chat", Member: true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	workerID := worker.(ViewIdentity).ViewID()
	if s, err := worker.(CoordinationSession).ReadCoordination(ctx); err != nil || s.ParentID != id || string(s.Records["mail"]["id"]) != `"chat"` {
		t.Fatalf("worker family: %+v, %v", s, err)
	}
	if err := worker.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Acquire(ctx, "worker", AcquireOptions{ExpectedID: workerID, SwarmRoot: true}); !errors.Is(err, errMemberAsRoot) {
		t.Fatalf("a retained worker cannot leave its swarm: %v", err)
	}
	if _, err := store.Create(ctx, "nested", AcquireOptions{Parent: "chat", SwarmRoot: true, Member: true}, nil); !errors.Is(err, errMemberAsRoot) {
		t.Fatalf("conflicting roles: %v", err)
	}
	if ok, err := store.Exists(ctx, "nested"); err != nil || ok {
		t.Fatalf("conflicting roles created a session: %t, %v", ok, err)
	}
	if err := chat.Rename(ctx, "renamed"); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "saved.db")
	if err := store.Promote(ctx, path); err != nil {
		t.Fatal(err)
	}
	if err := chat.Close(); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	disk, err := OpenStore(StoreConfig{Mode: ModeDisk, Path: path})
	if err != nil {
		t.Fatal(err)
	}
	defer disk.Close()
	for root, want := range map[string]string{project.ViewID(): `"project"`, id: `"chat"`} {
		view, err := disk.ReadCoordinationView(ctx, root)
		if err != nil || view.ParentID != root || string(view.Records["mail"]["id"]) != want {
			t.Fatalf("root %s after reopen: %+v, %v", root, view, err)
		}
	}
	view, err := disk.ReadView(ctx, ViewTarget{ID: id}, "")
	if err != nil || view.ParentID != project.ViewID() || view.Metadata.Name != "renamed" {
		t.Fatalf("changed conversation tree: %+v, %v", view, err)
	}
	if _, err := disk.ReadCoordinationView(ctx, workerID); !errors.Is(err, ErrSessionNotFound) {
		t.Fatalf("worker owns a swarm: %v", err)
	}
	for name, expected := range map[string]string{"worker": workerID, "renamed": id} {
		h, err := disk.Acquire(ctx, name, AcquireOptions{ExpectedID: expected})
		if err != nil {
			t.Fatal(err)
		}
		st, err := h.(CoordinationSession).ReadCoordination(ctx)
		if err != nil || st.ParentID != id || st.ActorID != expected {
			t.Fatalf("durable family: %+v, %v", st, err)
		}
		if err := h.Close(); err != nil {
			t.Fatal(err)
		}
	}
	if err := disk.Delete(ctx, "renamed"); err != nil {
		t.Fatal(err)
	}
	replacement, err := disk.Create(ctx, "renamed", AcquireOptions{Parent: "project"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer replacement.Close()
	if s, err := replacement.(CoordinationSession).ReadCoordination(ctx); err != nil || s.ParentID != project.ViewID() {
		t.Fatalf("name reuse inherited the old swarm: %+v, %v", s, err)
	}
}

func TestLinkedConversationPublications(t *testing.T) {
	ctx := t.Context()
	store, _ := openTestStore(t, ModeDisk, nil, 0)
	outer := acquireNamed(t, store, "project")
	inner, err := store.Create(ctx, "chat", AcquireOptions{Parent: "project", SwarmRoot: true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer inner.Close()
	w, err := store.Create(ctx, "child", AcquireOptions{Parent: "chat", Member: true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	publish := func(session Session, body string) string {
		t.Helper()
		ref, err := session.ArtifactStore().Put(ctx, artifacts.Blob{Kind: artifacts.KindText, Data: []byte(body)})
		if err != nil {
			t.Fatal(err)
		}
		if err := session.(CoordinationSession).UpdateCoordination(ctx, func(s *CoordinationState) error {
			s.Pins = []string{ref.ID}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		return ref.ID
	}
	check := func(session Session, id, want string) {
		t.Helper()
		_, r, err := session.(CoordinationSession).OpenPublishedArtifact(ctx, id)
		if r != nil {
			defer r.Close()
		}
		if want == "" {
			if err == nil || r != nil {
				t.Error("unexpected access across swarms")
			}
			return
		}
		if err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(r)
		if err != nil || string(data) != want {
			t.Fatalf("published bytes: %q, %v", data, err)
		}
	}
	outside := publish(outer, "outer")
	inside := publish(inner, "inside")
	report := publish(w, "result")
	check(w, inside, "inside")
	check(inner, report, "result")
	check(outer, report, "")
	check(outer, inside, "")
	check(inner, outside, "")
	check(w, outside, "")
	if err := outer.(CoordinationSession).UpdateCoordination(ctx, func(s *CoordinationState) error {
		s.PinOwner = inner.(ViewIdentity).ViewID()
		s.Pins = []string{inside}
		return nil
	}); err == nil {
		t.Error("outer conversation published the other swarm's artifact")
	}
}
