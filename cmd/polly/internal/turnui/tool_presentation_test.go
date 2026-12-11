package turnui

import (
	"context"
	"errors"
	"os/exec"
	"testing"
	"time"

	"github.com/alexschlessinger/pollytool/llm"
	"github.com/alexschlessinger/pollytool/messages"
	"github.com/alexschlessinger/pollytool/tools"
)

func shellExitError(t *testing.T, code int) error {
	t.Helper()
	err := exec.Command("sh", "-c", "exit "+itoa(code)).Run()
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != code {
		t.Fatalf("exit %d command returned %v", code, err)
	}
	return err
}

func itoa(n int) string {
	return string(rune('0' + n))
}

// toolResult is a stored result of Call: like the agent's, it names the tool
// that produced it, which is what decides whose tool_data is read.
func toolResult(call messages.ChatMessageToolCall, content string, meta map[string]any) messages.ChatMessage {
	return messages.ChatMessage{Role: messages.MessageRoleTool, ToolCallID: call.ID, ToolName: call.Name, Content: content, Metadata: meta}
}

// live is a callback's input: the result text plus the error the registry
// returned, before the durable message exists.
func live(call messages.ChatMessageToolCall, content string, err error, duration time.Duration) ToolPresentationInput {
	return ToolPresentationInput{Call: call, Result: LiveToolResult(call, content, err), Err: err, Duration: duration, Complete: true}
}

func TestNewToolPresentation(t *testing.T) {
	bash := messages.ChatMessageToolCall{ID: "c1", Name: "bash"}
	edit := messages.ChatMessageToolCall{ID: "c2", Name: "edit_file"}
	tracked := map[string]any{messages.MetadataKeyToolSucceeded: true, "tool_data": map[string]any{"tracked": true, "changes": []any{
		map[string]any{"path": "main.go", "additions": float64(3), "deletions": float64(1), "diff": "+x\n-y"},
	}}}
	untracked := map[string]any{messages.MetadataKeyToolSucceeded: true, "tool_data": map[string]any{"exitCode": float64(0), "changes": map[string]any{"tracked": false, "reason": "no git"}}}
	tests := []struct {
		name    string
		in      ToolPresentationInput
		want    ToolPresentation
		meta    string
		detail  string
		elapsed string
	}{
		{
			name:    "ok with output",
			in:      live(bash, "a\nb\nc\n", nil, 1200*time.Millisecond),
			want:    ToolPresentation{Outcome: ToolOutcomeOK, Lines: "3 lines", Duration: 1200 * time.Millisecond, HasText: true},
			meta:    "3 lines",
			detail:  "3 lines",
			elapsed: "1.2s",
		},
		{
			name:   "exit code error",
			in:     live(bash, "boom", shellExitError(t, 2), 0),
			want:   ToolPresentation{Outcome: ToolOutcomeFailed, Failure: "exit 2", Lines: "1 line", HasText: true},
			meta:   "exit 2",
			detail: "failed · exit 2 · 1 line",
		},
		{
			name:   "plain error",
			in:     live(edit, "", errors.New("nope"), 0),
			want:   ToolPresentation{Outcome: ToolOutcomeFailed},
			meta:   "failed",
			detail: "failed",
		},
		{
			name:   "iteration limit",
			in:     live(bash, "", &tools.ToolError{Code: "ITERATION_LIMIT"}, 0),
			want:   ToolPresentation{Outcome: ToolOutcomePaused},
			meta:   "paused · iteration limit",
			detail: "paused · iteration limit",
		},
		{
			name:   "canceled",
			in:     live(bash, "", context.Canceled, 0),
			want:   ToolPresentation{Outcome: ToolOutcomeCanceled},
			meta:   "canceled",
			detail: "canceled",
		},
		{
			name:   "denied drops its duration",
			in:     live(bash, llm.ToolDeniedContent, nil, time.Second),
			want:   ToolPresentation{Outcome: ToolOutcomeDenied, Lines: "1 line", Duration: time.Second, HasText: true},
			meta:   "denied",
			detail: "denied · 1 line",
		},
		{
			name: "running",
			in:   ToolPresentationInput{Call: bash},
			want: ToolPresentation{Outcome: ToolOutcomeRunning},
		},
		{
			name: "legacy result without an outcome stays neutral",
			in:   ToolPresentationInput{Call: bash, Result: toolResult(bash, "a\nb", nil), Complete: true},
			want: ToolPresentation{Outcome: ToolOutcomeUnknown, Lines: "2 lines", HasText: true},
		},
		{
			name:    "tracked changes on success",
			in:      ToolPresentationInput{Call: edit, Result: toolResult(edit, "ok", tracked), Duration: time.Second, Complete: true},
			want:    ToolPresentation{Outcome: ToolOutcomeOK, Lines: "1 line", Duration: time.Second, Counts: "+3 −1", HasText: true},
			meta:    "1 line",
			detail:  "1 line",
			elapsed: "1.0s",
		},
		{
			name:   "tracked changes on failure remain visible",
			in:     ToolPresentationInput{Call: edit, Result: toolResult(edit, "", tracked), Err: errors.New("nope"), Complete: true},
			want:   ToolPresentation{Outcome: ToolOutcomeFailed, Counts: "+3 −1"},
			meta:   "failed",
			detail: "failed",
		},
		{
			name: "untracked command",
			in:   ToolPresentationInput{Call: bash, Result: toolResult(bash, "", untracked), Complete: true},
			want: ToolPresentation{Outcome: ToolOutcomeOK},
		},
		{
			name: "untracked edit is not a command notice",
			in:   ToolPresentationInput{Call: edit, Result: toolResult(edit, "", map[string]any{messages.MetadataKeyToolSucceeded: true, "tool_data": map[string]any{"tracked": false}}), Complete: true},
			want: ToolPresentation{Outcome: ToolOutcomeOK},
		},
		{
			name: "hydrated failure from metadata",
			in: ToolPresentationInput{Call: bash, Result: toolResult(bash, "err\n", map[string]any{
				messages.MetadataKeyToolSucceeded: false,
				messages.MetadataKeyToolMillis:    1200,
				"tool_data":                       map[string]any{"exitCode": float64(1)},
			}), Complete: true},
			want:    ToolPresentation{Outcome: ToolOutcomeFailed, Failure: "exit 1", Lines: "1 line", Duration: 1200 * time.Millisecond, HasText: true},
			meta:    "exit 1",
			detail:  "failed · exit 1 · 1 line",
			elapsed: "1.2s",
		},
		{
			name:    "hydrated success from metadata",
			in:      ToolPresentationInput{Call: bash, Result: toolResult(bash, "a\nb", map[string]any{messages.MetadataKeyToolSucceeded: true, messages.MetadataKeyToolMillis: 500}), Complete: true},
			want:    ToolPresentation{Outcome: ToolOutcomeOK, Lines: "2 lines", Duration: 500 * time.Millisecond, HasText: true},
			meta:    "2 lines",
			detail:  "2 lines",
			elapsed: "0.5s",
		},
		{
			name:   "hydrated stream error",
			in:     ToolPresentationInput{Call: bash, Result: toolResult(bash, "", map[string]any{messages.MetadataKeyIsError: true}), Complete: true},
			want:   ToolPresentation{Outcome: ToolOutcomeFailed},
			meta:   "failed",
			detail: "failed",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := NewToolPresentation(tc.in)
			if tc.want.Counts != "" && got.Changes == nil {
				t.Fatalf("changes dropped: %+v", got)
			}
			got.Changes = nil
			if got != tc.want {
				t.Fatalf("presentation = %+v, want %+v", got, tc.want)
			}
			if got.Meta() != tc.meta || got.Detail() != tc.detail || got.Elapsed() != tc.elapsed {
				t.Fatalf("meta %q detail %q elapsed %q, want %q %q %q", got.Meta(), got.Detail(), got.Elapsed(), tc.meta, tc.detail, tc.elapsed)
			}
		})
	}
}

func TestToolPresentationLiveMatchesHydrated(t *testing.T) {
	call := messages.ChatMessageToolCall{ID: "c1", Name: "bash"}
	live := NewToolPresentation(live(call, "out\n", shellExitError(t, 1), 1200*time.Millisecond))
	hydrated := NewToolPresentation(ToolPresentationInput{Call: call, Result: toolResult(call, "out\n", map[string]any{
		messages.MetadataKeyToolSucceeded: false,
		messages.MetadataKeyToolMillis:    1200,
		"tool_data":                       map[string]any{"exitCode": float64(1)},
	}), Complete: true})
	if live != hydrated {
		t.Fatalf("live %+v differs from hydrated %+v", live, hydrated)
	}
	if live.Meta() != "exit 1" || live.Elapsed() != "1.2s" {
		t.Fatalf("meta=%q elapsed=%q", live.Meta(), live.Elapsed())
	}
}

func TestToolPresentationGlyphs(t *testing.T) {
	for outcome, want := range map[ToolOutcome][2]string{
		ToolOutcomeOK: {"✓", "ok"}, ToolOutcomeFailed: {"✗", "err"}, ToolOutcomeDenied: {"✗", "err"},
		ToolOutcomeCanceled: {"✗", "err"}, ToolOutcomeRunning: {"→", "run"}, ToolOutcomeUnknown: {"·", "muted"},
	} {
		p := ToolPresentation{Outcome: outcome}
		if p.Glyph() != want[0] || p.Tone() != want[1] {
			t.Fatalf("%q glyph=%q tone=%q", outcome, p.Glyph(), p.Tone())
		}
	}
}
