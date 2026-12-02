package swarm

import (
	"time"

	"github.com/alexschlessinger/pollytool/llm"
	"github.com/alexschlessinger/pollytool/messages"
	"github.com/alexschlessinger/pollytool/swarm/internal/live"
)

// LiveToolActivity identifies an executing call, without retaining its output.
// Started is when the batch was observed, before parallel execution began.
type LiveToolActivity = live.ToolActivity

// LiveActivity is a read-only, in-memory snapshot of an invocation. It carries
// no generated prose, reasoning or tool output and is never written to
// coordination state per chunk. Match Execution and Generation before combining
// it with persisted state.
type LiveActivity = live.Activity

type liveActivity = live.ActivityTracker

// LiveActivities returns independent copies; callers never acquire child
// session leases or change execution ownership to inspect activity.
func (r *Runtime) LiveActivities() map[string]LiveActivity {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make(map[string]LiveActivity, len(r.active))
	for member, i := range r.active {
		out[member] = i.activity.Snapshot(i.id, i.generation)
	}
	return out
}

func (i *invocation) bindActivity(cb *llm.AgentCallbacks, stall, deadline time.Duration) {
	i.activity.Bind(cb, stall, deadline)
}

const (
	liveTranscriptMessages = live.MaxTranscriptMessages
	liveTranscriptBytes    = live.MaxTranscriptBytes
	liveMessageBytes       = live.MaxMessageBytes
	liveMessageItems       = live.MaxMessageItems
	liveSettledTranscripts = live.MaxSettledTranscripts
)

// LiveTranscript is a bounded, display-only tail, never model history or replay
// authority. See live.Transcript for the full display protocol.
type LiveTranscript = live.Transcript

type (
	liveTranscript    = live.TranscriptTracker
	transcriptBinding = live.TranscriptBinding
)

func boundedLiveMessage(input messages.ChatMessage) (messages.ChatMessage, int, bool) {
	return live.BoundedMessage(input)
}

// LiveTranscript neither acquires a session lease nor changes execution
// ownership. Finished invocations retain at most 16 bounded, frozen snapshots;
// a newer invocation supersedes the old one. A reader seeing disappearance or
// settlement must refresh saved history before retiring its previous frame.
func (r *Runtime) LiveTranscript(memberID string) (LiveTranscript, bool) {
	r.mu.Lock()
	var tracker *liveTranscript
	if i := r.active[memberID]; i != nil {
		tracker = &i.transcript
	} else {
		tracker = r.settledTranscripts[memberID]
	}
	r.mu.Unlock()
	return tracker.Snapshot()
}

// Called under r.mu, before removing the active invocation. It retains the
// final handoff even when the last polling tick preceded the final checkpoint.
func (r *Runtime) settleTranscript(i *invocation) {
	live.RetainSettled(&r.settledTranscripts, &r.settledOrder, i.member, &i.transcript)
}

func (i *invocation) bindTranscript(cb *llm.AgentCallbacks, sessionID string) *transcriptBinding {
	return i.transcript.Bind(cb, sessionID, i.id, i.generation)
}
