//go:build unix

package safefile

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

// walkNoFollow opens the parent directory of path from the root one
// component at a time, each with O_NOFOLLOW so a symlink anywhere in the
// route fails the walk instead of redirecting it. It returns the parent's
// descriptor and the final component, which is empty for the root itself.
func walkNoFollow(path string) (dirfd int, last string, err error) {
	if !filepath.IsAbs(path) {
		return -1, "", &os.PathError{Op: "open", Path: path, Err: errors.New("path is not absolute")}
	}
	sep := string(os.PathSeparator)
	components := strings.Split(strings.TrimPrefix(filepath.Clean(path), sep), sep)
	dirfd, err = openat(unix.AT_FDCWD, sep, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return -1, "", &os.PathError{Op: "open", Path: sep, Err: err}
	}
	if len(components) == 1 && components[0] == "" {
		return dirfd, "", nil
	}
	for i, component := range components[:len(components)-1] {
		fd, err := openat(dirfd, component, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		unix.Close(dirfd)
		if err != nil {
			return -1, "", &os.PathError{Op: "open", Path: sep + strings.Join(components[:i+1], sep), Err: symlinkError(err)}
		}
		dirfd = fd
	}
	return dirfd, components[len(components)-1], nil
}

// openRegular opens the final component of a no-follow walk non-blocking so
// a FIFO or device cannot stall the caller before it is rejected; the
// descriptor is switched back to blocking mode once it is known to be a
// regular file.
func openRegular(path string, flag int, perm os.FileMode) (*os.File, error) {
	dirfd, last, err := walkNoFollow(path)
	if err != nil {
		return nil, err
	}
	path = filepath.Clean(path)
	if last == "" {
		unix.Close(dirfd)
		return nil, &NotRegularError{Path: path, Mode: os.ModeDir | 0o755}
	}
	fd, err := openat(dirfd, last, flag|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, uint32(perm.Perm()))
	unix.Close(dirfd)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: symlinkError(err)}
	}
	return regularFile(fd, path)
}

// openRegularFollow opens path as open(2) would, following symlinks, and
// applies the same non-blocking open and regular-file verification.
func openRegularFollow(path string) (*os.File, error) {
	fd, err := openat(unix.AT_FDCWD, path, unix.O_RDONLY|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	return regularFile(fd, path)
}

// regularFile verifies that the non-blocking descriptor fd is a regular file,
// switches it back to blocking mode and wraps it; on failure fd is closed.
func regularFile(fd int, path string) (*os.File, error) {
	var st unix.Stat_t
	if err := ignoringEINTR(func() error { return unix.Fstat(fd, &st) }); err != nil {
		unix.Close(fd)
		return nil, &os.PathError{Op: "stat", Path: path, Err: err}
	}
	if st.Mode&unix.S_IFMT != unix.S_IFREG {
		unix.Close(fd)
		return nil, &NotRegularError{Path: path, Mode: fileMode(uint32(st.Mode))}
	}
	if err := unix.SetNonblock(fd, false); err != nil {
		unix.Close(fd)
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	return os.NewFile(uintptr(fd), path), nil
}

// openDirectory opens the final component of a no-follow walk as a
// directory; the root opens as itself.
func openDirectory(path string) (*os.File, error) {
	dirfd, last, err := walkNoFollow(path)
	if err != nil {
		return nil, err
	}
	path = filepath.Clean(path)
	if last == "" {
		return os.NewFile(uintptr(dirfd), path), nil
	}
	fd, err := openat(dirfd, last, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	unix.Close(dirfd)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: symlinkError(err)}
	}
	return os.NewFile(uintptr(fd), path), nil
}

// mkdirAllNoFollow walks path from the root one component at a time using
// openat(..., O_DIRECTORY|O_NOFOLLOW) and creates missing components with
// mkdirat, refusing any symlink along the route.
func mkdirAllNoFollow(path string, perm os.FileMode) error {
	if !filepath.IsAbs(path) {
		return &os.PathError{Op: "mkdir", Path: path, Err: errors.New("path is not absolute")}
	}
	sep := string(os.PathSeparator)
	components := strings.Split(strings.TrimPrefix(filepath.Clean(path), sep), sep)
	dirfd, err := openat(unix.AT_FDCWD, sep, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return &os.PathError{Op: "mkdir", Path: sep, Err: err}
	}
	if len(components) == 1 && components[0] == "" {
		unix.Close(dirfd)
		return nil
	}
	for i, component := range components {
		curPath := sep + strings.Join(components[:i+1], sep)
		fd, err := openat(dirfd, component, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if err == syscall.ENOENT {
			if mkErr := mkdirat(dirfd, component, uint32(perm.Perm())); mkErr != nil && mkErr != syscall.EEXIST {
				unix.Close(dirfd)
				return &os.PathError{Op: "mkdir", Path: curPath, Err: mkErr}
			}
			fd, err = openat(dirfd, component, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		}
		unix.Close(dirfd)
		if err != nil {
			return &os.PathError{Op: "mkdir", Path: curPath, Err: symlinkError(err)}
		}
		dirfd = fd
	}
	unix.Close(dirfd)
	return nil
}

func mkdirat(dirfd int, name string, mode uint32) error {
	for {
		err := unix.Mkdirat(dirfd, name, mode)
		if err == syscall.EINTR {
			continue
		}
		return err
	}
}

func openat(dirfd int, name string, flag int, mode uint32) (int, error) {
	for {
		fd, err := unix.Openat(dirfd, name, flag, mode)
		if err == syscall.EINTR {
			continue
		}
		return fd, err
	}
}

func ignoringEINTR(fn func() error) error {
	for {
		err := fn()
		if err != syscall.EINTR {
			return err
		}
	}
}

// symlinkError makes the refusal of a symlinked component recognizable: the
// kernel reports ELOOP (Linux) or EMLINK (macOS) when O_NOFOLLOW meets a link.
func symlinkError(err error) error {
	switch err {
	case syscall.ELOOP, syscall.EMLINK:
		return fmt.Errorf("%w: refusing to follow a symbolic link", err)
	}
	return err
}

func fileMode(mode uint32) os.FileMode {
	out := os.FileMode(mode & 0o777)
	switch mode & unix.S_IFMT {
	case unix.S_IFDIR:
		out |= os.ModeDir
	case unix.S_IFIFO:
		out |= os.ModeNamedPipe
	case unix.S_IFSOCK:
		out |= os.ModeSocket
	case unix.S_IFLNK:
		out |= os.ModeSymlink
	case unix.S_IFBLK:
		out |= os.ModeDevice
	case unix.S_IFCHR:
		out |= os.ModeDevice | os.ModeCharDevice
	}
	return out
}
