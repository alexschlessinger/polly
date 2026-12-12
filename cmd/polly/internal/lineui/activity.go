package lineui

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
	Scope, id string
	agent     bool
	name      string
	Launch    *LineAgentProgress
}

const defaultWaitingHold = 300 * time.Millisecond

type LineAgentProgress struct {
	callID        string
	memberID      string
	Label         string
	status        string
	liveDetail    string
	Active        bool
	Tools, Images int
	Thought       time.Duration
	In, Out       int
}

// All state and writes are protected by lineTurnUI.toolMu, including the timer.
// Cursor ownership lives in lineTerminalFrame, separately from these metrics.
type LineActivity struct {
	cache   turnfmt.CacheUsage
	caps    lineStatusCapabilities
	Started time.Time
	// state and toolName mirror the TUI's live turn state; loggedLabel is the
	// last state line written when the status is not live.
	State         turnfmt.State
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
	Outcome       turnfmt.Outcome
	lastText      string
	Active        []lineActivityItem
	Tools, Images int
	Launches      []*LineAgentProgress
	scopes        map[string]*LineChildActivity
	Elapsed       time.Duration
	completed     bool
	// thought banks the parent's reasoning time by phase, the way the TUI
	// banks it by segment; reasoned records that any reasoning arrived.
	Thought                  time.Duration
	ThinkingSince            time.Time
	Reasoned                 bool
	model, modelSpeed        string
	agg                      *turnfmt.Aggregate
	In, Out                  int
	estimated                bool
	cost                     turnfmt.Cost
	visible, paused, stopped bool
	nextScope                int
}

func (ui *LineTurnUI) activityEnabled() bool { return !ui.Config.Quiet }

func (ui *LineTurnUI) startActivityLocked() {
	if !ui.activityEnabled() {
		return
	}
	columns := 80
	if width, _, err := term.GetSize(int(os.Stderr.Fd())); err == nil && width > 0 {
		columns = width
	}
	caps := resolveLineStatusCapabilities(ui.StderrTTY, columns, os.Getenv)
	var waitingHold time.Duration
	if caps.live {
		waitingHold = defaultWaitingHold
	}
	ui.Activity = &LineActivity{
		caps:        caps,
		Started:     time.Now(),
		State:       turnfmt.StateWaiting,
		waitingHold: waitingHold,
		model:       ui.model,
		modelSpeed:  ui.modelSpeed,
		agg:         ui.agg,
	}
	if !ui.Interactive && ui.Activity.caps.live {
		ui.fx = newLineTerminalFX(ui.ErrWriter, os.Getenv)
	}
	ui.renderActivityLocked()
	if !ui.Activity.caps.live {
		ui.logStateLocked()
	}
}

func (ui *LineTurnUI) clearActivityLocked() {
	if ui.Stream != nil && ui.SameTerminal {
		columns, rows := ui.answerSizeLocked()
		ui.Stream.resync(ui, columns, rows)
	}
	if a := ui.Activity; a != nil && a.visible {
		ui.statusFrame.clear(ui.ErrWriter, ui.statusColumnsLocked(), 0)
		a.visible = false
	}
}

func (ui *LineTurnUI) renderActivityLocked() {
	if ui.completed || ui.prompting {
		return
	}
	if a := ui.Activity; a != nil && !a.stopped && !a.paused && a.caps.live {
		ui.fx.sync(a, false, "")
	}
	if ui.Stream != nil {
		ui.Stream.draw(ui, false)
		if ui.SameTerminal {
			return
		}
	}
	a := ui.Activity
	if a == nil || a.stopped || a.paused || !a.caps.live || (ui.SameTerminal && ui.contentPrinted && !ui.endsWithNewline) {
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
	ui.statusFrame.replace(ui.ErrWriter, columns, rows)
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

func (a *LineActivity) busyLabel() string {
	return a.busyLabelAt(time.Now())
}

func (a *LineActivity) busyLabelAt(now time.Time) string {
	if a.retry.Waiting {
		return a.retry.Label(now)
	}
	if a.State != turnfmt.StateThinking && a.State != turnfmt.StateStreaming && a.State != turnfmt.StateWriting {
		for _, item := range a.Active {
			if item.Scope == "" && !item.agent {
				return turnfmt.BusyLabel(turnfmt.StateTool, item.name, false)
			}
		}
		for _, launch := range a.Launches {
			if launch.Active {
				return "waiting for agents"
			}
		}
	}
	if a.State == turnfmt.StateWaiting && a.heldLabel != "" && now.Before(a.heldUntil) {
		return a.heldLabel
	}
	return turnfmt.BusyLabel(a.State, a.toolName, false)
}

// liveThroughput quantizes live tok/s updates to a 1s cadence (matching
// liveElapsed) after the metric first becomes known, so 200ms ticks don't make
// the number flutter.
func (a *LineActivity) liveThroughput(now time.Time) turnfmt.Throughput {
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

func (a *LineActivity) thoughtDuration() time.Duration {
	elapsed := a.Thought
	if !a.ThinkingSince.IsZero() {
		elapsed += time.Since(a.ThinkingSince)
	}
	return elapsed
}

func (a *LineActivity) effectiveUsage() (in, out int, estimated bool, cost turnfmt.Cost, throughput turnfmt.Throughput) {
	if a.agg != nil {
		snap := a.agg.Snapshot()
		if snap.In > 0 || snap.Out > 0 || snap.Cost.Known || snap.Throughput.Known {
			return snap.In, snap.Out, snap.Estimated, snap.Cost, snap.Throughput
		}
	}
	return a.In, a.Out, a.estimated, a.cost, turnfmt.Throughput{}
}

func (a *LineActivity) Summary() turnfmt.ActivitySummary {
	in, out, _, cost, tp := a.effectiveUsage()
	s := turnfmt.ActivitySummary{
		Reasoned:   a.Reasoned,
		Thought:    a.thoughtDuration(),
		Tools:      a.Tools,
		Images:     a.Images,
		Outcome:    a.Outcome,
		Elapsed:    a.Elapsed,
		In:         in,
		Out:        out,
		Cost:       cost,
		Throughput: tp,
	}
	for _, launch := range a.Launches {
		s.Agents.AddOutcome(launch.status, launch.Active)
	}
	return s
}

// countFields shares parent tallies between the live and settled rows.
func (a *LineActivity) countFields() []turnfmt.DockField {
	var fields []turnfmt.DockField
	s := a.Summary()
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
func (ui *LineTurnUI) statusColumnsLocked() int {
	if ui.Size != nil {
		columns, _ := ui.Size(false)
		return columns
	}
	columns := 0
	if ui.Activity != nil {
		columns = ui.Activity.caps.columns
	}
	if ui.StderrTTY {
		if width, _, err := term.GetSize(int(os.Stderr.Fd())); err == nil && width > 0 {
			columns = width
		}
	}
	return columns
}

func (ui *LineTurnUI) PauseActivity() {
	ui.toolMu.Lock()
	defer ui.toolMu.Unlock()
	ui.clearActivityLocked()
	if ui.Activity != nil {
		ui.Activity.paused = true
	}
}

func (ui *LineTurnUI) activityLineLocked(text string, alert bool) {
	ui.activitySegmentsLocked("", statusSegment{text: text, alert: alert})
}

func (ui *LineTurnUI) activitySegmentsLocked(indent string, segments ...statusSegment) {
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
	if !ui.Interactive {
		if a := ui.Activity; a != nil && !a.stopped {
			a.notice = formatStatusLine(line, false)
			a.noticeAlert = anyAlert
			ui.renderActivityLocked()
		}
		return
	}
	color := ui.Activity != nil && ui.Activity.caps.color
	ui.statusLineLocked(formatStatusLine(line, color))
}

// statusLineLocked prints one settled, already rendered line to stderr.
func (ui *LineTurnUI) statusLineLocked(line string) {
	ui.clearActivityLocked()
	ui.flushBufferedMarkdown()
	// Only terminate stdout when it shares the terminal. Redirected answers
	// must not acquire newlines from asynchronous status events.
	if ui.SameTerminal && ui.contentPrinted && !ui.endsWithNewline {
		fmt.Fprintln(ui.Writer)
		ui.endsWithNewline = true
	}
	fmt.Fprintln(ui.statusWriterLocked(), line)
}

// An open approval prompt owns the terminal: notices raised meanwhile (a
// sibling's failure, an image caption) queue here and replay once it is
// answered, so they never land on the prompt line.
func (ui *LineTurnUI) statusWriterLocked() io.Writer {
	if ui.prompting {
		return &ui.pending
	}
	return ui.ErrWriter
}

// activityStateLocked moves the turn to its next TUI busy state.
func (ui *LineTurnUI) activityStateLocked(state turnfmt.State, toolName string) {
	a := ui.Activity
	if a == nil || a.stopped || (a.State == state && a.toolName == toolName) {
		return
	}
	prevLabel := ""
	if state == turnfmt.StateWaiting && a.State != turnfmt.StateWaiting && a.State != turnfmt.StateIdle {
		prevLabel = turnfmt.BusyLabel(a.State, a.toolName, false)
	}
	a.bankThinking()
	a.State, a.toolName = state, toolName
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
		a.Reasoned = true
		a.ThinkingSince = time.Now()
	}
	if !a.caps.live {
		ui.logStateLocked()
	}
}

// logStateLocked writes the state as a plain line when the status is not
// live. A log records what happened rather than the waits between events,
// and never names individual tools: one line per stretch of activity.
func (ui *LineTurnUI) logStateLocked() {
	if !ui.Interactive {
		return
	}
	a := ui.Activity
	label := turnfmt.BusyLabel(a.State, "", false)
	if label == a.loggedLabel || (a.State == turnfmt.StateWaiting && a.loggedLabel != "") {
		return
	}
	a.loggedLabel = label
	ui.activityLineLocked(label, false)
}

// bankThinking folds an open reasoning stretch into the turn's thought time.
func (a *LineActivity) bankThinking() {
	if !a.ThinkingSince.IsZero() {
		a.Thought += time.Since(a.ThinkingSince)
		a.ThinkingSince = time.Time{}
	}
}

func (ui *LineTurnUI) activityToolsLocked(scope string, calls []messages.ChatMessageToolCall) {
	a := ui.Activity
	if a == nil || a.stopped {
		return
	}
	for _, call := range calls {
		agent := call.Name == "spawn_agent"
		item := lineActivityItem{Scope: scope, id: call.ID, agent: agent, name: call.Name}
		if scope == "" {
			if agent {
				item.Launch = &LineAgentProgress{
					callID: call.ID,
					Label:  lineAgentName(call, fmt.Sprintf("agent %d", len(a.Launches)+1)),
					status: "starting",
					Active: true,
				}
				a.Launches = append(a.Launches, item.Launch)
			} else {
				a.Tools++
			}
		} else if child := a.scopes[scope]; child != nil {
			if !agent {
				child.Launch.Tools++
				child.Launch.liveDetail = "running " + turnui.ToolDisplayName(call.Name)
			}
		}
		a.Active = append(a.Active, item)
	}
}

func (ui *LineTurnUI) activityToolEndLocked(scope, prefix string, call messages.ChatMessageToolCall, result string, duration time.Duration, err error) {
	pres := turnui.NewToolPresentation(turnui.ToolPresentationInput{Call: call, Result: turnui.LiveToolResult(call, result, err), Err: err, Duration: duration, Complete: true})
	if a := ui.Activity; a != nil {
		denied := turnui.ToolWasDenied(result)
		for i, item := range a.Active {
			if item.Scope != scope || item.id != call.ID {
				continue
			}
			if item.Launch != nil {
				a.settleActiveLaunch(item.Launch, result, denied, err)
			}
			a.Active = append(a.Active[:i], a.Active[i+1:]...)
			break
		}
		// Like the TUI, the turn returns to waiting only once the whole batch
		// has finished, so parallel tools keep the running name.
		if scope == "" {
			if a.runningIn(scope) == 0 {
				ui.activityStateLocked(turnfmt.StateWaiting, "")
			} else {
				for _, item := range a.Active {
					if item.Scope == scope {
						a.toolName = item.name
						break
					}
				}
			}
		} else if child := a.scopes[scope]; child != nil {
			child.Launch.liveDetail = ""
			for _, item := range a.Active {
				if item.Scope == scope && !item.agent {
					child.Launch.liveDetail = "running " + turnui.ToolDisplayName(item.name)
					break
				}
			}
		}
	}
	// Successful work only updates counts. In one-shot mode, keep transient
	// child tool errors off the parent's live notice too: workers routinely
	// probe or retry internally and finish cleanly, while real worker failures
	// surface in the agent summary.
	if pres.Outcome != turnui.ToolOutcomeOK && (ui.Interactive || scope == "") {
		ui.activitySegmentsLocked("  ",
			statusSegment{text: "✗ " + prefix + turnui.ToolDisplayName(call.Name), alert: true},
			statusSegment{text: pres.Meta()},
		)
	}
}

func (a *LineActivity) settleActiveLaunch(launch *LineAgentProgress, result string, denied bool, err error) {
	if err == nil && !denied {
		if memberID := spawnedMemberID(result); memberID != "" {
			// Async spawn_agent returns once the worker is launched. Bind its
			// memberID and keep it running until finishMember settles it (or
			// merge if memberActivity already created the live entry).
			for _, existing := range a.Launches {
				if existing != launch && existing.memberID == memberID {
					if existing.callID == "" {
						existing.callID = launch.callID
					}
					for j, candidate := range a.Launches {
						if candidate == launch {
							a.Launches = append(a.Launches[:j], a.Launches[j+1:]...)
							break
						}
					}
					return
				}
			}
			if launch.memberID != memberID || launch.Active {
				launch.memberID = memberID
				launch.Active = true
				launch.status = "running"
			}
			// Otherwise the member was bound to this launch and finishMember has
			// settled it already: a worker that ends before its spawn reports
			// back stays ended.
			return
		}
	}
	launch.Active = false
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

func (ui *LineTurnUI) CompleteTurn(completion turnfmt.Completion) {
	ui.toolMu.Lock()
	defer ui.toolMu.Unlock()
	if ui.completed {
		return
	}
	ui.clearActivityLocked()
	if ui.Config.SchemaPath == "" {
		ui.flushBufferedMarkdown()
	}
	ui.completed = true
	ui.stopRendererLocked()
	if a := ui.Activity; a != nil {
		if a.completed {
			return
		}
		a.completed = true
		a.Outcome, a.Elapsed = completion.Outcome(), completion.Elapsed
		a.cache = completion.Cache
		if a.Elapsed == 0 {
			a.Elapsed = time.Since(a.Started)
		}
		ui.finishActivityLocked()
	}
}

// Children keep their replies private while forwarding attributed activity to
// the same serialized renderer. Scope IDs distinguish reused provider call IDs.
type LineChildActivity struct {
	Ui                   *LineTurnUI
	Scope, Prefix, Label string
	Launch               *LineAgentProgress
	State                turnfmt.State
	toolName             string
	ThinkingSince        time.Time
	In, Out              int
	completed            bool
	direct               bool
}

var (
	_ turnui.ChildActivityHost  = (*LineTurnUI)(nil)
	_ turnui.MemberActivityHost = (*LineTurnUI)(nil)
	_ turnui.ChildActivity      = (*LineChildActivity)(nil)
)

func (ui *LineTurnUI) ChildActivity(call messages.ChatMessageToolCall) turnui.ChildActivity {
	c := ui.newChildActivity("", call)
	if c == nil {
		return nil
	}
	return c
}

func (c *LineChildActivity) ChildActivity(call messages.ChatMessageToolCall) turnui.ChildActivity {
	if c == nil || c.Ui == nil {
		return nil
	}
	child := c.Ui.newChildActivity(c.Scope, call)
	if child == nil {
		return nil
	}
	return child
}

func (ui *LineTurnUI) MemberActivity(call messages.ChatMessageToolCall, memberID, label string) turnui.ChildActivity {
	ui.toolMu.Lock()
	defer ui.toolMu.Unlock()
	a := ui.Activity
	if a == nil || a.stopped {
		return nil
	}
	var launch *LineAgentProgress
	if call.ID != "" && call.Name == "spawn_agent" {
		for _, item := range a.Active {
			if item.Scope == "" && item.id == call.ID && item.Launch != nil {
				launch = item.Launch
				break
			}
		}
	}
	if launch == nil && memberID != "" {
		for _, existing := range a.Launches {
			if existing.memberID == memberID {
				launch = existing
				break
			}
		}
	}
	if launch == nil && call.ID != "" && call.Name == "spawn_agent" {
		for _, existing := range a.Launches {
			if existing.callID == call.ID && (existing.memberID == "" || existing.memberID == memberID) {
				launch = existing
				break
			}
		}
	}
	cleanLabel := style.Truncate(turnfmt.CleanActivityText(strings.TrimSpace(label)), 40)
	if launch == nil {
		if cleanLabel == "" {
			cleanLabel = fmt.Sprintf("agent %d", len(a.Launches)+1)
		}
		launch = &LineAgentProgress{
			callID:   call.ID,
			memberID: memberID,
			Label:    cleanLabel,
			status:   "running",
			Active:   true,
		}
		a.Launches = append(a.Launches, launch)
	} else {
		if memberID != "" {
			launch.memberID = memberID
		}
		if cleanLabel != "" && strings.HasPrefix(launch.Label, "agent ") {
			launch.Label = cleanLabel
		}
		launch.Active = true
		launch.status = "running"
		launch.liveDetail = ""
	}
	a.nextScope++
	c := &LineChildActivity{
		Ui:     ui,
		Scope:  fmt.Sprint(a.nextScope),
		Prefix: launch.Label + ": ",
		Label:  launch.Label,
		Launch: launch,
		State:  turnfmt.StateWaiting,
		direct: true,
	}
	if a.scopes == nil {
		a.scopes = make(map[string]*LineChildActivity)
	}
	a.scopes[c.Scope] = c
	ui.renderActivityLocked()
	return c
}

func (ui *LineTurnUI) FinishMember(memberID, status string) {
	ui.toolMu.Lock()
	defer ui.toolMu.Unlock()
	a := ui.Activity
	if a == nil || a.stopped || memberID == "" {
		return
	}
	var launch *LineAgentProgress
	for _, candidate := range a.Launches {
		if candidate.memberID == memberID {
			launch = candidate
			break
		}
	}
	if launch == nil {
		return
	}
	launch.Active = false
	launch.liveDetail = ""
	if status != "" {
		launch.status = status
	} else if launch.status == "running" || launch.status == "starting" {
		launch.status = "done"
	}
	for scope, child := range a.scopes {
		if child.Launch == launch {
			child.stateLocked(turnfmt.StateIdle, "")
			child.completed = true
			delete(a.scopes, scope)
		}
	}
	ui.renderActivityLocked()
}

// remoteAgentActivity implements remoteAgentLinker so --backend child updates
// flow into OSC 7501 worker status and agent tracking.
func (ui *LineTurnUI) RemoteAgentActivity(callID, session, live string) {
	ui.toolMu.Lock()
	defer ui.toolMu.Unlock()
	a := ui.Activity
	if a == nil || a.stopped || callID == "" {
		return
	}
	for _, launch := range a.Launches {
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

func (ui *LineTurnUI) newChildActivity(parentScope string, call messages.ChatMessageToolCall) *LineChildActivity {
	ui.toolMu.Lock()
	defer ui.toolMu.Unlock()
	if ui.Activity == nil || ui.Activity.stopped {
		return nil
	}
	ui.Activity.nextScope++
	var launch *LineAgentProgress
	prefix := ""
	if parent := ui.Activity.scopes[parentScope]; parent != nil {
		launch, prefix = parent.Launch, parent.Prefix
	} else {
		for _, item := range ui.Activity.Active {
			if item.Scope == parentScope && item.id == call.ID {
				launch = item.Launch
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
	label := launch.Label
	if parentScope != "" {
		label = prefix + lineAgentName(call, fmt.Sprintf("agent %d", ui.Activity.nextScope))
	}
	c := &LineChildActivity{Ui: ui, Scope: fmt.Sprint(ui.Activity.nextScope), Prefix: label + ": ", Label: label, Launch: launch, State: turnfmt.StateWaiting, direct: parentScope == ""}
	if ui.Activity.scopes == nil {
		ui.Activity.scopes = make(map[string]*LineChildActivity)
	}
	ui.Activity.scopes[c.Scope] = c
	return c
}

func (c *LineChildActivity) stateLocked(state turnfmt.State, name string) {
	if c.completed {
		return
	}
	if !c.ThinkingSince.IsZero() && state != turnfmt.StateThinking {
		c.Launch.Thought += time.Since(c.ThinkingSince)
		c.ThinkingSince = time.Time{}
	}
	if state == turnfmt.StateThinking && c.ThinkingSince.IsZero() {
		c.ThinkingSince = time.Now()
	}
	c.State, c.toolName = state, name
	switch state {
	case turnfmt.StateThinking:
		c.Launch.liveDetail = "thinking"
	case turnfmt.StateStreaming, turnfmt.StateWriting:
		c.Launch.liveDetail = "writing"
	case turnfmt.StateWaiting:
		if c.Ui.Activity.runningIn(c.Scope) == 0 {
			c.Launch.liveDetail = ""
		}
	case turnfmt.StateIdle:
		c.Launch.liveDetail = ""
	}
}

func (c *LineChildActivity) Phase(state turnfmt.State) {
	c.Ui.toolMu.Lock()
	defer c.Ui.toolMu.Unlock()
	if c.Ui.Activity.stopped {
		return
	}
	c.stateLocked(state, "")
	c.Ui.renderActivityLocked()
}

func (c *LineChildActivity) Retry(event llm.RetryEvent) {
	c.Ui.toolMu.Lock()
	defer c.Ui.toolMu.Unlock()
	if c.Ui.Activity.stopped || c.completed {
		return
	}
	if event.Waiting {
		c.stateLocked(turnfmt.StateWaiting, "")
		c.Launch.liveDetail = "retrying"
	} else {
		c.Launch.liveDetail = ""
	}
	c.Ui.renderActivityLocked()
}

func (c *LineChildActivity) Warning(text string) {
	c.Ui.toolMu.Lock()
	defer c.Ui.toolMu.Unlock()
	if c.Ui.Activity.stopped || c.completed {
		return
	}
	c.Ui.activityLineLocked("Warning: "+c.Prefix+text, true)
	c.Ui.renderActivityLocked()
}

func (c *LineChildActivity) Usage(in, out int) {
	c.Ui.toolMu.Lock()
	defer c.Ui.toolMu.Unlock()
	if c.Ui.Activity.stopped || c.completed {
		return
	}
	// Each child's totals replace its preceding sample, so its final
	// reconciliation cannot be counted a second time under Agents.
	c.Launch.In += in - c.In
	c.Launch.Out += out - c.Out
	c.In, c.Out = in, out
}

func (c *LineChildActivity) Complete(completion turnfmt.Completion) {
	c.Ui.toolMu.Lock()
	defer c.Ui.toolMu.Unlock()
	if c.Ui.Activity.stopped || c.completed {
		return
	}
	c.stateLocked(turnfmt.StateIdle, "")
	c.completed = true
	delete(c.Ui.Activity.scopes, c.Scope)
	// A nested run updates attributed work, never its direct ancestor's
	// lifecycle. Only the direct launch call can settle that agent.
	if c.direct {
		c.Launch.status = turnfmt.ToolActivityOutcome(false, completion.Err)
		c.Launch.Active = false
	}
	c.Ui.renderActivityLocked()
}

// runningIn counts the scope's tool calls still in flight.
func (a *LineActivity) runningIn(scope string) int {
	running := 0
	for _, item := range a.Active {
		if item.Scope == scope {
			running++
		}
	}
	return running
}

func (c *LineChildActivity) Tools(calls []messages.ChatMessageToolCall) {
	c.Ui.toolMu.Lock()
	defer c.Ui.toolMu.Unlock()
	if c.completed || c.Ui.Activity == nil || c.Ui.Activity.stopped {
		return
	}
	if len(calls) > 0 {
		c.stateLocked(turnfmt.StateTool, calls[0].Name)
	}
	c.Ui.activityToolsLocked(c.Scope, calls)
	c.Ui.renderActivityLocked()
}

func (c *LineChildActivity) ToolEnd(call messages.ChatMessageToolCall, result string, duration time.Duration, err error) {
	c.Ui.toolMu.Lock()
	defer c.Ui.toolMu.Unlock()
	if c.completed || c.Ui.Activity == nil || c.Ui.Activity.stopped {
		return
	}
	c.Ui.activityToolEndLocked(c.Scope, c.Prefix, call, result, duration, err)
	if c.Ui.Activity.runningIn(c.Scope) == 0 {
		c.stateLocked(turnfmt.StateWaiting, "")
	}
	c.Ui.renderActivityLocked()
}

func (c *LineChildActivity) Media(images []style.Image) {
	c.Ui.toolMu.Lock()
	defer c.Ui.toolMu.Unlock()
	if c.completed || c.Ui.Activity == nil || c.Ui.Activity.stopped {
		return
	}
	c.Launch.Images += len(images)
	for _, img := range images {
		c.Ui.activityLineLocked("    "+c.Prefix+style.ImageCaptionText(img), false)
	}
	c.Ui.renderActivityLocked()
}

// finishActivityLocked prints the settled summary for fallback REPL turns and
// live TTY one-shot runs. Redirected/dumb one-shot stderr and --metadata runs
// stay silent so piped output and JSON metadata remain clean.
func (ui *LineTurnUI) finishActivityLocked() {
	a := ui.Activity
	if a == nil || a.stopped {
		return
	}
	ui.clearActivityLocked()
	a.stopped = true
	ui.fx.shutdown()
	ui.fx = nil
	a.bankThinking()
	if a.Elapsed == 0 {
		a.Elapsed = time.Since(a.Started)
	}
	for _, launch := range a.Launches {
		if launch.Active {
			launch.status, launch.Active = "canceled", false
			launch.liveDetail = ""
		}
	}
	// A tool whose end never arrived may have half-changed the world. In
	// interactive scrollback, record the unfinished call before the summary.
	for _, item := range a.Active {
		if item.agent {
			continue
		}
		prefix := ""
		if child := a.scopes[item.Scope]; child != nil {
			prefix = child.Prefix
		}
		ui.activitySegmentsLocked("  ",
			statusSegment{text: "✗ " + prefix + turnui.ToolDisplayName(item.name), alert: true},
			statusSegment{text: "unfinished"},
		)
	}
	if a.Outcome == turnfmt.OutcomeNone {
		a.Outcome = turnfmt.OutcomeFailed
		if ui.finished {
			a.Outcome = turnfmt.OutcomeDone
		}
	}
	if !ui.Interactive && (!a.caps.live || ui.Config.Metadata) {
		return
	}
	for _, row := range ui.activityRowsLocked(true) {
		ui.statusLineLocked(row)
	}
}

// unboundedStatusWidth keeps a logged summary whole: only a live terminal
// line is fitted to its columns the way the TUI fits its trailer.
const unboundedStatusWidth = 1 << 30
