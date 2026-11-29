//go:build windows

package filelock

import (
	"errors"
	"fmt"
	"os"
	"runtime"

	"golang.org/x/sys/windows"
)

func lock(f *os.File) error {
	return lockFileEx(f, windows.LOCKFILE_EXCLUSIVE_LOCK)
}

func tryLock(f *os.File) error {
	return lockFileEx(f, windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY)
}

func rLock(f *os.File) error {
	return lockFileEx(f, 0)
}

func tryRLock(f *os.File) error {
	return lockFileEx(f, windows.LOCKFILE_FAIL_IMMEDIATELY)
}

func unlock(f *os.File) error {
	defer runtime.KeepAlive(f)
	var overlapped windows.Overlapped
	return windows.UnlockFileEx(windows.Handle(f.Fd()), 0, 1, 0, &overlapped)
}

func lockFileEx(f *os.File, flags uint32) error {
	defer runtime.KeepAlive(f)
	var overlapped windows.Overlapped
	err := windows.LockFileEx(windows.Handle(f.Fd()), flags, 0, 1, 0, &overlapped)
	if err == nil {
		return nil
	}
	if flags&windows.LOCKFILE_FAIL_IMMEDIATELY != 0 &&
		(errors.Is(err, windows.ERROR_LOCK_VIOLATION) || errors.Is(err, windows.ERROR_IO_PENDING)) {
		return fmt.Errorf("%w: %w", ErrLocked, err)
	}
	return err
}
