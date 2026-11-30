package live

import (
	"testing"
	"time"

	"github.com/alexschlessinger/pollytool/llm"
	"github.com/alexschlessinger/pollytool/messages"
)

func TestActivityTrackerEpochAndSnapshot(t *testing.T) {
	t.Parallel()
	var tracker ActivityTracker
	if snap := tracker.Snapshot("exec-1", 2); snap.Phase != "queued" || snap.Execution != "exec-1" || snap.Generation != 2 {
		t.Fatalf("initial snapshot = %+v", snap)
	}

	cb1 := &llm.AgentCallbacks{}
	tracker.Bind(cb1, time.Second, time.Minute)
	cb1.OnModelRequest(0, 0)
	cb1.OnContent("hello")
	if snap := tracker.Snapshot("exec-1", 2); snap.Phase != "generating" || snap.StreamedBytes != 5 {
		t.Fatalf("after content = %+v", snap)
	}

	// Re-binding increments the epoch so stale callbacks from cb1 are ignored.
	cb2 := &llm.AgentCallbacks{}
	tracker.Bind(cb2, time.Second, time.Minute)
	cb1.OnContent("stale")
	if snap := tracker.Snapshot("exec-1", 2); snap.Phase != "preparing" || snap.StreamedBytes != 0 {
		t.Fatalf("stale callback mutated new epoch: %+v", snap)
	}
}

func TestTranscriptTrackerAndRetainSettledBounds(t *testing.T) {
	t.Parallel()
	var settled map[string]*TranscriptTracker
	var order []string
	for n := range MaxSettledTranscripts + 3 {
		var tr TranscriptTracker
		cb := &llm.AgentCallbacks{}
		tr.Bind(cb, "sess", "exec", n)
		cb.OnMessage(0, messages.ChatMessage{Role: messages.MessageRoleAssistant, Content: "hi"})
		RetainSettled(&settled, &order, string(rune('a'+n)), &tr)
	}
	if len(settled) != MaxSettledTranscripts || len(order) != MaxSettledTranscripts {
		t.Fatalf("retained len=%d order=%d, want %d", len(settled), len(order), MaxSettledTranscripts)
	}
	if _, evicted := settled["a"]; evicted {
		t.Fatal("oldest settled transcript was not evicted")
	}
	snap, ok := settled[order[len(order)-1]].Snapshot()
	if !ok || !snap.Settled || !snap.Incomplete || len(snap.Messages) != 1 {
		t.Fatalf("latest settled snapshot = %+v ok=%v", snap, ok)
	}
}
