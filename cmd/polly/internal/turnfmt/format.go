package turnfmt

import (
	"fmt"
	"strings"
	"time"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/style"
)

// State describes what the agent is currently doing for the terminal title,
// quiet-mode fallback, scrolled-up activity ticker, and one-shot status line.
type State int

const (
	StateIdle State = iota
	StateWaiting
	StateThinking
	StateStreaming
	StateWriting
	StateTool
)

// Outcome is the last settled result shown in the fixed turn dock, terminal
// title, and one-shot summary. Completing a turn must not append chrome that
// shifts the answer vertically.
type Outcome int

const (
	OutcomeNone Outcome = iota
	OutcomeDone
	OutcomeFailed
	OutcomeCanceled
	// OutcomeIncomplete marks a turn cut short by a token or iteration cap.
	OutcomeIncomplete
	// OutcomePaused preserves an explicit recoverable retry-budget stop.
	OutcomePaused
)

// ActivityKind names one kind of turn activity an inline row can disclose.
type ActivityKind int

const (
	ActivityNone ActivityKind = iota
	ActivityThought
	ActivityTools
	ActivityAgents
	ActivityImages
	// ActivityAll is the whole activity line: one control that opens or folds
	// every disclosure the line carries.
	ActivityAll
	ActivityKindCount
)

type DockPlacement struct {
	// Chunk is the 1-based chunk of the line a header or label belongs to;
	// zero for a field that is not part of an activity line.
	Chunk int
	Kind  ActivityKind
	X, Y  int
	Cols  int
}

type DockField struct {
	Raw       string
	Rendered  string
	Kind      ActivityKind
	Optional  bool
	Protected bool
	Elapsed   string
	Outcome   Outcome
}

func HumanizeTokens(n int) string {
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

func FormatElapsed(d time.Duration) string {
	if d < time.Minute {
		return fmt.Sprintf("%.1fs", d.Seconds())
	}
	m := int(d / time.Minute)
	s := int((d % time.Minute) / time.Second)
	return fmt.Sprintf("%dm%02ds", m, s)
}

// CoarseElapsed formats a duration at whole-second granularity for surfaces
// that shouldn't churn ten times a second (window title, notifications).
func CoarseElapsed(d time.Duration) string {
	if d < time.Minute {
		return fmt.Sprintf("%ds", int(d.Seconds()))
	}
	return FormatElapsed(d)
}

func ActivityElapsed(d time.Duration) string {
	d = max(0, d).Truncate(time.Second)
	if d < time.Minute {
		return fmt.Sprintf("%ds", int(d/time.Second))
	}
	if d >= time.Hour {
		return fmt.Sprintf("%dh%02dm%02ds", int(d/time.Hour), int(d/time.Minute)%60, int(d/time.Second)%60)
	}
	return FormatElapsed(d)
}

// BusyLabel names what a live turn is doing, shared by the TUI's window title
// and scrolled-away ticker and by the one-shot status line.
func BusyLabel(state State, toolName string, canceling bool) string {
	if canceling {
		return "canceling"
	}
	switch state {
	case StateThinking:
		return "thinking"
	case StateStreaming:
		return "streaming"
	case StateWriting:
		return "writing"
	case StateTool:
		if toolName != "" {
			return "running " + toolName
		}
		return "running tool"
	default:
		return "waiting"
	}
}

func ToolLabel(total int) string {
	if total == 1 {
		return "1 tool"
	}
	return fmt.Sprintf("%d tools", total)
}

func ImageLabel(total int) string {
	if total == 1 {
		return "1 image viewed"
	}
	return fmt.Sprintf("%d images viewed", total)
}

func AgentLabel(n int) string {
	if n == 1 {
		return "1 agent"
	}
	return fmt.Sprintf("%d agents", n)
}

// AgentSummaryLabel composes the agent field's label from its counts, shared
// by the TUI launch row and the one-shot summary. Running agents lead while
// any child runs; afterwards one total with its failed and canceled tails.
func AgentSummaryLabel(total, running, failed, canceled, paused int, deferred ...int) string {
	label := AgentLabel(total)
	if running > 0 {
		label = AgentLabel(running) + " running"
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

func ReasoningDisclosureLabel(active, unsaved bool, elapsed time.Duration) string {
	// A paused segment (tool phase mid-run) reads "Thought" like a settled
	// one; the header styling, not the label, distinguishes live from done.
	// The label itself never flips to "thinking…": the elapsed timer keeps
	// ticking up in place, which already signals live activity.
	label := "thought"
	if elapsed > 0 {
		label += " " + FormatElapsed(elapsed)
	}
	if unsaved {
		label += " · not saved"
	}
	return label
}

// OutcomeField is the settled outcome glyph with the turn's elapsed time,
// shared by the TUI trailer and the one-shot summary.
func OutcomeField(outcome Outcome, elapsed string) DockField {
	raw, rendered := elapsed, style.Styled(elapsed, "muted", "")
	tail := ""
	if elapsed != "" {
		tail = " · " + elapsed
	}
	switch outcome {
	case OutcomeDone:
		raw = strings.TrimSpace("✓ " + elapsed)
		rendered = style.Styled("✓", "ok", "bold")
		if elapsed != "" {
			rendered += " " + style.Styled(elapsed, "muted", "")
		}
	case OutcomeFailed:
		raw = "✗ failed" + tail
		rendered = style.Styled("✗ failed", "err", "bold") + style.Styled(tail, "muted", "")
	case OutcomeCanceled:
		raw = "canceled" + tail
		rendered = style.Styled("canceled", "muted", "bold") + style.Styled(tail, "muted", "")
	case OutcomePaused:
		raw = RetryPausedLabel + tail
		rendered = style.Styled(RetryPausedLabel, "active", "bold") + style.Styled(tail, "muted", "")
	case OutcomeIncomplete:
		raw = "incomplete" + tail
		rendered = style.Styled("incomplete", "active", "bold") + style.Styled(tail, "muted", "")
	}
	return DockField{Raw: raw, Rendered: rendered, Protected: true, Elapsed: elapsed, Outcome: outcome}
}

// TokenField is the optional token-count tail of a status row. A "~" marks
// counts that include an estimate.
func TokenField(in, out int, estimated bool) (DockField, bool) {
	if in <= 0 && out <= 0 {
		return DockField{}, false
	}
	raw := fmt.Sprintf("%s%s in / %s out", EstimateMark(estimated), HumanizeTokens(in), HumanizeTokens(out))
	return DockField{Raw: raw, Rendered: style.Styled(raw, "muted", ""), Optional: true}, true
}

// CostField is the optional cost at the end of a status row, the first field a
// narrow row drops. A "~" marks a cost estimated from advertised rates rather
// than billed by the provider.
func CostField(cost Cost) (DockField, bool) {
	if !cost.Known {
		return DockField{}, false
	}
	raw := EstimateMark(cost.Estimated) + FormatCostUSD(cost.USD)
	return DockField{Raw: raw, Rendered: style.Styled(raw, "muted", ""), Optional: true}, true
}

// TokPerSecField is the optional aggregate generation throughput field.
func TokPerSecField(tp Throughput) (DockField, bool) {
	raw := FormatTokPerSec(tp)
	if raw == "" {
		return DockField{}, false
	}
	return DockField{Raw: raw, Rendered: style.Styled(raw, "muted", ""), Optional: true}, true
}

func CacheField(cache CacheUsage) (DockField, bool) {
	if !cache.Reported || cache.Missing || cache.Input <= 0 || cache.Read < 0 || cache.Read > cache.Input {
		return DockField{}, false
	}
	raw := fmt.Sprintf("%.0f%% cache hit", 100*float64(cache.Read)/float64(cache.Input))
	return DockField{Raw: raw, Rendered: style.Styled(raw, "muted", ""), Optional: true}, true
}

func EstimateMark(estimated bool) string {
	if estimated {
		return "~"
	}
	return ""
}

// DockFieldsWidth is the rendered width of an activity row: the indent, the
// raw fields, and a separator between each pair. The TUI dock and the one-shot
// status row fit their fields with the same measure.
func DockFieldsWidth(fields []DockField) int {
	if len(fields) == 0 {
		return 0
	}
	width := style.StringWidth("  ") + (len(fields)-1)*style.StringWidth(" · ")
	for _, f := range fields {
		width += style.StringWidth(f.Raw)
	}
	return width
}

// RenderActivityRow is the one-line status renderer shared by the live dock,
// the settled trailer, and the one-shot frontend. Fields that do not fit are
// truncated as one row; placements are returned only for controls wholly on
// that row.
func RenderActivityRow(fields []DockField, width int) (string, []DockPlacement) {
	if width <= 0 {
		return "", nil
	}
	const indent = "  "
	const separator = " · "
	fields = append([]DockField(nil), fields...)
	for DockFieldsWidth(fields) > width {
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
	// Keep the outcome and elapsed time visible. Activity controls may lose
	// detail on a narrow row, but may not push the result off its right edge.
	protected := 0
	for _, field := range fields {
		if field.Protected {
			protected += style.StringWidth(field.Raw)
		}
	}
	if protected > 0 {
		for DockFieldsWidth(fields) > width && len(fields) > 1 {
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
			excess := DockFieldsWidth(fields) - width
			f := fields[pick]
			available := style.StringWidth(f.Raw) - excess
			if available >= 3 {
				f.Raw = style.Truncate(f.Raw, available, "…")
				f.Rendered = style.Styled(f.Raw, "accent", "")
				f.Kind = ActivityNone
				fields[pick] = f
			} else {
				fields = append(fields[:pick], fields[pick+1:]...)
			}
		}
	}

	var raw, rendered strings.Builder
	raw.WriteString(indent)
	rendered.WriteString(indent)
	var placements []DockPlacement
	for i, field := range fields {
		if i > 0 {
			raw.WriteString(separator)
			rendered.WriteString(style.Styled(separator, "muted", ""))
		}
		start := style.StringWidth(raw.String())
		raw.WriteString(field.Raw)
		rendered.WriteString(field.Rendered)
		if field.Kind != ActivityNone && start+style.StringWidth(field.Raw) <= width {
			placements = append(placements, DockPlacement{
				Kind: field.Kind,
				X:    start,
				Cols: style.StringWidth(field.Raw),
			})
		}
	}
	if style.StringWidth(raw.String()) > width {
		return style.Styled(style.Truncate(raw.String(), width, "…"), "muted", ""), clippedPlacements(placements, width)
	}
	return rendered.String(), placements
}

// clippedPlacements keeps the controls that stay wholly visible on a row
// clipped to width, whose final cell the ellipsis occupies.
func clippedPlacements(placements []DockPlacement, width int) []DockPlacement {
	visibleWidth := width - style.StringWidth("…")
	kept := placements[:0]
	for _, placement := range placements {
		if placement.X+placement.Cols <= visibleWidth {
			kept = append(kept, placement)
		}
	}
	return kept
}
