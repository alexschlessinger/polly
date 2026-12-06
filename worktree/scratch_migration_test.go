package worktree

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/alexschlessinger/pollytool/internal/ids"
	"github.com/alexschlessinger/pollytool/internal/scratch"
)

func formerScratchRoot(t *testing.T) string {
	t.Helper()
	t.Setenv("TMPDIR", t.TempDir())
	t.Setenv("TMP", os.Getenv("TMPDIR"))
	t.Setenv("TEMP", os.Getenv("TMPDIR"))
	root := scratch.RootUnder(os.TempDir())
	t.Setenv(scratch.RootEnv, root)
	return root
}

func TestFinishCleanupMigratedScratch(t *testing.T) {
	for _, phase := range []string{"checkout", "tree_removed", "dir_removed", "discard"} {
		t.Run(phase, func(t *testing.T) {
			formerScratchRoot(t)
			m, root := fixture(t)
			ctx := context.Background()
			base, err := m.Capture(ctx, root)
			if err != nil {
				t.Fatal(err)
			}
			c, err := m.Create(ctx, base)
			if err != nil {
				t.Fatal(err)
			}
			old := c.ScratchDir()
			writeTest(t, filepath.Join(old, "retained"), "scratch")
			if phase == "tree_removed" || phase == "dir_removed" {
				gitTest(t, root, "worktree", "remove", "--force", c.Path)
			}
			if phase == "dir_removed" {
				if err := os.Remove(filepath.Dir(c.Path)); err != nil {
					t.Fatal(err)
				}
			}
			// A checkout written before paths were persisted still discovers
			// its previous TMPDIR-based root through the masked private roots.
			c.Scratch = ""
			t.Setenv(scratch.RootEnv, filepath.Join(t.TempDir(), "new-root"))
			if phase == "discard" {
				writeTest(t, filepath.Join(c.Path, "a.txt"), "disposable changes")
				err = m.FinishDiscard(ctx, c)
			} else {
				err = m.FinishCleanup(ctx, c, "")
			}
			if err != nil {
				t.Fatal(err)
			}
			for _, path := range []string{old, old + ".owner", c.Path, filepath.Dir(c.Path), filepath.Join(m.Directory, c.ID+".json")} {
				if _, err := os.Lstat(path); !os.IsNotExist(err) {
					t.Fatalf("finish kept %s: %v", path, err)
				}
			}
		})
	}
}

func TestNewReclaimsMigratedScratchOfStaleCheckoutsOnly(t *testing.T) {
	formerScratchRoot(t)
	m, root := fixture(t)
	ctx := context.Background()
	base, err := m.Capture(ctx, root)
	if err != nil {
		t.Fatal(err)
	}
	live, err := m.Create(ctx, base)
	if err != nil {
		t.Fatal(err)
	}
	staleDir := filepath.Join(m.Directory, ids.New()[:tokenLen])
	if err := os.Mkdir(staleDir, 0700); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-2 * staleClaim)
	if err := os.Chtimes(staleDir, old, old); err != nil {
		t.Fatal(err)
	}
	orphan, err := scratch.Claim(staleDir)
	if err != nil {
		t.Fatal(err)
	}
	legacySlot := filepath.Join(m.Directory, "slot-0001")
	if err := os.Mkdir(legacySlot, 0700); err != nil {
		t.Fatal(err)
	}
	legacyOwner := filepath.Join(legacySlot, "owner")
	writeTest(t, legacyOwner, "abandoned")
	if err := os.Chtimes(legacyOwner, old, old); err != nil {
		t.Fatal(err)
	}
	legacyOrphan, err := scratch.Claim(legacySlot)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv(scratch.RootEnv, filepath.Join(t.TempDir(), "new-root"))
	if _, err := New(ctx, m.Config); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{orphan, orphan + ".owner", staleDir, legacyOrphan, legacyOrphan + ".owner", legacyOwner, legacySlot} {
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			t.Fatalf("recovery kept stale %s: %v", path, err)
		}
	}
	for _, path := range []string{live.Path, live.ScratchDir(), live.ScratchDir() + ".owner"} {
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("recovery removed live %s: %v", path, err)
		}
	}
}

func TestFinishCleanupMigratedScratchPreservesReusedLegacySlot(t *testing.T) {
	t.Setenv(scratch.RootEnv, filepath.Join(t.TempDir(), "old-root"))
	m, root := fixture(t)
	ctx := context.Background()
	base, err := m.Capture(ctx, root)
	if err != nil {
		t.Fatal(err)
	}
	slot := filepath.Join(m.Directory, "slot-0000")
	if err := os.MkdirAll(slot, 0700); err != nil {
		t.Fatal(err)
	}
	c := Checkout{ID: ids.New(), Path: filepath.Join(slot, "tree"), Base: base}
	writeTest(t, filepath.Join(slot, "owner"), c.ID)
	gitTest(t, root, "worktree", "add", "--detach", c.Path, base.Commit)
	old, err := scratch.Claim(slot)
	if err != nil {
		t.Fatal(err)
	}
	c.Scratch = old
	if err := m.manifest(c.ID, c); err != nil {
		t.Fatal(err)
	}
	writeTest(t, filepath.Join(old, "keep"), "scratch")
	t.Setenv(scratch.RootEnv, filepath.Join(t.TempDir(), "new-root"))
	current, err := scratch.Claim(slot)
	if err != nil {
		t.Fatal(err)
	}
	writeTest(t, filepath.Join(slot, "owner"), "new-owner")
	if err := m.FinishDiscard(ctx, c); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{c.Path, old, current, old + ".owner", current + ".owner"} {
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("old release touched reused slot %s: %v", path, err)
		}
	}
}
