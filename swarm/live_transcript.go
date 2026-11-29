package swarm

import (
	"github.com/alexschlessinger/pollytool/llm"
	"github.com/alexschlessinger/pollytool/messages"
	"github.com/alexschlessinger/pollytool/swarm/internal/live"
)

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
