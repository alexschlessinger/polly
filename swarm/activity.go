package swarm

import (
	"time"

	"github.com/alexschlessinger/pollytool/llm"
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
