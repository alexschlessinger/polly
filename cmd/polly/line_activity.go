package main

import (
	"encoding/json"
	"fmt"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/turnui"
	"io"
	"os"
	"strings"
	"time"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/style"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/turnfmt"
	"github.com/alexschlessinger/pollytool/llm"
	"github.com/alexschlessinger/pollytool/messages"
	"golang.org/x/term"
)

// Status capabilities belong to stderr, independently of the answer on stdout.
// The status surface ignores the theme: on a color TTY the live state uses
// normal foreground, trailing metadata uses ANSI dim, and failures/warnings
// use alert red. NO_COLOR turns those off without disabling cursor updates.
type lineStatusCapabilities struct {
	live    bool
	color   bool
	columns int
}

func resolveLineStatusCapabilities(tty bool, columns int, getenv func(string) string) lineStatusCapabilities {
	live := tty && !strings.EqualFold(strings.TrimSpace(getenv("TERM")), "dumb")
	return lineStatusCapabilities{
		live:    live,
		color:   live && getenv("NO_COLOR") == "",
		columns: max(1, columns),
	}
}

type lineActivityItem struct {
	scope, id string
	agent     bool
	name      string
	launch    *lineAgentProgress
}

const defaultWaitingHold = 300 * time.Millisecond

type lineAgentProgress struct {
	callID        string
	memberID      string
	label         string
	status        string
	liveDetail    string
	active        bool
	tools, images int
	thought       time.Duration
	in, out       int
}

// All state and writes are protected by lineTurnUI.toolMu, including the timer.
// Cursor ownership lives in lineTerminalFrame, separately from these metrics.
type lineActivity struct {
	cache   turnfmt.CacheUsage
	caps    lineStatusCapabilities
	started time.Time
	// state and toolName mirror the TUI's live turn state; loggedLabel is the
	// last state line written when the status is not live.
	state         turnfmt.State
	retry         turnfmt.RetryStatus
	toolName      string
	waitingHold   time.Duration
	heldLabel     string
	heldUntil     time.Time
	lastTP        turnfmt.Throughput
	lastTPUpdated time.Time
	loggedLabel   string
	notice        string
	noticeAlert   bool
	outcome       turnfmt.Outcome
	lastText      string
	active        []lineActivityItem
	tools, images int
	launches      []*lineAgentProgress
	scopes        map[string]*lineChildActivity
	elapsed       time.Duration
	completed     bool
	// thought banks the parent's reasoning time by phase, the way the TUI
	// banks it by segment; reasoned records that any reasoning arrived.
	thought                  time.Duration
	thinkingSince            time.Time
	reasoned                 bool
	model, modelSpeed        string
	agg                      *turnfmt.Aggregate
	in, out                  int
	estimated                bool
	cost                     turnfmt.Cost
	visible, paused, stopped bool
	nextScope                int
}

func (ui *lineTurnUI) activityEnabled() bool { return !ui.config.Quiet }

func (ui *lineTurnUI) startActivityLocked() {
	if !ui.activityEnabled() {
		return
	}
	columns := 80
	if width, _, err := term.GetSize(int(os.Stderr.Fd())); err == nil && width > 0 {
		columns = width
	}
	caps := resolveLineStatusCapabilities(ui.stderrTTY, columns, os.Getenv)
	var waitingHold time.Duration
	if caps.live {
		waitingHold = defaultWaitingHold
	}
	ui.activity = &lineActivity{
		caps:        caps,
		started:     time.Now(),
		state:       turnfmt.StateWaiting,
		waitingHold: waitingHold,
		model:       ui.model,
		modelSpeed:  ui.modelSpeed,
		agg:         ui.agg,
	}
	if !ui.interactive && ui.activity.caps.live {
		ui.fx = newLineTerminalFX(ui.errWriter, os.Getenv)
	}
	ui.renderActivityLocked()
	if !ui.activity.caps.live {
		ui.logStateLocked()
	}
}

func (ui *lineTurnUI) clearActivityLocked() {
	if ui.stream != nil && ui.sameTerminal {
		columns, rows := ui.answerSizeLocked()
		ui.stream.resync(ui, columns, rows)
	}
	if a := ui.activity; a != nil && a.visible {
		ui.statusFrame.clear(ui.errWriter, ui.statusColumnsLocked(), 0)
		a.visible = false
	}
}

func (ui *lineTurnUI) renderActivityLocked() {
	if ui.completed || ui.prompting {
		return
	}
	if a := ui.activity; a != nil && !a.stopped && !a.paused && a.caps.live {
		ui.fx.sync(a, false, "")
	}
	if ui.stream != nil {
		ui.stream.draw(ui, false)
		if ui.sameTerminal {
			return
		}
	}
	a := ui.activity
	if a == nil || a.stopped || a.paused || !a.caps.live || (ui.sameTerminal && ui.contentPrinted && !ui.endsWithNewline) {
		return
	}
	// The line is overwritten in place and never terminated, so it stops
	// short of the last column to avoid a wrap.
	columns := ui.statusColumnsLocked()
	var rows []string
	if columns >= 5 {
		rows = ui.activityRowsLocked(false)
	}
	text := strings.Join(rows, "\n")
	if a.visible && text == a.lastText {
		return
	}
	ui.statusFrame.replace(ui.errWriter, columns, rows)
	a.visible = len(rows) > 0
	a.lastText = text
}

// liveElapsed is the live row's elapsed time in whole seconds, so the row
// changes once a second and that tick is the only motion it has.
func liveElapsed(d time.Duration) string {
	if d < time.Minute {
		return fmt.Sprintf("%ds", int(d/time.Second))
	}
	return turnfmt.FormatElapsed(d)
}

func (a *lineActivity) busyLabel() string {
	return a.busyLabelAt(time.Now())
}

func (a *lineActivity) busyLabelAt(now time.Time) string {
	if a.retry.Waiting {
		return a.retry.Label(now)
	}
	if a.state != turnfmt.StateThinking && a.state != turnfmt.StateStreaming && a.state != turnfmt.StateWriting {
		for _, item := range a.active {
			if item.scope == "" && !item.agent {
				return turnfmt.BusyLabel(turnfmt.StateTool, item.name, false)
			}
		}
		for _, launch := range a.launches {
			if launch.active {
				return "waiting for agents"
			}
		}
	}
	if a.state == turnfmt.StateWaiting && a.heldLabel != "" && now.Before(a.heldUntil) {
		return a.heldLabel
	}
	return turnfmt.BusyLabel(a.state, a.toolName, false)
}

// liveThroughput quantizes live tok/s updates to a 1s cadence (matching
// liveElapsed) after the metric first becomes known, so 200ms ticks don't make
// the number flutter.
func (a *lineActivity) liveThroughput(now time.Time) turnfmt.Throughput {
	_, _, _, _, tp := a.effectiveUsage()
	if !tp.Known {
		return turnfmt.Throughput{}
	}
	if !a.lastTP.Known || now.Sub(a.lastTPUpdated) >= time.Second {
		a.lastTP = tp
		a.lastTPUpdated = now
	}
	return a.lastTP
}

func (a *lineActivity) thoughtDuration() time.Duration {
	elapsed := a.thought
	if !a.thinkingSince.IsZero() {
		elapsed += time.Since(a.thinkingSince)
	}
	return elapsed
}

func (a *lineActivity) effectiveUsage() (in, out int, estimated bool, cost turnfmt.Cost, throughput turnfmt.Throughput) {
	if a.agg != nil {
		snap := a.agg.Snapshot()
		if snap.In > 0 || snap.Out > 0 || snap.Cost.Known || snap.Throughput.Known {
			return snap.In, snap.Out, snap.Estimated, snap.Cost, snap.Throughput
		}
	}
	return a.in, a.out, a.estimated, a.cost, turnfmt.Throughput{}
}

func (a *lineActivity) summary() turnfmt.ActivitySummary {
	in, out, _, cost, tp := a.effectiveUsage()
	s := turnfmt.ActivitySummary{
		Reasoned:   a.reasoned,
		Thought:    a.thoughtDuration(),
		Tools:      a.tools,
		Images:     a.images,
		Outcome:    a.outcome,
		Elapsed:    a.elapsed,
		In:         in,
		Out:        out,
		Cost:       cost,
		Throughput: tp,
	}
	for _, launch := range a.launches {
		s.Agents.AddOutcome(launch.status, launch.active)
	}
	return s
}

// countFields shares parent tallies between the live and settled rows.
func (a *lineActivity) countFields() []turnfmt.DockField {
	var fields []turnfmt.DockField
	s := a.summary()
	if s.Tools > 0 {
		fields = append(fields, accentField(turnfmt.ToolLabel(s.Tools)))
	}
	if c := s.Agents; c.Total > 0 {
		fields = append(fields, accentField(turnfmt.AgentSummaryLabel(c.Total, c.Running, c.Failed, c.Canceled, c.Paused, c.Deferred)))
	}
	if s.Images > 0 {
		fields = append(fields, accentField(turnfmt.ImageLabel(s.Images)))
	}
	return fields
}

func accentField(label string) turnfmt.DockField {
	return turnfmt.DockField{Raw: label, Rendered: style.Styled(label, "accent", "")}
}

func mutedField(label string, optional bool) turnfmt.DockField {
	return turnfmt.DockField{Raw: label, Rendered: style.Styled(label, "muted", ""), Optional: optional}
}

type statusSegment struct {
	text  string
	alert bool
}

type statusLine struct {
	indent   string
	segments []statusSegment
}

// paintAlertText wraps the non-space body of text in alert red, leaving any
// leading indentation plain.
func paintAlertText(text string) string {
	body := strings.TrimLeft(text, " ")
	if body == "" {
		return text
	}
	return text[:len(text)-len(body)] + "\x1b[31m" + body + "\x1b[0m"
}

// formatStatusLine renders one plain status line for stderr: alert segments
// are painted red when color is enabled, while indentation, separators, and
// non-alert segments print as written.
func formatStatusLine(line statusLine, color bool) string {
	var out strings.Builder
	out.WriteString(line.indent)
	for i, seg := range line.segments {
		if i > 0 {
			out.WriteString(" · ")
		}
		if color && seg.alert {
			out.WriteString(paintAlertText(seg.text))
		} else {
			out.WriteString(seg.text)
		}
	}
	return out.String()
}

// statusColumnsLocked is the current stderr width, falling back to the width
// resolved at start when the terminal cannot be measured.
func (ui *lineTurnUI) statusColumnsLocked() int {
	if ui.size != nil {
		columns, _ := ui.size(false)
		return columns
	}
	columns := 0
	if ui.activity != nil {
		columns = ui.activity.caps.columns
	}
	if ui.stderrTTY {
		if width, _, err := term.GetSize(int(os.Stderr.Fd())); err == nil && width > 0 {
			columns = width
		}
	}
	return columns
}

func (ui *lineTurnUI) PauseActivity() {
	ui.toolMu.Lock()
	defer ui.toolMu.Unlock()
	ui.clearActivityLocked()
	if ui.activity != nil {
		ui.activity.paused = true
	}
}

func (ui *lineTurnUI) activityLineLocked(text string, alert bool) {
	ui.activitySegmentsLocked("", statusSegment{text: text, alert: alert})
}

func (ui *lineTurnUI) activitySegmentsLocked(indent string, segments ...statusSegment) {
	cleaned := make([]statusSegment, len(segments))
	anyAlert := false
	for i, seg := range segments {
		cleaned[i] = statusSegment{
			text:  turnfmt.CleanActivityText(seg.text),
			alert: seg.alert,
		}
		if seg.alert {
			anyAlert = true
		}
	}
	line := statusLine{indent: indent, segments: cleaned}
	if !ui.interactive {
		if a := ui.activity; a != nil && !a.stopped {
			a.notice = formatStatusLine(line, false)
			a.noticeAlert = anyAlert
			ui.renderActivityLocked()
		}
		return
	}
	color := ui.activity != nil && ui.activity.caps.color
	ui.statusLineLocked(formatStatusLine(line, color))
}

// statusLineLocked prints one settled, already rendered line to stderr.
func (ui *lineTurnUI) statusLineLocked(line string) {
	ui.clearActivityLocked()
	ui.flushBufferedMarkdown()
	// Only terminate stdout when it shares the terminal. Redirected answers
	// must not acquire newlines from asynchronous status events.
	if ui.sameTerminal && ui.contentPrinted && !ui.endsWithNewline {
		fmt.Fprintln(ui.writer)
		ui.endsWithNewline = true
	}
	fmt.Fprintln(ui.statusWriterLocked(), line)
}

// An open approval prompt owns the terminal: notices raised meanwhile (a
// sibling's failure, an image caption) queue here and replay once it is
// answered, so they never land on the prompt line.
func (ui *lineTurnUI) statusWriterLocked() io.Writer {
	if ui.prompting {
		return &ui.pending
	}
	return ui.errWriter
}

// activityStateLocked moves the turn to its next TUI busy state.
func (ui *lineTurnUI) activityStateLocked(state turnfmt.State, toolName string) {
	a := ui.activity
	if a == nil || a.stopped || (a.state == state && a.toolName == toolName) {
		return
	}
	prevLabel := ""
	if state == turnfmt.StateWaiting && a.state != turnfmt.StateWaiting && a.state != turnfmt.StateIdle {
		prevLabel = turnfmt.BusyLabel(a.state, a.toolName, false)
	}
	a.bankThinking()
	a.state, a.toolName = state, toolName
	a.notice = ""
	a.noticeAlert = false
	if state == turnfmt.StateWaiting && prevLabel != "" && a.waitingHold > 0 {
		a.heldLabel = prevLabel
		a.heldUntil = time.Now().Add(a.waitingHold)
	} else if state != turnfmt.StateWaiting {
		a.heldLabel = ""
		a.heldUntil = time.Time{}
	}
	if state == turnfmt.StateThinking {
		a.reasoned = true
		a.thinkingSince = time.Now()
	}
	if !a.caps.live {
		ui.logStateLocked()
	}
}

// logStateLocked writes the state as a plain line when the status is not
// live. A log records what happened rather than the waits between events,
// and never names individual tools: one line per stretch of activity.
func (ui *lineTurnUI) logStateLocked() {
	if !ui.interactive {
		return
	}
	a := ui.activity
	label := turnfmt.BusyLabel(a.state, "", false)
	if label == a.loggedLabel || (a.state == turnfmt.StateWaiting && a.loggedLabel != "") {
		return
	}
	a.loggedLabel = label
	ui.activityLineLocked(label, false)
}

// bankThinking folds an open reasoning stretch into the turn's thought time.
func (a *lineActivity) bankThinking() {
	if !a.thinkingSince.IsZero() {
		a.thought += time.Since(a.thinkingSince)
		a.thinkingSince = time.Time{}
	}
}

func (ui *lineTurnUI) activityToolsLocked(scope string, calls []messages.ChatMessageToolCall) {
	a := ui.activity
	if a == nil || a.stopped {
		return
	}
	for _, call := range calls {
		agent := call.Name == "spawn_agent"
		item := lineActivityItem{scope: scope, id: call.ID, agent: agent, name: call.Name}
		if scope == "" {
			if agent {
				item.launch = &lineAgentProgress{
					callID: call.ID,
					label:  lineAgentName(call, fmt.Sprintf("agent %d", len(a.launches)+1)),
					status: "starting",
					active: true,
				}
				a.launches = append(a.launches, item.launch)
			} else {
				a.tools++
			}
		} else if child := a.scopes[scope]; child != nil {
			if !agent {
				child.launch.tools++
				child.launch.liveDetail = "running " + turnui.ToolDisplayName(call.Name)
			}
		}
		a.active = append(a.active, item)
	}
}

func (ui *lineTurnUI) activityToolEndLocked(scope, prefix string, call messages.ChatMessageToolCall, result string, duration time.Duration, err error) {
	pres := turnui.NewToolPresentation(turnui.ToolPresentationInput{Call: call, Result: turnui.LiveToolResult(call, result, err), Err: err, Duration: duration, Complete: true})
	if a := ui.activity; a != nil {
		denied := turnui.ToolWasDenied(result)
		for i, item := range a.active {
			if item.scope != scope || item.id != call.ID {
				continue
			}
			if item.launch != nil {
				a.settleActiveLaunch(item.launch, result, denied, err)
			}
			a.active = append(a.active[:i], a.active[i+1:]...)
			break
		}
		// Like the TUI, the turn returns to waiting only once the whole batch
		// has finished, so parallel tools keep the running name.
		if scope == "" {
			if a.runningIn(scope) == 0 {
				ui.activityStateLocked(turnfmt.StateWaiting, "")
			} else {
				for _, item := range a.active {
					if item.scope == scope {
						a.toolName = item.name
						break
					}
				}
			}
		} else if child := a.scopes[scope]; child != nil {
			child.launch.liveDetail = ""
			for _, item := range a.active {
				if item.scope == scope && !item.agent {
					child.launch.liveDetail = "running " + turnui.ToolDisplayName(item.name)
					break
				}
			}
		}
	}
	// Successful work only updates counts. In one-shot mode, keep transient
	// child tool errors off the parent's live notice too: workers routinely
	// probe or retry internally and finish cleanly, while real worker failures
	// surface in the agent summary.
	if pres.Outcome != turnui.ToolOutcomeOK && (ui.interactive || scope == "") {
		ui.activitySegmentsLocked("  ",
			statusSegment{text: "✗ " + prefix + turnui.ToolDisplayName(call.Name), alert: true},
			statusSegment{text: pres.Meta()},
		)
	}
}

func (a *lineActivity) settleActiveLaunch(launch *lineAgentProgress, result string, denied bool, err error) {
	if err == nil && !denied {
		if memberID := spawnedMemberID(result); memberID != "" {
			// Async spawn_agent returns once the worker is launched. Bind its
			// memberID and keep it running until finishMember settles it (or
			// merge if memberActivity already created the live entry).
			for _, existing := range a.launches {
				if existing != launch && existing.memberID == memberID {
					if existing.callID == "" {
						existing.callID = launch.callID
					}
					for j, candidate := range a.launches {
						if candidate == launch {
							a.launches = append(a.launches[:j], a.launches[j+1:]...)
							break
						}
					}
					return
				}
			}
			if launch.memberID != memberID || launch.active {
				launch.memberID = memberID
				launch.active = true
				launch.status = "running"
			}
			// Otherwise the member was bound to this launch and finishMember has
			// settled it already: a worker that ends before its spawn reports
			// back stays ended.
			return
		}
	}
	launch.active = false
	launch.liveDetail = ""
	if launch.status == "starting" || err != nil || denied {
		launch.status = turnfmt.ToolActivityOutcome(denied, err)
	}
}

func spawnedMemberID(result string) string {
	var out struct {
		Member string `json:"member"`
	}
	if json.Unmarshal([]byte(result), &out) == nil {
		return strings.TrimSpace(out.Member)
	}
	return ""
}

func lineAgentName(call messages.ChatMessageToolCall, fallback string) string {
	var args struct {
		Label    string `json:"label"`
		TaskName string `json:"task_name"`
	}
	if json.Unmarshal([]byte(call.Arguments), &args) == nil {
		if label := strings.TrimSpace(args.Label); label != "" {
			return style.Truncate(turnfmt.CleanActivityText(label), 40)
		}
		if taskName := strings.TrimSpace(args.TaskName); taskName != "" {
			return style.Truncate(turnfmt.CleanActivityText(strings.ReplaceAll(taskName, "_", " ")), 40)
		}
	}
	return fallback
}

func (ui *lineTurnUI) CompleteTurn(completion turnfmt.Completion) {
	ui.toolMu.Lock()
	defer ui.toolMu.Unlock()
	if ui.completed {
		return
	}
	ui.clearActivityLocked()
	if ui.config.SchemaPath == "" {
		ui.flushBufferedMarkdown()
	}
	ui.completed = true
	ui.stopRendererLocked()
	if a := ui.activity; a != nil {
		if a.completed {
			return
		}
		a.completed = true
		a.outcome, a.elapsed = completion.Outcome(), completion.Elapsed
		a.cache = completion.Cache
		if a.elapsed == 0 {
			a.elapsed = time.Since(a.started)
		}
		ui.finishActivityLocked()
	}
}

// Children keep their replies private while forwarding attributed activity to
// the same serialized renderer. Scope IDs distinguish reused provider call IDs.
type lineChildActivity struct {
	ui                   *lineTurnUI
	scope, prefix, label string
	launch               *lineAgentProgress
	state                turnfmt.State
	toolName             string
	thinkingSince        time.Time
	in, out              int
	completed            bool
	direct               bool
}

var (
	_ turnui.ChildActivityHost  = (*lineTurnUI)(nil)
	_ turnui.MemberActivityHost = (*lineTurnUI)(nil)
	_ turnui.ChildActivity      = (*lineChildActivity)(nil)
)

func (ui *lineTurnUI) ChildActivity(call messages.ChatMessageToolCall) turnui.ChildActivity {
	c := ui.newChildActivity("", call)
	if c == nil {
		return nil
	}
	return c
}

func (c *lineChildActivity) ChildActivity(call messages.ChatMessageToolCall) turnui.ChildActivity {
	if c == nil || c.ui == nil {
		return nil
	}
	child := c.ui.newChildActivity(c.scope, call)
	if child == nil {
		return nil
	}
	return child
}

func (ui *lineTurnUI) MemberActivity(call messages.ChatMessageToolCall, memberID, label string) turnui.ChildActivity {
	ui.toolMu.Lock()
	defer ui.toolMu.Unlock()
	a := ui.activity
	if a == nil || a.stopped {
		return nil
	}
	var launch *lineAgentProgress
	if call.ID != "" && call.Name == "spawn_agent" {
		for _, item := range a.active {
			if item.scope == "" && item.id == call.ID && item.launch != nil {
				launch = item.launch
				break
			}
		}
	}
	if launch == nil && memberID != "" {
		for _, existing := range a.launches {
			if existing.memberID == memberID {
				launch = existing
				break
			}
		}
	}
	if launch == nil && call.ID != "" && call.Name == "spawn_agent" {
		for _, existing := range a.launches {
			if existing.callID == call.ID && (existing.memberID == "" || existing.memberID == memberID) {
				launch = existing
				break
			}
		}
	}
	cleanLabel := style.Truncate(turnfmt.CleanActivityText(strings.TrimSpace(label)), 40)
	if launch == nil {
		if cleanLabel == "" {
			cleanLabel = fmt.Sprintf("agent %d", len(a.launches)+1)
		}
		launch = &lineAgentProgress{
			callID:   call.ID,
			memberID: memberID,
			label:    cleanLabel,
			status:   "running",
			active:   true,
		}
		a.launches = append(a.launches, launch)
	} else {
		if memberID != "" {
			launch.memberID = memberID
		}
		if cleanLabel != "" && strings.HasPrefix(launch.label, "agent ") {
			launch.label = cleanLabel
		}
		launch.active = true
		launch.status = "running"
		launch.liveDetail = ""
	}
	a.nextScope++
	c := &lineChildActivity{
		ui:     ui,
		scope:  fmt.Sprint(a.nextScope),
		prefix: launch.label + ": ",
		label:  launch.label,
		launch: launch,
		state:  turnfmt.StateWaiting,
		direct: true,
	}
	if a.scopes == nil {
		a.scopes = make(map[string]*lineChildActivity)
	}
	a.scopes[c.scope] = c
	ui.renderActivityLocked()
	return c
}

func (ui *lineTurnUI) FinishMember(memberID, status string) {
	ui.toolMu.Lock()
	defer ui.toolMu.Unlock()
	a := ui.activity
	if a == nil || a.stopped || memberID == "" {
		return
	}
	var launch *lineAgentProgress
	for _, candidate := range a.launches {
		if candidate.memberID == memberID {
			launch = candidate
			break
		}
	}
	if launch == nil {
		return
	}
	launch.active = false
	launch.liveDetail = ""
	if status != "" {
		launch.status = status
	} else if launch.status == "running" || launch.status == "starting" {
		launch.status = "done"
	}
	for scope, child := range a.scopes {
		if child.launch == launch {
			child.stateLocked(turnfmt.StateIdle, "")
			child.completed = true
			delete(a.scopes, scope)
		}
	}
	ui.renderActivityLocked()
}

// remoteAgentActivity implements remoteAgentLinker so --backend child updates
// flow into OSC 7501 worker status and agent tracking.
func (ui *lineTurnUI) remoteAgentActivity(callID, session, live string) {
	ui.toolMu.Lock()
	defer ui.toolMu.Unlock()
	a := ui.activity
	if a == nil || a.stopped || callID == "" {
		return
	}
	for _, launch := range a.launches {
		if launch.callID == callID {
			if session != "" && launch.memberID == "" {
				launch.memberID = session
			}
			if live != "" {
				launch.liveDetail = turnfmt.CleanActivityText(live)
			}
			ui.renderActivityLocked()
			return
		}
	}
}

func (ui *lineTurnUI) newChildActivity(parentScope string, call messages.ChatMessageToolCall) *lineChildActivity {
	ui.toolMu.Lock()
	defer ui.toolMu.Unlock()
	if ui.activity == nil || ui.activity.stopped {
		return nil
	}
	ui.activity.nextScope++
	var launch *lineAgentProgress
	prefix := ""
	if parent := ui.activity.scopes[parentScope]; parent != nil {
		launch, prefix = parent.launch, parent.prefix
	} else {
		for _, item := range ui.activity.active {
			if item.scope == parentScope && item.id == call.ID {
				launch = item.launch
				break
			}
		}
	}
	if launch == nil {
		return nil
	}
	// A direct child is named by its launch row so notices, captions, and
	// the Agents summary agree; nextScope also counts nested children, so
	// it only numbers those. Either way nextScope stays the scope identity.
	label := launch.label
	if parentScope != "" {
		label = prefix + lineAgentName(call, fmt.Sprintf("agent %d", ui.activity.nextScope))
	}
	c := &lineChildActivity{ui: ui, scope: fmt.Sprint(ui.activity.nextScope), prefix: label + ": ", label: label, launch: launch, state: turnfmt.StateWaiting, direct: parentScope == ""}
	if ui.activity.scopes == nil {
		ui.activity.scopes = make(map[string]*lineChildActivity)
	}
	ui.activity.scopes[c.scope] = c
	return c
}

func (c *lineChildActivity) stateLocked(state turnfmt.State, name string) {
	if c.completed {
		return
	}
	if !c.thinkingSince.IsZero() && state != turnfmt.StateThinking {
		c.launch.thought += time.Since(c.thinkingSince)
		c.thinkingSince = time.Time{}
	}
	if state == turnfmt.StateThinking && c.thinkingSince.IsZero() {
		c.thinkingSince = time.Now()
	}
	c.state, c.toolName = state, name
	switch state {
	case turnfmt.StateThinking:
		c.launch.liveDetail = "thinking"
	case turnfmt.StateStreaming, turnfmt.StateWriting:
		c.launch.liveDetail = "writing"
	case turnfmt.StateWaiting:
		if c.ui.activity.runningIn(c.scope) == 0 {
			c.launch.liveDetail = ""
		}
	case turnfmt.StateIdle:
		c.launch.liveDetail = ""
	}
}

func (c *lineChildActivity) Phase(state turnfmt.State) {
	c.ui.toolMu.Lock()
	defer c.ui.toolMu.Unlock()
	if c.ui.activity.stopped {
		return
	}
	c.stateLocked(state, "")
	c.ui.renderActivityLocked()
}

func (c *lineChildActivity) Retry(event llm.RetryEvent) {
	c.ui.toolMu.Lock()
	defer c.ui.toolMu.Unlock()
	if c.ui.activity.stopped || c.completed {
		return
	}
	if event.Waiting {
		c.stateLocked(turnfmt.StateWaiting, "")
		c.launch.liveDetail = "retrying"
	} else {
		c.launch.liveDetail = ""
	}
	c.ui.renderActivityLocked()
}

func (c *lineChildActivity) Warning(text string) {
	c.ui.toolMu.Lock()
	defer c.ui.toolMu.Unlock()
	if c.ui.activity.stopped || c.completed {
		return
	}
	c.ui.activityLineLocked("Warning: "+c.prefix+text, true)
	c.ui.renderActivityLocked()
}

func (c *lineChildActivity) Usage(in, out int) {
	c.ui.toolMu.Lock()
	defer c.ui.toolMu.Unlock()
	if c.ui.activity.stopped || c.completed {
		return
	}
	// Each child's totals replace its preceding sample, so its final
	// reconciliation cannot be counted a second time under Agents.
	c.launch.in += in - c.in
	c.launch.out += out - c.out
	c.in, c.out = in, out
}

func (c *lineChildActivity) Complete(completion turnfmt.Completion) {
	c.ui.toolMu.Lock()
	defer c.ui.toolMu.Unlock()
	if c.ui.activity.stopped || c.completed {
		return
	}
	c.stateLocked(turnfmt.StateIdle, "")
	c.completed = true
	delete(c.ui.activity.scopes, c.scope)
	// A nested run updates attributed work, never its direct ancestor's
	// lifecycle. Only the direct launch call can settle that agent.
	if c.direct {
		c.launch.status = turnfmt.ToolActivityOutcome(false, completion.Err)
		c.launch.active = false
	}
	c.ui.renderActivityLocked()
}

// runningIn counts the scope's tool calls still in flight.
func (a *lineActivity) runningIn(scope string) int {
	running := 0
	for _, item := range a.active {
		if item.scope == scope {
			running++
		}
	}
	return running
}

func (c *lineChildActivity) Tools(calls []messages.ChatMessageToolCall) {
	c.ui.toolMu.Lock()
	defer c.ui.toolMu.Unlock()
	if c.completed || c.ui.activity == nil || c.ui.activity.stopped {
		return
	}
	if len(calls) > 0 {
		c.stateLocked(turnfmt.StateTool, calls[0].Name)
	}
	c.ui.activityToolsLocked(c.scope, calls)
	c.ui.renderActivityLocked()
}

func (c *lineChildActivity) ToolEnd(call messages.ChatMessageToolCall, result string, duration time.Duration, err error) {
	c.ui.toolMu.Lock()
	defer c.ui.toolMu.Unlock()
	if c.completed || c.ui.activity == nil || c.ui.activity.stopped {
		return
	}
	c.ui.activityToolEndLocked(c.scope, c.prefix, call, result, duration, err)
	if c.ui.activity.runningIn(c.scope) == 0 {
		c.stateLocked(turnfmt.StateWaiting, "")
	}
	c.ui.renderActivityLocked()
}

func (c *lineChildActivity) Media(images []style.Image) {
	c.ui.toolMu.Lock()
	defer c.ui.toolMu.Unlock()
	if c.completed || c.ui.activity == nil || c.ui.activity.stopped {
		return
	}
	c.launch.images += len(images)
	for _, img := range images {
		c.ui.activityLineLocked("    "+c.prefix+style.ImageCaptionText(img), false)
	}
	c.ui.renderActivityLocked()
}

// finishActivityLocked prints the settled summary for fallback REPL turns and
// live TTY one-shot runs. Redirected/dumb one-shot stderr and --metadata runs
// stay silent so piped output and JSON metadata remain clean.
func (ui *lineTurnUI) finishActivityLocked() {
	a := ui.activity
	if a == nil || a.stopped {
		return
	}
	ui.clearActivityLocked()
	a.stopped = true
	ui.fx.shutdown()
	ui.fx = nil
	a.bankThinking()
	if a.elapsed == 0 {
		a.elapsed = time.Since(a.started)
	}
	for _, launch := range a.launches {
		if launch.active {
			launch.status, launch.active = "canceled", false
			launch.liveDetail = ""
		}
	}
	// A tool whose end never arrived may have half-changed the world. In
	// interactive scrollback, record the unfinished call before the summary.
	for _, item := range a.active {
		if item.agent {
			continue
		}
		prefix := ""
		if child := a.scopes[item.scope]; child != nil {
			prefix = child.prefix
		}
		ui.activitySegmentsLocked("  ",
			statusSegment{text: "✗ " + prefix + turnui.ToolDisplayName(item.name), alert: true},
			statusSegment{text: "unfinished"},
		)
	}
	if a.outcome == turnfmt.OutcomeNone {
		a.outcome = turnfmt.OutcomeFailed
		if ui.finished {
			a.outcome = turnfmt.OutcomeDone
		}
	}
	if !ui.interactive && (!a.caps.live || ui.config.Metadata) {
		return
	}
	for _, row := range ui.activityRowsLocked(true) {
		ui.statusLineLocked(row)
	}
}

// unboundedStatusWidth keeps a logged summary whole: only a live terminal
// line is fitted to its columns the way the TUI fits its trailer.
const unboundedStatusWidth = 1 << 30
