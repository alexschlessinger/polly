package worktree

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
)

func goGitFixture(t *testing.T, config Config) *Manager {
	t.Helper()
	t.Setenv("PATH", "")
	if config.Root == "" {
		config.Root = t.TempDir()
	}
	if config.Directory == "" {
		config.Directory = t.TempDir()
	}
	m, err := NewGoGit(t.Context(), config)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func captureDraft(t *testing.T, m *Manager, source string) Snapshot {
	t.Helper()
	s, err := m.Capture(t.Context(), source)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func copyDraft(t *testing.T, m *Manager, s Snapshot) Checkout {
	t.Helper()
	c, err := m.Create(t.Context(), s)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := m.FinishDiscard(context.Background(), c); err != nil {
			t.Errorf("cleanup: %v", err)
		}
	})
	return c
}

func draftFile(t *testing.T, dir, name, want string) {
	t.Helper()
	got, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil || string(got) != want {
		t.Fatalf("%s = %q, %v, want %q", name, got, err, want)
	}
}

func TestGoGitIsolationAndRecovery(t *testing.T) {
	ctx := t.Context()
	m := goGitFixture(t, Config{PrivatePaths: []string{"private"}, MaxWorktrees: 2})
	if m.GitDir != "" || m.Git != "" || m.Registry != nil {
		t.Fatal("opened a native workspace")
	}
	for _, dir := range []string{"private", ".git", "src"} {
		if err := os.Mkdir(filepath.Join(m.Root, dir), 0700); err != nil {
			t.Fatal(err)
		}
	}
	writeTest(t, filepath.Join(m.Root, ".git", "HEAD"), "host-only")
	writeTest(t, filepath.Join(m.Root, "private", "state"), "private")
	writeTest(t, filepath.Join(m.Root, "src", "main.lua"), "initial")
	writeTest(t, filepath.Join(m.Root, ".gitignore"), "*.lua")
	base := captureDraft(t, m, m.Root)
	if !validObjectID(base.Tree) || !validObjectID(base.Commit) {
		t.Fatal(base)
	}
	if same, err := m.CaptureCurrent(ctx, base); err != nil || same != base {
		t.Fatalf("baseline reuse: %+v %v", same, err)
	}
	if _, err := m.Capture(ctx, t.TempDir()); err == nil {
		t.Fatal("accepted unrelated directory")
	}
	if _, err := m.RetainCommit(ctx, m.Root, base.Commit); err == nil {
		t.Fatal("imported external commit")
	}
	a := copyDraft(t, m, base)
	b := copyDraft(t, m, base)
	if _, err := m.Create(ctx, base); err == nil {
		t.Fatal("capacity was ignored")
	}
	for _, name := range []string{".git", "private"} {
		if _, err := os.Lstat(filepath.Join(a.Path, name)); !os.IsNotExist(err) {
			t.Fatalf("checkout leaked %s: %v", name, err)
		}
	}
	if !CheckoutOnDisk(a) || a.Path == b.Path || a.Scratch == b.Scratch {
		t.Fatal("checkouts are not isolated")
	}
	if ok, err := m.Unchanged(ctx, a); err != nil || !ok {
		t.Fatalf("new checkout: %t %v", ok, err)
	}
	writeTest(t, filepath.Join(a.Path, "src", "main.lua"), "updated")
	draftFile(t, b.Path, "src/main.lua", "initial")
	draftFile(t, m.Root, "src/main.lua", "initial")
	if ok, err := m.Unchanged(ctx, a); err != nil || ok {
		t.Fatalf("edited checkout: %t %v", ok, err)
	}
	if err := m.Cleanup(ctx, a, ""); err == nil {
		t.Fatal("lost unintegrated edits")
	}
	accepted := captureDraft(t, m, a.Path)
	restored, err := NewGoGit(ctx, m.Config)
	if err != nil {
		t.Fatal(err)
	}
	if err = restored.ValidateSnapshot(ctx, accepted); err != nil {
		t.Fatal(err)
	}
	forged := accepted
	forged.Tree = base.Tree
	if err = restored.ValidateSnapshot(ctx, forged); err == nil {
		t.Fatal("accepted mismatched snapshot")
	}
	if err = restored.FinishCleanup(ctx, a, accepted.Tree); err != nil {
		t.Fatal(err)
	}
	if err = restored.FinishCleanup(ctx, a, accepted.Tree); err != nil {
		t.Fatal(err)
	}
	if err = restored.Cleanup(ctx, b, ""); err != nil {
		t.Fatal(err)
	}
	c, err := restored.CreateReadOnly(ctx, accepted)
	if err != nil {
		t.Fatal(err)
	}
	if c.Scratch != "" {
		t.Fatal("shared checkout owns scratch")
	}
	draftFile(t, c.Path, "src/main.lua", "updated")
	if err = restored.Cleanup(ctx, c, ""); err != nil {
		t.Fatal(err)
	}
	if err = restored.CleanupSnapshotRefs(ctx); err != nil {
		t.Fatal(err)
	}
	if err = restored.ValidateSnapshot(ctx, accepted); err == nil {
		t.Fatal("retired snapshot survived cleanup")
	}
	draftFile(t, m.Root, ".git/HEAD", "host-only")
	draftFile(t, m.Root, "private/state", "private")
	_ = captureDraft(t, restored, m.Root)
}

func TestGoGitThreeWayMerge(t *testing.T) {
	for _, tc := range []struct{ name, base, ours, theirs, want, reason string }{
		{"independent", "a\nb\nc", "A\nb\nc", "a\nb\nC", "A\nb\nC", ""},
		{"crlf", "a\r\nb\r\nc\r\n", "A\r\nb\r\nc\r\n", "a\r\nb\r\nC\r\n", "A\r\nb\r\nC\r\n", ""},
		{"identical", "a", "b", "b", "b", ""},
		{"content", "top\na\nend", "top\nb\nend", "top\nc\nend", "top\n<<<<<<< ours\nb\n=======\nc\n>>>>>>> theirs\nend", "content"},
		{"without newline", "original", "left", "right", "<<<<<<< ours\nleft\n=======\nright\n>>>>>>> theirs\n", "content"},
		{"binary", "\x00a", "\x00b", "\x00c", "\x00b", "binary"},
		{"invalid utf8", "a", "\xff", "\xfe", "\xff", "binary"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := goGitFixture(t, Config{})
			snapshots := []Snapshot{}
			for _, text := range []string{tc.base, tc.ours, tc.theirs} {
				writeTest(t, filepath.Join(m.Root, "code.lua"), text)
				snapshots = append(snapshots, captureDraft(t, m, m.Root))
			}
			result, err := m.Merge(t.Context(), snapshots[0], snapshots[1], snapshots[2])
			if err != nil {
				t.Fatal(err)
			}
			if tc.reason == "" {
				if len(result.Conflicts) != 0 {
					t.Fatalf("unexpected conflicts: %+v", result.Conflicts)
				}
			} else {
				if len(result.Conflicts) != 1 {
					t.Fatal(result.Conflicts)
				}
				c := result.Conflicts[0]
				if !strings.Contains(c.Type, tc.reason) || len(c.Entries) != 3 || !slices.Equal(c.Paths, []string{"code.lua"}) || c.Base != snapshots[0] || c.Ours != snapshots[1] || c.Theirs != snapshots[2] {
					t.Fatal(c)
				}
			}
			draftFile(t, copyDraft(t, m, result.Snapshot).Path, "code.lua", tc.want)
			draftFile(t, m.Root, "code.lua", tc.theirs)
		})
	}
}

func TestGoGitPreviewDriftAndReconciliation(t *testing.T) {
	ctx := t.Context()
	m := goGitFixture(t, Config{})
	writeTest(t, filepath.Join(m.Root, "edit"), "before")
	writeTest(t, filepath.Join(m.Root, "remove"), "obsolete")
	base := captureDraft(t, m, m.Root)
	a := copyDraft(t, m, base)
	writeTest(t, filepath.Join(a.Path, "edit"), "after")
	writeTest(t, filepath.Join(a.Path, "new"), "\x00asset")
	if err := os.Remove(filepath.Join(a.Path, "remove")); err != nil {
		t.Fatal(err)
	}
	candidate := captureDraft(t, m, a.Path)
	p, err := m.Preview(ctx, base, candidate)
	if err != nil {
		t.Fatal(err)
	}
	if p.Conflicts != "" {
		t.Fatal(p.Conflicts)
	}
	if err = m.Cleanup(ctx, p.Checkout, ""); err != nil {
		t.Fatal(err)
	}
	tree, err := m.BuildApplyPlan(ctx, p.ID, p.Parent, p.Merged, "tree")
	if err != nil {
		t.Fatal(err)
	}
	paths, err := m.BuildApplyPlan(ctx, p.ID, p.Parent, p.Merged, "paths")
	if err != nil {
		t.Fatal(err)
	}
	if len(paths.Paths) != 3 || paths.PatchHash == "" {
		t.Fatal(paths)
	}
	assertStatus := func(want string) {
		t.Helper()
		got, err := m.ReconcileApply(ctx, paths)
		if err != nil || got != want {
			t.Fatalf("reconcile: %q, %v, want %q", got, err, want)
		}
	}
	assertStatus("not_applied")
	writeTest(t, filepath.Join(m.Root, "user"), "preserve")
	if _, err = m.PreflightApply(ctx, tree); !errors.Is(err, ErrParentChanged) {
		t.Fatalf("whole-tree drift: %v", err)
	}
	if _, err = m.PreflightApply(ctx, paths); err != nil {
		t.Fatal(err)
	}
	writeTest(t, filepath.Join(m.Root, "edit"), "manual")
	if err = m.WriteApply(ctx, paths); !errors.Is(err, ErrParentChanged) {
		t.Fatalf("drift after preflight: %v", err)
	}
	draftFile(t, m.Root, "edit", "manual")
	writeTest(t, filepath.Join(m.Root, "edit"), "after")
	assertStatus("recovery_required")
	writeTest(t, filepath.Join(m.Root, "edit"), "before")
	forged := paths
	forged.Paths = slices.Clone(paths.Paths)
	forged.Paths[0].Path = "../unrelated"
	if err = m.WriteApply(ctx, forged); err == nil {
		t.Fatal("accepted a forged path list")
	}
	forged = paths
	forged.PatchHash = "unverified"
	if err = m.WriteApply(ctx, forged); err == nil {
		t.Fatal("accepted a forged patch")
	}
	if err = m.WriteApply(ctx, paths); err != nil {
		t.Fatal(err)
	}
	draftFile(t, m.Root, "user", "preserve")
	draftFile(t, m.Root, "edit", "after")
	draftFile(t, m.Root, "new", "\x00asset")
	if _, err := os.Stat(filepath.Join(m.Root, "remove")); !os.IsNotExist(err) {
		t.Fatal(err)
	}
	assertStatus("applied")
	if err = m.WriteApply(ctx, paths); !errors.Is(err, ErrParentChanged) {
		t.Fatal("replayed an already-applied patch", err)
	}
}

func TestGoGitBoundsAndCancellation(t *testing.T) {
	m := goGitFixture(t, Config{MaxUntrackedFileBytes: 4, MaxUntrackedBytes: 6})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := m.Capture(ctx, m.Root); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	writeTest(t, filepath.Join(m.Root, "big"), "12345")
	if _, err := m.Capture(t.Context(), m.Root); err == nil {
		t.Fatal("accepted large file")
	}
	writeTest(t, filepath.Join(m.Root, "big"), "1234")
	writeTest(t, filepath.Join(m.Root, "next"), "567")
	if _, err := m.Capture(t.Context(), m.Root); err == nil {
		t.Fatal("ignored total size")
	}
	if runtime.GOOS != "windows" {
		if err := os.Remove(filepath.Join(m.Root, "next")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("big", filepath.Join(m.Root, "link")); err != nil {
			t.Fatal(err)
		}
		if _, err := m.Capture(t.Context(), m.Root); err == nil {
			t.Fatal("accepted symlink")
		}
	}
}

func TestGoGitConcurrentCapture(t *testing.T) {
	m := goGitFixture(t, Config{})
	writeTest(t, filepath.Join(m.Root, "main.lua"), "base")
	base := captureDraft(t, m, m.Root)
	var wg sync.WaitGroup
	for range 6 {
		c := copyDraft(t, m, base)
		writeTest(t, filepath.Join(c.Path, "main.lua"), "same edit")
		wg.Go(func() {
			s, err := m.Capture(t.Context(), c.Path)
			if err != nil {
				t.Error(err)
				return
			}
			if err = m.ValidateSnapshot(t.Context(), s); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
}

func TestGoGitCombinedLimits(t *testing.T) {
	ctx := t.Context()
	m := goGitFixture(t, Config{MaxUntrackedFileBytes: 6, MaxUntrackedBytes: 6})
	base := captureDraft(t, m, m.Root)
	a, b := copyDraft(t, m, base), copyDraft(t, m, base)
	writeTest(t, filepath.Join(a.Path, "a"), "1234")
	writeTest(t, filepath.Join(b.Path, "b"), "5678")
	left, right := captureDraft(t, m, a.Path), captureDraft(t, m, b.Path)
	if _, err := m.Merge(ctx, base, left, right); err == nil {
		t.Fatal("two individually valid snapshots exceeded combined size limit")
	}
	plan, err := m.BuildApplyPlan(ctx, "plan", base, left, "paths")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = m.PreflightApply(ctx, plan); err != nil {
		t.Fatal(err)
	}
	writeTest(t, filepath.Join(m.Root, "user"), "5678")
	if err = m.WriteApply(ctx, plan); err == nil {
		t.Fatal("unrelated parent edit exceeded combined limit")
	}
	if _, err = os.Stat(filepath.Join(m.Root, "a")); !os.IsNotExist(err) {
		t.Fatal("partial apply", err)
	}
	draftFile(t, m.Root, "user", "5678")
}

func TestGoGitMatchesNativeGitTree(t *testing.T) {
	native, root := fixture(t)
	if err := os.MkdirAll(filepath.Join(root, "src", "lib"), 0700); err != nil {
		t.Fatal(err)
	}
	writeTest(t, filepath.Join(root, "src", "lib", "main.lua"), "return 1")
	writeTest(t, filepath.Join(root, "src.txt"), "\x00\xff")
	if err := os.Chmod(filepath.Join(root, "a.txt"), 0700); err != nil {
		t.Fatal(err)
	}
	before := captureDraft(t, native, root)
	m := goGitFixture(t, Config{Root: root})
	s := captureDraft(t, m, root)
	if s.Tree != before.Tree {
		t.Fatalf("Go Git tree %s, native Git tree %s", s.Tree, before.Tree)
	}
	c := copyDraft(t, m, s)
	if err := m.CleanupSnapshotRefs(t.Context()); err == nil {
		t.Fatal("retired live snapshot")
	}
	draftFile(t, c.Path, "src/lib/main.lua", "return 1")
	draftFile(t, c.Path, "src.txt", "\x00\xff")
	info, err := os.Stat(filepath.Join(c.Path, "a.txt"))
	if err != nil || info.Mode()&0111 == 0 {
		t.Fatal("executable mode lost", err)
	}
}

func TestGoGitRefusesForeignRootsAndStores(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	ctx := t.Context()
	if _, err := NewGoGit(ctx, Config{Root: os.Getenv("HOME"), Directory: t.TempDir()}); err == nil {
		t.Fatal("captured home directory")
	}
	m := goGitFixture(t, Config{})
	if _, err := NewGoGit(ctx, Config{Root: t.TempDir(), Directory: m.Directory}); err == nil {
		t.Fatal("reused private Git store for another root")
	}
	other := goGitFixture(t, Config{Root: m.Root})
	s := captureDraft(t, m, m.Root)
	if _, err := other.Create(ctx, s); err == nil {
		t.Fatal("restored another manager's snapshot")
	}
	if n, err := other.countCheckouts(); err != nil || n != 0 {
		t.Fatalf("failed restore left %d checkouts: %v", n, err)
	}
}

func TestGoGitStructuralConflicts(t *testing.T) {
	ctx := t.Context()
	m := goGitFixture(t, Config{})
	writeTest(t, filepath.Join(m.Root, "old"), "old")
	base := captureDraft(t, m, m.Root)
	a, b := copyDraft(t, m, base), copyDraft(t, m, base)
	writeTest(t, filepath.Join(a.Path, "new"), "first")
	writeTest(t, filepath.Join(b.Path, "new"), "second")
	writeTest(t, filepath.Join(a.Path, "old"), "modified")
	if err := os.Remove(filepath.Join(b.Path, "old")); err != nil {
		t.Fatal(err)
	}
	writeTest(t, filepath.Join(a.Path, "dir"), "file")
	if err := os.Mkdir(filepath.Join(b.Path, "dir"), 0700); err != nil {
		t.Fatal(err)
	}
	writeTest(t, filepath.Join(b.Path, "dir", "child"), "child")
	left, right := captureDraft(t, m, a.Path), captureDraft(t, m, b.Path)
	for _, pair := range [][2]Snapshot{{left, right}, {right, left}} {
		result, err := m.Merge(ctx, base, pair[0], pair[1])
		if err != nil {
			t.Fatal(err)
		}
		var kinds []string
		for _, conflict := range result.Conflicts {
			kinds = append(kinds, conflict.Type)
		}
		want := []string{"CONFLICT (file/directory)", "CONFLICT (add/add)", "CONFLICT (modify/delete)"}
		if !slices.Equal(kinds, want) {
			t.Fatalf("conflicts: %v", kinds)
		}
		copy := copyDraft(t, m, result.Snapshot)
		draftFile(t, copy.Path, "old", "modified")
		if pair[0] == left {
			draftFile(t, copy.Path, "dir", "file")
		} else {
			draftFile(t, copy.Path, "dir/child", "child")
		}
		if data, err := os.ReadFile(filepath.Join(copy.Path, "new")); err != nil || !strings.Contains(string(data), "<<<<<<< ours") || !strings.Contains(string(data), "second") || !strings.Contains(string(data), "first") {
			t.Fatalf("repair copy: %q, %v", data, err)
		}
	}
}
