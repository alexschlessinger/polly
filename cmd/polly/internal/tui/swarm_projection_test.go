package tui

import (
	"context"
	"fmt"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/appconfig"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/engine"
	"strings"
	"testing"
	"time"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/style"
	"github.com/alexschlessinger/pollytool/llm"
	"github.com/alexschlessinger/pollytool/messages"
	"github.com/alexschlessinger/pollytool/swarm"
	"github.com/alexschlessinger/pollytool/workflow"
	ui "github.com/metaspartan/gotui/v5"
)

func projectedAgentRows(m *replModel) map[string][]*agentActivity {
	rows := map[string][]*agentActivity{}
	for _, record := range m.toolDisclosures.all() {
		for _, row := range record.rows {
			if row.agent != nil && row.agent.viewID != "" {
				rows[row.agent.viewID] = append(rows[row.agent.viewID], row.agent)
			}
		}
	}
	return rows
}

func TestWorkflowAgentLabelUsesTaskBrief(t *testing.T) {
	const brief = "Reviewing code in packages: llm, agent"
	for _, tc := range []struct {
		name, label, executionBrief, taskBrief, want string
	}{
		{"execution brief", "", brief, "", brief},
		{"explicit label", "Code review", brief, brief, "Code review"},
		{"saved task brief", "", "", brief, brief},
		{"missing brief", "", "", "", "agent-234252345"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newReplModel()
			s := &swarm.State{
				Members:    map[string]*swarm.Member{"member": {ID: "member", Name: "agent-234252345", Label: tc.label, Execution: "execution", Task: "task"}},
				Tasks:      map[string]*swarm.Task{"task": {ID: "task", Description: tc.taskBrief}},
				Executions: map[string]*swarm.Execution{"execution": {ID: "execution", Member: "member", Request: swarm.AgentRequest{CallID: "step", Task: tc.executionBrief}}},
				Workflows:  map[string]*workflow.Report{"workflow": {ID: "workflow", Name: "Review", Steps: []workflow.Step{{Operation: workflow.Operation{ID: "step", Kind: "agent"}}}}},
			}
			for range 2 {
				m.projectSwarmAgents(s)
				for range 2 {
					rows := projectedAgentRows(m)["member"]
					if len(rows) != 1 || rows[0].label != tc.want || rows[0].workflowID != "workflow" {
						t.Fatalf("workflow rows = %+v, want label %q", rows, tc.want)
					}
					m.hydrateSwarmAgents(s)
				}
				m.hydrateHistory(nil, "parent")
			}
		})
	}
}

func TestSwarmProjectionGroupsWorkflowMembersAndPreservesDirectRows(t *testing.T) {
	m := newReplModel()
	direct := agentCall("direct", `{"label":"direct reviewer"}`)
	workflowCall := messages.ChatMessageToolCall{ID: "workflow-call", Name: "workflow_run", Arguments: `{}`}
	m.hydrateHistory([]messages.ChatMessage{{Role: messages.MessageRoleUser, Content: "review"}, {Role: messages.MessageRoleAssistant, ToolCalls: []messages.ChatMessageToolCall{direct, workflowCall}}}, "parent")
	launch := m.currentToolDisclosure()
	// Hydrated history need not retain the live turn pointer.
	for _, record := range m.toolDisclosures.all() {
		for _, row := range record.rows {
			if row.callID == workflowCall.ID {
				launch = record
			}
		}
	}
	if launch == nil {
		t.Fatal("missing workflow launch disclosure")
	}
	s := &swarm.State{Members: map[string]*swarm.Member{}, Executions: map[string]*swarm.Execution{}, Workflows: map[string]*workflow.Report{
		"workflow": {ID: "workflow", CallID: workflowCall.ID, Name: "review change", Steps: []workflow.Step{
			{Operation: workflow.Operation{ID: "workflow/1", Kind: "agent"}},
			{Operation: workflow.Operation{ID: "workflow/2", Kind: "agent"}},
			{Operation: workflow.Operation{ID: "workflow/3", Kind: "agent"}},
		}},
	}}
	for _, id := range []string{"direct", "worker-a", "worker-b", "typed"} {
		s.Members[id] = &swarm.Member{ID: id, Name: id, Label: id, Execution: id}
	}
	for id, call := range map[string]string{"direct": "direct", "worker-a": "workflow/1", "worker-b": "workflow/2", "typed": ""} {
		s.Executions[id] = &swarm.Execution{ID: id, Member: id, Request: swarm.AgentRequest{CallID: call}}
	}
	// Continuation steps belong to the same member and must not duplicate it.
	s.Executions["continued"] = &swarm.Execution{ID: "continued", Member: "worker-a", Request: swarm.AgentRequest{CallID: "workflow/3"}}
	for range 3 {
		m.hydrateSwarmAgents(s)
	}
	rows := projectedAgentRows(m)
	if len(rows) != 4 {
		t.Fatalf("member rows=%v", rows)
	}
	for id, agents := range rows {
		if len(agents) != 1 {
			t.Errorf("member %s has %d rows", id, len(agents))
		}
	}
	if m.toolDisclosures.count() != 2 {
		t.Fatalf("expected original launch and typed disclosure, got %d", m.toolDisclosures.count())
	}
	if len(ordinaryToolRows(launch.rows)) != 1 {
		t.Fatal("projected agents inflated the tool count")
	}
	if rows["direct"][0].label != "direct reviewer" {
		t.Fatal("direct launch label changed")
	}
	for _, id := range []string{"worker-a", "worker-b"} {
		found := false
		for _, row := range launch.rows {
			found = found || row.agent != nil && row.agent.viewID == id
		}
		if !found {
			t.Fatalf("%s not attached to workflow launch", id)
		}
	}
	m.setLineOpenOf(launch, true)
	detail, links := m.agentDetail([]int64{launch.id}, 32, "  ")
	if strings.Count(plainStyledText(detail), "Workflow · review change") != 1 || len(links) < 3 {
		t.Fatalf("workflow group or links missing: %s, %+v", detail, links)
	}
	visual := style.VisualRows(detail, ui.StyleClear, 32)
	for _, link := range links {
		if link.Y >= len(visual) {
			t.Fatalf("agent link outside wrapped detail: %+v", link)
		}
	}
	// Queued approvals and updated usage use the same rows as direct launches.
	m.approvalQueue = []*approvalState{{requester: "worker-a"}}
	in, out := 123, 45
	s.Executions["worker-a"].Usage = swarm.Usage{InputTokens: &in, OutputTokens: &out}
	m.hydrateSwarmAgents(s)
	a := rows["worker-a"][0]
	if a.display() != "approval needed" || !a.approval || a.inputTokens != 123 || a.outputTokens != 45 {
		t.Fatalf("live projection: %+v", a)
	}
}

func TestSwarmProjectionRestoresMembersWithoutToolHistoryAndKeepsStreaming(t *testing.T) {
	m := newReplModel()
	m.appendAssistant("answer in progress")
	current := m.currentAssistant
	s := &swarm.State{Members: map[string]*swarm.Member{"member": {ID: "member", Name: "renamable"}}}
	m.hydrateSwarmAgents(s)
	m.appendAssistant(" continues")
	m.renderPendingMarkdown()
	if m.currentAssistant != current || !strings.Contains(m.transcript[current].text, "answer in progress continues") {
		t.Fatalf("member projection split the parent reply: current=%d previous=%d transcript=%+v", m.currentAssistant, current, m.transcript)
	}
	if len(projectedAgentRows(m)["member"]) != 1 {
		t.Fatal("missing member without tool history")
	}
	view := viewState{}
	for _, record := range m.toolDisclosures.all() {
		m.setLineOpenOf(record, true)
	}
	rememberViewSections(m, &view)
	s.Members["member"].Name = "renamed"
	s.Members["member"].Context = ""
	m.hydrateSwarmAgents(s)
	a := projectedAgentRows(m)["member"][0]
	if a.session != "renamed" || a.display() != "idle" || a.busy() {
		t.Fatalf("member update: %+v", a)
	}
	m.hydrateHistory(nil, "parent")
	m.hydrateSwarmAgents(s)
	applyViewSections(m, view)
	if len(projectedAgentRows(m)["member"]) != 1 {
		t.Fatal("restored member missing or duplicated")
	}
	for _, record := range m.toolDisclosures.all() {
		if !m.lineOpenOf(record) {
			t.Fatal("restored member lost its inspector disclosure state")
		}
	}
}

func TestSwarmProjectionKeepsInterleavedWorkflowsGrouped(t *testing.T) {
	withDisplayTTY(t)
	r := newManagedREPL(&appconfig.Config{}, "parent", 0, 0)
	m := r.model
	m.beginTurn("review")
	tui := &gotuiTurnUI{repl: r, model: m, config: r.config, turnID: m.turnID}
	tui.AppendToolStart([]messages.ChatMessageToolCall{
		{ID: "first", Name: "workflow_start"}, {ID: "second", Name: "workflow_start"},
	})
	s := &swarm.State{Members: map[string]*swarm.Member{}, Executions: map[string]*swarm.Execution{}, Workflows: map[string]*workflow.Report{}}
	add := func(id, group string) {
		s.Members[id] = &swarm.Member{ID: id, Name: id}
		s.Executions[id] = &swarm.Execution{Member: id, Request: swarm.AgentRequest{CallID: id}}
		s.Workflows[group].Steps = append(s.Workflows[group].Steps, workflow.Step{Operation: workflow.Operation{ID: id, Kind: "agent"}})
		m.hydrateSwarmAgents(s)
	}
	s.Workflows["first"] = &workflow.Report{ID: "first", CallID: "first", Name: "first [review]"}
	s.Workflows["second"] = &workflow.Report{ID: "second", CallID: "second", Name: "second review"}
	add("one", "first")
	lateCall := messages.ChatMessageToolCall{ID: "late", Name: "read_file"}
	tui.AppendToolStart([]messages.ChatMessageToolCall{lateCall})
	add("two", "second")
	add("three", "first")
	if got := m.turnToolCallCount(); got != 3 {
		t.Fatalf("projected members inflated execution count to %d", got)
	}
	_, lastTool := m.toolDisclosureRowForCall("")
	if lastTool == nil || lastTool.callID != lateCall.ID {
		t.Fatal("tool media fallback selected a projected member")
	}
	tui.AppendToolEnd(lateCall, "contents", time.Millisecond, nil)
	_, lastTool = m.toolDisclosureRowForCall(lateCall.ID)
	if !lastTool.settled {
		t.Fatal("late workflow member displaced an active tool row")
	}
	// The launches are one chunk and the later read another. A member is
	// listed with the call that launched its workflow, whichever batch was
	// newest when the swarm reported it.
	blocks := activityBlocks(m, 120)
	if len(blocks) != 1 || len(blocks[0].chunks) != 2 {
		t.Fatalf("workflow launches and the later read want one line of two chunks: %+v", blocks)
	}
	if got := plainStyledText(blocks[0].text); got != "▸ 3 agents\n▸ Read a file" {
		t.Fatalf("folded headers = %q", got)
	}
	expandLines(m, nil)
	text := strings.Join(transcriptRowsText(m.transcriptRows(120)), "\n")
	if strings.Count(text, "Workflow · first [review]") != 1 || strings.Count(text, "Workflow · second review") != 1 {
		t.Fatalf("workflow headings repeated or escaped incorrectly:\n%s", text)
	}
	at := func(want string) int {
		t.Helper()
		i := strings.Index(text, want)
		if i < 0 {
			t.Fatalf("no %q in:\n%s", want, text)
		}
		return i
	}
	first, second, read := at("Workflow · first [review]"), at("Workflow · second review"), at("▾ Read a file")
	if one, two, three := at("· one"), at("· two"), at("· three"); !(first < one && one < three && three < second && second < two && two < read) {
		t.Fatalf("a member appeared outside its workflow or its launch's chunk:\n%s", text)
	}
}

func TestTypedAndWorkflowLaunchesExposeClickableMemberRows(t *testing.T) {
	withDisplayTTY(t)
	release := make(chan struct{})
	r := newSwarmTestREPL(t, integrationModel(func(ctx context.Context, _ *llm.CompletionRequest) messages.ChatMessage {
		select {
		case <-release:
		case <-ctx.Done():
		}
		return spawnTestReply("done")
	}), nil)
	defer close(release)
	r.runTabCommand("/spawn --read-only inspect typed work")
	runUITask(t, r)
	if len(projectedAgentRows(r.model)) != 1 {
		t.Fatal("typed launch did not show an agent row immediately")
	}
	call := messages.ChatMessageToolCall{ID: "workflow-launch", Name: "workflow_start", Arguments: `{}`}
	tui := &gotuiTurnUI{repl: r, model: r.model, config: r.config}
	tui.AppendToolStart([]messages.ChatMessageToolCall{call})
	source := `polly.defineWorkflow({name:"parallel review",inputSchema:polly.schema.object({}),async run(){return await polly.parallel(["one","two"], label=>polly.agent({task:"review "+label,label,readOnly:true,tools:[]}));}});`
	id, err := r.state.Swarm.StartWorkflow(engine.WithToolCall(context.Background(), call), source, map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	var state *swarm.State
	deadline := time.After(5 * time.Second)
	for {
		state, err = r.state.Swarm.State(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if len(state.Members) == 3 {
			break
		}
		select {
		case <-deadline:
			t.Fatal("workflow members did not start")
		case <-time.After(time.Millisecond):
		}
	}
	if state.Workflows[id].CallID != call.ID {
		t.Fatal("workflow launch provenance was not saved")
	}
	r.model.mu.Lock()
	r.model.hydrateSwarmAgents(state)
	rows := projectedAgentRows(r.model)
	if len(rows) != 3 {
		r.model.mu.Unlock()
		t.Fatalf("only %d of 3 members are visible", len(rows))
	}
	var recordID int64
	var memberID string
	for _, record := range r.model.toolDisclosures.all() {
		for _, row := range record.rows {
			if row.agent != nil && row.agent.workflowID == id {
				recordID = record.id
				memberID = row.agent.viewID
				r.model.setLineOpenOf(record, true)
			}
		}
	}
	_, links := r.model.agentDetail([]int64{recordID}, 120, "  ")
	if len(links) == 0 {
		r.model.mu.Unlock()
		t.Fatal("workflow member has no inspector link")
	}
	link := links[0]
	memberID = r.model.toolDisclosures.get(link.recordID).rows[link.rowIndex].agent.viewID
	if !r.inspectAgent(r.model, tabViewTarget(r.visibleTab()), link) {
		r.model.mu.Unlock()
		t.Fatal("workflow member link did not open")
	}
	r.model.mu.Unlock()
	waitInspector(t, r, 140)
	if got := r.workspace().inspector.current.info.ID; got != memberID {
		t.Fatalf("inspected %s, wanted %s", got, memberID)
	}
	if len(r.tabs) != 1 {
		t.Fatal("inspecting a member created an execution tab")
	}
	// Reopening the parent hydrates members even when its saved transcript
	// contains no spawn tool calls (as with these command-driven launches).
	_, restored, err := r.newTabModelContext(context.Background(), r.state)
	if err != nil {
		t.Fatal(err)
	}
	if got := len(projectedAgentRows(restored)); got != 3 {
		t.Fatalf("restored parent exposes %d of 3 members", got)
	}
}

func TestResumeLeavesAgentsLaunchedBeforeTheWindowUndrawn(t *testing.T) {
	spawn := agentCall("spawn-call", `{"label":"scout"}`)
	run := messages.ChatMessageToolCall{ID: "workflow-call", Name: "workflow_run", Arguments: `{}`}
	history := []messages.ChatMessage{
		{Role: messages.MessageRoleUser, Content: "take a package tour"},
		{Role: messages.MessageRoleAssistant, ToolCalls: []messages.ChatMessageToolCall{spawn, run}},
		{Role: messages.MessageRoleTool, ToolCallID: spawn.ID, ToolName: spawn.Name, Content: "started"},
		{Role: messages.MessageRoleTool, ToolCallID: run.ID, ToolName: run.Name, Content: "started"},
		{Role: messages.MessageRoleAssistant, Content: "agents are touring"},
		agentLaunchMarker(agentLaunch{CallID: "spawn-early", Label: "early"}),
	}
	for i := range resumedTurnLimit {
		history = append(history,
			messages.ChatMessage{Role: messages.MessageRoleUser, Content: fmt.Sprintf("question %d", i)},
			messages.ChatMessage{Role: messages.MessageRoleAssistant, Content: fmt.Sprintf("answer %d", i)},
		)
	}
	s := &swarm.State{Members: map[string]*swarm.Member{}, Executions: map[string]*swarm.Execution{}, Workflows: map[string]*workflow.Report{
		"workflow": {ID: "workflow", CallID: run.ID, Name: "tour", Steps: []workflow.Step{{Operation: workflow.Operation{ID: "workflow/1", Kind: "agent"}}}},
	}}
	// legacy is a /spawn from before launches were recorded: history holds
	// nothing of it, so it keeps its standalone row.
	for id, call := range map[string]string{"scout": spawn.ID, "worker": "workflow/1", "early": "spawn-early", "legacy": ""} {
		s.Members[id] = &swarm.Member{ID: id, Name: id, Label: id, Execution: id}
		s.Executions[id] = &swarm.Execution{ID: id, Member: id, Request: swarm.AgentRequest{CallID: call}}
	}
	m := newReplModel()
	m.hydrateHistory(history, "parent")
	for range 2 {
		m.hydrateSwarmAgents(s)
	}
	if rows := projectedAgentRows(m); len(rows) != 1 || len(rows["legacy"]) != 1 {
		t.Fatalf("agent rows = %v, want only the unrecorded launch", rows)
	}
}

func TestResumeDrawsTypedLaunchesWhereTheyHappened(t *testing.T) {
	// Token counts give each settled turn a trailer to be placed against.
	usage := map[string]any{messages.MetadataKeyInputTokens: 1200, messages.MetadataKeyOutputTokens: 40}
	history := []messages.ChatMessage{
		{Role: messages.MessageRoleUser, Content: "alpha"},
		{Role: messages.MessageRoleAssistant, Content: "reply one", Metadata: usage},
		agentLaunchMarker(agentLaunch{CallID: "spawn-between", Label: "between turns"}),
		{Role: messages.MessageRoleUser, Content: "beta"},
		agentLaunchMarker(agentLaunch{CallID: "spawn-during", Label: "during a turn", DuringTurn: true}),
		{Role: messages.MessageRoleAssistant, Content: "reply two", Metadata: usage},
	}
	m := newReplModel()
	m.hydrateHistory(history, "parent")
	m.renderPendingMarkdown()
	s := &swarm.State{Members: map[string]*swarm.Member{}, Executions: map[string]*swarm.Execution{}}
	for id, call := range map[string]string{"between": "spawn-between", "during": "spawn-during"} {
		s.Members[id] = &swarm.Member{ID: id, Name: id, Label: id + " agent", Execution: id}
		s.Executions[id] = &swarm.Execution{ID: id, Member: id, Request: swarm.AgentRequest{CallID: call}}
	}
	for range 2 {
		m.hydrateSwarmAgents(s)
	}
	rows := projectedAgentRows(m)
	if len(rows) != 2 || len(rows["between"]) != 1 || len(rows["during"]) != 1 || m.toolDisclosures.count() != 2 {
		t.Fatalf("agent rows = %v across %d disclosures, want each launch bound once", rows, m.toolDisclosures.count())
	}
	if rows["between"][0].label != "between agent" {
		t.Fatalf("launch row label = %q, want the member's", rows["between"][0].label)
	}

	at := map[string]int{}
	for i, entry := range m.transcript {
		text := plainStyledText(entry.text)
		for _, want := range []string{"alpha", "reply one", "beta", "reply two"} {
			if strings.Contains(text, want) {
				at[want] = i
			}
		}
		if m.turnTrailers.idAt(i) != 0 {
			if _, ok := at["trailer"]; !ok {
				at["trailer"] = i
			}
		}
	}
	for _, record := range m.toolDisclosures.all() {
		at[record.rows[0].callID] = record.transcriptIndex
	}
	order := []string{"reply one", "spawn-between", "beta", "spawn-during", "reply two"}
	for i := 1; i < len(order); i++ {
		if at[order[i-1]] >= at[order[i]] {
			t.Fatalf("transcript order %v, want %v", at, order)
		}
	}
}
