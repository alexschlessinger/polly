package main

import (
	"strings"
	"testing"
	"time"

	"github.com/alexschlessinger/pollytool/messages"
	"github.com/alexschlessinger/pollytool/sessions"
	"github.com/alexschlessinger/pollytool/swarm"
)

func TestInspectorRuntimeOnlyToolKeepsManualSectionsAtCheckpoint(t *testing.T) {
	store := testOpenMemoryStore(t, nil)
	child := testAcquireSession(t, store, "worker")
	id := child.(sessions.ViewIdentity).ViewID()
	read := readCall("setup")
	read.DisplayID = "host-setup"
	setup := continuationMessage(read.DisplayID, messages.MessageRoleTool, "setup complete")
	setup.ToolCallID, setup.ToolName = read.ID, read.Name
	setup.SetToolSucceeded(true)
	testAddMessages(t, child, []messages.ChatMessage{
		{Role: messages.MessageRoleUser, Content: "Run the suite"},
		{Role: messages.MessageRoleAssistant, ToolCalls: []messages.ChatMessageToolCall{read}},
		setup,
		{Role: messages.MessageRoleAssistant, Content: "Running it now."},
	})
	if err := child.Close(); err != nil {
		t.Fatal(err)
	}
	r := newTabTestREPL(t, store, "root")
	root := r.visibleTab()
	root.swarmSnapshot = &swarm.State{
		Members:    map[string]*swarm.Member{id: {ID: id, Execution: "execution"}},
		Executions: map[string]*swarm.Execution{"execution": {ID: "execution", Generation: 2, Status: "running", InputSaved: true}},
	}
	call := messages.ChatMessageToolCall{ID: "provider-call", DisplayID: "host-call", Name: "bash", Arguments: `{"command":"sleep 60"}`}
	root.swarmActivities = map[string]swarm.LiveActivity{id: {
		Execution: "execution", Generation: 2, Phase: "tools",
		Tools: []swarm.LiveToolActivity{{Call: call, Started: time.Now()}},
	}}
	r.inspect(viewTarget{session: sessions.ViewTarget{ID: id}})
	v := waitInspector(t, r, 140)
	record := v.model.currentTurnToolRecord()
	if record == nil || len(record.rows) != 1 || record.rows[0].step != 2 {
		t.Fatalf("initial running call missing from its own step: %+v", record)
	}
	// Expand manually, then verify both manual fold and detailed-row choice
	// survive the runtime row becoming durable.
	v.model.setLineOpenOf(record, true)
	record.rows[0].outputExpanded = true
	state := r.workspace().viewState(r.workspace().inspector.target)
	rememberViewSections(v.model, state)
	text := inspectorRowsText(v, 100)
	if setup, prose, runtime := strings.Index(text, "setup.go"), strings.Index(text, "Running it now."), strings.Index(text, "sleep 60"); setup < 0 || prose <= setup || runtime <= prose {
		t.Fatalf("runtime batch crossed preceding prose: %q", text)
	}
	check := func(v *viewInstance) *toolDisclosureRow {
		t.Helper()
		record := v.model.currentTurnToolRecord()
		if record == nil || !v.model.lineOpenOf(record) || len(record.rows) != 1 {
			t.Fatalf("manual fold or row identity lost: record=%+v sections=%+v", record, state.sections)
		}
		row := &record.rows[0]
		if row.sectionKey != "tool:host-call" || !row.outputExpanded {
			t.Fatalf("host-identified output choice lost: %+v", row)
		}
		return row
	}
	for _, width := range []int{140, 85} {
		r.workspace().inspector.refreshAt = time.Time{}
		check(waitInspector(t, r, width))
	}

	child = testAcquireSession(t, store, "worker")
	result := messages.ChatMessage{Role: messages.MessageRoleTool, ToolCallID: call.ID, ToolName: call.Name, Content: "saved output"}
	result.SetToolSucceeded(true)
	testAddMessages(t, child, []messages.ChatMessage{
		{Role: messages.MessageRoleAssistant, ToolCalls: []messages.ChatMessageToolCall{call}}, result,
	})
	if err := child.Close(); err != nil {
		t.Fatal(err)
	}
	// Stale runtime metadata must not duplicate the now-durable host identity.
	r.workspace().inspector.refreshAt = time.Time{}
	v = waitInspector(t, r, 140)
	row := check(v)
	if !row.settled || row.output == nil {
		t.Fatal("checkpoint did not replace the running row")
	}
	output := row.output
	r.workspace().inspector.refreshAt = time.Time{}
	if row := check(waitInspector(t, r, 85)); row.output != output {
		t.Fatal("reprojection discarded the carried output snapshot")
	}
}
