package updatelog

import (
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/alexschlessinger/pollytool/internal/filelock"
)

// Log is one store handle's part of the update log.
type Log struct {
	dir   string
	owner []byte
	// lock stays locked while the owner lives.
	lock *os.File

	mu     sync.Mutex
	active *os.File
	size   int64
	number int
	// files are the owner's log files, oldest first, each with the place of
	// the last update it holds. The last one is the active file.
	files []segmentFile
	frame []byte
}

type segmentFile struct {
	path string
	last uint64
}

// Dir returns the update log directory beside databasePath.
func Dir(databasePath string) string { return databasePath + DirSuffix }

// LockPath returns the lock file path for owner inside dir.
func LockPath(dir string, owner []byte) string {
	return filepath.Join(dir, hex.EncodeToString(owner)+".lock")
}

// SameFilePath reports whether open file f still refers to path on disk.
func SameFilePath(f *os.File, path string) (bool, error) {
	openInfo, err := f.Stat()
	if err != nil {
		return false, err
	}
	pathInfo, err := os.Stat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	return os.SameFile(openInfo, pathInfo), nil
}

// TryLock takes the exclusive lock on an owner's lock file without waiting,
// and reports whether it got it. The lock goes when the file is closed or the
// process ends. Where file locks are unavailable, it reports no lock taken so
// logs whose owners may still be running are not recovered.
func TryLock(f *os.File) (bool, error) {
	err := filelock.TryLock(f)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, filelock.ErrLocked) || errors.Is(err, filelock.ErrUnsupported) {
		return false, nil
	}
	return false, err
}

// RemoveIfPresent removes path, ignoring os.ErrNotExist.
func RemoveIfPresent(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// ScanOwners returns the hex owner IDs present in dir (excluding ownHex),
// mapping each owner to whether at least one .log segment file was observed.
func ScanOwners(dir, ownHex string) (map[string]bool, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read update log directory: %w", err)
	}
	owners := map[string]bool{}
	for _, entry := range entries {
		name := entry.Name()
		if len(name) < 2*IDBytes || entry.IsDir() {
			continue
		}
		owner := name[:2*IDBytes]
		if owner == ownHex {
			continue
		}
		if strings.HasSuffix(name, ".log") {
			owners[owner] = true
		} else if strings.HasSuffix(name, ".lock") {
			if _, seen := owners[owner]; !seen {
				owners[owner] = false
			}
		}
	}
	return owners, nil
}

// OwnerFiles returns the sorted .log segment file paths belonging to owner in dir.
func OwnerFiles(dir string, owner []byte) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	prefix := hex.EncodeToString(owner) + "-"
	var files []string
	for _, entry := range entries {
		name := entry.Name()
		if !entry.IsDir() && strings.HasPrefix(name, prefix) && strings.HasSuffix(name, ".log") {
			files = append(files, filepath.Join(dir, name))
		}
	}
	slices.Sort(files)
	return files, nil
}

// Open creates a new owner's part of the log beside the database.
func Open(databasePath string) (*Log, error) {
	return open(databasePath, filelock.TryLock)
}

// open is Open with the call that locks a file given, which a test replaces
// to put Open where a lock held elsewhere, or a platform without locks, does.
func open(databasePath string, tryLock func(*os.File) error) (*Log, error) {
	dir := Dir(databasePath)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create update log directory: %w", err)
	}
	for range 8 {
		owner := make([]byte, IDBytes)
		if _, err := rand.Read(owner); err != nil {
			return nil, err
		}
		lockPath := LockPath(dir, owner)
		lock, err := os.OpenFile(lockPath, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			return nil, fmt.Errorf("create update log lock: %w", err)
		}
		err = tryLock(lock)
		if errors.Is(err, filelock.ErrLocked) {
			// Only a store recovering the logs of owners that are gone locks
			// a file it did not create, and it removes one that has no logs.
			// This one came between OpenFile and the lock: retry with a fresh
			// owner ID, as below. Waiting for the lock instead would win a
			// file about to be unlinked. Whoever holds the file open may keep
			// it from being removed here; a recovery removes it then.
			_ = lock.Close()
			_ = RemoveIfPresent(lockPath)
			continue
		}
		if err != nil {
			// Not held but unavailable, as where the platform has no file
			// locks: no other name fares better.
			return nil, fmt.Errorf("lock update log: %w", errors.Join(err, lock.Close(), RemoveIfPresent(lockPath)))
		}
		// Confirm a concurrent recoverer did not unlink lockPath between
		// OpenFile and TryLock; if it did, retry with a fresh owner ID.
		same, err := SameFilePath(lock, lockPath)
		if err != nil {
			return nil, fmt.Errorf("stat update log lock: %w", errors.Join(err, lock.Close(), RemoveIfPresent(lockPath)))
		}
		if !same {
			_ = lock.Close()
			continue
		}
		return &Log{dir: dir, owner: owner, lock: lock}, nil
	}
	return nil, errors.New("lock update log: lock file held or unlinked during creation")
}

// Owner returns the 16-byte owner ID for this log handle.
func (l *Log) Owner() []byte { return l.owner }

// OwnerHex returns the hex-encoded owner ID for this log handle.
func (l *Log) OwnerHex() string { return hex.EncodeToString(l.owner) }

// Append writes one frame holding encoded records whose places run from first to last.
func (l *Log) Append(first, last uint64, records []byte) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.active == nil || l.size >= logSegmentBytes {
		if err := l.rotate(); err != nil {
			return err
		}
	}
	l.frame = AppendFrame(l.frame[:0], first, records)
	n, err := l.active.Write(l.frame)
	l.size += int64(n)
	if err != nil {
		return fmt.Errorf("write update log: %w", err)
	}
	l.files[len(l.files)-1].last = last
	return nil
}

// rotate starts a new active file. The caller holds mu.
func (l *Log) rotate() error {
	l.number++
	path := filepath.Join(l.dir, fmt.Sprintf("%x-%08d.log", l.owner, l.number))
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL|os.O_APPEND, 0o600)
	if err != nil {
		return fmt.Errorf("create update log file: %w", err)
	}
	header := append([]byte(logMagic), 0, 0, 0, 0)
	binary.LittleEndian.PutUint32(header[len(logMagic):], logVersion)
	header = append(header, l.owner...)
	if _, err := file.Write(header); err != nil {
		_ = file.Close()
		return fmt.Errorf("write update log header: %w", errors.Join(err, os.Remove(path)))
	}
	if l.active != nil {
		_ = l.active.Close()
	}
	l.active, l.size = file, int64(len(header))
	l.files = append(l.files, segmentFile{path: path})
	return nil
}

// Release removes the files whose every update the database holds, which is
// every update up to place applied. The active file stays.
func (l *Log) Release(applied uint64) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for len(l.files) > 1 && l.files[0].last <= applied {
		if RemoveIfPresent(l.files[0].path) != nil {
			return
		}
		l.files = l.files[1:]
	}
}

// Close gives the log up. With remove set the database holds every update, so
// the owner's files go; otherwise they stay for whoever opens the store next.
func (l *Log) Close(remove bool) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	var err error
	if l.active != nil {
		err = l.active.Close()
		l.active = nil
	}
	if remove {
		for _, file := range l.files {
			err = errors.Join(err, os.Remove(file.path))
		}
		l.files = nil
	}
	lock := l.lock.Name()
	err = errors.Join(err, l.lock.Close())
	if remove {
		err = errors.Join(err, os.Remove(lock))
	}
	return err
}
