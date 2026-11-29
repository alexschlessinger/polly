package swarm

import (
	"github.com/alexschlessinger/pollytool/sessions"
	swarmstate "github.com/alexschlessinger/pollytool/swarm/internal/state"
)

// swarmFormatVersion is the record shape this build reads and writes. A root
// records it on its first coordination mutation; every read checks it.
const swarmFormatVersion = swarmstate.FormatVersion

// FormatRecord names the shape a root's swarm records were written in.
type FormatRecord = swarmstate.FormatRecord

// ErrUnsupportedFormat reports swarm records this build cannot read. There is
// no migration: delegated work continues in a new root.
var ErrUnsupportedFormat = swarmstate.ErrUnsupportedFormat

// The format is one record per root.
const formatKind, formatID = swarmstate.FormatKind, swarmstate.FormatID

func swarmRecordsPresent(raw *sessions.CoordinationState) bool {
	return swarmstate.RecordsPresent(raw)
}

func decodeFormat(raw *sessions.CoordinationState) (*FormatRecord, error) {
	return swarmstate.DecodeFormat(raw)
}

func unsupportedFormat(root string, found *FormatRecord) error {
	return swarmstate.UnsupportedFormat(root, found)
}
