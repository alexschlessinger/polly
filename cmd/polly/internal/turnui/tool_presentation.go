package turnui

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/turnfmt"
	"github.com/alexschlessinger/pollytool/messages"
)

// Tool presentation: what every frontend knows about a tool call's result,
// derived once from the durable call and result pair. The transcript row,
// the tool inspector and the line frontend lay this value out with their
// own width and detail policy; none of them reads the raw result again.

type ToolOutcome string

const (
	ToolOutcomeUnknown  ToolOutcome = ""
	ToolOutcomeRunning  ToolOutcome = "running"
	ToolOutcomeOK       ToolOutcome = "ok"
	ToolOutcomeFailed   ToolOutcome = "failed"
	ToolOutcomeDenied   ToolOutcome = "denied"
	ToolOutcomeCanceled ToolOutcome = "canceled"
	ToolOutcomePaused   ToolOutcome = "paused · iteration limit"
)

// ToolPresentation is plain, width-independent data. Frontends choose the
// glyph, colour and budget; producers fill it and never style it.
type ToolPresentation struct {
	Outcome ToolOutcome
	// Failure is the compact failure descriptor ("exit 1"), from the live
	// error chain or from the exit code a command stored in its result.
	Failure string
	// Lines counts the stored result text ("3 lines"); the inspector counts
	// its expanded artifact body separately, which can be longer.
	Lines    string
	Duration time.Duration
	// Counts summarizes tracked file changes ("+3 −1") for a successful call.
	Counts  string
	Changes *FileChanges
	HasText bool
}

// ToolPresentationInput is the pair every producer holds. Live callbacks
// add the error and the measured duration; hydration reconstructs both from
// the result's metadata. A zero duration falls back to the stored one.
type ToolPresentationInput struct {
	Call     messages.ChatMessageToolCall
	Result   messages.ChatMessage
	Err      error
	Duration time.Duration
	Complete bool
}

// LiveToolResult is the result message a live callback holds before the
// durable one arrives: the text and the outcome the agent loop will record.
func LiveToolResult(call messages.ChatMessageToolCall, result string, err error) messages.ChatMessage {
	msg := messages.ChatMessage{Role: messages.MessageRoleTool, ToolCallID: call.ID, ToolName: call.Name, Content: result}
	msg.SetToolSucceeded(err == nil)
	return msg
}

func NewToolPresentation(in ToolPresentationInput) ToolPresentation {
	content := in.Result.Content
	p := ToolPresentation{Duration: in.Duration, Changes: FileChangesFromResult(in.Result)}
	if p.Duration == 0 {
		p.Duration = in.Result.ToolDuration()
	}
	p.Lines = ToolResultMeta(in.Call.Name, content)
	p.HasText = strings.TrimSpace(content) != ""
	switch {
	case !in.Complete:
		p.Outcome = ToolOutcomeRunning
	case ToolWasDenied(content):
		p.Outcome = ToolOutcomeDenied
	case in.Err != nil:
		p.Outcome = ToolOutcome(turnfmt.ToolActivityOutcome(false, in.Err))
		p.Failure = toolFailureMeta(in.Err)
	default:
		// A result that recorded no outcome (history from before outcomes
		// were stored) stays neutral rather than claiming success.
		succeeded, known := in.Result.ToolSucceeded()
		switch {
		case in.Result.IsError() || (known && !succeeded):
			p.Outcome = ToolOutcomeFailed
			if code := ExitCodeFromResult(in.Result); code > 0 {
				p.Failure = fmt.Sprintf("exit %d", code)
			}
		case known:
			p.Outcome = ToolOutcomeOK
		}
	}
	if p.Changes != nil && !p.Changes.Tracked {
		p.Changes = nil
	}
	if p.Changes != nil {
		p.Counts = p.Changes.CountText()
	}
	return p
}

func (p ToolPresentation) Glyph() string {
	switch p.Outcome {
	case ToolOutcomeOK:
		return "✓"
	case ToolOutcomeRunning:
		return "→"
	case ToolOutcomeUnknown:
		return "·"
	}
	return "✗"
}

func (p ToolPresentation) Tone() string {
	switch p.Outcome {
	case ToolOutcomeOK:
		return "ok"
	case ToolOutcomeRunning:
		return "run"
	case ToolOutcomeUnknown:
		return "muted"
	}
	return "err"
}

// Meta is the settled row's annotation: the output size for success, the
// failure descriptor otherwise.
func (p ToolPresentation) Meta() string {
	switch p.Outcome {
	case ToolOutcomeOK:
		return p.Lines
	case ToolOutcomeFailed:
		if p.Failure != "" {
			return p.Failure
		}
		return string(p.Outcome)
	case ToolOutcomeRunning, ToolOutcomeUnknown:
		return ""
	}
	return string(p.Outcome)
}

// Detail is the line frontend's fuller annotation for a settled call that
// did not succeed: "failed · exit 1 · 3 lines".
func (p ToolPresentation) Detail() string {
	switch p.Outcome {
	case ToolOutcomeOK:
		return p.Lines
	case ToolOutcomeRunning, ToolOutcomeUnknown:
		return ""
	}
	parts := []string{string(p.Outcome)}
	if p.Failure != "" {
		parts = append(parts, p.Failure)
	}
	if p.Lines != "" {
		parts = append(parts, p.Lines)
	}
	return strings.Join(parts, " · ")
}

// Elapsed is the row's duration. A denial ran nothing, so it shows none.
func (p ToolPresentation) Elapsed() string {
	if p.Outcome == ToolOutcomeDenied || p.Duration <= 0 {
		return ""
	}
	return turnfmt.FormatElapsed(p.Duration)
}

// File changes: what edit_file, write_file and bash report having changed,
// decoded from the tool result's durable metadata and rendered as counts on
// the tool row and the full recorded diff under it. Recording bounds the diff;
// the display must not silently impose another, unreachable tail.

type FileChange struct {
	Path, Kind           string
	Additions, Deletions int
	Diff                 string
	Truncated, Binary    bool
	CountsUnknown        bool
}

type FileChanges struct {
	ObservedAt time.Time
	Root       string
	Changes    []FileChange
	Tracked    bool
	Reason     string
	Truncated  bool
	Omitted    int
}

// FileChangesFromResult decodes the FileChanges a tool stored as tool_data:
// the whole payload for edit_file and write_file, the "changes" member of a
// bash CommandResult. Only those tools' results are read. Another tool's data
// is its own, whatever its shape, and is never shown as recorded changes.
// Values arrive JSON-decoded, so every field is read generically; anything
// else yields nil.
func FileChangesFromResult(msg messages.ChatMessage) *FileChanges {
	data, ok := msg.Metadata["tool_data"].(map[string]any)
	if !ok {
		return nil
	}
	switch msg.ToolName {
	case "edit_file", "write_file":
		if _, ok := data["tracked"]; ok {
			return decodeFileChanges(data)
		}
	case "bash":
		if nested, ok := data["changes"].(map[string]any); ok {
			return decodeFileChanges(nested)
		}
	}
	return nil
}

// ExitCodeFromResult is the exit code a bash command stored in its result, so
// a hydrated failure can name it without the live error chain. No other
// tool's data is read as an exit code.
func ExitCodeFromResult(msg messages.ChatMessage) int {
	if msg.ToolName != "bash" {
		return 0
	}
	data, ok := msg.Metadata["tool_data"].(map[string]any)
	if !ok {
		return 0
	}
	return jsonInt(data["exitCode"])
}

func decodeFileChanges(data map[string]any) *FileChanges {
	c := &FileChanges{}
	c.Root, _ = data["root"].(string)
	c.Tracked, _ = data["tracked"].(bool)
	c.Reason, _ = data["reason"].(string)
	c.Truncated, _ = data["truncated"].(bool)
	c.Omitted = jsonInt(data["omitted"])
	if list, ok := data["changes"].([]any); ok {
		for _, item := range list {
			entry, ok := item.(map[string]any)
			if !ok {
				continue
			}
			change := FileChange{Additions: jsonInt(entry["additions"]), Deletions: jsonInt(entry["deletions"])}
			change.Path, _ = entry["path"].(string)
			change.Kind, _ = entry["kind"].(string)
			change.Diff, _ = entry["diff"].(string)
			change.Truncated, _ = entry["truncated"].(bool)
			change.Binary, _ = entry["binary"].(bool)
			change.CountsUnknown, _ = entry["counts_unknown"].(bool)
			c.Changes = append(c.Changes, change)
		}
	}
	return c
}

func jsonInt(v any) int {
	switch n := v.(type) {
	case float64:
		return int(n)
	case int:
		return n
	}
	return 0
}

func (c *FileChanges) Totals() (adds, dels int) {
	if c == nil {
		return 0, 0
	}
	for _, change := range c.Changes {
		adds += change.Additions
		dels += change.Deletions
	}
	return adds, dels
}

// Single returns the one changed file, or nil for none or several.
func (c *FileChanges) Single() *FileChange {
	if c == nil || len(c.Changes) != 1 {
		return nil
	}
	return &c.Changes[0]
}

// CountText is the plain change summary for a tool row: "+3 −1", "new +12",
// "deleted −4", "binary", or "" when nothing is known. Line mode prints it
// as is; the TUI colors it with styledChangeCounts.
func (c *FileChanges) CountText() string {
	if c == nil || !c.Tracked {
		return ""
	}
	var parts []string
	if one := c.Single(); one != nil {
		switch {
		case one.Binary:
			parts = append(parts, "binary")
		case one.Kind == "created":
			parts = append(parts, "new")
		case one.Kind == "deleted":
			parts = append(parts, "deleted")
		}
	}
	for _, change := range c.Changes {
		if change.CountsUnknown {
			parts = append(parts, "counts unavailable")
			break
		}
	}
	adds, dels := c.Totals()
	if adds > 0 {
		parts = append(parts, "+"+strconv.Itoa(adds))
	}
	if dels > 0 {
		parts = append(parts, "−"+strconv.Itoa(dels))
	}
	return strings.Join(parts, " ")
}
