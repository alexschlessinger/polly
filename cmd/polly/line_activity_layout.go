package main

import (
	"fmt"
	"strings"
	"time"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/style"
	rw "github.com/mattn/go-runewidth"
)

// formatStatusModel formats the bare model name with its paid speed badge
// (matching the TUI status bar: "gpt-5.4" or "gpt-5.4 [Fast]").
func formatStatusModel(model, speed string) string {
	if model == "" {
		return ""
	}
	name := shortModelName(model)
	if speed != "" {
		name += " [" + speed + "]"
	}
	return name
}

// Use two rows only when necessary. Each row is fitted independently to
// preserve activity, outcome, and elapsed time.
func renderLineActivityRows(activity, status []turnDockField, width int) []string {
	// At very small widths the outcome and elapsed time need both rows by
	// themselves. Drop activity/usage first, then indentation, to keep these
	// two facts whole wherever the terminal can hold their individual labels.
	if len(status) > 0 && status[0].elapsed != "" && turnDockFieldsWidth(status[:1]) > width {
		primary := status[0]
		var rows []string
		for _, field := range []turnDockField{lineOutcomeField(primary.outcome, ""), mutedField(primary.elapsed, false)} {
			if field.raw == "" {
				continue
			}
			rowWidth := width
			withoutIndent := rw.StringWidth(field.raw)+2 > width
			if withoutIndent {
				rowWidth += 2
			}
			row, _ := renderTurnActivityRow([]turnDockField{field}, rowWidth)
			if withoutIndent {
				row = strings.TrimPrefix(row, "  ")
			}
			rows = append(rows, row)
		}
		return rows
	}
	all := append(append([]turnDockField(nil), activity...), status...)
	if len(all) == 0 {
		return nil
	}
	if turnDockFieldsWidth(all) <= width {
		row, _ := renderTurnActivityRow(all, width)
		return []string{row}
	}
	var rows []string
	for _, fields := range [][]turnDockField{activity, status} {
		if len(fields) == 0 {
			continue
		}
		row, _ := renderTurnActivityRow(fields, width)
		if strings.TrimSpace(row) != "" {
			rows = append(rows, row)
		}
	}
	return rows
}

// lineOutcomeField is the trailer's outcome. A successful turn needs no mark
// and opens with its elapsed time alone; the other outcomes keep the TUI's
// words, and a failure keeps its ✗.
func lineOutcomeField(outcome turnOutcome, elapsed string) turnDockField {
	field := turnOutcomeField(outcome, elapsed)
	if outcome == turnOutcomeDone {
		field.raw, field.rendered = elapsed, style.Styled(elapsed, "muted", "")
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
	width := (len(fields) - 1) * rw.StringWidth(" · ")
	for _, f := range fields {
		width += rw.StringWidth(f.text)
	}
	return width
}

var liveSpinnerFrames = []string{"⠋", "⠙", "⠹", "⠸", "⠼", "⠴", "⠦", "⠧", "⠇", "⠏"}

func (a *lineActivity) spinnerAt(now time.Time) string {
	elapsed := now.Sub(a.started)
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

// formatLiveTokPerSec pads live throughput to 10 columns (" ~84 tok/s",
// "~102 tok/s", "  98 tok/s") and holds the slot with "   — tok/s" while an
// attached turnAggregate is waiting for its first sample, keeping model and
// elapsed columns stationary from turn start.
func formatLiveTokPerSec(tp turnThroughput, hasAgg bool) string {
	if s := formatTokPerSec(tp); s != "" {
		return fmt.Sprintf("%10s", s)
	}
	if hasAgg {
		return "   — tok/s"
	}
	return ""
}

// formatLiveCost keeps the live line's cost width fixed to cents with a
// reserved slot for the estimate mark ("%1s$%.2f", matching the TUI status
// bar) so settling an estimate or crossing precision thresholds never shifts
// neighboring fields.
func formatLiveCost(cost turnCost) string {
	if !cost.known {
		return ""
	}
	return fmt.Sprintf("%1s$%.2f", estimateMark(cost.estimated), cost.usd)
}

// dimStatusLine paints a settled status line in calm ANSI dim, breaking out to
// alert red only for failure ("✗") or warning ("Warning:") segments.
func dimStatusLine(text string) string {
	parts := strings.Split(text, " · ")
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
	for i, part := range parts {
		if i > 0 {
			openDim()
			out.WriteString(" · ")
		}
		body := strings.TrimLeft(part, " ")
		if strings.Contains(body, "✗") || strings.HasPrefix(body, "Warning:") {
			closeDim()
			out.WriteString(part[:len(part)-len(body)])
			out.WriteString("\x1b[31m")
			out.WriteString(body)
			out.WriteString("\x1b[0m")
			continue
		}
		openDim()
		out.WriteString(part)
	}
	closeDim()
	return out.String()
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
	indentW := rw.StringWidth(indent)

	left = append([]liveStatusField(nil), left...)
	right = append([]liveStatusField(nil), right...)

	// Reserve a fixed left column budget when deciding which optional right
	// fields fit, so varying state lengths ("waiting" vs "running read_file")
	// never cause right-side metrics to drop out and pop back in.
	reservedLeft := liveReservedLeftWidth
	if maxLeft := width - indentW - minGap - 6; maxLeft < reservedLeft {
		reservedLeft = max(0, maxLeft)
	}
	for indentW+reservedLeft+minGap+liveFieldGroupWidth(right) > width {
		pick, bestDrop := -1, 0
		for i := len(right) - 1; i >= 0; i-- {
			if right[i].drop > bestDrop {
				bestDrop, pick = right[i].drop, i
			}
		}
		if pick < 0 {
			break
		}
		right = append(right[:pick], right[pick+1:]...)
	}
	// When only elapsed remains on a very narrow terminal, drop its fixed
	// left-padding so the state label keeps those columns.
	if len(right) == 1 && right[0].drop == 0 {
		right[0].text = strings.TrimLeft(right[0].text, " ")
	}

	// Fit the left group into whatever space remains to the left of right.
	// An active notice/warning on left[1] may reclaim space from optional
	// right fields, whereas left[0] alone never evicts right columns.
	if len(left) > 1 {
		for indentW+liveFieldGroupWidth(left)+minGap+liveFieldGroupWidth(right) > width {
			pick, bestDrop := -1, 0
			for i := len(right) - 1; i >= 0; i-- {
				if right[i].drop > bestDrop {
					bestDrop, pick = right[i].drop, i
				}
			}
			if pick < 0 {
				break
			}
			right = append(right[:pick], right[pick+1:]...)
		}
		if len(right) == 1 && right[0].drop == 0 {
			right[0].text = strings.TrimLeft(right[0].text, " ")
		}
	}
	rightW := liveFieldGroupWidth(right)
	gap := minGap
	availLeft := width - indentW - rightW
	if rightW > 0 {
		availLeft -= gap
	}
	for liveFieldGroupWidth(left) > availLeft {
		pick, bestDrop := -1, 0
		for i := len(left) - 1; i >= 0; i-- {
			if left[i].drop > bestDrop {
				bestDrop, pick = left[i].drop, i
			}
		}
		if pick < 0 {
			break
		}
		left = append(left[:pick], left[pick+1:]...)
	}
	if liveFieldGroupWidth(left) > availLeft && rightW > 0 && gap > 1 {
		gap = 1
		availLeft++
	}
	if liveFieldGroupWidth(left) > availLeft && len(left) > 0 {
		if availLeft >= 3 && len(left) == 1 {
			left[0].text = rw.Truncate(left[0].text, availLeft, "…")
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
	if rw.StringWidth(plain.String()) > width {
		clipped := rw.Truncate(plain.String(), width, "…")
		if !color {
			return clipped
		}
		return alertStatusLine(clipped)
	}
	if !color {
		return plain.String()
	}

	var out strings.Builder
	out.WriteString(indent)
	isAlert := func(f liveStatusField) bool {
		body := strings.TrimLeft(f.text, " ")
		return f.alert || strings.Contains(body, "✗") || strings.HasPrefix(body, "Warning:")
	}
	paintAlert := func(text string) {
		body := strings.TrimLeft(text, " ")
		out.WriteString(text[:len(text)-len(body)])
		out.WriteString("\x1b[31m")
		out.WriteString(body)
		out.WriteString("\x1b[0m")
	}
	for i, f := range left {
		if i == 0 {
			if isAlert(f) {
				paintAlert(f.text)
			} else {
				out.WriteString(f.text)
			}
			continue
		}
		out.WriteString("\x1b[2m")
		out.WriteString(sep)
		if isAlert(f) {
			out.WriteString("\x1b[0m")
			paintAlert(f.text)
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

func (a *lineActivity) liveRow(width int) string {
	now := time.Now()
	left := []liveStatusField{{text: a.spinnerAt(now) + " " + a.busyLabelAt(now), drop: 0, alert: a.retry.waiting}}
	if a.notice != "" {
		notice := strings.TrimSpace(a.notice)
		left = append(left, liveStatusField{
			text:  notice,
			drop:  1,
			alert: strings.Contains(notice, "✗") || strings.HasPrefix(notice, "Warning:"),
		})
	}
	// Place variable-width counts on the left edge of the right-aligned block
	// so adding/incrementing tools or agents expands into the center gap
	// instead of shifting model, elapsed, tok/s, or cost.
	var right []liveStatusField
	for _, cf := range a.countFields() {
		right = append(right, liveStatusField{text: cf.raw, drop: 1})
	}
	if model := formatStatusModel(a.model, a.modelSpeed); model != "" {
		right = append(right, liveStatusField{text: model, drop: 2})
	}
	right = append(right, liveStatusField{text: formatLiveElapsed(now.Sub(a.started)), drop: 0})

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
func (ui *lineTurnUI) activityRowsLocked(settled bool) []string {
	a := ui.activity
	if a == nil || ui.config.Quiet {
		return nil
	}
	width := unboundedStatusWidth
	if a.caps.live {
		width = max(1, ui.statusColumnsLocked()-1)
	}
	if !settled {
		return []string{a.liveRow(width)}
	}

	var activity []turnDockField
	var status []turnDockField
	if model := formatStatusModel(a.model, a.modelSpeed); model != "" {
		activity = append(activity, mutedField(model, true))
	}
	if a.reasoned {
		activity = append(activity, accentField(reasoningDisclosureLabel(false, false, a.thought)))
	}
	activity = append(activity, a.countFields()...)
	status = append(status, lineOutcomeField(a.outcome, formatElapsed(a.elapsed)))

	in, out, estimated, cost, tp := a.effectiveUsage()
	if field, ok := turnTokenField(in, out, estimated); ok {
		status = append(status, field)
	}
	if field, ok := turnTokPerSecField(tp); ok {
		status = append(status, field)
	}
	if field, ok := turnCacheField(a.cache); ok {
		status = append(status, field)
	}
	if field, ok := turnCostField(cost); ok {
		status = append(status, field)
	}
	rows := renderLineActivityRows(activity, status, width)
	for i := range rows {
		plain := plainStatusText(rows[i])
		if a.caps.color {
			rows[i] = dimStatusLine(plain)
		} else {
			rows[i] = plain
		}
	}
	return rows
}
