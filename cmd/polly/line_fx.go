package main

import (
	"bytes"
	"io"
	"maps"
	"slices"
	"strings"
	"time"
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

	titlePushed     bool
	lastTitle       string
	lastProgress    string
	lastRootStatus  string
	lastChildStatus map[string]string
}

func newLineTerminalFX(w io.Writer, getenv func(string) string) *lineTerminalFX {
	return &lineTerminalFX{
		w: w,
		// The title is put back by popping the terminal's title stack. GNU
		// screen takes the title and has no stack, so it would keep ours.
		titleOK:         getenv("STY") == "",
		progressOK:      supportsProgressOSC(getenv),
		programStatusOK: supportsProgramStatusOSC(getenv),
	}
}

func (fx *lineTerminalFX) sync(a *lineActivity, prompting bool, promptMsg string) {
	if fx == nil || fx.w == nil || a == nil || a.stopped {
		return
	}
	var buf bytes.Buffer
	fx.appendTitle(&buf, a, prompting)
	fx.appendProgress(&buf, progressBusy)
	fx.appendProgramStatus(&buf, lineProgramStatus(a, prompting, promptMsg))
	if buf.Len() > 0 {
		_, _ = fx.w.Write(buf.Bytes())
	}
}

func (fx *lineTerminalFX) appendTitle(buf *bytes.Buffer, a *lineActivity, prompting bool) {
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
		title += " — " + a.busyLabel() + " · " + coarseElapsed(time.Since(a.started))
	}
	title = sanitizeNotice(title)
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
	if !fx.progressOK || state == fx.lastProgress {
		return
	}
	fx.lastProgress = state
	buf.WriteString("\x1b]9;4;")
	buf.WriteString(state)
	buf.WriteString("\x1b\\")
}

func (fx *lineTerminalFX) appendProgramStatus(buf *bytes.Buffer, snap programStatusSnapshot) {
	if !fx.programStatusOK {
		return
	}
	if rootSeq := formatProgramStatusOSC(snap.Root); rootSeq != "" && rootSeq != fx.lastRootStatus {
		fx.lastRootStatus = rootSeq
		buf.WriteString(rootSeq)
	}
	nextChildren := make(map[string]string, len(snap.Children))
	for _, child := range snap.Children {
		if child.ID == "" {
			continue
		}
		seq := formatProgramStatusOSC(child)
		if seq == "" {
			continue
		}
		nextChildren[child.ID] = seq
		if fx.lastChildStatus[child.ID] != seq {
			buf.WriteString(seq)
		}
	}
	if len(fx.lastChildStatus) > 0 {
		stale := make([]string, 0, len(fx.lastChildStatus))
		for id := range fx.lastChildStatus {
			if _, ok := nextChildren[id]; !ok {
				stale = append(stale, id)
			}
		}
		slices.Sort(stale)
		for _, id := range stale {
			if clearSeq := formatProgramStatusOSC(programStatusRecord{ID: id, State: "clear"}); clearSeq != "" {
				buf.WriteString(clearSeq)
			}
		}
	}
	if len(nextChildren) == 0 {
		fx.lastChildStatus = nil
	} else {
		fx.lastChildStatus = maps.Clone(nextChildren)
	}
}

func (fx *lineTerminalFX) shutdown() {
	if fx == nil || fx.w == nil {
		return
	}
	var buf bytes.Buffer
	if fx.progressOK && fx.lastProgress != "" && fx.lastProgress != progressNone {
		fx.appendProgress(&buf, progressNone)
	}
	if fx.programStatusOK && (fx.lastRootStatus != "" || len(fx.lastChildStatus) > 0) {
		buf.WriteString("\x1b]7501;state=clear\x1b\\")
		fx.lastRootStatus = ""
		fx.lastChildStatus = nil
	}
	if fx.titlePushed {
		buf.WriteString("\x1b[23;0t")
		fx.titlePushed = false
		fx.lastTitle = ""
	}
	if buf.Len() > 0 {
		_, _ = fx.w.Write(buf.Bytes())
	}
}

func lineProgramStatus(a *lineActivity, prompting bool, promptMsg string) programStatusSnapshot {
	root := programStatusRecord{App: "polly"}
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

	var children []programStatusRecord
	seen := make(map[string]bool)
	for _, launch := range a.launches {
		if !launch.active {
			continue
		}
		key := launch.memberID
		if key == "" {
			key = launch.label
		}
		childID := sanitizeProgramStatusID("worker/" + key)
		if childID == "" || seen[childID] {
			continue
		}
		msg := strings.TrimSpace(launch.liveDetail)
		if msg == "" {
			msg = "Running"
		}
		seen[childID] = true
		children = append(children, programStatusRecord{
			ID:    childID,
			State: "working",
			Title: launch.label,
			Msg:   msg,
		})
	}
	return programStatusSnapshot{Root: root, Children: children}
}
