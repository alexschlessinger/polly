package main

import (
	"context"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/engine"
	"strings"
	"testing"

	"github.com/alexschlessinger/pollytool/sessions"
)

func TestListContextsNestsAgentsUnlessFlat(t *testing.T) {
	store := testOpenMemoryStore(t, nil)
	ctx := context.Background()
	spawn := func(name, parent, description string) {
		session, err := store.Acquire(ctx, name, sessions.AcquireOptions{Parent: parent})
		if err != nil {
			t.Fatal(err)
		}
		metadata, err := session.GetMetadata(ctx)
		if err != nil {
			t.Fatal(err)
		}
		metadata.Description = description
		if err := session.SetMetadata(ctx, metadata); err != nil {
			t.Fatal(err)
		}
		if err := session.Close(); err != nil {
			t.Fatal(err)
		}
	}
	// omega's parent is deleted under it; omega keeps the name it knew.
	if err := testAcquireSession(t, store, "gone").Close(); err != nil {
		t.Fatal(err)
	}
	spawn("omega", "gone", "")
	if err := store.Delete(ctx, "gone"); err != nil {
		t.Fatal(err)
	}
	if err := testAcquireSession(t, store, "gamma").Close(); err != nil {
		t.Fatal(err)
	}
	spawn("delta", "gamma", "count files")

	tree := strings.Split(strings.TrimSpace(captureStdout(t, func() {
		if err := engine.HandleListContexts(ctx, store, false); err != nil {
			t.Fatal(err)
		}
	})), "\n")
	if len(tree) != 3 {
		t.Fatalf("tree lines = %q", tree)
	}
	if !strings.HasPrefix(tree[0], "gamma ") {
		t.Fatalf("parent did not lead the tree: %q", tree)
	}
	if !strings.HasPrefix(tree[1], "  ↳ delta · count files ") || strings.Contains(tree[1], "spawned by") {
		t.Fatalf("agent row = %q, want it nested under gamma with its label", tree[1])
	}
	if !strings.HasPrefix(tree[2], "omega ") || !strings.Contains(tree[2], "(spawned by gone)") {
		t.Fatalf("orphan row = %q, want it top-level naming its parent", tree[2])
	}

	flat := captureStdout(t, func() {
		if err := engine.HandleListContexts(ctx, store, true); err != nil {
			t.Fatal(err)
		}
	})
	if strings.Contains(flat, "↳") || !strings.Contains(flat, "\ndelta · count files (spawned by gamma) - ") {
		t.Fatalf("flat list = %q, want one plain line per session naming the agent's parent", flat)
	}
}
