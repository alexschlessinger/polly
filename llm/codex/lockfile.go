package codex

import (
	"context"
	"errors"
	"os"

	"github.com/alexschlessinger/pollytool/internal/filelock"
)

// lockFile takes an exclusive advisory lock on path, creating it readable
// by its owner alone, and returns the release. It waits as long as ctx
// allows. Where advisory file locks are unavailable, it is a no-op and
// refreshes from several processes are serialized only within each process.
func lockFile(ctx context.Context, path string) (func(), error) {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, err
	}
	if err := filelock.LockContext(ctx, f); err != nil {
		_ = f.Close()
		if errors.Is(err, filelock.ErrUnsupported) {
			return func() {}, nil
		}
		return nil, err
	}
	return func() {
		_ = filelock.Unlock(f)
		_ = f.Close()
	}, nil
}
