package updatelog

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/alexschlessinger/pollytool/internal/filelock"
)

func testRecord(n byte) Record {
	id := func(b byte) []byte { return append(make([]byte, 15), b) }
	rec := Record{
		Parent: id(1), ParentToken: id(2), Session: id(3), SessionToken: id(4),
		Sequence: int64(n), NowNS: 1700000000000000000 + int64(n),
		Appended:   [][]byte{[]byte(`{"role":"user","content":"a"}`), []byte(`{}`)},
		Transcript: &Transcript{Execution: "e", Generation: 2, Sequence: int64(n) + 2},
		Changes: map[string]map[string]json.RawMessage{
			"task": {"kept": json.RawMessage(`{"n":1}`), "gone": nil},
			"mail": {"m": json.RawMessage(`[]`)},
		},
	}
	// Every other update carries an outcome, and every third no transcript.
	if n%2 == 0 {
		rec.Outcome = "paused"
	}
	if n%3 == 0 {
		rec.Transcript = nil
	}
	return rec
}

// A log file gives back the updates appended to it, with the place each was
// accepted at, and a file cut short or damaged gives back the updates of the
// frames before the damage.
func TestUpdateLogReadsWhatWasAppendedUpToDamage(t *testing.T) {
	path := filepath.Join(t.TempDir(), "polly.db")
	log, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	var want []Entry
	var ends []int64
	place := uint64(1)
	for _, batch := range []int{1, 3, 2} {
		var encoded []byte
		first := place
		for range batch {
			rec := testRecord(byte(place))
			if encoded, err = AppendRecord(encoded, &rec); err != nil {
				t.Fatal(err)
			}
			want = append(want, Entry{place, rec})
			place++
		}
		if err := log.Append(first, place-1, encoded); err != nil {
			t.Fatal(err)
		}
		ends = append(ends, log.size)
	}
	file := log.files[0].path
	if err := log.Close(false); err != nil {
		t.Fatal(err)
	}
	whole, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	flipped := append([]byte(nil), whole...)
	flipped[ends[0]+20] ^= 1
	for name, tc := range map[string]struct {
		data []byte
		want int
	}{
		"whole":               {whole, 6},
		"cut inside a frame":  {whole[:ends[1]+9], 4},
		"cut inside a header": {whole[:ends[0]+3], 1},
		"zeros after":         {append(append([]byte(nil), whole...), make([]byte, 4096)...), 6},
		"garbage after":       {append(append([]byte(nil), whole...), []byte("not a frame at all")...), 6},
		"a bit flipped":       {flipped, 1},
		"header only":         {whole[:HeaderBytes], 0},
	} {
		owner, got, err := ReadFile(tc.data)
		if err != nil || !reflect.DeepEqual(owner, log.Owner()) {
			t.Fatalf("%s: owner %x, %v", name, owner, err)
		}
		if len(got) != tc.want || tc.want > 0 && !reflect.DeepEqual(got, want[:tc.want]) {
			t.Fatalf("%s: read %d updates, want the first %d:\n%+v", name, len(got), tc.want, got)
		}
	}
	if _, _, err := ReadFile(whole[:10]); err == nil {
		t.Fatal("a file without a header was read as a log")
	}
}

// logDirNames lists what the update log directory beside path holds.
func logDirNames(t *testing.T, path string) []string {
	t.Helper()
	entries, err := os.ReadDir(Dir(path))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return names
}

// A store that recovers the logs of owners that are gone locks every lock
// file it finds, and removes one that has no logs. It can come by between a
// new owner creating its lock file and locking it. The lock is then held,
// which a platform that cannot lock would not be: the owner starts over under
// another name.
func TestOpenStartsOverWhenItsLockFileIsHeld(t *testing.T) {
	path := filepath.Join(t.TempDir(), "polly.db")
	var first string
	var recovering *os.File
	log, err := open(path, func(lock *os.File) error {
		if recovering == nil {
			// The recovering store gets to the new file first.
			first = lock.Name()
			var err error
			if recovering, err = os.OpenFile(first, os.O_RDWR, 0); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = recovering.Close() })
			if err := filelock.TryLock(recovering); err != nil {
				if errors.Is(err, filelock.ErrUnsupported) {
					t.Skip("file locking unsupported on this platform")
				}
				t.Fatal(err)
			}
		}
		return filelock.TryLock(lock)
	})
	if err != nil {
		t.Fatalf("opening a log whose lock file a recovering store held: %v", err)
	}
	// The recovering store found no logs under the name, and ends as
	// recoverOwner does.
	if err := errors.Join(recovering.Close(), RemoveIfPresent(first)); err != nil {
		t.Fatal(err)
	}
	own := LockPath(Dir(path), log.Owner())
	if own == first {
		t.Fatal("the log kept the name whose lock file was held")
	}
	if names := logDirNames(t, path); len(names) != 1 || names[0] != hex.EncodeToString(log.Owner())+".lock" {
		t.Fatalf("the log directory holds %v, want the owner's lock file alone", names)
	}
	// The owner holds the lock on the file it ended up with.
	other, err := os.OpenFile(own, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	if held, err := TryLock(other); err != nil || held {
		t.Fatalf("locking the owner's lock file again = %v, %v", held, err)
	}
	rec := testRecord(1)
	encoded, err := AppendRecord(nil, &rec)
	if err != nil {
		t.Fatal(err)
	}
	if err := log.Append(1, 1, encoded); err != nil {
		t.Fatal(err)
	}
	if err := log.Close(false); err != nil {
		t.Fatal(err)
	}
}

// Where files cannot be locked there is no log to be had under any name:
// Open says so at the first try and leaves nothing behind.
func TestOpenFailsWhereFilesCannotBeLocked(t *testing.T) {
	path := filepath.Join(t.TempDir(), "polly.db")
	tries := 0
	log, err := open(path, func(*os.File) error {
		tries++
		return filelock.ErrUnsupported
	})
	if log != nil || !errors.Is(err, filelock.ErrUnsupported) || tries != 1 {
		t.Fatalf("opening a log where files cannot be locked = %v after %d tries", err, tries)
	}
	if names := logDirNames(t, path); len(names) != 0 {
		t.Fatalf("a log that could not be locked left %v", names)
	}
}
