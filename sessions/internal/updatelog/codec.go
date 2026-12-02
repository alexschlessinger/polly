// Package updatelog implements the append-only binary update log beside a disk
// SQLite session store: wire framing, CRC32C checksums, owner lock files, and
// segment rotation.
package updatelog

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"slices"
)

const (
	// DirSuffix is appended to the database path to form the update log directory.
	DirSuffix = "-log"
	// IDBytes is the fixed byte length of session, owner, and lease-token IDs.
	IDBytes = 16
	// HeaderBytes is the fixed size of a segment file's magic + version + owner header.
	HeaderBytes = len(logMagic) + 4 + IDBytes

	logMagic        = "pollylog"
	logVersion      = 1
	logFrameHeader  = 8
	logSegmentBytes = 16 << 20
	// The flags of what an update carries besides messages and records.
	logCarriesTranscript = 1
	logCarriesOutcome    = 2
)

var logChecksums = crc32.MakeTable(crc32.Castagnoli)

// Transcript mirrors the JSON wire shape of a session transcript binding.
type Transcript struct {
	Execution  string `json:"execution"`
	Generation int    `json:"generation"`
	Sequence   int64  `json:"sequence"`
	Counts     string `json:"counts,omitempty"`
}

// Record is the wire payload of one coordination update in the log.
type Record struct {
	Parent       []byte
	ParentToken  []byte
	Session      []byte
	SessionToken []byte
	Sequence     int64
	NowNS        int64
	Appended     [][]byte
	Transcript   *Transcript
	Outcome      string
	Changes      map[string]map[string]json.RawMessage
}

// Entry is a Record read back from a log, with its owner-assigned place.
type Entry struct {
	Place uint64
	Record
}

// AppendRecord encodes rec after dst in pollylog v1 wire format.
func AppendRecord(dst []byte, rec *Record) ([]byte, error) {
	need := 4*IDBytes + 32 + len(rec.Outcome)
	for _, payload := range rec.Appended {
		need += len(payload) + 4
	}
	for kind, group := range rec.Changes {
		need += len(kind) + 4
		for id, value := range group {
			need += len(id) + len(value) + 8
		}
	}
	dst = slices.Grow(dst, need)
	for _, id := range [][]byte{rec.Parent, rec.ParentToken, rec.Session, rec.SessionToken} {
		if len(id) != IDBytes {
			return nil, errors.New("coordination update names a malformed session")
		}
		dst = append(dst, id...)
	}
	dst = binary.AppendVarint(dst, rec.Sequence)
	dst = binary.AppendVarint(dst, rec.NowNS)
	dst = binary.AppendUvarint(dst, uint64(len(rec.Appended)))
	for _, payload := range rec.Appended {
		dst = appendLogBytes(dst, payload)
	}
	// What else the update carries for its session, as flags, then each in
	// the order of its flag.
	var identity []byte
	var carried uint64
	if rec.Transcript != nil {
		var err error
		if identity, err = json.Marshal(rec.Transcript); err != nil {
			return nil, err
		}
		carried |= logCarriesTranscript
	}
	if rec.Outcome != "" {
		carried |= logCarriesOutcome
	}
	dst = binary.AppendUvarint(dst, carried)
	if rec.Transcript != nil {
		dst = appendLogBytes(dst, identity)
	}
	if rec.Outcome != "" {
		dst = appendLogBytes(dst, []byte(rec.Outcome))
	}
	dst = binary.AppendUvarint(dst, uint64(len(rec.Changes)))
	for kind, group := range rec.Changes {
		dst = appendLogBytes(dst, []byte(kind))
		dst = binary.AppendUvarint(dst, uint64(len(group)))
		for id, value := range group {
			dst = appendLogBytes(dst, []byte(id))
			if value == nil {
				dst = binary.AppendUvarint(dst, 0)
				continue
			}
			dst = binary.AppendUvarint(dst, 1)
			dst = appendLogBytes(dst, value)
		}
	}
	return dst, nil
}

func appendLogBytes(dst, value []byte) []byte {
	dst = binary.AppendUvarint(dst, uint64(len(value)))
	return append(dst, value...)
}

// decoder reads what AppendRecord wrote. A read past the end sets bad
// and returns zero values, so a caller checks once after decoding.
type decoder struct {
	data []byte
	bad  bool
}

func (d *decoder) fixed(n int) []byte {
	if d.bad || len(d.data) < n {
		d.bad = true
		return nil
	}
	value := d.data[:n:n]
	d.data = d.data[n:]
	return value
}

func (d *decoder) uvarint() uint64 {
	value, n := binary.Uvarint(d.data)
	if d.bad || n <= 0 {
		d.bad = true
		return 0
	}
	d.data = d.data[n:]
	return value
}

func (d *decoder) varint() int64 {
	value, n := binary.Varint(d.data)
	if d.bad || n <= 0 {
		d.bad = true
		return 0
	}
	d.data = d.data[n:]
	return value
}

func (d *decoder) bytes() []byte {
	n := d.uvarint()
	if n > uint64(len(d.data)) {
		d.bad = true
		return nil
	}
	return d.fixed(int(n))
}

// count reads a number of items that each take at least one byte.
func (d *decoder) count() int {
	n := d.uvarint()
	if n > uint64(len(d.data)) {
		d.bad = true
		return 0
	}
	return int(n)
}

func (d *decoder) record() Record {
	rec := Record{
		Parent: d.fixed(IDBytes), ParentToken: d.fixed(IDBytes),
		Session: d.fixed(IDBytes), SessionToken: d.fixed(IDBytes),
		Sequence: d.varint(), NowNS: d.varint(),
	}
	for n := d.count(); n > 0 && !d.bad; n-- {
		rec.Appended = append(rec.Appended, d.bytes())
	}
	carried := d.uvarint()
	if carried&^(logCarriesTranscript|logCarriesOutcome) != 0 {
		d.bad = true
	}
	if carried&logCarriesTranscript != 0 {
		var identity Transcript
		if json.Unmarshal(d.bytes(), &identity) != nil {
			d.bad = true
		}
		rec.Transcript = &identity
	}
	if carried&logCarriesOutcome != 0 {
		rec.Outcome = string(d.bytes())
	}
	for kinds := d.count(); kinds > 0 && !d.bad; kinds-- {
		kind := string(d.bytes())
		group := map[string]json.RawMessage{}
		for ids := d.count(); ids > 0 && !d.bad; ids-- {
			id := string(d.bytes())
			var value json.RawMessage
			if d.uvarint() == 1 {
				value = d.bytes()
			}
			group[id] = value
		}
		if rec.Changes == nil {
			rec.Changes = map[string]map[string]json.RawMessage{}
		}
		rec.Changes[kind] = group
	}
	return rec
}

// AppendFrame writes the frame holding encoded records starting at place first after dst.
func AppendFrame(dst []byte, first uint64, records []byte) []byte {
	start := len(dst)
	dst = binary.LittleEndian.AppendUint32(dst, uint32(8+len(records)))
	dst = binary.LittleEndian.AppendUint32(dst, 0)
	dst = binary.LittleEndian.AppendUint64(dst, first)
	dst = append(dst, records...)
	sum := crc32.Update(crc32.Checksum(dst[start:start+4], logChecksums), logChecksums, dst[start+logFrameHeader:])
	binary.LittleEndian.PutUint32(dst[start+4:], sum)
	return dst
}

// ReadFile returns the owner of a log file and the entries in the frames that
// verify, in order. A file cut short, or one whose tail is not what its owner
// wrote, yields the entries before the damage.
func ReadFile(data []byte) (owner []byte, entries []Entry, err error) {
	if len(data) < HeaderBytes || string(data[:len(logMagic)]) != logMagic {
		return nil, nil, errors.New("not an update log")
	}
	if version := binary.LittleEndian.Uint32(data[len(logMagic):]); version != logVersion {
		return nil, nil, fmt.Errorf("update log version %d is not supported", version)
	}
	owner = data[len(logMagic)+4 : HeaderBytes]
	data = data[HeaderBytes:]
	for len(data) >= logFrameHeader {
		size := int(binary.LittleEndian.Uint32(data))
		// An empty frame is never written, and a run of zeros would read as one.
		if size < 8 || size > len(data)-logFrameHeader {
			break
		}
		body := data[logFrameHeader : logFrameHeader+size]
		sum := crc32.Update(crc32.Checksum(data[:4], logChecksums), logChecksums, body)
		if sum != binary.LittleEndian.Uint32(data[4:]) {
			break
		}
		place := binary.LittleEndian.Uint64(body)
		dec := decoder{data: body[8:]}
		var frame []Entry
		for len(dec.data) > 0 && !dec.bad {
			frame = append(frame, Entry{place, dec.record()})
			place++
		}
		if dec.bad {
			break
		}
		entries = append(entries, frame...)
		data = data[logFrameHeader+size:]
	}
	return owner, entries, nil
}
