package tui

import (
	"fmt"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/appconfig"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/turnui"
	"slices"
	"strings"
	"time"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/style"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/termfx"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/turnfmt"
	"github.com/alexschlessinger/pollytool/llm"
	"github.com/alexschlessinger/pollytool/sessions"
	rw "github.com/mattn/go-runewidth"
)

// Status bar, frame title, activity ticker, and desktop-notice state.

const turnCancelDetachAfter = 2 * time.Second

// sessionStatus is what the status bar shows and what its mouse target
// needs: the model and context names, the tool and skill counts, the last
// context usage report, the recently used models for the picker, and where
// the session field landed on the last render. Context usage describes the
// provider-visible request, not the complete durable transcript or the
// cumulative billed tokens.
type sessionStatus struct {
	modelName    string
	modelSpeed   string // paid tier Polly expects to request, if any
	contextName  string
	title        string
	titleSource  sessions.TitleSource
	description  string
	toolCount    int
	skillCount   int
	recentModels []string

	// contextUsed is the size of the session's latest request against
	// contextLimit, the budget it was sized to; contextEstimated marks a
	// size no provider's count covers. contextBudget is how that request
	// was sized, nil until one is known.
	contextUsed      int
	contextLimit     int
	contextEstimated bool
	contextBudget    *turnfmt.BudgetDetails

	parentName   string
	modelField   statusSessionPlacement
	sessionField statusSessionPlacement
	contextField statusSessionPlacement

	// agents is what this workspace's agents are doing, as the status row
	// says it ("Agents · 2 running · 3 finished"), and agentsStyled its
	// colored form; agentsField is where it was painted, for a click that
	// opens the Agents inspector.
	agents       string
	agentsStyled string
	agentsField  statusSessionPlacement

	// changes is the session's cumulative tracked line counts ("+100 −20")
	// and changesStyled its colored form.
	changes       string
	changesStyled string

	// spend is the session's cost since this process opened it, members
	// included; nil for views that do not run the session.
	spend *turnfmt.SessionSpend

	changesCache struct {
		valid bool
		epoch uint64
		adds  int
		dels  int
		files int
		ws    *turnui.FileChanges
	}

	rowCache statusRowCache
}

type statusRowCache struct {
	valid         bool
	width         int
	epoch         uint64
	leftRaw       string
	leftStyled    string
	leftExtraRaw  string
	modelName     string
	modelSpeed    string
	displayLabel  string
	agents        string
	agentsStyled  string
	changes       string
	changesStyled string
	costKnown     bool
	costEstimated bool
	costUSD       float64
	contextUsed   int
	contextLimit  int
	contextEst    bool
	row           string
	modelField    statusSessionPlacement
	sessionField  statusSessionPlacement
	agentsField   statusSessionPlacement
	contextField  statusSessionPlacement
}

func newSessionStatus(settings *appconfig.Settings, contextName string, toolCount, skillCount int) sessionStatus {
	s := sessionStatus{
		modelName:   settings.Model,
		contextName: contextName,
		toolCount:   toolCount,
		skillCount:  skillCount,
	}
	if settings.Model != "" {
		s.recentModels = []string{settings.Model}
	}
	return s
}

func (s *sessionStatus) displayLabel() string {
	return sessions.DisplayLabel(&sessions.Metadata{Name: s.contextName, Title: s.title, Parent: s.parentName, Description: s.description})
}

// rememberModel puts a newly chosen model at the front of the picker's
// recent list unless it is already listed.
func (s *sessionStatus) rememberModel(model string) {
	if !slices.Contains(s.recentModels, model) {
		s.recentModels = append([]string{model}, s.recentModels...)
	}
}

func (s *sessionStatus) contextUsageText() string {
	used, limit := s.contextUsageParts()
	return used + limit
}

// contextUsageParts splits the usage readout into the used count and the
// budget it is measured against: "12.3k" and "/156k", or "448 tok" and ""
// when no budget is known. The count is the latest request's size in the
// provider's count, "~" marking one only estimated; it only ever means
// context usage, so no other prefix qualifies it.
func (s *sessionStatus) contextUsageParts() (used, limit string) {
	if s.contextUsed <= 0 && s.contextLimit <= 0 {
		return "", ""
	}
	used = turnfmt.HumanizeTokens(s.contextUsed)
	if s.contextEstimated {
		used = "~" + used
	}
	if s.contextLimit <= 0 {
		return used + " tok", ""
	}
	return used, "/" + turnfmt.HumanizeTokens(s.contextLimit)
}

// contextUsageStyled colors the used count by how full the window is; the
// window itself stays muted so the number carries the signal.
func (s *sessionStatus) contextUsageStyled() string {
	used, limit := s.contextUsageParts()
	if used == "" {
		return ""
	}
	return style.Styled(used, contextUsageColor(s.contextUsed, s.contextLimit), "") + style.Styled(limit, "muted", "")
}

// contextUsageColor is muted without a limit, then ok, active from three
// quarters of the budget, and err past the point compaction brings requests
// under: a request there is one compaction could not shrink.
func contextUsageColor(used, limit int) string {
	if limit <= 0 {
		return "muted"
	}
	switch {
	case used > llm.CompactionPoint(limit):
		return "err"
	case used*4 >= limit*3:
		return "active"
	default:
		return "ok"
	}
}

// recordContextUsage takes a request's size in the provider's count against
// the budget it was sized to.
func (s *sessionStatus) recordContextUsage(used, limit int) {
	s.contextUsed, s.contextLimit, s.contextEstimated = max(used, 0), limit, false
}

// seedContextUsage takes the session's size before any request this
// process made, estimated or not, and how its next request is sized, nil
// when that is unknown.
func (s *sessionStatus) seedContextUsage(used int, estimated bool, budget *turnfmt.BudgetDetails) {
	s.contextUsed, s.contextEstimated, s.contextBudget, s.contextLimit = used, estimated, budget, 0
	if budget != nil {
		s.contextLimit = budget.Input
	}
}

// resizeContext takes how the next request is sized after the model or its
// limits changed: the conversation is as large as it was, though only an
// estimate in the new model's count.
func (s *sessionStatus) resizeContext(budget *turnfmt.BudgetDetails) {
	s.seedContextUsage(s.contextUsed, s.contextUsed > 0, budget)
}

// statusRow renders session context. Detailed turn activity and completion
// metrics live in the transcript.
func (m *replModel) statusRow(width int) string {
	m.status.modelField = statusSessionPlacement{}
	m.status.sessionField = statusSessionPlacement{}
	m.status.agentsField = statusSessionPlacement{}
	m.status.contextField = statusSessionPlacement{}
	if m.quiet || width <= 0 {
		return ""
	}
	const sep = " · "

	leftRaw, leftStyled := "", ""
	leftExtraRaw, leftExtraStyled := "", ""
	now := time.Now()
	switch depth := m.depthNotice(now); {
	case depth != "":
		// A Ctrl-O press names the depth it set, over the clock, for a
		// moment.
		leftRaw, leftStyled = depth, style.Styled(depth, "accent", "")
	case m.busy && !m.turnStarted.IsZero():
		leftRaw = turnfmt.FormatElapsed(now.Sub(m.turnStarted))
		leftStyled = style.Styled(leftRaw, "accent", "")
		if snap, ok := m.liveTurnAggregate(); ok {
			if tps := turnfmt.FormatTokPerSec(snap.Throughput); tps != "" {
				leftExtraRaw = sep + tps
				leftExtraStyled = style.Styled(leftExtraRaw, "muted", "")
			}
		}
	case m.hoverHint != "":
		// A wordless target under the pointer names its action here while
		// no turn owns the slot.
		leftRaw, leftStyled = m.hoverHint, style.Styled(m.hoverHint, "muted", "")
	}
	// The session's cumulative diff, summed from every tool result that
	// reported one.
	epoch := style.Epoch()
	additions, deletions, files := m.changeStats()
	if !m.status.changesCache.valid ||
		m.status.changesCache.epoch != epoch ||
		m.status.changesCache.adds != additions ||
		m.status.changesCache.dels != deletions ||
		m.status.changesCache.files != files ||
		m.status.changesCache.ws != m.workspaceChanges {
		m.status.changes, m.status.changesStyled = changeTotalsText(additions, deletions)
		if m.status.changes == "" && files > 0 {
			m.status.changes = fmt.Sprintf("%d files", files)
			if files == 1 {
				m.status.changes = "1 file"
			}
			m.status.changesStyled = style.Styled(m.status.changes, "muted", "")
		}
		if m.workspaceChanges != nil {
			partial := m.workspaceChanges.Omitted > 0
			for _, c := range m.workspaceChanges.Changes {
				partial = partial || c.CountsUnknown
			}
			if partial {
				m.status.changes += " · partial"
				m.status.changesStyled += style.Styled(" · partial", "muted", "")
			}
			if !m.workspaceChanges.Tracked {
				m.status.changes = "changes unavailable"
				m.status.changesStyled = style.Styled(m.status.changes, "muted", "")
			}
		}
		m.status.changesCache.valid = true
		m.status.changesCache.epoch = epoch
		m.status.changesCache.adds = additions
		m.status.changesCache.dels = deletions
		m.status.changesCache.files = files
		m.status.changesCache.ws = m.workspaceChanges
	}

	inLeftRaw, inLeftStyled := leftRaw, leftStyled
	displayLabel := m.status.displayLabel()
	cost := m.status.spend.Total()
	rc := &m.status.rowCache
	if rc.valid &&
		rc.width == width &&
		rc.epoch == epoch &&
		rc.leftRaw == inLeftRaw &&
		rc.leftStyled == inLeftStyled &&
		rc.leftExtraRaw == leftExtraRaw &&
		rc.modelName == m.status.modelName &&
		rc.modelSpeed == m.status.modelSpeed &&
		rc.displayLabel == displayLabel &&
		rc.agents == m.status.agents &&
		rc.agentsStyled == m.status.agentsStyled &&
		rc.changes == m.status.changes &&
		rc.changesStyled == m.status.changesStyled &&
		rc.costKnown == cost.Known &&
		rc.costEstimated == cost.Estimated &&
		rc.costUSD == cost.USD &&
		rc.contextUsed == m.status.contextUsed &&
		rc.contextLimit == m.status.contextLimit &&
		rc.contextEst == m.status.contextEstimated {
		m.status.modelField = rc.modelField
		m.status.sessionField = rc.sessionField
		m.status.agentsField = rc.agentsField
		m.status.contextField = rc.contextField
		return rc.row
	}

	// A field drops in order of drop when the row is too narrow (0 never
	// drops), and records where it landed in place for its mouse target,
	// when it has one.
	type field struct {
		drop     int
		text     string
		rendered string // styled form when the field carries its own colors
		color    string
		place    *statusSessionPlacement
	}
	var fieldBuf [8]field
	fields := fieldBuf[:0]
	if m.status.modelName != "" {
		// Show the bare model name; the provider prefix is redundant once
		// you know which model you're talking to ("gpt-5.4", not
		// "openai/gpt-5.4").
		model := llm.BareModelName(m.status.modelName)
		if m.status.modelSpeed != "" {
			model += " [" + m.status.modelSpeed + "]"
		}
		fields = append(fields, field{drop: 3, text: model, color: "muted", place: &m.status.modelField})
	}
	fields = append(fields, field{text: displayLabel, color: "accent", place: &m.status.sessionField})
	if m.status.agents != "" {
		fields = append(fields, field{drop: 2, text: m.status.agents, rendered: m.status.agentsStyled, color: "muted", place: &m.status.agentsField})
	}
	if m.status.changes != "" {
		fields = append(fields, field{drop: 1, text: m.status.changes, rendered: m.status.changesStyled, color: "muted"})
	}
	if cost.Known {
		// Keep cents and a slot for the estimate mark so precision changes
		// and settling an estimate do not shift the other status fields.
		text := fmt.Sprintf("%1s$%.2f", turnfmt.EstimateMark(cost.Estimated), cost.USD)
		fields = append(fields, field{drop: 2, text: text, color: "muted"})
	}
	if context := m.status.contextUsageText(); context != "" {
		fields = append(fields, field{drop: 1, text: context, rendered: m.status.contextUsageStyled(), color: "muted", place: &m.status.contextField})
	}

	sepWidth := rw.StringWidth(sep)
	leftWidth := rw.StringWidth(leftRaw)
	fieldWidth := func(fs []field) int {
		if len(fs) == 0 {
			return 0
		}
		w := (len(fs) - 1) * sepWidth
		for _, f := range fs {
			w += rw.StringWidth(f.text)
		}
		return w
	}
	needed := func() int {
		n := leftWidth + fieldWidth(fields)
		if leftRaw != "" && len(fields) > 0 {
			n++
		}
		return n
	}
	for needed() > width && len(fields) > 1 {
		idx := -1
		best := 0
		for i, f := range fields {
			if f.drop > best {
				best = f.drop
				idx = i
			}
		}
		if idx < 0 {
			break
		}
		fields = slices.Delete(fields, idx, idx+1)
	}

	// Truncate the session name when it is the only remaining field.
	if needed() > width && len(fields) == 1 {
		budget := width - leftWidth
		if leftRaw != "" {
			budget--
		}
		if budget <= 0 {
			fields[0].text = ""
		} else {
			fields[0].text = rw.Truncate(fields[0].text, budget, "…")
		}
	}

	var rightRawBuf, rightStyledBuf strings.Builder
	styledSep := style.Styled(sep, "muted", "")
	for i, f := range fields {
		if i > 0 {
			rightRawBuf.WriteString(sep)
			rightStyledBuf.WriteString(styledSep)
		}
		rightRawBuf.WriteString(f.text)
		if f.rendered != "" && !strings.HasPrefix(f.text, "…") {
			rightStyledBuf.WriteString(f.rendered)
		} else {
			rightStyledBuf.WriteString(style.Styled(f.text, f.color, ""))
		}
	}
	rightRaw := rightRawBuf.String()
	rightStyled := rightStyledBuf.String()

	rightWidth := fieldWidth(fields)
	leftBudget := width - rightWidth
	if leftRaw != "" && rightRaw != "" {
		leftBudget--
	}
	if leftBudget < 0 {
		leftBudget = 0
	}
	if leftWidth > leftBudget {
		if leftBudget == 0 {
			leftRaw, leftStyled, leftWidth = "", "", 0
		} else {
			leftRaw = rw.Truncate(leftRaw, leftBudget, "…")
			leftStyled = style.Styled(leftRaw, "muted", "")
			leftWidth = rw.StringWidth(leftRaw)
		}
	}

	x := width - rightWidth
	for i, f := range fields {
		fieldCols := rw.StringWidth(f.text)
		if fieldCols > 0 && f.place != nil {
			*f.place = statusSessionPlacement{X: x, Cols: fieldCols}
		}
		x += fieldCols
		if i < len(fields)-1 {
			x += sepWidth
		}
	}
	// Right-align: pad the left edge so the field block ends at the
	// terminal's right margin. Append optional live tok/s beside elapsed only
	// when spare room remains, so right-side fields stay anchored.
	pad := width - leftWidth - rightWidth
	if leftExtraRaw != "" && pad >= rw.StringWidth(leftExtraRaw)+1 {
		leftRaw += leftExtraRaw
		leftStyled += leftExtraStyled
		pad -= rw.StringWidth(leftExtraRaw)
	}
	if pad < 0 {
		pad = 0
	}
	row := leftStyled + strings.Repeat(" ", pad) + rightStyled
	*rc = statusRowCache{
		valid:         true,
		width:         width,
		epoch:         epoch,
		leftRaw:       inLeftRaw,
		leftStyled:    inLeftStyled,
		leftExtraRaw:  leftExtraRaw,
		modelName:     m.status.modelName,
		modelSpeed:    m.status.modelSpeed,
		displayLabel:  displayLabel,
		agents:        m.status.agents,
		agentsStyled:  m.status.agentsStyled,
		changes:       m.status.changes,
		changesStyled: m.status.changesStyled,
		costKnown:     cost.Known,
		costEstimated: cost.Estimated,
		costUSD:       cost.USD,
		contextUsed:   m.status.contextUsed,
		contextLimit:  m.status.contextLimit,
		contextEst:    m.status.contextEstimated,
		row:           row,
		modelField:    m.status.modelField,
		sessionField:  m.status.sessionField,
		agentsField:   m.status.agentsField,
		contextField:  m.status.contextField,
	}
	return row
}

// activityTicker is the pinned bottom-row notice shown while the user is
// scrolled up: how much transcript lies below the viewport, what the agent is
// doing right now, and the way back. Empty when following or nothing is below.
// Caller must hold m.mu.
func (m *replModel) activityTicker(totalRows, topRow, height int) string {
	if m.followBottom || height <= 0 {
		return ""
	}
	below := totalRows - (topRow + height)
	if below <= 0 {
		return ""
	}
	word := "rows"
	if below == 1 {
		word = "row"
	}
	raw := fmt.Sprintf("↓ %d %s below", below, word)
	if m.busy {
		raw += " · " + m.busyLabel()
	}
	return style.Styled(raw, "accent", "bold") + style.Styled(" · End to follow", "muted", "")
}

func compactQueuePreview(text string) string {
	return style.Truncate(strings.Join(strings.Fields(text), " "), 36)
}

// frameTitle is the desired terminal window title: app · context, then the
// live turn state so progress is readable from another window or the tab bar.
// Caller must hold m.mu.
func (m *replModel) frameTitle() string {
	title := "polly"
	if label := m.status.displayLabel(); label != "" && label != "-" {
		title += " · " + label
	}
	switch {
	case m.approval != nil:
		return title + " — approval needed"
	case m.busy:
		s := title + " — " + m.busyLabel()
		if !m.turnStarted.IsZero() {
			s += " · " + turnfmt.CoarseElapsed(time.Since(m.turnStarted))
		}
		return s
	}
	switch m.lastOutcome {
	case turnfmt.OutcomeDone:
		return title + " — done · " + turnfmt.FormatElapsed(m.lastElapsed)
	case turnfmt.OutcomeFailed:
		return title + " — failed"
	case turnfmt.OutcomeCanceled:
		return title + " — canceled"
	case turnfmt.OutcomePaused:
		return title + " — " + turnfmt.RetryPausedLabel
	case turnfmt.OutcomeIncomplete:
		return title + " — incomplete"
	}
	return title
}

// frameProgress is the desired taskbar progress payload (see terminalFX): an
// indeterminate bar while a turn runs, an error badge while a failure is the
// settled outcome, nothing otherwise. Caller must hold m.mu.
func (m *replModel) frameProgress() string {
	if m.busy {
		return termfx.ProgressBusy
	}
	if m.lastOutcome == turnfmt.OutcomeFailed {
		return termfx.ProgressFail
	}
	return termfx.ProgressNone
}

// frameProgramStatus projects Polly's live turn, approval/question prompt, and
// active worker states into OSC 7501 records for terminals such as Rex.
// Caller must hold m.mu.
func (m *replModel) frameProgramStatus() termfx.ProgramStatusSnapshot {
	root := termfx.ProgramStatusRecord{App: "polly"}
	switch {
	case m.approval != nil:
		root.State = "blocked"
		root.Kind = "permission"
		msg := "Approval needed"
		if len(m.approval.calls) > 0 {
			msg = "Approve " + turnui.ToolLabel(m.approval.calls[0])
		}
		root.Msg = msg
	case m.modal != nil && m.modal.ask != nil && !m.modal.ask.readOnly():
		root.State = "blocked"
		root.Kind = "question"
		msg := strings.TrimSpace(m.modal.ask.req.Header)
		if msg == "" {
			msg = strings.TrimSpace(m.modal.ask.req.Question)
		}
		if msg == "" {
			msg = "Question waiting for answer"
		}
		root.Msg = msg
	case m.busy:
		root.State = "working"
		root.Msg = m.busyLabel()
	case m.lastOutcome == turnfmt.OutcomeFailed:
		root.State = "error"
		root.Msg = "Turn failed"
	case m.lastOutcome == turnfmt.OutcomeIncomplete:
		root.State = "error"
		root.Msg = "Turn incomplete"
	case m.lastOutcome == turnfmt.OutcomeDone:
		root.State = "done"
		root.Msg = "Done"
	default:
		root.State = "idle"
	}

	var ids []int64
	for id, rec := range m.toolDisclosures.all() {
		if rec == nil {
			continue
		}
		for i := range rec.rows {
			if a := rec.rows[i].agent; a != nil && !agentSettled(a) {
				ids = append(ids, id)
				break
			}
		}
	}
	if len(ids) == 0 {
		return termfx.ProgramStatusSnapshot{Root: root}
	}
	slices.Sort(ids)

	var children []termfx.ProgramStatusRecord
	seen := make(map[string]bool)
	for _, id := range ids {
		rec := m.toolDisclosures.get(id)
		if rec == nil {
			continue
		}
		for i := range rec.rows {
			a := rec.rows[i].agent
			if a == nil || agentSettled(a) {
				continue
			}
			key := a.viewID
			if key == "" {
				key = a.label
			}
			childID := termfx.SanitizeProgramStatusID("worker/" + key)
			if childID == "" || seen[childID] {
				continue
			}
			child := termfx.ProgramStatusRecord{
				ID:    childID,
				Title: a.label,
			}
			switch {
			case a.approval:
				child.State = "blocked"
				child.Kind = "permission"
				child.Msg = "Approval needed"
			case a.busy():
				child.State = "working"
				child.Msg = "Running"
			case a.state.Outcome == "failed":
				child.State = "error"
				child.Msg = "Failed"
			default:
				continue
			}
			seen[childID] = true
			children = append(children, child)
		}
	}

	return termfx.ProgramStatusSnapshot{Root: root, Children: children}
}

// notifyMinTurn is the shortest turn whose completion is worth a desktop
// notification; anything quicker, the user never had time to look away.
const notifyMinTurn = 10 * time.Second

// pushNotice queues a desktop-notification body. Caller must hold m.mu.
func (m *replModel) pushNotice(body string) {
	m.notificationMu.Lock()
	defer m.notificationMu.Unlock()
	m.notices = append(m.notices, body)
}

// takeNotices drains queued notifications, returning them only when the
// terminal has explicitly reported itself unfocused — a watching user needs no
// ping. Drained-but-dropped notices are gone for good; going unfocused later
// must not replay stale news. Caller must hold m.mu.
func (m *replModel) takeNotices() []string {
	m.notificationMu.Lock()
	defer m.notificationMu.Unlock()
	out := m.notices
	m.notices = nil
	if !m.focusKnown || m.focused {
		return nil
	}
	return out
}

func (r *managedREPL) refreshStatusSpeed() {
	// Metadata can arrive after the session's first frame. Resolve at paint
	// time so the label follows the current route and cached catalog.
	env := appconfig.SettingContext{Config: r.config, Session: r.state.SettingSession()}
	name, usable, _ := appconfig.PaidSpeed(env, r.sessionSettings())
	r.model.status.modelSpeed = ""
	if usable {
		r.model.status.modelSpeed = name
	}
}
