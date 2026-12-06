package tui

import (
	"context"
	"errors"
	"fmt"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/appconfig"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/engine"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/turnui"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/turnfmt"
	"github.com/alexschlessinger/pollytool/llm"
	"github.com/alexschlessinger/pollytool/messages"
	"github.com/alexschlessinger/pollytool/swarm"
)

func savedRetryPauseForTest() error {
	return &swarm.RetryPauseError{Session: "test-session", Pause: swarm.RetryPause{Reason: "service unavailable", Attempts: 2, RetryCount: 1}, Err: &llm.RetryExhaustedError{Err: io.ErrUnexpectedEOF, Attempts: 2, RetryCount: 1}}
}

func TestRetryPauseRequiresConfirmedSaveAndNoLaterFailure(t *testing.T) {
	pause := savedRetryPauseForTest()
	for _, tc := range []struct {
		name string
		err  error
		want turnfmt.Outcome
	}{
		{"confirmed", pause, turnfmt.OutcomePaused},
		{"wrapped", &turnui.TurnProgressSavedError{Cause: pause}, turnfmt.OutcomePaused},
		{"unsaved exhaustion", &llm.RetryExhaustedError{Err: io.ErrUnexpectedEOF}, turnfmt.OutcomeFailed},
		{"later save failure", errors.Join(pause, errors.New("save failed")), turnfmt.OutcomeFailed},
		{"later output failure", errors.Join(pause, io.ErrClosedPipe), turnfmt.OutcomeFailed},
		{"cancel wins", errors.Join(pause, context.Canceled), turnfmt.OutcomeCanceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := (turnfmt.Completion{Err: tc.err}).Outcome(); got != tc.want {
				t.Fatalf("outcome=%v want %v for %v", got, tc.want, tc.err)
			}
			marker := engine.InterruptedTurnMarker(tc.err)
			paused, _ := marker.Metadata[turnfmt.RetryPauseMetadataKey].(bool)
			if paused != (tc.want == turnfmt.OutcomePaused) {
				t.Fatalf("marker claims wrong durability: %+v", marker)
			}
		})
	}
}

func TestRetryPauseLiveLineAndTUIAgreeWithHydration(t *testing.T) {
	pause := savedRetryPauseForTest()
	line, _, status := activityTestUI(t, true, &appconfig.Config{})
	line.Interactive = true
	line.CompleteTurn(turnfmt.Completion{Err: pause, ProgressSaved: true, Elapsed: time.Second})
	if line.Activity.Outcome != turnfmt.OutcomePaused {
		t.Fatalf("line outcome=%v", line.Activity.Outcome)
	}
	if got := plainStyledText(status.String()); !strings.Contains(got, turnfmt.RetryPausedLabel) || strings.Contains(got, "failed") || strings.Contains(got, "incomplete") {
		t.Fatalf("line contradicts pause: %q", got)
	}
	r := newManagedREPL(&appconfig.Config{}, "ctx", 0, 0)
	r.model.beginTurn("question")
	r.model.completion = &turnfmt.Completion{Err: pause, ProgressSaved: true, Elapsed: time.Second}
	r.endTurn(pause)
	if r.model.lastOutcome != turnfmt.OutcomePaused || r.model.ed.Text() != "" || r.model.restoreDraftNext {
		t.Fatalf("pause restored unsent draft: outcome=%v draft=%q restore=%v", r.model.lastOutcome, r.model.ed.Text(), r.model.restoreDraftNext)
	}
	// The outcome rides on the prompt's row, live and reloaded alike.
	live := shown(r.model, 100)
	if !strings.Contains(live, turnfmt.RetryPausedLabel) || strings.Contains(live, "failed") || strings.Contains(live, "incomplete") {
		t.Fatalf("TUI contradicts pause: %q", live)
	}
	m := newReplModel()
	m.hydrateHistory([]messages.ChatMessage{{Role: messages.MessageRoleUser, Content: "question"}, engine.InterruptedTurnMarker(pause)}, "ctx")
	hydrated := shown(m, 100)
	if !strings.Contains(hydrated, turnfmt.RetryPausedLabel) || strings.Contains(hydrated, "✓") || m.ed.Text() != "" || m.restoreDraftNext {
		t.Fatalf("hydration contradicts pause: %q draft=%q restore=%v", hydrated, m.ed.Text(), m.restoreDraftNext)
	}
	if text := engine.SettledAnswer(nil, pause, "test-session"); !strings.HasPrefix(text, "Paused:") || !strings.Contains(text, "test-session") {
		t.Fatalf("settled line answer contradicts pause: %q", text)
	}
}

func TestRetryPauseSavesMarkerWithoutGeneratedMessages(t *testing.T) {
	state, session := newInterruptedTurnState(t, &scriptedStreamLLM{}, nil)
	ctx := context.Background()
	if err := session.AddMessage(ctx, messages.ChatMessage{Role: messages.MessageRoleUser, Content: "question"}); err != nil {
		t.Fatal(err)
	}
	execution := &engine.TurnExecution{Ctx: ctx, State: state, TurnUI: &collectingTurnUI{}, PersistAttempted: true}
	err := execution.SettlePersistence(&llm.AgentResponse{}, savedRetryPauseForTest())
	if !turnfmt.RetryPauseError(err) || !turnui.TurnProgressSaved(err) {
		t.Fatalf("marker-only pause not saved: %v", err)
	}
	history := testSessionHistory(t, session)
	if len(history) != 2 || history[1].Metadata[turnfmt.RetryPauseMetadataKey] != true {
		t.Fatalf("missing marker-only pause: %+v", history)
	}
	// A raw retry exhaustion is not proof a recovery checkpoint committed.
	before := len(history)
	_ = execution.SettlePersistence(&llm.AgentResponse{}, fmt.Errorf("unsaved: %w", &llm.RetryExhaustedError{Err: io.ErrUnexpectedEOF}))
	if got := len(testSessionHistory(t, session)); got != before {
		t.Fatalf("unconfirmed pause wrote marker: count=%d want=%d", got, before)
	}
}
