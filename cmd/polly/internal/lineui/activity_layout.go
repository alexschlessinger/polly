package lineui

import (
	"fmt"
	"strings"
	"time"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/style"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/turnfmt"
	"github.com/alexschlessinger/pollytool/llm"
)

// formatStatusModel formats the bare model name with its paid speed badge
// (matching the TUI status bar: "gpt-5.4" or "gpt-5.4 [Fast]").
func formatStatusModel(model, speed string) string {
	if model == "" {
		return ""
	}
	name := llm.BareModelName(model)
	if speed != "" {
		name += " [" + speed + "]"
	}
	return name
}

// Use two rows only when necessary. Each row is fitted independently to
// preserve activity, outcome, and elapsed time.
func renderLineActivityRows(activity, status []turnfmt.DockField, width int) []string {
	// At very small widths the outcome and elapsed time need both rows by
	// themselves. Drop activity/usage first, then indentation, to keep these
	// two facts whole wherever the terminal can hold their individual labels.
	if len(status) > 0 && status[0].Elapsed != "" && turnfmt.DockFieldsWidth(status[:1]) > width {
		primary := status[0]
		var rows []string
		for _, field := range []turnfmt.DockField{lineOutcomeField(primary.Outcome, ""), mutedField(primary.Elapsed, false)} {
			if field.Raw == "" {
				continue
			}
			rowWidth := width
			withoutIndent := style.StringWidth(field.Raw)+2 > width
			if withoutIndent {
				rowWidth += 2
			}
			row, _ := turnfmt.RenderActivityRow([]turnfmt.DockField{field}, rowWidth)
			if withoutIndent {
				row = strings.TrimPrefix(row, "  ")
			}
			rows = append(rows, row)
		}
		return rows
	}
	all := append(append([]turnfmt.DockField(nil), activity...), status...)
	if len(all) == 0 {
		return nil
	}
	if turnfmt.DockFieldsWidth(all) <= width {
		row, _ := turnfmt.RenderActivityRow(all, width)
		return []string{row}
	}
	var rows []string
	for _, fields := range [][]turnfmt.DockField{activity, status} {
		if len(fields) == 0 {
			continue
		}
		row, _ := turnfmt.RenderActivityRow(fields, width)
		if strings.TrimSpace(row) != "" {
			rows = append(rows, row)
		}
	}
	return rows
}

// lineOutcomeField is the trailer's outcome. A successful turn needs no mark
// and opens with its elapsed time alone; the other outcomes keep the TUI's
// words, and a failure keeps its ✗.
func lineOutcomeField(outcome turnfmt.Outcome, elapsed string) turnfmt.DockField {
	field := turnfmt.OutcomeField(outcome, elapsed)
	if outcome == turnfmt.OutcomeDone {
		field.Raw, field.Rendered = elapsed, style.Styled(elapsed, "muted", "")
	}
	return field
}

type liveStatusField struct {
	text  string
	drop  int // 0 = protected; higher numbers drop first on narrow terminals
	alert bool
}

func liveFieldGroupWidth(fields []liveStatusField) int {
	if len(fields) == 0 {
		return 0
	}
	width := (len(fields) - 1) * style.StringWidth(" · ")
	for _, f := range fields {
		width += style.StringWidth(f.text)
	}
	return width
}

var liveSpinnerFrames = []string{"⠋", "⠙", "⠹", "⠸", "⠼", "⠴", "⠦", "⠧", "⠇", "⠏"}

func (a *LineActivity) spinnerAt(now time.Time) string {
	elapsed := now.Sub(a.Started)
	if elapsed < 0 {
		elapsed = 0
	}
	return liveSpinnerFrames[int(elapsed/(100*time.Millisecond))%len(liveSpinnerFrames)]
}

// formatLiveElapsed pads elapsed time to 5 columns ("   4s", "  12s", "1m05s")
// so digit-count growth never shifts neighboring right-aligned fields.
func formatLiveElapsed(d time.Duration) string {
	return fmt.Sprintf("%5s", liveElapsed(d))
}

const liveTokPerSecWidth = 10

// formatLiveTokPerSec pads live throughput to 10 columns (" ~84 tok/s",
// "~102 tok/s", "  98 tok/s") and holds the slot with "— tok/s" padded through
// the same width rule while an attached turnAggregate is waiting for its first
// sample, keeping model and elapsed columns stationary from turn start.
func formatLiveTokPerSec(tp turnfmt.Throughput, hasAgg bool) string {
	s := turnfmt.FormatTokPerSec(tp)
	if s == "" {
		if !hasAgg {
			return ""
		}
		s = "— tok/s"
	}
	if pad := liveTokPerSecWidth - style.StringWidth(s); pad > 0 {
		return strings.Repeat(" ", pad) + s
	}
	return s
}

// formatLiveCost keeps the live line's cost width fixed to cents with a
// reserved slot for the estimate mark ("%1s$%.2f", matching the TUI status
// bar) so settling an estimate or crossing precision thresholds never shifts
// neighboring fields.
func formatLiveCost(cost turnfmt.Cost) string {
	if !cost.Known {
		return ""
	}
	return fmt.Sprintf("%1s$%.2f", turnfmt.EstimateMark(cost.Estimated), cost.USD)
}

// formatDimStatusLine paints a settled status line in calm ANSI dim, breaking
// out to alert red only for explicitly marked alert segments.
func formatDimStatusLine(line statusLine, color bool) string {
	if !color {
		return formatStatusLine(line, false)
	}
	var out strings.Builder
	dimOpen := false
	openDim := func() {
		if !dimOpen {
			out.WriteString("\x1b[2m")
			dimOpen = true
		}
	}
	closeDim := func() {
		if dimOpen {
			out.WriteString("\x1b[0m")
			dimOpen = false
		}
	}
	if line.indent != "" {
		if len(line.segments) > 0 && line.segments[0].alert {
			out.WriteString(line.indent)
		} else {
			openDim()
			out.WriteString(line.indent)
		}
	}
	for i, seg := range line.segments {
		if i > 0 {
			openDim()
			out.WriteString(" · ")
		}
		if seg.alert {
			closeDim()
			out.WriteString(paintAlertText(seg.text))
			continue
		}
		openDim()
		out.WriteString(seg.text)
	}
	closeDim()
	return out.String()
}

func settledFieldsWidth(fields []turnfmt.DockField, indent string) int {
	if len(fields) == 0 {
		return 0
	}
	width := style.StringWidth(indent) + (len(fields)-1)*style.StringWidth(" · ")
	for _, f := range fields {
		width += style.StringWidth(f.Raw)
	}
	return width
}

func statusLineWidth(line statusLine) int {
	if len(line.segments) == 0 {
		return style.StringWidth(line.indent)
	}
	width := style.StringWidth(line.indent) + (len(line.segments)-1)*style.StringWidth(" · ")
	for _, seg := range line.segments {
		width += style.StringWidth(seg.text)
	}
	return width
}

func clipStatusLine(line statusLine, width int) statusLine {
	if width <= 0 {
		return statusLine{}
	}
	if statusLineWidth(line) <= width {
		return line
	}
	ellipsisW := style.StringWidth("…")
	if width <= ellipsisW {
		return statusLine{segments: []statusSegment{{text: style.Truncate("…", width, "")}}}
	}
	budget := width - ellipsisW
	indentW := style.StringWidth(line.indent)
	if indentW > budget {
		return statusLine{indent: style.Truncate(line.indent, budget, "") + "…"}
	}
	used := indentW
	sepW := style.StringWidth(" · ")
	kept := make([]statusSegment, 0, len(line.segments))
	for i, seg := range line.segments {
		if i > 0 {
			if used+sepW > budget {
				if len(kept) > 0 {
					kept[len(kept)-1].text += "…"
				}
				break
			}
			used += sepW
		}
		segW := style.StringWidth(seg.text)
		if used+segW > budget {
			kept = append(kept, statusSegment{
				text:  style.Truncate(seg.text, budget-used, "") + "…",
				alert: seg.alert,
			})
			break
		}
		kept = append(kept, seg)
		used += segW
	}
	return statusLine{indent: line.indent, segments: kept}
}

func fitSettledStatusLine(fields []turnfmt.DockField, width int, indent string) statusLine {
	if width <= 0 || len(fields) == 0 {
		return statusLine{}
	}
	fields = append([]turnfmt.DockField(nil), fields...)
	for settledFieldsWidth(fields, indent) > width {
		removed := false
		for i := len(fields) - 1; i >= 0; i-- {
			if !fields[i].Optional {
				continue
			}
			fields = append(fields[:i], fields[i+1:]...)
			removed = true
			break
		}
		if !removed {
			break
		}
	}
	hasProtected := false
	for _, field := range fields {
		if field.Protected {
			hasProtected = true
			break
		}
	}
	if hasProtected {
		for settledFieldsWidth(fields, indent) > width && len(fields) > 1 {
			pick := -1
			for i, f := range fields {
				if !f.Protected {
					pick = i
					break
				}
			}
			if pick < 0 {
				break
			}
			excess := settledFieldsWidth(fields, indent) - width
			f := fields[pick]
			available := style.StringWidth(f.Raw) - excess
			if available >= 3 {
				f.Raw = style.Truncate(f.Raw, available, "…")
				fields[pick] = f
			} else {
				fields = append(fields[:pick], fields[pick+1:]...)
			}
		}
	}
	var segments []statusSegment
	for _, f := range fields {
		if f.Outcome == turnfmt.OutcomeFailed {
			segments = append(segments, statusSegment{text: "✗ failed", alert: true})
			if f.Elapsed != "" {
				segments = append(segments, statusSegment{text: f.Elapsed})
			}
			continue
		}
		if f.Raw != "" {
			segments = append(segments, statusSegment{text: f.Raw})
		}
	}
	return clipStatusLine(statusLine{indent: indent, segments: segments}, width)
}

func renderSettledStatusLines(activity, status []turnfmt.DockField, width int) []statusLine {
	if len(status) > 0 && status[0].Elapsed != "" && turnfmt.DockFieldsWidth(status[:1]) > width {
		primary := status[0]
		var rows []statusLine
		for _, field := range []turnfmt.DockField{lineOutcomeField(primary.Outcome, ""), mutedField(primary.Elapsed, false)} {
			if field.Raw == "" {
				continue
			}
			indent := "  "
			if style.StringWidth(field.Raw)+style.StringWidth(indent) > width {
				indent = ""
			}
			rows = append(rows, fitSettledStatusLine([]turnfmt.DockField{field}, width, indent))
		}
		return rows
	}
	all := append(append([]turnfmt.DockField(nil), activity...), status...)
	if len(all) == 0 {
		return nil
	}
	if turnfmt.DockFieldsWidth(all) <= width {
		return []statusLine{fitSettledStatusLine(all, width, "  ")}
	}
	var rows []statusLine
	for _, fields := range [][]turnfmt.DockField{activity, status} {
		if len(fields) == 0 {
			continue
		}
		row := fitSettledStatusLine(fields, width, "  ")
		if len(row.segments) > 0 {
			rows = append(rows, row)
		}
	}
	return rows
}

// formatLiveStatusRow lays out the single live status line as a split row
// (matching the TUI status bar): spinner + busy state on the left in normal
// foreground (alert red on retry wait/warnings/failures) and fixed-width
// metadata right-aligned to width in ANSI dim. Right-side dropping uses a
// constant reserved left width so changing the first field's length never
// evicts or shifts right-side columns.
func formatLiveStatusRow(left, right []liveStatusField, width int, color bool) string {
	if width <= 0 || (len(left) == 0 && len(right) == 0) {
		return ""
	}
	const indent = "  "
	const sep = " · "
	const minGap = 2
	const liveReservedLeftWidth = 22
	indentW := style.StringWidth(indent)

	left = append([]liveStatusField(nil), left...)
	right = append([]liveStatusField(nil), right...)

	// Reserve a fixed left column budget when deciding which optional right
	// fields fit, so varying state lengths ("waiting" vs "running read_file")
	// never cause right-side metrics to drop out and pop back in.
	reservedLeft := liveReservedLeftWidth
	if maxLeft := width - indentW - minGap - 6; maxLeft < reservedLeft {
		reservedLeft = max(0, maxLeft)
	}
	right = dropLiveFieldsToFit(right, width-indentW-reservedLeft-minGap)
	// When only elapsed remains on a very narrow terminal, drop its fixed
	// left-padding so the state label keeps those columns.
	trimSoloProtectedField(right)

	// Fit the left group into whatever space remains to the left of right.
	// An active notice/warning on left[1] may reclaim space from optional
	// right fields, whereas left[0] alone never evicts right columns.
	if len(left) > 1 {
		right = dropLiveFieldsToFit(right, width-indentW-liveFieldGroupWidth(left)-minGap)
		trimSoloProtectedField(right)
	}
	rightW := liveFieldGroupWidth(right)
	gap := minGap
	availLeft := width - indentW - rightW
	if rightW > 0 {
		availLeft -= gap
	}
	left = dropLiveFieldsToFit(left, availLeft)
	if liveFieldGroupWidth(left) > availLeft && rightW > 0 && gap > 1 {
		gap = 1
		availLeft++
	}
	if liveFieldGroupWidth(left) > availLeft && len(left) > 0 {
		if availLeft >= 3 && len(left) == 1 {
			left[0].text = style.Truncate(left[0].text, availLeft, "…")
		} else if len(right) > 0 {
			left = nil
		}
	}

	lw, rw_ := liveFieldGroupWidth(left), liveFieldGroupWidth(right)
	pad := 0
	if lw > 0 && rw_ > 0 {
		pad = max(gap, width-indentW-lw-rw_)
	} else if lw == 0 && rw_ > 0 {
		pad = max(0, width-indentW-rw_)
	}

	// Build plain text first to guard against extreme widths (<5 cols).
	var plain strings.Builder
	plain.WriteString(indent)
	for i, f := range left {
		if i > 0 {
			plain.WriteString(sep)
		}
		plain.WriteString(f.text)
	}
	if pad > 0 {
		plain.WriteString(strings.Repeat(" ", pad))
	}
	for i, f := range right {
		if i > 0 {
			plain.WriteString(sep)
		}
		plain.WriteString(f.text)
	}
	if style.StringWidth(plain.String()) > width {
		clipped := style.Truncate(plain.String(), width, "…")
		if !color {
			return clipped
		}
		if len(left) > 0 && left[0].alert {
			return paintAlertText(clipped)
		}
		if len(left) == 0 && len(right) > 0 {
			return "\x1b[2m" + clipped + "\x1b[0m"
		}
		return clipped
	}
	if !color {
		return plain.String()
	}

	var out strings.Builder
	out.WriteString(indent)
	for i, f := range left {
		if i == 0 {
			if f.alert {
				out.WriteString(paintAlertText(f.text))
			} else {
				out.WriteString(f.text)
			}
			continue
		}
		out.WriteString("\x1b[2m")
		out.WriteString(sep)
		if f.alert {
			out.WriteString("\x1b[0m")
			out.WriteString(paintAlertText(f.text))
		} else {
			out.WriteString(f.text)
			out.WriteString("\x1b[0m")
		}
	}
	if pad > 0 {
		out.WriteString(strings.Repeat(" ", pad))
	}
	if len(right) > 0 {
		out.WriteString("\x1b[2m")
		for i, f := range right {
			if i > 0 {
				out.WriteString(sep)
			}
			out.WriteString(f.text)
		}
		out.WriteString("\x1b[0m")
	}
	return out.String()
}

func (a *LineActivity) liveRow(width int) string {
	now := time.Now()
	left := []liveStatusField{{text: a.spinnerAt(now) + " " + a.busyLabelAt(now), drop: 0, alert: a.retry.Waiting}}
	if a.notice != "" {
		notice := strings.TrimSpace(a.notice)
		left = append(left, liveStatusField{
			text:  notice,
			drop:  1,
			alert: a.noticeAlert,
		})
	}
	// Place variable-width counts on the left edge of the right-aligned block
	// so adding/incrementing tools or agents expands into the center gap
	// instead of shifting model, elapsed, tok/s, or cost.
	var right []liveStatusField
	for _, cf := range a.countFields() {
		right = append(right, liveStatusField{text: cf.Raw, drop: 1})
	}
	if model := formatStatusModel(a.model, a.modelSpeed); model != "" {
		right = append(right, liveStatusField{text: model, drop: 2})
	}
	right = append(right, liveStatusField{text: formatLiveElapsed(now.Sub(a.Started)), drop: 0})

	_, _, _, cost, _ := a.effectiveUsage()
	if tps := formatLiveTokPerSec(a.liveThroughput(now), a.agg != nil); tps != "" {
		right = append(right, liveStatusField{text: tps, drop: 3})
	}
	if costText := formatLiveCost(cost); costText != "" {
		right = append(right, liveStatusField{text: costText, drop: 4})
	}
	return formatLiveStatusRow(left, right, width, a.caps.color)
}

// activityRowsLocked renders the single live status line or the settled
// trailer. The live row is always one calm line (dropping optional fields
// rather than wrapping); the settled trailer prints once at turn end and may
// take two rows to keep every fact.
func (ui *LineTurnUI) activityRowsLocked(settled bool) []string {
	a := ui.Activity
	if a == nil || ui.Config.Quiet {
		return nil
	}
	width := unboundedStatusWidth
	if a.caps.live {
		width = max(1, ui.statusColumnsLocked()-1)
	}
	if !settled {
		return []string{a.liveRow(width)}
	}

	var activity []turnfmt.DockField
	var status []turnfmt.DockField
	if model := formatStatusModel(a.model, a.modelSpeed); model != "" {
		activity = append(activity, mutedField(model, true))
	}
	if a.Reasoned {
		activity = append(activity, accentField(turnfmt.ReasoningDisclosureLabel(false, false, a.Thought)))
	}
	activity = append(activity, a.countFields()...)
	status = append(status, lineOutcomeField(a.Outcome, turnfmt.FormatElapsed(a.Elapsed)))

	in, out, estimated, cost, tp := a.effectiveUsage()
	if field, ok := turnfmt.TokenField(in, out, estimated); ok {
		status = append(status, field)
	}
	if field, ok := turnfmt.TokPerSecField(tp); ok {
		status = append(status, field)
	}
	if field, ok := turnfmt.CacheField(a.cache); ok {
		status = append(status, field)
	}
	if field, ok := turnfmt.CostField(cost); ok {
		status = append(status, field)
	}
	lines := renderSettledStatusLines(activity, status, width)
	rows := make([]string, len(lines))
	for i, line := range lines {
		rows[i] = formatDimStatusLine(line, a.caps.color)
	}
	return rows
}

func dropLiveFieldsToFit(fields []liveStatusField, maxWidth int) []liveStatusField {
	for liveFieldGroupWidth(fields) > maxWidth {
		pick, bestDrop := -1, 0
		for i := len(fields) - 1; i >= 0; i-- {
			if fields[i].drop > bestDrop {
				bestDrop, pick = fields[i].drop, i
			}
		}
		if pick < 0 {
			break
		}
		fields = append(fields[:pick], fields[pick+1:]...)
	}
	return fields
}

func trimSoloProtectedField(fields []liveStatusField) {
	if len(fields) == 1 && fields[0].drop == 0 {
		fields[0].text = strings.TrimLeft(fields[0].text, " ")
	}
}
