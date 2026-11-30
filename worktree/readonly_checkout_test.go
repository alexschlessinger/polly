package worktree

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/alexschlessinger/pollytool/internal/scratch"
)

func TestCreateReadOnlyCheckoutLifecycleAndSlotReuse(t *testing.T) {
	m, root := fixture(t)
	ctx := context.Background()
	writeTest(t, filepath.Join(root, "doc.txt"), "immutable content\n")
	base := testSnapshot(t, m, root)

	// Claim and release an exclusive checkout first, then plant a stale slot
	// scratch to verify CreateReadOnly clears it without claiming a new one.
	exclusive, err := m.Create(ctx, base)
	if err != nil {
		t.Fatal(err)
	}
	slot := filepath.Dir(exclusive.Path)
	if err := m.Cleanup(ctx, exclusive, base.Tree); err != nil {
		t.Fatal(err)
	}
	staleScratch, err := scratch.Claim(slot)
	if err != nil {
		t.Fatal(err)
	}
	writeTest(t, filepath.Join(staleScratch, "leftover"), "stale")

	ro, err := m.CreateReadOnly(ctx, base)
	if err != nil {
		t.Fatal(err)
	}
	if ro.Scratch != "" {
		t.Fatalf("CreateReadOnly claimed slot scratch %q", ro.Scratch)
	}
	if ro.Path != exclusive.Path {
		t.Fatalf("expected slot reuse: got %s, want %s", ro.Path, exclusive.Path)
	}
	for _, path := range []string{staleScratch, staleScratch + ".owner"} {
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			t.Fatalf("CreateReadOnly left stale slot scratch %s: %v", path, err)
		}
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
	for _, path := range []string{ro.Path, filepath.Join(slot, "owner"), filepath.Join(m.Directory, ro.ID+".json")} {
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
	if _, err := os.Lstat(ro2.Path); !os.IsNotExist(err) {
		t.Fatalf("FinishDiscard left %s: %v", ro2.Path, err)
	}
}
