package codex

import (
	"context"
	"os"

	"github.com/alexschlessinger/pollytool/internal/filelock"
	"github.com/alexschlessinger/pollytool/internal/safefile"
)

// lockFile takes an exclusive advisory lock on path, creating it readable
// by its owner alone, and returns the release. It waits as long as ctx
// allows.
func lockFile(ctx context.Context, path string) (func(), error) {
	f, err := safefile.OpenRegular(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, err
	}
	if err := filelock.LockContext(ctx, f); err != nil {
		_ = f.Close()
		return nil, err
	}
	return func() {
		_ = filelock.Unlock(f)
		_ = f.Close()
	}, nil
}
