package tui

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/turnui"
	"path/filepath"
	"strings"
	"time"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/style"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/turnfmt"
	"github.com/alexschlessinger/pollytool/messages"
	"github.com/alexschlessinger/pollytool/sessions"
	"github.com/alexschlessinger/pollytool/swarm"
	rw "github.com/mattn/go-runewidth"
)

// Tool disclosures: the collapsible activity rows for tool calls.

// activeTool is one still-executing tool call, pinned to its disclosure row.
type activeTool struct {
	id      string
	row     int
	label   string
	started time.Time
}

// currentToolDisclosure returns the disclosure currently receiving rows, or —
// once a batch has settled mid-turn — the turn's most recent disclosure, so
// callers inspecting the just-completed batch still find it. Caller must hold
// m.mu.
func (m *replModel) currentToolDisclosure() *toolDisclosureRecord {
	if m.turnToolDisclosureID != 0 {
		return m.toolDisclosures.get(m.turnToolDisclosureID)
	}
	if n := len(m.turnToolDisclosureIDs); n > 0 {
		return m.toolDisclosures.get(m.turnToolDisclosureIDs[n-1])
	}
	return nil
}

func (m *replModel) ensureToolDisclosure() *toolDisclosureRecord {
	// Only the live pointer receives new rows: once a batch settles, the next
	// batch opens a fresh disclosure at its own transcript position.
	if record := m.toolDisclosures.get(m.turnToolDisclosureID); record != nil {
		return record
	}
	m.appendLine("")
	record := m.toolDisclosures.add(&toolDisclosureRecord{}, len(m.transcript)-1)
	m.turnToolDisclosureID = record.id
	m.turnToolDisclosureIDs = append(m.turnToolDisclosureIDs, record.id)
	return record
}

func (m *replModel) appendToolStartRow(id, label string) *toolDisclosureRecord {
	label = style.StripImageMarkers(label)
	record := m.ensureToolDisclosure()
	row := len(record.rows)
	record.rows = append(record.rows, toolDisclosureRow{
		callID: id,
		label:  label,
		step:   m.turnStep, stepAt: m.turnStepAt, stepKnown: m.turnStepKnown,
	})
	record.rows[row].setLine(runningInlineTool(0))
	if len(m.activeTools) == 0 {
		// A fresh batch restarts the pulse clock; drop the drained batch's
		// phase so a bucket collision cannot skip the first repaint.
		m.activeToolsPhase = -1
	}
	m.activeTools = append(m.activeTools, activeTool{
		id:      id,
		row:     row,
		label:   label,
		started: time.Now(),
	})
	return record
}

// appendSettledToolRow adds a settled row for call to the live disclosure:
// the fallback for a result with no running row to freeze over, because the
// display was cleared while the tool ran or it produced only media.
func (m *replModel) appendSettledToolRow(call messages.ChatMessageToolCall) (*toolDisclosureRecord, *toolDisclosureRow) {
	record := m.ensureToolDisclosure()
	record.rows = append(record.rows, toolDisclosureRow{
		callID:  call.ID,
		label:   style.StripImageMarkers(turnui.ToolLabel(call)),
		settled: true,
		step:    m.turnStep, stepAt: m.turnStepAt, stepKnown: m.turnStepKnown,
	})
	row := &record.rows[len(record.rows)-1]
	row.setCall(call)
	row.resolveArtifactOrigin(m.artifactOrigins)
	row.sectionKey = m.displayCatalog.ensureTool(call).key
	return record, row
}

func (m *replModel) appendToolCallStart(call messages.ChatMessageToolCall) *toolDisclosureRecord {
	record := m.appendToolStartRow(call.ID, turnui.ToolLabel(call))
	row := &record.rows[len(record.rows)-1]
	row.sectionKey = m.displayCatalog.startTool(call)
	row.setCall(call)
	row.resolveArtifactOrigin(m.artifactOrigins)
	if row.isAgent() {
		// Agent-only batches leave the canonical Tools text unchanged. Their
		// count and expanded rows still need a fresh layout before launch ends.
		m.refreshAgentRecord(record)
	}
	return record
}

func toolDisclosureHeader(total int) string {
	return activityRowHeader("▾", turnfmt.ToolLabel(total))
}

// toolRecordText is a tool record's transcript entry. It lists every
// ordinary row: which of them a view shows is its chunks' folds, decided at
// layout. clocks says whether a call in flight is written with its running
// clock. Behind a fold it is not, so a tick there leaves the entry, and the
// layout built on it, as they were.
func toolRecordText(record *toolDisclosureRecord, width int, clocks bool) string {
	if record == nil {
		return ""
	}
	rows := ordinaryToolRows(record.rows)
	header := toolDisclosureHeader(len(rows))
	if len(rows) == 0 {
		header = ""
	}
	var b strings.Builder
	b.WriteString(header)
	for _, row := range rows {
		if row.line == "" {
			continue
		}
		b.WriteByte('\n')
		if !clocks && !row.settled {
			b.WriteString(row.label)
			continue
		}
		b.WriteString(row.inlineLine(width))
		if row.outputExpanded && row.changeText != "" {
			b.WriteByte('\n')
			if width > 0 {
				b.WriteString(row.changeDetail(width - 2))
			} else {
				b.WriteString(row.changeText)
			}
		}
	}
	return b.String()
}

func (m *replModel) refreshToolDisclosure(record *toolDisclosureRecord) {
	m.refreshToolDisclosureWithAnchor(record, true)
}

func (m *replModel) refreshToolDisclosureWithAnchor(record *toolDisclosureRecord, reanchor bool) {
	if record == nil || record.transcriptIndex < 0 || record.transcriptIndex >= len(m.transcript) {
		return
	}
	// The snapshot is current whether or not its rows are on screen, so a
	// chunk that opens later lists them as they stand.
	record.displayRows = ordinaryToolRows(record.rows)
	index := record.transcriptIndex
	text := toolRecordText(record, 0, m.showsRows(record))
	if m.transcript[index].text == text {
		return
	}
	// Tool activity renders inline, so text updates re-anchor a held viewport.
	apply := func(bool) {
		m.transcript[index].text = text
		m.transcript[index].images = nil
		m.setTranscriptImageTracked(index, false)
		m.visual.invalidateRecords(nil, []int64{record.id})
	}
	if !reanchor {
		apply(false)
		return
	}
	m.mutateAnchored(m.disclosureLayoutWidth(0), matchToolGroup([]int64{record.id}), apply)
}

// completeToolDisclosure settles the live tool disclosure where it stands;
// the next batch opens a fresh disclosure at its own transcript position.
// Caller must hold m.mu.
func (m *replModel) completeToolDisclosure() {
	if record := m.toolDisclosures.get(m.turnToolDisclosureID); record != nil {
		record.complete = true
		m.refreshToolDisclosure(record)
	}
	m.turnToolDisclosureID = 0
}

func (m *replModel) resetToolDisclosure() {
	m.turnToolDisclosureID = 0
}

func (m *replModel) clearToolDisclosures() {
	m.toolDisclosures.reset()
	m.imageToolDisclosureIDs = nil
	m.turnToolDisclosureID = 0
	m.turnToolDisclosureIDs = nil
	m.disclosurePlacements[turnfmt.ActivityTools] = nil
	m.toolOutputLinks = nil
	m.inlineKeyboardAction = ""
	m.disclosurePlacements[turnfmt.ActivityImages] = nil
}

// arrowPulse breathes the running-tool arrow between two brightnesses of one
// themed hue: it alternates the modifier (bold ↔ dim) on a fixed color so the
// arrow gently pulses while a tool executes — and follows the terminal theme.
var arrowPulse = []string{"bold", "dim"}

// arrowPulsePeriod is how long each pulse shade holds; len(arrowPulse) steps
// make one full breath (~1s), slow enough to read as a pulse, not a strobe.
const arrowPulsePeriod = 500 * time.Millisecond

// runningToolLine renders a still-executing tool entry: a breathing arrow whose
// modifier is chosen from elapsed time, the label, and a live elapsed timer.
func runningToolLine(label string, elapsed time.Duration) string {
	label = style.StripImageMarkers(label)
	mod := arrowPulse[int(elapsed/arrowPulsePeriod)%len(arrowPulse)]
	return "  " + style.Styled("→", "run", mod) + " " +
		styledToolText(label) + " " +
		style.Styled("· "+turnfmt.FormatElapsed(elapsed), "muted", "")
}

// refreshActiveTools updates each running disclosure row with the current
// breathing-arrow frame and live elapsed time. The arrow pulses every
// arrowPulsePeriod and the timer rolls each second, so the disclosure is
// refreshed whenever either boundary has crossed since the last paint —
// comparing row text alone would freeze the timer for the ~1s stretches
// where formatElapsed's output is unchanged. The header is always visible,
// so this repaints whether or not the detail rows are expanded.
func (m *replModel) refreshActiveTools() {
	if len(m.activeTools) == 0 {
		return
	}
	record := m.currentToolDisclosure()
	if record == nil {
		return
	}
	// The fastest-changing element is the 500ms arrow pulse; repaint once per
	// pulse phase. Elapsed-time changes are subsumed by that finer cadence.
	phase := int(time.Since(m.activeTools[0].started) / arrowPulsePeriod)
	if phase == m.activeToolsPhase {
		return
	}
	m.activeToolsPhase = phase
	for i := range m.activeTools {
		at := &m.activeTools[i]
		if at.row < 0 || at.row >= len(record.rows) {
			continue
		}
		record.rows[at.row].setLine(runningInlineTool(time.Since(at.started)))
	}
	m.refreshToolDisclosure(record)
}

// takeActiveTool stops tracking a finished tool and returns its disclosure row.
// It matches by call ID, falling back to the oldest still-running row when an
// ID is absent. Caller must hold m.mu.
func (m *replModel) takeActiveTool(id string) (int, bool) {
	if len(m.activeTools) == 0 {
		return -1, false
	}
	pick := 0
	for i, at := range m.activeTools {
		if at.id == id {
			pick = i
			break
		}
	}
	row := m.activeTools[pick].row
	m.activeTools = append(m.activeTools[:pick], m.activeTools[pick+1:]...)
	return row, true
}

func (m *replModel) settleActiveTools(reason string) {
	for i := range m.displayCatalog.tools {
		t := &m.displayCatalog.tools[i]
		if !t.complete {
			t.complete = true
			t.pres = turnui.ToolPresentation{Outcome: turnui.ToolOutcome(reason)}
			t.version++
			m.displayCatalog.version++
		}
	}
	if len(m.activeTools) == 0 {
		return
	}
	record := m.currentToolDisclosure()
	if record == nil {
		return
	}
	for _, at := range m.activeTools {
		if at.row < 0 || at.row >= len(record.rows) {
			continue
		}
		row := &record.rows[at.row]
		if row.agent != nil && !row.agent.attached {
			row.agent.setLocal(reason, false)
		}
		row.setPresentation(turnui.ToolPresentation{Outcome: turnui.ToolOutcome(reason)})
		row.settled = true
	}
	m.refreshToolDisclosure(record)
	m.refreshAgentRecord(record)
}

// toolOKLine / toolDeniedLine / toolErrorLine build the final transcript entry
// for a completed tool call; line mode and hydration freeze them over the
// running line in place.

// styledToolText protects arbitrary labels from gotui's inline-style parser.
// A command may contain an unmatched bracket (for example, grep "["), which
// would otherwise keep the parser nested and expose this row's style markup as
// literal text. Tool rows always flow through parseStyledCells, which restores
// these temporary bracket runes after assigning the intended style.
func styledToolText(text string) string {
	return style.Styled(style.StripImageMarkers(text), "muted", "")
}

func toolOKLine(label, duration, meta string) string {
	return "  " + style.Styled("✓", "ok", "bold") + " " + styledToolText(turnui.ToolLineBody(label, meta, duration))
}

func toolDeniedLine(label string) string {
	return "  " + style.Styled("✗", "err", "bold") + " " + styledToolText(turnui.ToolLineBody(label, "denied", ""))
}

// toolErrorLine renders a failed tool call as a red ✗ plus the muted metadata
// (command · exit code · timing) — the same shape as a success line. The
// tool's own output/error text is deliberately not shown; the model still
// receives the full output, this is display only.
func toolErrorLine(label, duration, meta string) string {
	return "  " + style.Styled("✗", "err", "bold") + " " + styledToolText(turnui.ToolLineBody(label, meta, duration))
}

// pendingToolLine is the row for a tool call whose outcome is not (yet) known.
func pendingToolLine(label string) string {
	return "  " + style.Styled("·", "muted", "bold") + " " + styledToolText(label)
}

func (m *replModel) appendCompletedToolDisclosure(rows []toolDisclosureRow) *toolDisclosureRecord {
	if len(rows) == 0 {
		return nil
	}
	record := &toolDisclosureRecord{
		rows:     append([]toolDisclosureRow(nil), rows...),
		complete: true,
	}
	for i := range record.rows {
		record.rows[i].label = style.StripImageMarkers(record.rows[i].label)
		record.rows[i].line = style.StripImageMarkers(record.rows[i].line)
		if record.rows[i].line == "" {
			record.rows[i].line = pendingToolLine(record.rows[i].label)
		}
	}
	m.appendLine("")
	m.toolDisclosures.add(record, len(m.transcript)-1)
	for i := range record.rows {
		if len(record.rows[i].inspectionImages) > 0 {
			m.trackToolDisclosureImages(record.id)
			break
		}
	}
	m.refreshToolDisclosure(record)
	return record
}

func (m *replModel) toolDisclosureRowForCall(callID string) (*toolDisclosureRecord, *toolDisclosureRow) {
	for i := len(m.turnToolDisclosureIDs) - 1; i >= 0; i-- {
		record := m.toolDisclosures.get(m.turnToolDisclosureIDs[i])
		if record == nil {
			continue
		}
		for rowIndex := len(record.rows) - 1; rowIndex >= 0; rowIndex-- {
			if record.rows[rowIndex].isProjectedAgent() {
				continue
			}
			if callID != "" && record.rows[rowIndex].callID != callID {
				continue
			}
			return record, &record.rows[rowIndex]
		}
	}
	return nil, nil
}

type inlineFileSummary struct{ path, detail string }

func compactToolName(name string) string {
	switch name {
	case "read_file":
		return "read"
	case "write_file":
		return "write"
	case "edit_file":
		return "edit"
	case "list_dir":
		return "list"
	case "read_artifact":
		return "read artifact"
	case "restore_artifact":
		return "restore"
	case "read_transcript":
		return "read transcript"
	case "list_artifacts":
		return "list artifacts"
	}
	return name
}

func fileSummaryOf(call messages.ChatMessageToolCall) *inlineFileSummary {
	switch call.Name {
	case "read_file", "write_file", "edit_file", "list_dir", "restore_artifact", "read", "write", "edit":
	default:
		return nil
	}
	var args struct {
		Path     string `json:"path"`
		FilePath string `json:"file_path"`
		Query    string `json:"query"`
		Offset   int    `json:"offset"`
		Limit    int    `json:"limit"`
	}
	if json.Unmarshal([]byte(call.Arguments), &args) != nil {
		return nil
	}
	path := args.Path
	if path == "" {
		path = args.FilePath
	}
	if path == "" {
		return nil
	}
	f := &inlineFileSummary{path: path}
	if call.Name == "read_file" || call.Name == "read" {
		if args.Query != "" {
			f.detail = fmt.Sprintf(" (query %q)", rw.Truncate(turnfmt.BashSummaryLine(args.Query), 30, "…"))
		} else if args.Offset > 0 {
			f.detail = fmt.Sprintf(":%d", args.Offset)
			if args.Limit > 0 {
				f.detail += fmt.Sprintf("–%d", args.Offset+args.Limit-1)
			} else {
				f.detail += "…"
			}
		}
	}
	return f
}

func relativeToolPath(path, root string) string {
	if filepath.IsAbs(path) && filepath.IsAbs(root) {
		if relative, err := filepath.Rel(root, path); err == nil && relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
			path = relative
		}
	}
	return turnfmt.BashSummaryLine(filepath.ToSlash(path))
}

func fitToolPath(path string, width int) string {
	if width <= 0 {
		return ""
	}
	if rw.StringWidth(path) <= width {
		return path
	}
	end := strings.LastIndexByte(strings.TrimRight(path, "/"), '/')
	if end >= 0 {
		leaf := path[end+1:]
		first := strings.IndexByte(path, '/')
		for _, candidate := range []string{path[:first+1] + "…/" + leaf, "…/" + leaf, "…" + leaf} {
			if rw.StringWidth(candidate) <= width {
				return candidate
			}
		}
		return rw.Truncate("…/"+leaf, width, "…")
	}
	return rw.Truncate(path, width, "…")
}

// resolveToolBaseDir is a read-only display lookup. Never infer the owner's
// workspace by stripping a familiar-looking worktree prefix from a tool path.
func resolveToolBaseDir(ctx context.Context, reader sessions.ViewStore, info *sessions.SessionView, m *replModel) {
	if info == nil || info.Metadata == nil || info.Metadata.SwarmID == "" || info.Metadata.ExecutionContext == "" {
		return
	}
	store, ok := reader.(sessions.CoordinationViewStore)
	if !ok {
		return
	}
	state, err := swarm.ReadStateView(ctx, store, info.Metadata.SwarmID)
	if err != nil {
		return
	}
	member := state.Members[info.ID]
	execution := state.Contexts[info.Metadata.ExecutionContext]
	if member != nil && member.Context == info.Metadata.ExecutionContext && execution != nil && execution.Owner == info.ID {
		m.toolBaseDir = execution.Root
		m.visual.invalidate()
	}
}
