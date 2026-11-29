package main

import (
	"errors"
	"os"

	"github.com/alexschlessinger/pollytool/internal/filelock"
)

// lockFile takes an exclusive advisory lock on f, released by unlockFile.
// It is a no-op where advisory file locks are unavailable.
func lockFile(f *os.File) error {
	err := filelock.Lock(f)
	if errors.Is(err, filelock.ErrUnsupported) {
		return nil
	}
	return err
}

func unlockFile(f *os.File) error {
	err := filelock.Unlock(f)
	if errors.Is(err, filelock.ErrUnsupported) {
		return nil
	}
	return err
}
