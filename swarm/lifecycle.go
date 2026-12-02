package swarm

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/alexschlessinger/pollytool/messages"
	"github.com/alexschlessinger/pollytool/sessions"
	swarmstate "github.com/alexschlessinger/pollytool/swarm/internal/state"
)

// Lifecycle is the one activity vocabulary shared by members and the parent.
// It is derived from the execution record and the member's control on every
// read; nothing persists it.
type Lifecycle string

const (
	LifecycleIdle    Lifecycle = "idle"    // no execution, or a completed one
	LifecycleActive  Lifecycle = "active"  // queued or running
	LifecycleWaiting Lifecycle = "waiting" // parked until an addressed event
	LifecyclePaused  Lifecycle = "paused"  // continues only on an explicit decision
)

// MemberControl is the host's standing instruction for a member. It is the
// only member activity that persists; execution status carries the rest.
type MemberControl = swarmstate.MemberControl

const (
	MemberControlEnabled MemberControl = swarmstate.MemberControlEnabled
	MemberControlStopped MemberControl = swarmstate.MemberControlStopped
)

// AgentPresentation is what a view knows about an agent. Consumers decide on
// the typed fields; Display is for people. Every field is a scalar so a view
// can compare two presentations to detect a change.
type AgentPresentation struct {
	Lifecycle Lifecycle `json:"lifecycle"`
	// Busy is true for active and waiting agents.
	Busy bool `json:"busy"`
	// Outcome is the raw execution status, or "" without an execution.
	Outcome       string        `json:"outcome,omitempty"`
	Control       MemberControl `json:"control,omitempty"`
	StopReason    string        `json:"stopReason,omitempty"`
	Iterations    int           `json:"iterations,omitempty"`
	MaxIterations int           `json:"maxIterations,omitempty"`
	RetryPause    RetryPause    `json:"retryPause,omitzero"`
	TaskStatus    string        `json:"taskStatus,omitempty"`
	Deferred      bool          `json:"deferred"`
	Delivering    bool          `json:"delivering,omitempty"`
	// Attention marks open work that no execution is advancing.
	Attention bool   `json:"attention"`
	Workflow  string `json:"workflow,omitempty"`
	Detail    string `json:"detail,omitempty"`
	// Display is "<lifecycle>[ · <detail>][ · deferred]".
	Display string `json:"display"`
}

// DisplayLabel composes the label grammar shared by every agent view.
func DisplayLabel(lifecycle Lifecycle, detail string, deferred bool) string {
	label := string(lifecycle)
	if detail != "" {
		label += " · " + detail
	}
	if deferred {
		label += " · deferred"
	}
	return label
}

// ReadStateView observes a root's coordination state without constructing a
// runtime, repairing records, claiming a lease or reading private transcripts.
func ReadStateView(ctx context.Context, store sessions.CoordinationViewStore, rootID string) (*State, error) {
	return new(StateCache).ReadView(ctx, store, rootID)
}

// ExecutionWorkflow also supports pre-binding records for display only.
// Deferral authority always requires the host-authored Execution.Workflow.
func ExecutionWorkflow(s *State, e *Execution) string {
	if e == nil {
		return ""
	}
	if e.Workflow != "" {
		return e.Workflow
	}
	if m := s.Members[e.Member]; m != nil && m.Execution == e.ID && m.Controller != "" {
		return m.Controller
	}
	if e.Request.CallID != "" {
		for id, w := range s.Workflows {
			for _, step := range w.Steps {
				if step.Kind == "agent" && step.ID == e.Request.CallID {
					return id
				}
			}
		}
	}
	return ""
}

// workflowControlled reports whether a running workflow still owns an
// execution's progress. The parent hears about such work once, when the
// workflow reaches a terminal status; afterwards the member is an ordinary
// member again and its transitions and outcomes reach the parent directly.
// Only the host-authored Execution.Workflow counts, as for deferral.
func workflowControlled(s *State, e *Execution) bool {
	if e == nil || e.Workflow == "" {
		return false
	}
	w := s.Workflows[e.Workflow]
	return w != nil && w.Status == "running"
}

// memberControlled extends workflowControlled to the member record: a member
// reserved by a running workflow is controlled from the moment it is created,
// including the window before its first execution is recorded, so a parked
// parent does not wake on the workflow's own launches.
func memberControlled(s *State, m *Member) bool {
	if m == nil {
		return false
	}
	if workflowControlled(s, s.Executions[m.Execution]) {
		return true
	}
	if m.Controller == "" {
		return false
	}
	w := s.Workflows[m.Controller]
	return w != nil && w.Status == "running"
}

// memberLifecycle is a member's lifecycle and what qualifies it, from its own
// record and its execution alone.
func memberLifecycle(m *Member, e *Execution) (Lifecycle, string) {
	switch {
	case m.Control == MemberControlStopped:
		return LifecyclePaused, "stopped"
	case e == nil || e.Status == "completed":
		return LifecycleIdle, ""
	case e.Status == "queued":
		return LifecycleActive, "queued"
	case e.Status == "running":
		return LifecycleActive, ""
	case e.Status == "waiting":
		return LifecycleWaiting, ""
	case e.Status == "failed":
		return LifecyclePaused, "failed"
	case e.RetryPause != nil:
		return LifecyclePaused, "retry budget exhausted"
	case e.StopReason == messages.StopReasonMaxIterations:
		return LifecyclePaused, fmt.Sprintf("iteration limit (%d/%d)", e.Iterations, e.Request.MaxIterations)
	default:
		return LifecyclePaused, "interrupted"
	}
}

// MemberState derives a member's presentation. Reading never repairs records,
// accepts tasks or claims an execution.
func MemberState(s *State, m *Member) AgentPresentation {
	p := AgentPresentation{}
	if m == nil {
		return p
	}
	e := s.Executions[m.Execution]
	if e != nil {
		p.Outcome, p.Workflow, p.StopReason = e.Status, ExecutionWorkflow(s, e), string(e.StopReason)
		p.Iterations, p.MaxIterations = e.Iterations, e.Request.MaxIterations
		if e.RetryPause != nil {
			p.RetryPause = *e.RetryPause
		}
	}
	p.Control = m.Control
	open := false
	if t := s.Tasks[m.Task]; t != nil {
		p.TaskStatus, p.Deferred = TaskStatusIn(s, t), TaskDeferred(s, t)
		p.Delivering = deliveringTask(s, t) && !p.Deferred
		open = t.Status != "done" && t.Status != "canceled"
	}
	if p.Lifecycle, p.Detail = memberLifecycle(m, e); p.Lifecycle == LifecycleIdle {
		p.Detail = p.TaskStatus
	}
	p.Busy = p.Lifecycle == LifecycleActive || p.Lifecycle == LifecycleWaiting
	p.Attention = !p.Deferred && !p.Busy && !p.Delivering && open
	// A control hides the execution, not the work the member leaves behind.
	if p.Control != MemberControlEnabled && p.Attention && p.TaskStatus != "" {
		p.Detail += " · " + p.TaskStatus
	}
	p.Display = DisplayLabel(p.Lifecycle, p.Detail, p.Deferred)
	return p
}

// compactRoster is the roster a member's first prompt carries: counts, then
// the members working right now. Finished members are counted, not listed;
// swarm_read shows agent history and status on demand.
func compactRoster(s *State) string {
	// Every member is counted from its own record and execution; only the
	// listed ones, the first by id, get the full presentation.
	const listed = 32
	working, idle, paused := 0, 0, 0
	var first []string
	for id, m := range s.Members {
		switch lifecycle, _ := memberLifecycle(m, s.Executions[m.Execution]); lifecycle {
		case LifecycleActive, LifecycleWaiting:
			working++
			if at, _ := slices.BinarySearch(first, id); at < listed {
				if first = slices.Insert(first, at, id); len(first) > listed {
					first = first[:listed]
				}
			}
		case LifecyclePaused:
			paused++
		default:
			idle++
		}
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Roster at assignment start (use list_agents to refresh): %d members: %d working, %d idle, %d paused.\n", working+idle+paused, working, idle, paused)
	if working == 0 {
		b.WriteString("Working now: none.\n")
		return b.String()
	}
	b.WriteString("Working now:\n")
	for _, id := range first {
		m := s.Members[id]
		fmt.Fprintf(&b, "%s · %s · %s · task %s\n", agentName(m), m.Label, MemberState(s, m).Display, m.Task)
	}
	if working > len(first) {
		fmt.Fprintf(&b, "%d additional working members available through list_agents.\n", working-len(first))
	}
	return b.String()
}
