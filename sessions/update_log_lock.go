package sessions

import (
	"errors"
	"os"

	"github.com/alexschlessinger/pollytool/internal/filelock"
)

// lockLogFile takes the exclusive lock on an owner's lock file without
// waiting, and reports whether it got it. The lock goes when the file is
// closed or the process ends. Where file locks are unavailable, it reports
// no lock taken so logs whose owners may still be running are not recovered.
func lockLogFile(f *os.File) (bool, error) {
	err := filelock.TryLock(f)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, filelock.ErrLocked) || errors.Is(err, filelock.ErrUnsupported) {
		return false, nil
	}
	return false, err
}
