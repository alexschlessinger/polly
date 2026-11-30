//go:build unix

package filelock

import (
	"errors"
	"fmt"
	"os"
	"runtime"

	"golang.org/x/sys/unix"
)

func lock(f *os.File) error     { return flock(f, unix.LOCK_EX) }
func tryLock(f *os.File) error  { return flock(f, unix.LOCK_EX|unix.LOCK_NB) }
func rLock(f *os.File) error    { return flock(f, unix.LOCK_SH) }
func tryRLock(f *os.File) error { return flock(f, unix.LOCK_SH|unix.LOCK_NB) }
func unlock(f *os.File) error   { return flock(f, unix.LOCK_UN) }

func flock(f *os.File, how int) error {
	defer runtime.KeepAlive(f)
	fd := int(f.Fd())
	for {
		err := unix.Flock(fd, how)
		if err == nil {
			return nil
		}
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if how&unix.LOCK_NB != 0 && (errors.Is(err, unix.EWOULDBLOCK) || errors.Is(err, unix.EAGAIN)) {
			return fmt.Errorf("%w: %w", ErrLocked, err)
		}
		return err
	}
}
