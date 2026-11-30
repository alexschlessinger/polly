package worktree

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestCheckoutPresentHonorsContext(t *testing.T) {
	m, root := fixture(t)
	ctx := context.Background()
	snap, err := m.Capture(ctx, root)
	if err != nil {
		t.Fatalf("Capture: %v", err)
	}
	checkout, err := m.Create(ctx, snap)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	defer func() { _ = m.Cleanup(ctx, checkout, checkout.Base.Tree) }()

	present, err := m.CheckoutPresent(ctx, checkout)
	if err != nil || !present {
		t.Fatalf("CheckoutPresent live: present=%v err=%v", present, err)
	}

	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := m.CheckoutPresent(canceled, checkout); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled for pre-canceled ctx, got %v", err)
	}

	// Hold the checkout's source reservation and cancel while CheckoutPresent waits.
	unlock, err := m.reserveSource(ctx, checkout.Path)
	if err != nil {
		t.Fatalf("reserveSource: %v", err)
	}
	defer unlock()

	waitCtx, stopWait := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() {
		_, err := m.CheckoutPresent(waitCtx, checkout)
		done <- err
	}()
	stopWait()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled while waiting on source reservation, got %v", err)
	}
}

func TestCleanupSnapshotRefsHandlesExternallyPrunedRef(t *testing.T) {
	m, root := fixture(t)
	ctx := context.Background()

	s1, err := m.Capture(ctx, root)
	if err != nil {
		t.Fatalf("Capture s1: %v", err)
	}
	writeTest(t, filepath.Join(root, "b.txt"), "second\n")
	s2, err := m.Capture(ctx, root)
	if err != nil {
		t.Fatalf("Capture s2: %v", err)
	}

	// Simulate an external prune of s1's snapshot ref.
	gitTest(t, root, "update-ref", "-d", "refs/polly/snapshots/"+s1.ID)

	if err := m.CleanupSnapshotRefs(ctx); err != nil {
		t.Fatalf("CleanupSnapshotRefs with externally pruned ref: %v", err)
	}

	remaining, err := filepath.Glob(filepath.Join(m.Directory, "snapshot-*.json"))
	if err != nil {
		t.Fatalf("Glob: %v", err)
	}
	if len(remaining) != 0 {
		t.Fatalf("expected all snapshot manifests removed, got %v", remaining)
	}
	if _, err := m.git(ctx, root, nil, nil, "rev-parse", "--verify", "--quiet", "refs/polly/snapshots/"+s2.ID); err == nil {
		t.Fatalf("expected s2 snapshot ref to be deleted")
	}
}

func TestCleanupSnapshotRefsGuardsModifiedRefWhileCleaningOthers(t *testing.T) {
	m, root := fixture(t)
	ctx := context.Background()

	s1, err := m.Capture(ctx, root)
	if err != nil {
		t.Fatalf("Capture s1: %v", err)
	}
	writeTest(t, filepath.Join(root, "b.txt"), "second\n")
	s2, err := m.Capture(ctx, root)
	if err != nil {
		t.Fatalf("Capture s2: %v", err)
	}

	// Repoint s1's ref to a different commit (s2.Commit) to simulate external drift.
	gitTest(t, root, "update-ref", "refs/polly/snapshots/"+s1.ID, s2.Commit)

	if err := m.CleanupSnapshotRefs(ctx); err == nil {
		t.Fatalf("expected CleanupSnapshotRefs to report error for modified ref")
	}

	// s2's ref and manifest should still have been cleaned up.
	if _, err := os.Stat(filepath.Join(m.Directory, "snapshot-"+s2.ID+".json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected s2 manifest removed, stat err=%v", err)
	}
	if _, err := m.git(ctx, root, nil, nil, "rev-parse", "--verify", "--quiet", "refs/polly/snapshots/"+s2.ID); err == nil {
		t.Fatalf("expected s2 ref deleted")
	}
	// s1's modified ref and manifest must remain guarded.
	if _, err := os.Stat(filepath.Join(m.Directory, "snapshot-"+s1.ID+".json")); err != nil {
		t.Fatalf("expected s1 manifest preserved, stat err=%v", err)
	}
	if _, err := m.git(ctx, root, nil, nil, "rev-parse", "--verify", "--quiet", "refs/polly/snapshots/"+s1.ID); err != nil {
		t.Fatalf("expected modified s1 ref preserved, err=%v", err)
	}
}

func TestCleanupSnapshotRefsPreservesManifestsOnGitFailure(t *testing.T) {
	ctx := context.Background()

	t.Run("missing-git-binary", func(t *testing.T) {
		m, root := fixture(t)
		s1, err := m.Capture(ctx, root)
		if err != nil {
			t.Fatalf("Capture s1: %v", err)
		}
		writeTest(t, filepath.Join(root, "b.txt"), "second\n")
		s2, err := m.Capture(ctx, root)
		if err != nil {
			t.Fatalf("Capture s2: %v", err)
		}

		origGit := m.Git
		m.Git = filepath.Join(t.TempDir(), "nonexistent-git")
		if err := m.CleanupSnapshotRefs(ctx); err == nil {
			t.Fatalf("expected CleanupSnapshotRefs to fail when git binary is unavailable")
		}

		// Both manifests and refs must remain intact after a non-missing Git/exec error.
		for _, id := range []string{s1.ID, s2.ID} {
			if _, err := os.Stat(filepath.Join(m.Directory, "snapshot-"+id+".json")); err != nil {
				t.Fatalf("expected manifest for %s preserved, stat err=%v", id, err)
			}
		}
		m.Git = origGit
		for _, id := range []string{s1.ID, s2.ID} {
			if _, err := m.git(ctx, root, nil, nil, "rev-parse", "--verify", "--quiet", "refs/polly/snapshots/"+id); err != nil {
				t.Fatalf("expected ref for %s preserved, err=%v", id, err)
			}
		}

		// Once Git works again and refs are pruned or intact, cleanup succeeds cleanly.
		gitTest(t, root, "update-ref", "-d", "refs/polly/snapshots/"+s1.ID)
		if err := m.CleanupSnapshotRefs(ctx); err != nil {
			t.Fatalf("CleanupSnapshotRefs after recovery: %v", err)
		}
		remaining, err := filepath.Glob(filepath.Join(m.Directory, "snapshot-*.json"))
		if err != nil {
			t.Fatalf("Glob: %v", err)
		}
		if len(remaining) != 0 {
			t.Fatalf("expected all snapshot manifests removed after recovery, got %v", remaining)
		}
	})

	t.Run("corrupt-repository", func(t *testing.T) {
		m, root := fixture(t)
		s1, err := m.Capture(ctx, root)
		if err != nil {
			t.Fatalf("Capture s1: %v", err)
		}

		// Point Root at a non-repository directory so git fails with a fatal error.
		m.Root = t.TempDir()
		if err := m.CleanupSnapshotRefs(ctx); err == nil {
			t.Fatalf("expected CleanupSnapshotRefs to fail on non-repository root")
		}
		if _, err := os.Stat(filepath.Join(m.Directory, "snapshot-"+s1.ID+".json")); err != nil {
			t.Fatalf("expected manifest preserved on repository error, stat err=%v", err)
		}
	})

	t.Run("all-refs-pruned", func(t *testing.T) {
		m, root := fixture(t)
		s1, err := m.Capture(ctx, root)
		if err != nil {
			t.Fatalf("Capture s1: %v", err)
		}
		gitTest(t, root, "update-ref", "-d", "refs/polly/snapshots/"+s1.ID)

		if err := m.CleanupSnapshotRefs(ctx); err != nil {
			t.Fatalf("CleanupSnapshotRefs when all refs pruned: %v", err)
		}
		remaining, err := filepath.Glob(filepath.Join(m.Directory, "snapshot-*.json"))
		if err != nil {
			t.Fatalf("Glob: %v", err)
		}
		if len(remaining) != 0 {
			t.Fatalf("expected stale manifests removed when all refs pruned, got %v", remaining)
		}
	})
}
