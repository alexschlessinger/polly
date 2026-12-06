package backend

import (
	"context"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/engine"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/turnui"
	"slices"
	"strings"
	"time"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/style"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/turnfmt"
	"github.com/alexschlessinger/pollytool/control"
	"github.com/alexschlessinger/pollytool/messages"
	"github.com/alexschlessinger/pollytool/subagent"
)

// The agents of a backend's session. The backend runs its children itself;
// polly shows them from what it says: the rows `agents` gives of a root's
// children (the Agents inspector), and, while a turn runs, its children's
// events, which say whose spawn_agent row each is.

// remoteAgentRoster is a root tab's children, as their rows last said. It
// is owned by the event loop; a refresh runs in the background and posts.
type RemoteAgentRoster struct {
	Since     uint64
	Rows      map[control.ID]control.Row
	Order     []control.ID
	Loading   bool
	RefreshAt time.Time
	// finals are the children that ended, whose final row was read.
	Finals map[control.ID]bool
}

// remoteRosterEvery is how often a root's children are asked after while
// something of them may be moving, and remoteRosterIdle when nothing is.
const (
	RemoteRosterEvery = time.Second
	RemoteRosterIdle  = 10 * time.Second
)

func (r *RemoteAgentRoster) Running() bool {
	for _, row := range r.Rows {
		if row.Running() {
			return true
		}
	}
	return false
}

// childRows asks for a window of a root's latest children, and the final
// rows of those that ended since they were last seen running.
func (b *RemoteBackend) childRows(ctx context.Context, parent control.ID, since uint64, ended []control.ID) (control.Rows, []control.Row, error) {
	c, err := b.StoreClient(ctx)
	if err != nil {
		return control.Rows{}, nil, err
	}
	offset := int64(-control.AgentsMost)
	rows, err := c.Agents(ctx, control.AgentsReq{Parent: parent, Offset: &offset, Limit: control.AgentsMost, Since: since})
	if err != nil {
		return control.Rows{}, nil, err
	}
	var finals []control.Row
	over := append(slices.Clone(rows.Over), ended...)
	slices.Sort(over)
	over = slices.Compact(over)
	if len(over) > control.AgentsMost {
		over = over[:control.AgentsMost]
	}
	if len(over) > 0 {
		if byID, err := c.Agents(ctx, control.AgentsReq{IDs: over}); err == nil {
			for _, row := range byID.Rows {
				if !row.Running() {
					finals = append(finals, row)
				}
			}
		}
	}
	return rows, finals, nil
}

// remoteRowStatus is a child row's short status as the agents list shows one.
func RemoteRowStatus(row control.Row) string {
	switch row.State {
	case control.StateRunning:
		if row.Phase != "" {
			return row.Phase
		}
		return "running"
	case control.StateCancelled:
		return "canceled"
	case "":
		return "starting"
	}
	return row.State
}

func RemoteRowGlyph(row control.Row) (glyph, color string) {
	switch row.State {
	case control.StateRunning:
		return "●", "run"
	case control.StateFailed:
		return "✗", "err"
	case control.StateDone:
		return "✓", "ok"
	default:
		return "·", "muted"
	}
}

func Style1Line(text string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(text), "\n")
	return style.Truncate(line, 80)
}

// remoteAgentLinker is the part of a turn's UI that links a backend child
// to the spawn_agent row that made it, and shows what it does.
type remoteAgentLinker interface {
	RemoteAgentActivity(callID, session, live string)
}

// remoteChildren follows a backend turn's children: which spawn_agent call
// made each (by its label, else in spawn order), and what each does.
type remoteChildren struct {
	Calls   []messages.ChatMessageToolCall
	byChild map[control.ID]string
	taken   map[string]bool
	labels  map[string]string
	// seen is how far each child's reply has been told, by kind of text.
	seen map[control.ID]map[string]uint64
}

func NewRemoteChildren() *remoteChildren {
	return &remoteChildren{byChild: map[control.ID]string{}, taken: map[string]bool{}, labels: map[string]string{}, seen: map[control.ID]map[string]uint64{}}
}

// fresh is the part of a child's delta not told before. A watcher that came
// late is told a reply from where it was, as the root's is (see
// remoteTurnView.delta), and text counted twice would inflate the child's
// tokens.
func (c *remoteChildren) Fresh(child control.ID, d control.Delta) string {
	if d.Last {
		delete(c.seen, child)
		return ""
	}
	seen := c.seen[child]
	if seen == nil {
		seen = map[string]uint64{}
		c.seen[child] = seen
	}
	text, _ := freshDeltaText(seen, d)
	return text
}

// spawned notes a spawn_agent call as it starts.
func (c *remoteChildren) spawned(call messages.ChatMessageToolCall) {
	if call.Name != subagent.ToolName {
		return
	}
	c.Calls = append(c.Calls, call)
	label, _ := engine.SpawnCallLabel(call)
	c.labels[call.ID] = label
}

// callOf is the spawn_agent call that made child, labeled label.
func (c *remoteChildren) callOf(child control.ID, label string) string {
	if call, ok := c.byChild[child]; ok {
		return call
	}
	pick := ""
	for _, call := range c.Calls {
		if c.taken[call.ID] {
			continue
		}
		if label != "" && c.labels[call.ID] == label {
			pick = call.ID
			break
		}
		if pick == "" {
			pick = call.ID
		}
	}
	if pick != "" {
		c.byChild[child] = pick
		c.taken[pick] = true
	}
	return pick
}

// event shows a child's event on its row and feeds its usage/throughput into
// the turn aggregate.
func (c *remoteChildren) event(ui turnui.TurnUI, agg *turnfmt.Aggregate, ev control.Event) {
	if ev.Parent == "" {
		return
	}
	agentID := string(ev.Agent)
	switch {
	case ev.Delta != nil:
		text := c.Fresh(ev.Agent, *ev.Delta)
		if ev.Delta.Last {
			agg.MemberPauseGen(agentID)
		} else if text != "" {
			agg.MemberStreamed(agentID, text)
		}
	case ev.Message != nil:
		agg.MemberPauseGen(agentID)
		if ev.Message.Usage != nil && ev.Message.Usage.TokensReported {
			agg.MemberIteration(agentID, int(ev.Message.Usage.InputTokens), int(ev.Message.Usage.OutputTokens), turnfmt.Cost{})
		}
	case ev.Tool != nil && ev.Tool.State == "start":
		agg.MemberPauseGen(agentID)
	case ev.Notice != nil && ev.Notice.Kind == "retry" && ev.Notice.Waiting:
		agg.MemberPauseGen(agentID)
	case ev.Notice != nil && ev.Notice.Kind == "summary" && ev.Notice.Usage != nil:
		agg.MemberCompaction(agentID, int(ev.Notice.Usage.InputTokens), int(ev.Notice.Usage.OutputTokens), turnfmt.Cost{})
	case ev.End != nil:
		agg.MemberPauseGen(agentID)
	}
	linker, ok := ui.(remoteAgentLinker)
	if !ok {
		return
	}
	call := c.callOf(ev.Agent, ev.Label)
	if call == "" {
		return
	}
	switch {
	case ev.Delta != nil && !ev.Delta.Last && ev.Delta.Text != "":
		if ev.Delta.Kind == control.TextReasoning {
			linker.RemoteAgentActivity(call, "", "thinking")
		} else if ev.Delta.Kind == control.TextAnswer {
			linker.RemoteAgentActivity(call, "", "writing")
		}
	case ev.Tool != nil && ev.Tool.State == "start":
		live := ev.Tool.Name
		if ev.Tool.Summary != "" {
			live += " " + Style1Line(ev.Tool.Summary)
		}
		linker.RemoteAgentActivity(call, "", live)
	case ev.Notice != nil && ev.Notice.Kind == "retry" && ev.Notice.Waiting:
		linker.RemoteAgentActivity(call, "", "retrying")
	}
}

// result links a spawn_agent call's row to the session its result names.
func (c *remoteChildren) result(ui turnui.TurnUI, call messages.ChatMessageToolCall, content string) {
	if call.Name != subagent.ToolName {
		return
	}
	if linker, ok := ui.(remoteAgentLinker); ok {
		if name := control.SpawnedSession(content); name != "" {
			linker.RemoteAgentActivity(call.ID, name, "")
		}
	}
}
