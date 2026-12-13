package lineui

import (
	"bytes"
	"io"
	"strings"
	"time"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/termfx"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/turnfmt"
)

// lineTerminalFX emits window-level terminal signals for one-shot runs on a
// live TTY stderr: OSC 7501 program status (Rex), OSC 9;4 taskbar progress
// (Ghostty / Windows Terminal), and window title updates wrapped in CSI 22/23
// title stack push/pop. Every signal clears cleanly on exit. All calls are
// serialized under lineTurnUI.toolMu and are no-ops on a nil receiver.
type lineTerminalFX struct {
	w               io.Writer
	titleOK         bool
	progressOK      bool
	programStatusOK bool

	titlePushed bool
	lastTitle   string
	osc         termfx.OSCState
}

func newLineTerminalFX(w io.Writer, getenv func(string) string) *lineTerminalFX {
	return &lineTerminalFX{
		w: w,
		// The title is put back by popping the terminal's title stack. GNU
		// screen takes the title and has no stack, so it would keep ours.
		titleOK:         getenv("STY") == "",
		progressOK:      termfx.SupportsProgressOSC(getenv),
		programStatusOK: termfx.SupportsProgramStatusOSC(getenv),
	}
}

func (fx *lineTerminalFX) sync(a *LineActivity, prompting bool, promptMsg string) {
	if fx == nil || fx.w == nil || a == nil || a.stopped {
		return
	}
	var buf bytes.Buffer
	fx.appendTitle(&buf, a, prompting)
	fx.appendProgress(&buf, termfx.ProgressBusy)
	fx.appendProgramStatus(&buf, lineProgramStatus(a, prompting, promptMsg))
	if buf.Len() > 0 {
		_, _ = fx.w.Write(buf.Bytes())
	}
}

func (fx *lineTerminalFX) appendTitle(buf *bytes.Buffer, a *LineActivity, prompting bool) {
	if !fx.titleOK {
		return
	}
	title := "polly"
	if model := formatStatusModel(a.model, a.modelSpeed); model != "" {
		title += " · " + model
	}
	if prompting {
		title += " — approval needed"
	} else {
		title += " — " + a.busyLabel() + " · " + turnfmt.CoarseElapsed(time.Since(a.Started))
	}
	title = termfx.SanitizeNotice(title)
	if title == fx.lastTitle {
		return
	}
	if !fx.titlePushed {
		buf.WriteString("\x1b[22;0t")
		fx.titlePushed = true
	}
	buf.WriteString("\x1b]0;")
	buf.WriteString(title)
	buf.WriteString("\x1b\\")
	fx.lastTitle = title
}

func (fx *lineTerminalFX) appendProgress(buf *bytes.Buffer, state string) {
	fx.osc.WriteProgress(fx.progressOK, state, func(seq string) { buf.WriteString(seq) })
}

func (fx *lineTerminalFX) appendProgramStatus(buf *bytes.Buffer, snap termfx.ProgramStatusSnapshot) {
	fx.osc.WriteProgramStatus(fx.programStatusOK, snap, func(seq string) { buf.WriteString(seq) })
}

func (fx *lineTerminalFX) shutdown() {
	if fx == nil || fx.w == nil {
		return
	}
	var buf bytes.Buffer
	if fx.progressOK && fx.osc.LastProgress() != "" && fx.osc.LastProgress() != termfx.ProgressNone {
		fx.appendProgress(&buf, termfx.ProgressNone)
	}
	fx.osc.ClearProgramStatus(fx.programStatusOK, func(seq string) { buf.WriteString(seq) })
	if fx.titlePushed {
		buf.WriteString("\x1b[23;0t")
		fx.titlePushed = false
		fx.lastTitle = ""
	}
	if buf.Len() > 0 {
		_, _ = fx.w.Write(buf.Bytes())
	}
}

func lineProgramStatus(a *LineActivity, prompting bool, promptMsg string) termfx.ProgramStatusSnapshot {
	root := termfx.ProgramStatusRecord{App: "polly"}
	if prompting {
		root.State = "blocked"
		root.Kind = "permission"
		msg := strings.TrimSpace(promptMsg)
		if msg == "" {
			msg = "Approval needed"
		}
		root.Msg = msg
	} else {
		root.State = "working"
		root.Msg = a.busyLabel()
	}

	var children []termfx.ProgramStatusRecord
	seen := make(map[string]bool)
	for _, launch := range a.Launches {
		if !launch.Active {
			continue
		}
		key := launch.memberID
		if key == "" {
			key = launch.Label
		}
		childID := termfx.SanitizeProgramStatusID("worker/" + key)
		if childID == "" || seen[childID] {
			continue
		}
		msg := strings.TrimSpace(launch.liveDetail)
		if msg == "" {
			msg = "Running"
		}
		seen[childID] = true
		children = append(children, termfx.ProgramStatusRecord{
			ID:    childID,
			State: "working",
			Title: launch.Label,
			Msg:   msg,
		})
	}
	return termfx.ProgramStatusSnapshot{Root: root, Children: children}
}
