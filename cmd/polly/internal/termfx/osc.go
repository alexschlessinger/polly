package termfx

import (
	"encoding/base64"
	"maps"
	"slices"
	"strings"
	"unicode/utf8"
)

// SupportsProgressOSC reports whether the terminal understands the ConEmu
// OSC 9;4 progress sequence. Gated by terminal identity rather than emitted
// blind: iTerm2 parses any OSC 9 as a desktop notification, so a progress
// write there would surface as notification spam.
func SupportsProgressOSC(env func(string) string) bool {
	if strings.EqualFold(env("TERM_PROGRAM"), "ghostty") {
		return true
	}
	return env("WT_SESSION") != ""
}

// SupportsProgramStatusOSC reports whether the terminal understands the
// Program Status Protocol (OSC 7501), such as Rex.
func SupportsProgramStatusOSC(env func(string) string) bool {
	return env("REX_SESSION") != "" || env("REX_BLOCK") != ""
}

// Desired taskbar progress, expressed as the OSC 9;4 payload.
const (
	ProgressNone = "0"     // remove indicator
	ProgressBusy = "3;0"   // indeterminate: a turn is running
	ProgressFail = "2;100" // error badge; holds until the next turn starts
)

// ProgramStatusRecord describes one OSC 7501 status report.
type ProgramStatusRecord struct {
	ID    string // Empty for the root record; "worker/<id>" for child workers.
	State string // idle, working, done, blocked, error, clear
	Kind  string // permission, question, auth (only with blocked)
	App   string // Stable app identifier (root carries "polly")
	Title string // Short human-readable label (encoded as base64)
	Msg   string // Single-line human-readable status message (encoded as base64)
}

// ProgramStatusSnapshot is the complete desired OSC 7501 state for one frame.
type ProgramStatusSnapshot struct {
	Root     ProgramStatusRecord
	Children []ProgramStatusRecord
}

// OSCState tracks previously emitted OSC 9;4 progress and OSC 7501 program
// status records so both the TUI and one-shot line frontends emit only diffs
// and clear vanished child records identically.
type OSCState struct {
	lastProgress    string
	lastRootStatus  string
	lastChildStatus map[string]string
}

func (s *OSCState) LastProgress() string {
	return s.lastProgress
}

func (s *OSCState) WriteProgress(enabled bool, state string, emit func(string)) {
	if !enabled || state == s.lastProgress {
		return
	}
	s.lastProgress = state
	emit("\x1b]9;4;" + state + "\x1b\\")
}

func (s *OSCState) WriteProgramStatus(enabled bool, snap ProgramStatusSnapshot, emit func(string)) {
	if !enabled {
		return
	}
	if rootSeq := FormatProgramStatusOSC(snap.Root); rootSeq != "" && rootSeq != s.lastRootStatus {
		s.lastRootStatus = rootSeq
		emit(rootSeq)
	}

	nextChildren := make(map[string]string, len(snap.Children))
	for _, child := range snap.Children {
		if child.ID == "" {
			continue
		}
		seq := FormatProgramStatusOSC(child)
		if seq == "" {
			continue
		}
		nextChildren[child.ID] = seq
		if s.lastChildStatus[child.ID] != seq {
			emit(seq)
		}
	}

	// Clear any previously reported child record that has settled or vanished.
	if len(s.lastChildStatus) > 0 {
		stale := make([]string, 0, len(s.lastChildStatus))
		for id := range s.lastChildStatus {
			if _, stillPresent := nextChildren[id]; !stillPresent {
				stale = append(stale, id)
			}
		}
		slices.Sort(stale)
		for _, id := range stale {
			if clearSeq := FormatProgramStatusOSC(ProgramStatusRecord{ID: id, State: "clear"}); clearSeq != "" {
				emit(clearSeq)
			}
		}
	}
	if len(nextChildren) == 0 {
		s.lastChildStatus = nil
	} else {
		s.lastChildStatus = maps.Clone(nextChildren)
	}
}

func (s *OSCState) ClearProgramStatus(enabled bool, emit func(string)) {
	if !enabled || (s.lastRootStatus == "" && len(s.lastChildStatus) == 0) {
		return
	}
	emit("\x1b]7501;state=clear\x1b\\")
	s.lastRootStatus = ""
	s.lastChildStatus = nil
}

// FormatProgramStatusOSC encodes one OSC 7501 escape sequence according to the
// Program Status Protocol specification. Returns "" when rec.State is empty.
func FormatProgramStatusOSC(rec ProgramStatusRecord) string {
	if rec.State == "" {
		return ""
	}
	var pairs []string
	pairs = append(pairs, "state="+rec.State)
	if id := SanitizeProgramStatusID(rec.ID); id != "" {
		pairs = append(pairs, "id="+id)
	} else if rec.ID != "" {
		// Malformed non-empty ID must not fall back to the root record.
		return ""
	}
	if rec.State == "blocked" && rec.Kind != "" {
		pairs = append(pairs, "kind="+rec.Kind)
	}
	if rec.App != "" {
		pairs = append(pairs, "app="+rec.App)
	}
	if title := sanitizeProgramStatusText(rec.Title, 192); title != "" {
		pairs = append(pairs, "title="+base64.StdEncoding.EncodeToString([]byte(title)))
	}
	if msg := sanitizeProgramStatusText(rec.Msg, 512); msg != "" {
		pairs = append(pairs, "msg="+base64.StdEncoding.EncodeToString([]byte(msg)))
	}
	return "\x1b]7501;" + strings.Join(pairs, ":") + "\x1b\\"
}

// sanitizeProgramStatusText removes C0/DEL/C1 control characters (required by
// OSC 7501), collapses whitespace to single spaces, and truncates to maxBytes
// on a UTF-8 rune boundary.
func sanitizeProgramStatusText(s string, maxBytes int) string {
	cleaned := strings.Map(func(r rune) rune {
		if r <= 0x1f || r == 0x7f || (r >= 0x80 && r <= 0x9f) {
			return ' '
		}
		return r
	}, s)
	cleaned = strings.Join(strings.Fields(cleaned), " ")
	if maxBytes > 0 && len(cleaned) > maxBytes {
		cleaned = truncateUTF8Bytes(cleaned, maxBytes)
	}
	return cleaned
}

func truncateUTF8Bytes(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	i := limit
	for i > 0 && !utf8.RuneStart(s[i]) {
		i--
	}
	return s[:i]
}

// SanitizeProgramStatusID normalizes a slash-delimited OSC 7501 record id so
// every segment matches [A-Za-z0-9_.+-]{1,32}.
func SanitizeProgramStatusID(id string) string {
	if id == "" {
		return ""
	}
	rawParts := strings.Split(id, "/")
	parts := make([]string, 0, len(rawParts))
	for _, seg := range rawParts {
		var b strings.Builder
		for _, r := range seg {
			if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') ||
				r == '_' || r == '.' || r == '+' || r == '-' {
				b.WriteRune(r)
			} else {
				b.WriteByte('-')
			}
			if b.Len() == 32 {
				break
			}
		}
		clean := strings.Trim(b.String(), "-")
		if clean == "" {
			continue
		}
		parts = append(parts, clean)
		if len(parts) == 8 {
			break
		}
	}
	return strings.Join(parts, "/")
}

// SanitizeNotice strips C0, DEL, and C1 control runes so notification text
// can't terminate or corrupt the OSC sequence carrying it.
func SanitizeNotice(s string) string {
	return strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f) {
			return ' '
		}
		return r
	}, s)
}
