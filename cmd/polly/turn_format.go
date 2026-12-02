package main

import (
	"fmt"
	"strings"
	"time"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/style"
	rw "github.com/mattn/go-runewidth"
)

// turnState describes what the agent is currently doing for the terminal title,
// quiet-mode fallback, scrolled-up activity ticker, and one-shot status line.
type turnState int

const (
	turnStateIdle turnState = iota
	turnStateWaiting
	turnStateThinking
	turnStateStreaming
	turnStateWriting
	turnStateTool
)

// turnOutcome is the last settled result shown in the fixed turn dock,
// terminal title, and one-shot summary. Completing a turn must not append
// chrome that shifts the answer vertically.
type turnOutcome int

const (
	turnOutcomeNone turnOutcome = iota
	turnOutcomeDone
	turnOutcomeFailed
	turnOutcomeCanceled
	// turnOutcomeIncomplete marks a turn cut short by a token or iteration cap.
	turnOutcomeIncomplete
	// turnOutcomePaused preserves an explicit recoverable retry-budget stop.
	turnOutcomePaused
)

// activityKind names one kind of turn activity an inline row can disclose.
type activityKind int

const (
	activityNone activityKind = iota
	activityThought
	activityTools
	activityAgents
	activityImages
	// activityAll is the whole activity line: one control that opens or
	// folds every disclosure the line carries.
	activityAll
	activityKindCount
)

type turnDockPlacement struct {
	// chunk is the 1-based chunk of the line a header or label belongs to;
	// zero for a field that is not part of an activity line.
	chunk int
	kind  activityKind
	X, Y  int
	Cols  int
}

type turnDockField struct {
	raw       string
	rendered  string
	kind      activityKind
	optional  bool
	protected bool
	elapsed   string
	outcome   turnOutcome
}

func humanizeTokens(n int) string {
	switch {
	case n < 1000:
		return fmt.Sprintf("%d", n)
	case n < 100_000:
		whole := n / 1000
		frac := (n % 1000) / 100
		return fmt.Sprintf("%d.%dk", whole, frac)
	case n < 1_000_000:
		return fmt.Sprintf("%dk", n/1000)
	default:
		whole := n / 1_000_000
		frac := (n % 1_000_000) / 100_000
		return fmt.Sprintf("%d.%dM", whole, frac)
	}
}

func formatElapsed(d time.Duration) string {
	if d < time.Minute {
		return fmt.Sprintf("%.1fs", d.Seconds())
	}
	m := int(d / time.Minute)
	s := int((d % time.Minute) / time.Second)
	return fmt.Sprintf("%dm%02ds", m, s)
}

// coarseElapsed formats a duration at whole-second granularity for surfaces
// that shouldn't churn ten times a second (window title, notifications).
func coarseElapsed(d time.Duration) string {
	if d < time.Minute {
		return fmt.Sprintf("%ds", int(d.Seconds()))
	}
	return formatElapsed(d)
}

func activityElapsed(d time.Duration) string {
	d = max(0, d).Truncate(time.Second)
	if d < time.Minute {
		return fmt.Sprintf("%ds", int(d/time.Second))
	}
	if d >= time.Hour {
		return fmt.Sprintf("%dh%02dm%02ds", int(d/time.Hour), int(d/time.Minute)%60, int(d/time.Second)%60)
	}
	return formatElapsed(d)
}

// turnBusyLabel names what a live turn is doing, shared by the TUI's window
// title and scrolled-away ticker and by the one-shot status line.
func turnBusyLabel(state turnState, toolName string, canceling bool) string {
	if canceling {
		return "canceling"
	}
	switch state {
	case turnStateThinking:
		return "thinking"
	case turnStateStreaming:
		return "streaming"
	case turnStateWriting:
		return "writing"
	case turnStateTool:
		if toolName != "" {
			return "running " + toolName
		}
		return "running tool"
	default:
		return "waiting"
	}
}

func turnToolLabel(total int) string {
	if total == 1 {
		return "1 tool"
	}
	return fmt.Sprintf("%d tools", total)
}

func turnImageLabel(total int) string {
	if total == 1 {
		return "1 image viewed"
	}
	return fmt.Sprintf("%d images viewed", total)
}

func turnAgentLabel(n int) string {
	if n == 1 {
		return "1 agent"
	}
	return fmt.Sprintf("%d agents", n)
}

// turnAgentSummaryLabel composes the agent field's label from its counts,
// shared by the TUI launch row and the one-shot summary. Running agents lead
// while any child runs; afterwards one total with its failed and canceled
// tails.
func turnAgentSummaryLabel(total, running, failed, canceled, paused int, deferred ...int) string {
	label := turnAgentLabel(total)
	if running > 0 {
		label = turnAgentLabel(running) + " running"
		if completed := total - running - failed - canceled - paused; completed > 0 {
			label += fmt.Sprintf(", %d completed", completed)
		}
	}
	if failed > 0 {
		label += fmt.Sprintf(", %d failed", failed)
	}
	if canceled > 0 {
		label += fmt.Sprintf(", %d canceled", canceled)
	}
	if paused > 0 {
		label += fmt.Sprintf(", %d paused", paused)
	}
	if len(deferred) > 0 && deferred[0] > 0 {
		label += fmt.Sprintf(", %d deferred", deferred[0])
	}
	return label
}

func reasoningDisclosureLabel(active, unsaved bool, elapsed time.Duration) string {
	// A paused segment (tool phase mid-run) reads "Thought" like a settled
	// one; the header styling, not the label, distinguishes live from done.
	// The label itself never flips to "thinking…": the elapsed timer keeps
	// ticking up in place, which already signals live activity.
	label := "thought"
	if elapsed > 0 {
		label += " " + formatElapsed(elapsed)
	}
	if unsaved {
		label += " · not saved"
	}
	return label
}

// turnOutcomeField is the settled outcome glyph with the turn's elapsed time,
// shared by the TUI trailer and the one-shot summary.
func turnOutcomeField(outcome turnOutcome, elapsed string) turnDockField {
	raw, rendered := elapsed, style.Styled(elapsed, "muted", "")
	tail := ""
	if elapsed != "" {
		tail = " · " + elapsed
	}
	switch outcome {
	case turnOutcomeDone:
		raw = strings.TrimSpace("✓ " + elapsed)
		rendered = style.Styled("✓", "ok", "bold")
		if elapsed != "" {
			rendered += " " + style.Styled(elapsed, "muted", "")
		}
	case turnOutcomeFailed:
		raw = "✗ failed" + tail
		rendered = style.Styled("✗ failed", "err", "bold") + style.Styled(tail, "muted", "")
	case turnOutcomeCanceled:
		raw = "canceled" + tail
		rendered = style.Styled("canceled", "muted", "bold") + style.Styled(tail, "muted", "")
	case turnOutcomePaused:
		raw = retryPausedLabel + tail
		rendered = style.Styled(retryPausedLabel, "active", "bold") + style.Styled(tail, "muted", "")
	case turnOutcomeIncomplete:
		raw = "incomplete" + tail
		rendered = style.Styled("incomplete", "active", "bold") + style.Styled(tail, "muted", "")
	}
	return turnDockField{raw: raw, rendered: rendered, protected: true, elapsed: elapsed, outcome: outcome}
}

// turnTokenField is the optional token-count tail of a status row. A "~"
// marks counts that include an estimate.
func turnTokenField(in, out int, estimated bool) (turnDockField, bool) {
	if in <= 0 && out <= 0 {
		return turnDockField{}, false
	}
	raw := fmt.Sprintf("%s%s in / %s out", estimateMark(estimated), humanizeTokens(in), humanizeTokens(out))
	return turnDockField{raw: raw, rendered: style.Styled(raw, "muted", ""), optional: true}, true
}

// turnCostField is the optional cost at the end of a status row, the first
// field a narrow row drops. A "~" marks a cost estimated from advertised
// rates rather than billed by the provider.
func turnCostField(cost turnCost) (turnDockField, bool) {
	if !cost.known {
		return turnDockField{}, false
	}
	raw := estimateMark(cost.estimated) + formatCostUSD(cost.usd)
	return turnDockField{raw: raw, rendered: style.Styled(raw, "muted", ""), optional: true}, true
}

// turnTokPerSecField is the optional aggregate generation throughput field.
func turnTokPerSecField(tp turnThroughput) (turnDockField, bool) {
	raw := formatTokPerSec(tp)
	if raw == "" {
		return turnDockField{}, false
	}
	return turnDockField{raw: raw, rendered: style.Styled(raw, "muted", ""), optional: true}, true
}

func turnCacheField(cache turnCacheUsage) (turnDockField, bool) {
	if !cache.reported || cache.missing || cache.input <= 0 || cache.read < 0 || cache.read > cache.input {
		return turnDockField{}, false
	}
	raw := fmt.Sprintf("%.0f%% cache hit", 100*float64(cache.read)/float64(cache.input))
	return turnDockField{raw: raw, rendered: style.Styled(raw, "muted", ""), optional: true}, true
}

func estimateMark(estimated bool) string {
	if estimated {
		return "~"
	}
	return ""
}

// turnDockFieldsWidth is the rendered width of an activity row: the indent,
// the raw fields, and a separator between each pair. The TUI dock and the
// one-shot status row fit their fields with the same measure.
func turnDockFieldsWidth(fields []turnDockField) int {
	if len(fields) == 0 {
		return 0
	}
	width := rw.StringWidth("  ") + (len(fields)-1)*rw.StringWidth(" · ")
	for _, f := range fields {
		width += rw.StringWidth(f.raw)
	}
	return width
}

// renderTurnActivityRow is the one-line status renderer shared by the live
// dock, the settled trailer, and the one-shot frontend. Fields that do not
// fit are truncated as one row; placements are returned only for controls
// wholly on that row.
func renderTurnActivityRow(fields []turnDockField, width int) (string, []turnDockPlacement) {
	if width <= 0 {
		return "", nil
	}
	const indent = "  "
	const separator = " · "
	fields = append([]turnDockField(nil), fields...)
	for turnDockFieldsWidth(fields) > width {
		removed := false
		for i := len(fields) - 1; i >= 0; i-- {
			if !fields[i].optional {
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
	// Keep the outcome and elapsed time visible. Activity controls may lose
	// detail on a narrow row, but may not push the result off its right edge.
	protected := 0
	for _, field := range fields {
		if field.protected {
			protected += rw.StringWidth(field.raw)
		}
	}
	if protected > 0 {
		for turnDockFieldsWidth(fields) > width && len(fields) > 1 {
			pick := -1
			for i, f := range fields {
				if !f.protected {
					pick = i
					break
				}
			}
			if pick < 0 {
				break
			}
			excess := turnDockFieldsWidth(fields) - width
			f := fields[pick]
			available := rw.StringWidth(f.raw) - excess
			if available >= 3 {
				f.raw = rw.Truncate(f.raw, available, "…")
				f.rendered = style.Styled(f.raw, "accent", "")
				f.kind = activityNone
				fields[pick] = f
			} else {
				fields = append(fields[:pick], fields[pick+1:]...)
			}
		}
	}

	var raw, rendered strings.Builder
	raw.WriteString(indent)
	rendered.WriteString(indent)
	var placements []turnDockPlacement
	for i, field := range fields {
		if i > 0 {
			raw.WriteString(separator)
			rendered.WriteString(style.Styled(separator, "muted", ""))
		}
		start := rw.StringWidth(raw.String())
		raw.WriteString(field.raw)
		rendered.WriteString(field.rendered)
		if field.kind != activityNone && start+rw.StringWidth(field.raw) <= width {
			placements = append(placements, turnDockPlacement{
				kind: field.kind,
				X:    start,
				Cols: rw.StringWidth(field.raw),
			})
		}
	}
	if rw.StringWidth(raw.String()) > width {
		return style.Styled(rw.Truncate(raw.String(), width, "…"), "muted", ""), clippedPlacements(placements, width)
	}
	return rendered.String(), placements
}

// clippedPlacements keeps the controls that stay wholly visible on a row
// clipped to width, whose final cell the ellipsis occupies. Keeping those
// placements prevents the inline fallback from turning the entire truncated
// row into overlapping reasoning and tool targets.
func clippedPlacements(placements []turnDockPlacement, width int) []turnDockPlacement {
	visibleWidth := width - rw.StringWidth("…")
	kept := placements[:0]
	for _, placement := range placements {
		if placement.X+placement.Cols <= visibleWidth {
			kept = append(kept, placement)
		}
	}
	return kept
}
