package filelock

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func openLockFile(t *testing.T, path string) *os.File {
	t.Helper()
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatalf("open %s: %v", path, err)
	}
	t.Cleanup(func() { _ = f.Close() })
	return f
}

func TestNilFile(t *testing.T) {
	ctx := context.Background()
	for name, err := range map[string]error{
		"Lock":         Lock(nil),
		"TryLock":      TryLock(nil),
		"RLock":        RLock(nil),
		"TryRLock":     TryRLock(nil),
		"Unlock":       Unlock(nil),
		"LockContext":  LockContext(ctx, nil),
		"RLockContext": RLockContext(ctx, nil),
	} {
		if !errors.Is(err, os.ErrInvalid) {
			t.Fatalf("%s(nil) = %v, want os.ErrInvalid", name, err)
		}
	}
}

func TestExclusiveLockAndUnlock(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.lock")
	f1 := openLockFile(t, path)
	f2 := openLockFile(t, path)

	if err := Lock(f1); err != nil {
		if errors.Is(err, ErrUnsupported) {
			t.Skip("file locking unsupported on this platform")
		}
		t.Fatalf("Lock(f1): %v", err)
	}

	if err := TryLock(f2); !errors.Is(err, ErrLocked) {
		t.Fatalf("TryLock(f2) while locked = %v, want ErrLocked", err)
	}
	if err := TryRLock(f2); !errors.Is(err, ErrLocked) {
		t.Fatalf("TryRLock(f2) while exclusively locked = %v, want ErrLocked", err)
	}

	if err := Unlock(f1); err != nil {
		t.Fatalf("Unlock(f1): %v", err)
	}

	if err := TryLock(f2); err != nil {
		t.Fatalf("TryLock(f2) after unlock: %v", err)
	}
	if err := Unlock(f2); err != nil {
		t.Fatalf("Unlock(f2): %v", err)
	}
}

func TestSharedLocksCoexistAndExcludeExclusive(t *testing.T) {
	path := filepath.Join(t.TempDir(), "shared.lock")
	f1 := openLockFile(t, path)
	f2 := openLockFile(t, path)
	f3 := openLockFile(t, path)

	if err := TryRLock(f1); err != nil {
		if errors.Is(err, ErrUnsupported) {
			t.Skip("file locking unsupported on this platform")
		}
		t.Fatalf("TryRLock(f1): %v", err)
	}
	if err := TryRLock(f2); err != nil {
		t.Fatalf("TryRLock(f2) alongside f1: %v", err)
	}
	if err := TryLock(f3); !errors.Is(err, ErrLocked) {
		t.Fatalf("TryLock(f3) while shared locks held = %v, want ErrLocked", err)
	}

	if err := Unlock(f1); err != nil {
		t.Fatalf("Unlock(f1): %v", err)
	}
	if err := TryLock(f3); !errors.Is(err, ErrLocked) {
		t.Fatalf("TryLock(f3) with f2 still holding shared lock = %v, want ErrLocked", err)
	}

	if err := Unlock(f2); err != nil {
		t.Fatalf("Unlock(f2): %v", err)
	}
	if err := TryLock(f3); err != nil {
		t.Fatalf("TryLock(f3) after all shared locks released: %v", err)
	}
	if err := Unlock(f3); err != nil {
		t.Fatalf("Unlock(f3): %v", err)
	}
}

func TestBlockingLockWaitsForRelease(t *testing.T) {
	path := filepath.Join(t.TempDir(), "blocking.lock")
	f1 := openLockFile(t, path)
	f2 := openLockFile(t, path)

	if err := Lock(f1); err != nil {
		if errors.Is(err, ErrUnsupported) {
			t.Skip("file locking unsupported on this platform")
		}
		t.Fatalf("Lock(f1): %v", err)
	}

	acquired := make(chan error, 1)
	go func() {
		acquired <- Lock(f2)
	}()

	select {
	case err := <-acquired:
		t.Fatalf("Lock(f2) returned while f1 held lock: %v", err)
	case <-time.After(60 * time.Millisecond):
	}

	if err := Unlock(f1); err != nil {
		t.Fatalf("Unlock(f1): %v", err)
	}

	select {
	case err := <-acquired:
		if err != nil {
			t.Fatalf("Lock(f2): %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Lock(f2) did not acquire after f1 unlocked")
	}
	if err := Unlock(f2); err != nil {
		t.Fatalf("Unlock(f2): %v", err)
	}
}

func TestBlockingRLockWaitsForExclusiveRelease(t *testing.T) {
	path := filepath.Join(t.TempDir(), "blocking-shared.lock")
	f1 := openLockFile(t, path)
	f2 := openLockFile(t, path)

	if err := Lock(f1); err != nil {
		if errors.Is(err, ErrUnsupported) {
			t.Skip("file locking unsupported on this platform")
		}
		t.Fatalf("Lock(f1): %v", err)
	}

	acquired := make(chan error, 1)
	go func() {
		acquired <- RLock(f2)
	}()

	select {
	case err := <-acquired:
		t.Fatalf("RLock(f2) returned while f1 held exclusive lock: %v", err)
	case <-time.After(60 * time.Millisecond):
	}

	if err := Unlock(f1); err != nil {
		t.Fatalf("Unlock(f1): %v", err)
	}

	select {
	case err := <-acquired:
		if err != nil {
			t.Fatalf("RLock(f2): %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("RLock(f2) did not acquire after f1 unlocked")
	}
	if err := Unlock(f2); err != nil {
		t.Fatalf("Unlock(f2): %v", err)
	}
}

func TestLockContext(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ctx.lock")
	f1 := openLockFile(t, path)
	f2 := openLockFile(t, path)

	// Already canceled context fails immediately without acquiring.
	canceled, cancelNow := context.WithCancel(context.Background())
	cancelNow()
	if err := LockContext(canceled, f1); !errors.Is(err, context.Canceled) {
		t.Fatalf("LockContext(canceled) = %v, want context.Canceled", err)
	}

	if err := Lock(f1); err != nil {
		if errors.Is(err, ErrUnsupported) {
			t.Skip("file locking unsupported on this platform")
		}
		t.Fatalf("Lock(f1): %v", err)
	}

	// Times out while f1 holds the lock.
	shortCtx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer cancel()
	if err := LockContext(shortCtx, f2); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("LockContext(contended) = %v, want context.DeadlineExceeded", err)
	}

	// Succeeds once f1 releases before deadline.
	waitCtx, waitCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer waitCancel()
	done := make(chan error, 1)
	go func() {
		done <- LockContext(waitCtx, f2)
	}()

	time.Sleep(50 * time.Millisecond)
	if err := Unlock(f1); err != nil {
		t.Fatalf("Unlock(f1): %v", err)
	}
	if err := <-done; err != nil {
		t.Fatalf("LockContext(f2) after unlock: %v", err)
	}
	if err := Unlock(f2); err != nil {
		t.Fatalf("Unlock(f2): %v", err)
	}
}

func TestRLockContext(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rctx.lock")
	f1 := openLockFile(t, path)
	f2 := openLockFile(t, path)

	if err := Lock(f1); err != nil {
		if errors.Is(err, ErrUnsupported) {
			t.Skip("file locking unsupported on this platform")
		}
		t.Fatalf("Lock(f1): %v", err)
	}

	shortCtx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer cancel()
	if err := RLockContext(shortCtx, f2); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("RLockContext(contended) = %v, want context.DeadlineExceeded", err)
	}

	waitCtx, waitCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer waitCancel()
	done := make(chan error, 1)
	go func() {
		done <- RLockContext(waitCtx, f2)
	}()

	time.Sleep(50 * time.Millisecond)
	if err := Unlock(f1); err != nil {
		t.Fatalf("Unlock(f1): %v", err)
	}
	if err := <-done; err != nil {
		t.Fatalf("RLockContext(f2) after unlock: %v", err)
	}
	if err := Unlock(f2); err != nil {
		t.Fatalf("Unlock(f2): %v", err)
	}
}

func TestClosingFileReleasesLock(t *testing.T) {
	path := filepath.Join(t.TempDir(), "close.lock")
	f1, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatalf("open f1: %v", err)
	}
	f2 := openLockFile(t, path)

	if err := Lock(f1); err != nil {
		_ = f1.Close()
		if errors.Is(err, ErrUnsupported) {
			t.Skip("file locking unsupported on this platform")
		}
		t.Fatalf("Lock(f1): %v", err)
	}
	if err := TryLock(f2); !errors.Is(err, ErrLocked) {
		_ = f1.Close()
		t.Fatalf("TryLock(f2) while f1 open = %v, want ErrLocked", err)
	}
	if err := f1.Close(); err != nil {
		t.Fatalf("f1.Close(): %v", err)
	}
	if err := TryLock(f2); err != nil {
		t.Fatalf("TryLock(f2) after f1.Close(): %v", err)
	}
	if err := Unlock(f2); err != nil {
		t.Fatalf("Unlock(f2): %v", err)
	}
}

func TestClosedFileReturnsNonContentionError(t *testing.T) {
	path := filepath.Join(t.TempDir(), "closed.lock")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	err = TryLock(f)
	if err == nil {
		t.Fatal("TryLock on closed file succeeded")
	}
	if errors.Is(err, ErrUnsupported) {
		t.Skip("file locking unsupported on this platform")
	}
	if errors.Is(err, ErrLocked) {
		t.Fatalf("TryLock on closed file returned ErrLocked: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	start := time.Now()
	err = LockContext(ctx, f)
	if err == nil || errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("LockContext on closed file = %v, want immediate OS error", err)
	}
	if time.Since(start) > 250*time.Millisecond {
		t.Fatalf("LockContext on closed file polled instead of failing fast: %v", time.Since(start))
	}
}

func TestConcurrentMutualExclusion(t *testing.T) {
	path := filepath.Join(t.TempDir(), "concurrent.lock")
	probe := openLockFile(t, path)
	if err := TryLock(probe); err != nil {
		if errors.Is(err, ErrUnsupported) {
			t.Skip("file locking unsupported on this platform")
		}
		t.Fatalf("probe TryLock: %v", err)
	}
	if err := Unlock(probe); err != nil {
		t.Fatalf("probe Unlock: %v", err)
	}

	const workers = 6
	const iters = 15
	var active atomic.Int32
	var violations atomic.Int32
	var wg sync.WaitGroup

	for w := range workers {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := range iters {
				f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
				if err != nil {
					t.Errorf("worker %d open: %v", id, err)
					return
				}
				if i%2 == 0 {
					err = Lock(f)
				} else {
					err = LockContext(context.Background(), f)
				}
				if err != nil {
					_ = f.Close()
					t.Errorf("worker %d lock: %v", id, err)
					return
				}
				if active.Add(1) != 1 {
					violations.Add(1)
				}
				time.Sleep(time.Millisecond)
				active.Add(-1)
				if err := Unlock(f); err != nil {
					t.Errorf("worker %d unlock: %v", id, err)
				}
				_ = f.Close()
			}
		}(w)
	}
	wg.Wait()
	if v := violations.Load(); v != 0 {
		t.Fatalf("observed %d mutual exclusion violations", v)
	}
}

func TestUnixUpgradeAndDowngrade(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("flock in-place upgrade/downgrade semantics are Unix-specific")
	}
	path := filepath.Join(t.TempDir(), "upgrade.lock")
	f1 := openLockFile(t, path)
	f2 := openLockFile(t, path)

	if err := TryRLock(f1); err != nil {
		if errors.Is(err, ErrUnsupported) {
			t.Skip("file locking unsupported on this platform")
		}
		t.Fatalf("TryRLock(f1): %v", err)
	}
	if err := TryLock(f1); err != nil {
		t.Fatalf("upgrade TryLock(f1): %v", err)
	}
	if err := TryRLock(f2); !errors.Is(err, ErrLocked) {
		t.Fatalf("TryRLock(f2) during exclusive = %v, want ErrLocked", err)
	}
	if err := RLock(f1); err != nil {
		t.Fatalf("downgrade RLock(f1): %v", err)
	}
	if err := TryRLock(f2); err != nil {
		t.Fatalf("TryRLock(f2) after downgrade: %v", err)
	}
	if err := Unlock(f2); err != nil {
		t.Fatalf("Unlock(f2): %v", err)
	}
	if err := Unlock(f1); err != nil {
		t.Fatalf("Unlock(f1): %v", err)
	}
}
