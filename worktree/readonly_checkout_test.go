package worktree

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCreateReadOnlyCheckoutLifecycle(t *testing.T) {
	m, root := fixture(t)
	ctx := context.Background()
	writeTest(t, filepath.Join(root, "doc.txt"), "immutable content\n")
	base := testSnapshot(t, m, root)

	ro, err := m.CreateReadOnly(ctx, base)
	if err != nil {
		t.Fatal(err)
	}
	if ro.Scratch != "" {
		t.Fatalf("CreateReadOnly claimed checkout scratch %q", ro.Scratch)
	}
	if filepath.Dir(ro.Path) != filepath.Join(m.Directory, ro.ID[:tokenLen]) {
		t.Fatalf("read-only checkout path = %s, want <dir>/%s/tree", ro.Path, ro.ID[:tokenLen])
	}
	if data, err := os.ReadFile(filepath.Join(ro.Path, "doc.txt")); err != nil || string(data) != "immutable content\n" {
		t.Fatalf("read-only checkout contents = %q, %v", data, err)
	}
	if present, err := m.CheckoutPresent(ctx, ro); err != nil || !present {
		t.Fatalf("CheckoutPresent = %v, %v", present, err)
	}
	if unchanged, err := m.Unchanged(ctx, ro); err != nil || !unchanged {
		t.Fatalf("Unchanged = %v, %v", unchanged, err)
	}
	if err := m.FinishCleanup(ctx, ro, base.Tree); err != nil {
		t.Fatalf("FinishCleanup: %v", err)
	}
	for _, path := range []string{ro.Path, filepath.Dir(ro.Path), filepath.Join(m.Directory, ro.ID+".json")} {
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			t.Fatalf("FinishCleanup left %s: %v", path, err)
		}
	}

	// Verify dirty read-only checkout is still caught by FinishCleanup and
	// removable via FinishDiscard.
	ro2, err := m.CreateReadOnly(ctx, base)
	if err != nil {
		t.Fatal(err)
	}
	if ro2.ID == ro.ID || ro2.Path == ro.Path {
		t.Fatalf("second read-only checkout reused path: %s", ro2.Path)
	}
	writeTest(t, filepath.Join(ro2.Path, "unexpected.txt"), "dirty\n")
	if unchanged, err := m.Unchanged(ctx, ro2); err != nil || unchanged {
		t.Fatalf("Unchanged on dirty checkout = %v, %v", unchanged, err)
	}
	if err := m.FinishCleanup(ctx, ro2, base.Tree); err == nil || !strings.Contains(err.Error(), "unintegrated changes") {
		t.Fatalf("FinishCleanup on dirty read-only checkout = %v", err)
	}
	if err := m.FinishDiscard(ctx, ro2); err != nil {
		t.Fatalf("FinishDiscard: %v", err)
	}
	for _, path := range []string{ro2.Path, filepath.Dir(ro2.Path)} {
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			t.Fatalf("FinishDiscard left %s: %v", path, err)
		}
	}
}
