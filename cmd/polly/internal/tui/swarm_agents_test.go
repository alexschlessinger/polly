package tui

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/commands"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/engine"
	"strings"
	"testing"
	"time"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/turnfmt"
	"github.com/alexschlessinger/pollytool/llm"
	"github.com/alexschlessinger/pollytool/messages"
	"github.com/alexschlessinger/pollytool/sessions"
	"github.com/alexschlessinger/pollytool/swarm"
	"github.com/alexschlessinger/pollytool/tools"
	"github.com/alexschlessinger/pollytool/worktree"
)

func swarmTestRow(t *testing.T, m *replModel, callID string) *toolDisclosureRow {
	t.Helper()
	for _, record := range m.toolDisclosures.all() {
		for i := range record.rows {
			if record.rows[i].callID == callID {
				return &record.rows[i]
			}
		}
	}
	t.Fatalf("missing saved agent row %s", callID)
	return nil
}

func TestSwarmIterationPauseRendersReasonAndResumesThroughCommand(t *testing.T) {
	store := testOpenMemoryStore(t, nil)
	parent := testAcquireSession(t, store, "iteration-parent")
	registry := tools.NewToolRegistry(nil, tools.WithNativeTools(), tools.WithUnsafeNoSandbox())
	defer registry.Close()
	model := &scriptedStreamLLM{responses: []messages.ChatMessage{
		spawnTestToolCall("swarm_publish", `{"text":"saved review finding"}`),
		spawnTestReply("completed review"),
	}, failErr: errors.New("unexpected repeated model call")}
	runtime, err := swarm.New(swarm.Config{Store: store, Parent: parent, Registry: registry, OpenTools: tools.NativeOpenTools(registry), OpenWorktrees: engine.NativeWorktrees(registry), Client: model, Root: t.TempDir(), Directory: t.TempDir(), Agent: llm.AgentConfig{MaxIterations: 1}})
	if err != nil {
		t.Fatal(err)
	}
	defer runtime.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	result, err := runtime.Agent(ctx, "", swarm.AgentRequest{Task: "review", Label: "review tests", ReadOnly: true, Review: true, CallID: "review-call"})
	if !llm.IsIterationLimit(err) {
		t.Fatal(err)
	}
	s, err := runtime.State(ctx)
	if err != nil {
		t.Fatal(err)
	}
	m := newReplModel()
	call := agentCall("review-call", `{"label":"review tests","background":true}`)
	m.hydrateHistory([]messages.ChatMessage{{Role: messages.MessageRoleUser, Content: "review"}, {Role: messages.MessageRoleAssistant, ToolCalls: []messages.ChatMessageToolCall{call}}}, "iteration-parent")
	m.hydrateSwarmAgents(s)
	row := swarmTestRow(t, m, call.ID)
	want := "paused · iteration limit (1/1)"
	if row.agent.display() != want || row.agent.busy() || !strings.Contains(engine.SwarmInspectorText(s, nil, "members"), want) {
		t.Fatalf("pause not visible: %+v", row.agent)
	}
	command := &commands.ReplCommandContext{Ctx: ctx, State: &engine.ConversationState{Swarm: runtime}}
	reg := commands.NewReplCommandRegistry()
	commands.RegisterSwarmCommands(reg) // Exercise the retained, currently disabled command.
	for _, suffix := range []string{"", " 0", " -1", " nope", " 1 extra"} {
		_, _, err := reg.Dispatch("/swarm resume "+result.Session+suffix, command)
		if err == nil {
			t.Fatalf("invalid/unfunded continuation %q succeeded", suffix)
		}
	}
	if handled, _, err := reg.Dispatch("/swarm resume "+result.Session+" 1", command); err != nil || !handled {
		t.Fatalf("resume: handled=%v err=%v", handled, err)
	}
	for runtime.HasActive() {
		if ctx.Err() != nil {
			t.Fatal("command did not resume the member")
		}
		time.Sleep(time.Millisecond)
	}
	s, err = runtime.State(ctx)
	if err != nil {
		t.Fatal(err)
	}
	m.hydrateSwarmAgents(s)
	if row.agent.display() != "idle · awaiting review" || row.agent.viewID != result.Session || len(s.Executions) != 1 {
		t.Fatalf("continuation not reflected: %+v", row.agent)
	}
	for _, e := range s.Executions {
		if e.Iterations != 2 || e.Request.MaxIterations != 2 {
			t.Fatalf("command grant: %+v", e)
		}
	}
	if got := spawnOutcomeStatus(sessions.ReportPaused); got != "paused · iteration limit" {
		t.Fatalf("paused outcome labeled %q", got)
	}
}

func TestSwarmRowsFollowMemberLifecycleWithoutChildTabs(t *testing.T) {
	m := newReplModel()
	call := agentCall("review", `{"label":"review llm tests","background":true}`)
	result := messages.ChatMessage{Role: messages.MessageRoleTool, ToolCallID: call.ID, ToolName: call.Name, Content: "started"}
	result.SetToolSucceeded(true)
	m.hydrateHistory([]messages.ChatMessage{{Role: messages.MessageRoleUser, Content: "review"}, {Role: messages.MessageRoleAssistant, ToolCalls: []messages.ChatMessageToolCall{call}}, result}, "parent")
	row := swarmTestRow(t, m, call.ID)
	if row == nil || row.agent.display() != "unknown" {
		t.Fatal("fixture must exercise the old background-result gap")
	}
	member := &swarm.Member{ID: "member-id", Name: "reviewer", Execution: "execution", Task: "task"}
	execution := &swarm.Execution{ID: "execution", Member: member.ID, Request: swarm.AgentRequest{CallID: call.ID}, Status: "queued"}
	task := &swarm.Task{ID: "task", Status: "running"}
	s := &swarm.State{Members: map[string]*swarm.Member{member.ID: member}, Executions: map[string]*swarm.Execution{execution.ID: execution}, Tasks: map[string]*swarm.Task{task.ID: task}}
	for _, tc := range []struct {
		member, execution, task, want string
		active                        bool
	}{
		{"queued", "queued", "running", "active · queued", true},
		{"running", "running", "running", "active", true},
		{"waiting", "waiting", "running", "waiting", true},
		{"paused", "paused", "running", "paused · interrupted", false},
		{"paused", "failed", "blocked", "paused · failed", false},
		{"idle", "completed", "awaiting_review", "idle · awaiting review", false},
		{"idle", "completed", "changes_requested", "idle · changes requested", false},
		{"idle", "completed", "done", "idle · done", false},
		{"idle", "completed", "canceled", "idle · canceled", false},
	} {
		execution.Status, task.Status = tc.execution, tc.task
		m.hydrateSwarmAgents(s)
		if row.agent.display() != tc.want || row.agent.busy() != tc.active || row.agent.viewID != member.ID || row.agent.session != member.Name || !row.agent.attached {
			t.Fatalf("%s/%s/%s: %+v", tc.member, tc.execution, tc.task, row.agent)
		}
	}
	// A deleted ID cannot be rebound to a different member reusing the name or
	// call ID. Rendering never acquires a child session or an execution lease.
	delete(s.Members, member.ID)
	s.Members["replacement"] = &swarm.Member{ID: "replacement", Name: member.Name}
	execution.Member = "replacement"
	m.hydrateSwarmAgents(s)
	if row.agent.viewID != member.ID || row.agent.busy() {
		t.Fatal("saved row was rebound to a replacement identity")
	}
}

func TestSwarmRowsRejectAmbiguousCallIdentity(t *testing.T) {
	m := newReplModel()
	call := agentCall("same-call", `{"background":true}`)
	m.hydrateHistory([]messages.ChatMessage{{Role: messages.MessageRoleUser, Content: "review"}, {Role: messages.MessageRoleAssistant, ToolCalls: []messages.ChatMessageToolCall{call}}}, "parent")
	s := &swarm.State{Members: map[string]*swarm.Member{}, Executions: map[string]*swarm.Execution{}}
	for _, id := range []string{"first", "second"} {
		s.Members[id] = &swarm.Member{ID: id, Name: id}
		s.Executions[id] = &swarm.Execution{ID: id, Member: id, Request: swarm.AgentRequest{CallID: call.ID}}
	}
	m.hydrateSwarmAgents(s)
	row := swarmTestRow(t, m, call.ID)
	if row.agent.attached || row.agent.viewID != "" {
		t.Fatal("ambiguous call selected a member")
	}
}

func TestPausedAgentsAreNotCountedAsCompletedOrFailed(t *testing.T) {
	var counts turnfmt.AgentCounts
	counts.Add(swarm.AgentPresentation{Lifecycle: swarm.LifecyclePaused, Outcome: "paused", StopReason: string(messages.StopReasonMaxIterations)})
	counts.Add(swarm.AgentPresentation{Lifecycle: swarm.LifecycleActive, Busy: true})
	label := turnfmt.AgentSummaryLabel(counts.Total, counts.Running, counts.Failed, counts.Canceled, counts.Paused)
	if label != "1 agent running, 1 paused" {
		t.Fatalf("misleading aggregate: %q", label)
	}
	// Launch calls keep their own words; only they can be canceled.
	var local turnfmt.AgentCounts
	for _, word := range []string{"paused · iteration limit", "canceled", "denied", "done"} {
		local.AddOutcome(word, false)
	}
	if local.Total != 4 || local.Paused != 1 || local.Canceled != 1 || local.Failed != 1 || local.Running != 0 {
		t.Fatalf("launch outcome buckets: %+v", local)
	}
	err := tools.NewToolError("agent paused", "ITERATION_LIMIT")
	if status := turnfmt.ToolActivityOutcome(false, err); status != "paused · iteration limit" {
		t.Fatalf("live tool pause: %q", status)
	}
}

func TestSwarmTaskProgressAcrossViews(t *testing.T) {
	ctx := context.Background()
	r := newSwarmTestREPL(t, integrationModel(func(context.Context, *llm.CompletionRequest) messages.ChatMessage {
		return spawnTestReply("findings")
	}), nil)
	call := agentCall("review-call", `{"label":"review tests","background":true}`)
	result, err := r.state.Swarm.Agent(ctx, "", swarm.AgentRequest{Task: "review", Label: "review tests", ReadOnly: true, Review: true, CallID: call.ID})
	if err != nil {
		t.Fatal(err)
	}
	shared, err := r.state.Swarm.State(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// The cases below edit the display snapshot, so it is a copy: the
	// runtime's own readers share the state it returned.
	data, err := json.Marshal(shared)
	if err != nil {
		t.Fatal(err)
	}
	s := &swarm.State{}
	if err := json.Unmarshal(data, s); err != nil {
		t.Fatal(err)
	}
	member := s.Members[result.Session]
	execution, task := s.Executions[member.Execution], s.Tasks[member.Task]
	r.visibleTab().swarmSnapshot = s
	inline := newReplModel()
	inline.affordances.enabled = true
	inline.hydrateHistory([]messages.ChatMessage{{Role: messages.MessageRoleUser, Content: "review"}, {Role: messages.MessageRoleAssistant, ToolCalls: []messages.ChatMessageToolCall{call}}}, "parent-work")
	row := swarmTestRow(t, inline, call.ID)
	r.inspect(viewTarget{session: sessions.ViewTarget{ID: member.ID, Name: member.Name}})
	waitInspector(t, r, 180)
	r.model.mu.Lock()
	r.openSessionsPickerSelected(member.ID)
	picker := r.model.modal
	r.model.mu.Unlock()

	for _, tc := range []struct {
		name, member, execution, task, want, wantTask, agents string
		accepted, active                                      bool
	}{
		{"running", "running", "running", "running", "active", "running", "Agents · 1 running", false, true},
		{"accepted", "idle", "completed", "awaiting_review", "idle · integration pending", "integration pending", "Agents · 1 finished", true, false},
		{"unreviewed", "idle", "completed", "awaiting_review", "idle · awaiting review", "awaiting review", "Agents · 1 finished", false, false},
		{"released accepted", "released", "completed", "awaiting_review", "idle · integration pending", "integration pending", "Agents · 1 finished", true, false},
		{"released unreviewed", "released", "completed", "awaiting_review", "idle · awaiting review", "awaiting review", "Agents · 1 finished", false, false},
		{"done", "idle", "completed", "done", "idle · done", "done", "Agents · 1 finished", true, false},
		{"released done", "released", "completed", "done", "idle · done", "done", "Agents · 1 finished", true, false},
		{"conflicted", "idle", "completed", "awaiting_review", "idle · integration halted", "integration halted", "Agents · 1 finished", true, false},
		{"unchanged in conflict", "idle", "completed", "done", "idle · done", "done", "Agents · 2 finished", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Only this display snapshot changes: the runtime, lease, and IDs stay fixed.
			member.Control = swarm.MemberControlEnabled
			if tc.member == "released" {
				member.Context = ""
			}
			execution.Status, task.Status = tc.execution, tc.task
			task.Snapshot, task.AcceptedRevision = "candidate", 0
			if tc.accepted {
				task.AcceptedRevision = task.Revision
			}
			member.ReadOnly, task.Requirement = true, swarm.RequirementReviewed
			delete(s.Integrations, "merge")
			delete(s.Tasks, "other")
			delete(s.Members, "other")
			if tc.name == "conflicted" || tc.name == "unchanged in conflict" {
				member.ReadOnly, task.Requirement = false, swarm.RequirementApplied
				base := worktree.Snapshot{ID: "base", Tree: "base-tree", Commit: "base-commit", Source: "parent"}
				submitted := worktree.Snapshot{ID: "candidate", Tree: "changed-tree", Commit: "candidate-commit", Source: "child"}
				if tc.name == "unchanged in conflict" {
					submitted.Tree = base.Tree
				}
				task.StartingSnapshot = base.ID
				s.Snapshots[base.ID], s.Snapshots[submitted.ID] = &base, &submitted
				c := &swarm.IntegrationCandidate{ID: "merge", Run: task.Run, Status: "conflicted", Parent: base, Merged: submitted, Inputs: []swarm.IntegrationInput{{TaskReference: swarm.TaskReference{Task: task.ID, Revision: task.Revision}, Base: base, Submitted: submitted}}}
				if tc.name == "unchanged in conflict" {
					other := &swarm.Task{ID: "other", Run: task.Run, Owner: "other", Status: "awaiting_review", Requirement: swarm.RequirementApplied, Revision: 1, AcceptedRevision: 1, Snapshot: "changed", StartingSnapshot: base.ID}
					s.Tasks[other.ID], s.Members[other.Owner] = other, &swarm.Member{ID: other.Owner, Task: other.ID, Control: swarm.MemberControlEnabled}
					changed := worktree.Snapshot{ID: "changed", Tree: "changed-tree", Commit: "changed-commit", Source: "other"}
					s.Snapshots[changed.ID] = &changed
					c.Inputs = append(c.Inputs, swarm.IntegrationInput{TaskReference: swarm.TaskReference{Task: other.ID, Revision: other.Revision}, Base: base, Submitted: changed})
				}
				s.Integrations[c.ID] = c
			}
			inline.hydrateSwarmAgents(s)
			if row.agent.display() != tc.want || row.agent.busy() != tc.active || row.agent.viewID != member.ID {
				t.Fatalf("inline projection: %+v", row.agent)
			}
			if tc.name == "accepted" && len(inline.affordances.agents) != 1 {
				t.Fatal("acceptance before paint suppressed the completion cue")
			}
			r.model.mu.Lock()
			r.refreshSessionsPickerItems(r.sessionsPicker, picker, member.ID)
			item := pickerItem(t, picker, r.visibleTab().viewID())
			selected := pickerSelection(picker)
			agents, _ := r.agentsStatus()
			r.model.mu.Unlock()
			if strings.Contains(item.label, tc.want) || selected != r.visibleTab().viewID() {
				t.Fatalf("picker projection: %+v, selected=%s", item, selected)
			}
			if agents != tc.agents {
				t.Fatalf("status row = %q, want %q", agents, tc.agents)
			}
			header := r.inspectorHeader(180, 20, 0, 0)
			wantShort := agentShortPresentationStatus(swarm.MemberState(s, member), false)
			if !strings.HasSuffix(headerTitle(header.text), "  "+wantShort) || !headerButton(header.buttons, "stop").Empty() != tc.active {
				t.Fatalf("inspector projection: %s", header.text)
			}
			if text := engine.SwarmInspectorText(s, nil, "members"); !strings.Contains(text, "review tests — "+tc.want) || !strings.Contains(text, "Execution: "+tc.execution) {
				t.Fatalf("member inspector: %s", text)
			}
			text := engine.SwarmInspectorText(s, nil, "tasks")
			if !strings.HasPrefix(text, tc.wantTask+" · revision ") || !strings.Contains(text, "Acceptance criteria: "+task.Criteria) {
				t.Fatalf("task inspector: %s", text)
			}
			if strings.Contains(text, "Accepted revision:") != tc.accepted {
				t.Fatalf("task acceptance missing or fabricated: %s", text)
			}
			if len(r.tabs) != 1 || r.visibleTab().state.Swarm == nil {
				t.Fatal("projection acquired a child runtime or changed the parent")
			}
		})
	}
}

func TestSwarmOpenRunDistinguishesActiveExecutionsFromPendingTasks(t *testing.T) {
	s := &swarm.State{
		Runs: map[string]*swarm.Run{"current": {ID: "current", Status: "running", Starts: 4, Limit: 256}},
		Executions: map[string]*swarm.Execution{
			"finished": {Run: "current", Status: "completed"},
			"old":      {Run: "old", Status: "running"},
		},
		Tasks: map[string]*swarm.Task{
			"pending":  {Run: "current", Status: "awaiting_review", Revision: 2, AcceptedRevision: 2, Snapshot: "candidate"},
			"done":     {Run: "current", Status: "done"},
			"canceled": {Run: "current", Status: "canceled"},
			"old":      {Run: "old", Status: "awaiting_review"},
		},
	}
	text := engine.SwarmInspectorText(s, nil, "members")
	if !strings.Contains(text, "open · active executions: 0 · pending tasks: 1 · 4 / 256 logical executions") {
		t.Fatalf("open run looked like running agents: %s", text)
	}
	for _, status := range []string{"queued", "running", "waiting"} {
		s.Executions[status] = &swarm.Execution{Run: "current", Status: status}
	}
	if text = engine.SwarmInspectorText(s, nil, "members"); !strings.Contains(text, "open · active executions: 3 · pending tasks: 1") {
		t.Fatalf("active execution count: %s", text)
	}
	s.Runs["current"].Status = "completed"
	for _, e := range s.Executions {
		e.Status = "completed"
	}
	s.Tasks["pending"].Status = "done"
	if text = engine.SwarmInspectorText(s, nil, "members"); !strings.Contains(text, "completed · active executions: 0 · pending tasks: 0") {
		t.Fatalf("closed run: %s", text)
	}
}
