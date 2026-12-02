package updatelog

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"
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
