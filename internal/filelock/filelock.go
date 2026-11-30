// Package filelock provides cross-platform file locking backed by flock(2) on
// Unix and LockFileEx/UnlockFileEx on Windows.
//
// Locks are per open file description (each os.OpenFile handle is independent,
// including within the same process). Closing the file releases any lock held
// on it. On Unix locks are advisory and lock mode transitions (shared <->
// exclusive) replace the existing lock in place; on Windows LockFileEx locks
// byte 0 of the file as a mandatory byte-range lock.
package filelock

import (
	"context"
	"errors"
	"os"
	"time"
)

// ErrLocked is returned by non-blocking lock operations when another open file
// description or process holds a conflicting lock.
var ErrLocked = errors.New("file is locked")

// ErrUnsupported is returned on platforms without file locking support.
var ErrUnsupported = errors.New("file locking is not supported on this platform")

const pollInterval = 25 * time.Millisecond

// Lock acquires an exclusive lock on f, blocking until it is available.
func Lock(f *os.File) error {
	if f == nil {
		return os.ErrInvalid
	}
	return lock(f)
}

// TryLock acquires an exclusive lock on f without blocking. It returns an error
// matching ErrLocked if a conflicting lock is held.
func TryLock(f *os.File) error {
	if f == nil {
		return os.ErrInvalid
	}
	return tryLock(f)
}

// RLock acquires a shared lock on f, blocking until it is available.
func RLock(f *os.File) error {
	if f == nil {
		return os.ErrInvalid
	}
	return rLock(f)
}

// TryRLock acquires a shared lock on f without blocking. It returns an error
// matching ErrLocked if a conflicting exclusive lock is held.
func TryRLock(f *os.File) error {
	if f == nil {
		return os.ErrInvalid
	}
	return tryRLock(f)
}

// Unlock releases a lock held on f.
func Unlock(f *os.File) error {
	if f == nil {
		return os.ErrInvalid
	}
	return unlock(f)
}

// LockContext acquires an exclusive lock on f, polling until the lock is
// acquired or ctx is canceled.
func LockContext(ctx context.Context, f *os.File) error {
	return lockContext(ctx, f, TryLock)
}

// RLockContext acquires a shared lock on f, polling until the lock is acquired
// or ctx is canceled.
func RLockContext(ctx context.Context, f *os.File) error {
	return lockContext(ctx, f, TryRLock)
}

func lockContext(ctx context.Context, f *os.File, try func(*os.File) error) error {
	if f == nil {
		return os.ErrInvalid
	}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		err := try(f)
		if err == nil {
			return nil
		}
		if !errors.Is(err, ErrLocked) {
			return err
		}
		timer := time.NewTimer(pollInterval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}
