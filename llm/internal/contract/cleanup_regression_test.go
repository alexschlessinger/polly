package contract

import (
	"context"
	"testing"
	"time"

	"github.com/alexschlessinger/pollytool/llm/streaming"
	"github.com/alexschlessinger/pollytool/messages"
)

type noopAdapter struct{}

func (noopAdapter) ProcessChunk(any, streaming.StreamStateInterface) error                   { return nil }
func (noopAdapter) EnrichFinalMessage(*messages.ChatMessage, streaming.StreamStateInterface) {}

func TestRunStreamWatchdogAfterCompleteDoesNotDestroyReply(t *testing.T) {
	ctx := context.Background()
	processor := messages.NewStreamProcessor()
	events := RunStream(ctx, 0, 15*time.Millisecond, processor, noopAdapter{}, func(_ context.Context, core *streaming.StreamingCore) {
		core.EmitContent("finished answer")
		core.GetState().SetStopReason(messages.StopReasonEndTurn)
		core.Complete()
		// Simulate post-completion body drain/close outliving the deadline.
		time.Sleep(40 * time.Millisecond)
	})
	var completed *messages.ChatMessage
	for ev := range events {
		switch ev.Type {
		case messages.EventTypeError:
			t.Fatalf("late watchdog error destroyed completed reply: %v", ev.Error)
		case messages.EventTypeComplete:
			completed = ev.Message
		}
	}
	if completed == nil || completed.Content != "finished answer" {
		t.Fatalf("completed = %+v, want finished answer", completed)
	}
}
