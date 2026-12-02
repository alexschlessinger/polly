package main

import (
	"fmt"
	"strings"
	"time"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/turnfmt"
	"github.com/alexschlessinger/pollytool/messages"
)

// Tool presentation: what every frontend knows about a tool call's result,
// derived once from the durable call and result pair. The transcript row,
// the tool inspector and the line frontend lay this value out with their
// own width and detail policy; none of them reads the raw result again.

type toolOutcome string

const (
	toolOutcomeUnknown  toolOutcome = ""
	toolOutcomeRunning  toolOutcome = "running"
	toolOutcomeOK       toolOutcome = "ok"
	toolOutcomeFailed   toolOutcome = "failed"
	toolOutcomeDenied   toolOutcome = "denied"
	toolOutcomeCanceled toolOutcome = "canceled"
	toolOutcomePaused   toolOutcome = "paused · iteration limit"
)

// toolPresentation is plain, width-independent data. Frontends choose the
// glyph, colour and budget; producers fill it and never style it.
type toolPresentation struct {
	outcome toolOutcome
	// failure is the compact failure descriptor ("exit 1"), from the live
	// error chain or from the exit code a command stored in its result.
	failure string
	// lines counts the stored result text ("3 lines"); the inspector counts
	// its expanded artifact body separately, which can be longer.
	lines    string
	duration time.Duration
	// counts summarizes tracked file changes ("+3 −1") for a successful call.
	counts  string
	changes *fileChanges
	hasText bool
}

// toolPresentationInput is the pair every producer holds. Live callbacks
// add the error and the measured duration; hydration reconstructs both from
// the result's metadata. A zero duration falls back to the stored one.
type toolPresentationInput struct {
	call     messages.ChatMessageToolCall
	result   messages.ChatMessage
	err      error
	duration time.Duration
	complete bool
}

// liveToolResult is the result message a live callback holds before the
// durable one arrives: the text and the outcome the agent loop will record.
func liveToolResult(call messages.ChatMessageToolCall, result string, err error) messages.ChatMessage {
	msg := messages.ChatMessage{Role: messages.MessageRoleTool, ToolCallID: call.ID, ToolName: call.Name, Content: result}
	msg.SetToolSucceeded(err == nil)
	return msg
}

func newToolPresentation(in toolPresentationInput) toolPresentation {
	content := in.result.Content
	p := toolPresentation{duration: in.duration, changes: fileChangesFromResult(in.result)}
	if p.duration == 0 {
		p.duration = in.result.ToolDuration()
	}
	p.lines = toolResultMeta(in.call.Name, content)
	p.hasText = strings.TrimSpace(content) != ""
	switch {
	case !in.complete:
		p.outcome = toolOutcomeRunning
	case toolWasDenied(content):
		p.outcome = toolOutcomeDenied
	case in.err != nil:
		p.outcome = toolOutcome(turnfmt.ToolActivityOutcome(false, in.err))
		p.failure = toolFailureMeta(in.err)
	default:
		// A result that recorded no outcome (history from before outcomes
		// were stored) stays neutral rather than claiming success.
		succeeded, known := in.result.ToolSucceeded()
		switch {
		case in.result.IsError() || (known && !succeeded):
			p.outcome = toolOutcomeFailed
			if code := exitCodeFromResult(in.result); code > 0 {
				p.failure = fmt.Sprintf("exit %d", code)
			}
		case known:
			p.outcome = toolOutcomeOK
		}
	}
	if p.changes != nil && !p.changes.tracked {
		p.changes = nil
	}
	if p.changes != nil {
		p.counts = p.changes.countText()
	}
	return p
}

func (p toolPresentation) glyph() string {
	switch p.outcome {
	case toolOutcomeOK:
		return "✓"
	case toolOutcomeRunning:
		return "→"
	case toolOutcomeUnknown:
		return "·"
	}
	return "✗"
}

func (p toolPresentation) tone() string {
	switch p.outcome {
	case toolOutcomeOK:
		return "ok"
	case toolOutcomeRunning:
		return "run"
	case toolOutcomeUnknown:
		return "muted"
	}
	return "err"
}

// meta is the settled row's annotation: the output size for success, the
// failure descriptor otherwise.
func (p toolPresentation) meta() string {
	switch p.outcome {
	case toolOutcomeOK:
		return p.lines
	case toolOutcomeFailed:
		if p.failure != "" {
			return p.failure
		}
		return string(p.outcome)
	case toolOutcomeRunning, toolOutcomeUnknown:
		return ""
	}
	return string(p.outcome)
}

// detail is the line frontend's fuller annotation for a settled call that
// did not succeed: "failed · exit 1 · 3 lines".
func (p toolPresentation) detail() string {
	switch p.outcome {
	case toolOutcomeOK:
		return p.lines
	case toolOutcomeRunning, toolOutcomeUnknown:
		return ""
	}
	parts := []string{string(p.outcome)}
	if p.failure != "" {
		parts = append(parts, p.failure)
	}
	if p.lines != "" {
		parts = append(parts, p.lines)
	}
	return strings.Join(parts, " · ")
}

// elapsed is the row's duration. A denial ran nothing, so it shows none.
func (p toolPresentation) elapsed() string {
	if p.outcome == toolOutcomeDenied || p.duration <= 0 {
		return ""
	}
	return turnfmt.FormatElapsed(p.duration)
}

// File changes: what edit_file, write_file and bash report having changed,
// decoded from the tool result's durable metadata and rendered as counts on
// the tool row and the full recorded diff under it. Recording bounds the diff;
// the display must not silently impose another, unreachable tail.

type fileChange struct {
	path, kind           string
	additions, deletions int
	diff                 string
	truncated, binary    bool
	countsUnknown        bool
}

type fileChanges struct {
	observedAt time.Time
	root       string
	changes    []fileChange
	tracked    bool
	reason     string
	truncated  bool
	omitted    int
}

// fileChangesFromResult decodes the FileChanges a tool stored as tool_data:
// the whole payload for edit_file and write_file, the "changes" member of a
// bash CommandResult. Only those tools' results are read. Another tool's data
// is its own, whatever its shape, and is never shown as recorded changes.
// Values arrive JSON-decoded, so every field is read generically; anything
// else yields nil.
func fileChangesFromResult(msg messages.ChatMessage) *fileChanges {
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

// exitCodeFromResult is the exit code a bash command stored in its result, so
// a hydrated failure can name it without the live error chain. No other
// tool's data is read as an exit code.
func exitCodeFromResult(msg messages.ChatMessage) int {
	if msg.ToolName != "bash" {
		return 0
	}
	data, ok := msg.Metadata["tool_data"].(map[string]any)
	if !ok {
		return 0
	}
	return jsonInt(data["exitCode"])
}

func decodeFileChanges(data map[string]any) *fileChanges {
	c := &fileChanges{}
	c.root, _ = data["root"].(string)
	c.tracked, _ = data["tracked"].(bool)
	c.reason, _ = data["reason"].(string)
	c.truncated, _ = data["truncated"].(bool)
	c.omitted = jsonInt(data["omitted"])
	if list, ok := data["changes"].([]any); ok {
		for _, item := range list {
			entry, ok := item.(map[string]any)
			if !ok {
				continue
			}
			change := fileChange{additions: jsonInt(entry["additions"]), deletions: jsonInt(entry["deletions"])}
			change.path, _ = entry["path"].(string)
			change.kind, _ = entry["kind"].(string)
			change.diff, _ = entry["diff"].(string)
			change.truncated, _ = entry["truncated"].(bool)
			change.binary, _ = entry["binary"].(bool)
			change.countsUnknown, _ = entry["counts_unknown"].(bool)
			c.changes = append(c.changes, change)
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

func (c *fileChanges) totals() (adds, dels int) {
	if c == nil {
		return 0, 0
	}
	for _, change := range c.changes {
		adds += change.additions
		dels += change.deletions
	}
	return adds, dels
}

// single returns the one changed file, or nil for none or several.
func (c *fileChanges) single() *fileChange {
	if c == nil || len(c.changes) != 1 {
		return nil
	}
	return &c.changes[0]
}
