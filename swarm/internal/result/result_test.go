package result

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/alexschlessinger/pollytool/llm"
	"github.com/alexschlessinger/pollytool/messages"
	"github.com/alexschlessinger/pollytool/subagent"
	swarmstate "github.com/alexschlessinger/pollytool/swarm/internal/state"
)

func TestStructuredDecodeCoercionAndKeyHint(t *testing.T) {
	t.Parallel()
	s, err := NewStructured(&swarmstate.Execution{
		Request: swarmstate.AgentRequest{
			Schema: map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"required":             []any{"detail"},
				"properties": map[string]any{
					"detail": map[string]any{"type": "string"},
				},
			},
		},
	}, "task-1", true)
	if err != nil {
		t.Fatal(err)
	}
	// JSON string coercion unwraps string-encoded objects once.
	got, err := s.Decode(`{"value":"{\"detail\":\"ok\"}"}`, true)
	if err != nil {
		t.Fatalf("string coercion failed: %v", err)
	}
	if m, ok := got.(map[string]any); !ok || m["detail"] != "ok" {
		t.Fatalf("decoded = %#v", got)
	}
	// Wrong-case property yields a case hint.
	_, err = s.Decode(`{"value":{"Detail":"oops"}}`, true)
	if err == nil || !strings.Contains(err.Error(), `did you mean "detail"`) {
		t.Fatalf("expected case hint error, got %v", err)
	}
}

func TestElideMiddlePreservesUTF8(t *testing.T) {
	t.Parallel()
	text := strings.Repeat("é", 40)
	elided := ElideMiddle(text, 20)
	if !strings.Contains(elided, "bytes elided") {
		t.Fatalf("expected elision marker: %q", elided)
	}
	if ElideMiddle("short", 20) != "short" {
		t.Fatal("short string should not be elided")
	}
}

func TestFinalValueAndMeaningful(t *testing.T) {
	t.Parallel()
	if MeaningfulFinal(&messages.ChatMessage{Content: "   "}) {
		t.Fatal("whitespace-only message must not be meaningful")
	}
	media := &messages.ChatMessage{
		Parts: []messages.ContentPart{{Type: "image_url", ImageURL: "https://example.test/a.png", MimeType: "image/png"}},
	}
	if !MeaningfulFinal(media) {
		t.Fatal("image_url part should count as meaningful")
	}
	if got := FinalValue(media, "sess-1", ""); !strings.Contains(got, "sess-1") || !strings.Contains(got, "image/png") {
		t.Fatalf("unexpected media summary: %q", got)
	}
}

func TestRetryPauseAndIterationLimitErrors(t *testing.T) {
	t.Parallel()
	next := time.Now().Add(time.Minute)
	exhausted := &llm.RetryExhaustedError{Attempts: 3, RetryCount: 2, NextRetryAt: next, Err: context.DeadlineExceeded}
	pause := RetryPauseFromError(exhausted)
	if pause == nil || pause.Attempts != 3 {
		t.Fatalf("pause = %+v", pause)
	}
	if RetryPauseFromError(errors.Join(exhausted, context.Canceled)) != nil {
		t.Fatal("root cancellation must suppress retry pause")
	}
	rpe := &RetryPauseError{Session: "s1", Pause: *pause, Err: exhausted}
	if !errors.Is(rpe, subagent.ErrRetryPaused) {
		t.Fatal("RetryPauseError must match subagent.ErrRetryPaused")
	}
	if err := RetryPauseResumeError(pause); err == nil {
		t.Fatal("future NextRetryAt must refuse resume")
	}
	ile := NewIterationLimitError(&swarmstate.Execution{
		ID: "e1", Member: "m1", Iterations: 5,
		Request: swarmstate.AgentRequest{MaxIterations: 5},
	})
	if !errors.Is(ile, llm.ErrMaxIterations) {
		t.Fatal("IterationLimitError must unwrap to llm.ErrMaxIterations")
	}
}
