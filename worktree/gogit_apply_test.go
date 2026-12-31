package worktree

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"testing"
)

func draftPlan(t *testing.T, m *Manager, base, candidate Snapshot) ApplyPlan {
	t.Helper()
	merged, err := m.Merge(t.Context(), base, base, candidate)
	if err != nil || len(merged.Conflicts) != 0 {
		t.Fatalf("merge: %v %v", merged.Conflicts, err)
	}
	plan, err := m.BuildApplyPlan(t.Context(), "draft", base, merged.Snapshot, "paths")
	if err != nil {
		t.Fatal(err)
	}
	return plan
}

func applyDraft(t *testing.T, m *Manager, p ApplyPlan) {
	t.Helper()
	ctx := t.Context()
	if status, err := m.ReconcileApply(ctx, p); err != nil || status != "not_applied" {
		t.Fatalf("before: %s %v", status, err)
	}
	if _, err := m.PreflightApply(ctx, p); err != nil {
		t.Fatal(err)
	}
	if err := m.WriteApply(ctx, p); err != nil {
		t.Fatal(err)
	}
	if status, err := m.ReconcileApply(ctx, p); err != nil || status != "applied" {
		t.Fatalf("after: %s %v", status, err)
	}
}

func TestGoGitApplyFileDirectorySwap(t *testing.T) {
	for _, direction := range []string{"expand", "collapse"} {
		t.Run(direction, func(t *testing.T) {
			m := goGitFixture(t, Config{PrivatePaths: []string{"x/private"}})
			parent := filepath.Join(m.Root, "x")
			writeTest(t, parent, "file")
			file := captureDraft(t, m, m.Root)
			if err := os.Remove(parent); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(filepath.Join(parent, "sub"), 0700); err != nil {
				t.Fatal(err)
			}
			writeTest(t, filepath.Join(parent, "sub", "a"), "one")
			writeTest(t, filepath.Join(parent, "b"), "two")
			dir := captureDraft(t, m, m.Root)
			if direction == "expand" {
				if err := os.RemoveAll(parent); err != nil {
					t.Fatal(err)
				}
				writeTest(t, parent, "file")
				plan := draftPlan(t, m, file, dir)
				if err := os.Remove(parent); err != nil {
					t.Fatal(err)
				}
				if status, err := m.ReconcileApply(t.Context(), plan); err != nil || status != "recovery_required" {
					t.Fatalf("partial swap: %s %v", status, err)
				}
				writeTest(t, parent, "file")
				applyDraft(t, m, plan)
				draftFile(t, m.Root, "x/sub/a", "one")
				draftFile(t, m.Root, "x/b", "two")
				return
			}
			plan := draftPlan(t, m, dir, file)
			for _, extra := range []string{"private", "sub/user", "empty"} {
				name := filepath.Join(parent, extra)
				if extra == "empty" {
					if err := os.Mkdir(name, 0700); err != nil {
						t.Fatal(err)
					}
				} else {
					writeTest(t, name, "preserve")
				}
				if _, err := m.PreflightApply(t.Context(), plan); !errors.Is(err, ErrParentChanged) {
					t.Fatalf("preflight with %s: %v", extra, err)
				}
				if err := m.WriteApply(t.Context(), plan); !errors.Is(err, ErrParentChanged) {
					t.Fatalf("apply with %s: %v", extra, err)
				}
				draftFile(t, m.Root, "x/sub/a", "one")
				draftFile(t, m.Root, "x/b", "two")
				if err := os.Remove(name); err != nil {
					t.Fatal(err)
				}
			}
			applyDraft(t, m, plan)
			draftFile(t, m.Root, "x", "file")
		})
	}
}

func TestGoGitApplyPrunesOnlyEmptiedParents(t *testing.T) {
	m := goGitFixture(t, Config{})
	empty := captureDraft(t, m, m.Root)
	parent := filepath.Join(m.Root, "keep", "x")
	if err := os.MkdirAll(filepath.Join(parent, "sub"), 0700); err != nil {
		t.Fatal(err)
	}
	writeTest(t, filepath.Join(parent, "sub", "child"), "data")
	base := captureDraft(t, m, m.Root)
	writeTest(t, filepath.Join(m.Root, "keep", "other"), "user")
	applyDraft(t, m, draftPlan(t, m, base, empty))
	if _, err := os.Stat(parent); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("empty ancestor left behind: %v", err)
	}
	draftFile(t, m.Root, "keep/other", "user")
	c := copyDraft(t, m, empty)
	if err := os.Mkdir(filepath.Join(c.Path, "keep"), 0700); err != nil {
		t.Fatal(err)
	}
	writeTest(t, filepath.Join(c.Path, "keep", "x"), "file")
	applyDraft(t, m, draftPlan(t, m, empty, captureDraft(t, m, c.Path)))
	draftFile(t, m.Root, "keep/x", "file")
	draftFile(t, m.Root, "keep/other", "user")
}

func TestGoGitLimitCheckClosesObjects(t *testing.T) {
	fdPath := "/proc/self/fd"
	if runtime.GOOS == "darwin" {
		fdPath = "/dev/fd"
	}
	if _, err := os.ReadDir(fdPath); err != nil {
		t.Skip("no descriptor directory")
	}
	m := goGitFixture(t, Config{})
	writeTest(t, filepath.Join(m.Root, "file"), "data")
	db := m.goGit.storage()
	files, err := m.goGitStates(t.Context(), db, captureDraft(t, m, m.Root))
	if err != nil {
		t.Fatal(err)
	}
	// A finalizer must not be necessary to release a loose object.
	defer debug.SetGCPercent(debug.SetGCPercent(-1))
	count := func() int {
		t.Helper()
		entries, err := os.ReadDir(fdPath)
		if err != nil {
			t.Fatal(err)
		}
		return len(entries)
	}
	before := count()
	for range 32 {
		if err := m.checkGoGitLimits(t.Context(), db, files); err != nil {
			t.Fatal(err)
		}
	}
	if delta := count() - before; delta > 4 {
		t.Fatalf("limit checks left %d additional descriptors open", delta)
	}
}

func TestGoGitApplyKeepsParentForSiblingRename(t *testing.T) {
	m := goGitFixture(t, Config{})
	dir := filepath.Join(m.Root, "scripts")
	if err := os.Mkdir(dir, 0755); err != nil {
		t.Fatal(err)
	}
	writeTest(t, filepath.Join(dir, "old.lua"), "code")
	base := captureDraft(t, m, m.Root)
	old, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	c := copyDraft(t, m, base)
	if err := os.Rename(filepath.Join(c.Path, "scripts/old.lua"), filepath.Join(c.Path, "scripts/new.lua")); err != nil {
		t.Fatal(err)
	}
	applyDraft(t, m, draftPlan(t, m, base, captureDraft(t, m, c.Path)))
	current, err := os.Stat(dir)
	if err != nil || !os.SameFile(old, current) || current.Mode() != old.Mode() {
		t.Fatalf("replaced the existing parent: %v", err)
	}
	draftFile(t, m.Root, "scripts/new.lua", "code")
}

func TestGoGitApplyRejectsUnplannedAncestor(t *testing.T) {
	m := goGitFixture(t, Config{})
	base := captureDraft(t, m, m.Root)
	c := copyDraft(t, m, base)
	if err := os.Mkdir(filepath.Join(c.Path, "src"), 0700); err != nil {
		t.Fatal(err)
	}
	writeTest(t, filepath.Join(c.Path, "src/main.lua"), "new")
	plan := draftPlan(t, m, base, captureDraft(t, m, c.Path))
	parent := filepath.Join(m.Root, "src")
	writeTest(t, parent, "preserve")
	if err := m.WriteApply(t.Context(), plan); !errors.Is(err, ErrParentChanged) {
		t.Fatalf("unplanned file: %v", err)
	}
	draftFile(t, m.Root, "src", "preserve")
	if err := os.Remove(parent); err != nil {
		t.Fatal(err)
	}
	target := t.TempDir()
	if err := os.Symlink(target, parent); err != nil {
		t.Skip(err)
	}
	if err := m.WriteApply(t.Context(), plan); !errors.Is(err, ErrParentChanged) {
		t.Fatalf("ancestor symlink: %v", err)
	}
	if entries, err := os.ReadDir(target); err != nil || len(entries) != 0 {
		t.Fatalf("changed symlink target: %v %v", entries, err)
	}
}
