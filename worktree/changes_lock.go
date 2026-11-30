package worktree

import (
	"errors"
	"io"
	"os"

	"github.com/alexschlessinger/pollytool/internal/filelock"
)

// Observers share a lease; pruning requires the exclusive lease. Closing the
// descriptor releases it, including when a process exits unexpectedly.
func lockChangeStore(path string, exclusive bool) (io.Closer, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if exclusive {
		err = filelock.TryLock(f)
	} else {
		err = filelock.TryRLock(f)
	}
	if err != nil {
		_ = f.Close()
		if errors.Is(err, filelock.ErrUnsupported) {
			return nil, errors.New("change tracking leases are unsupported on this platform")
		}
		return nil, err
	}
	return f, nil
}
