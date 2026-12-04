package main

import (
	"context"
	"image"
	"slices"
	"strings"
	"testing"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/style"
	"github.com/alexschlessinger/pollytool/sessions"
	"github.com/alexschlessinger/pollytool/swarm"
	ui "github.com/metaspartan/gotui/v5"
)

func agentsInspectorFixture(t *testing.T) (*managedREPL, []string) {
	t.Helper()
	store := testOpenMemoryStore(t, nil)
	r := newTabTestREPL(t, store, "root")
	s := &swarm.State{Members: map[string]*swarm.Member{}, Executions: map[string]*swarm.Execution{}, Tasks: map[string]*swarm.Task{}}
	var ids []string
	for n, name := range []string{"Reviewer", "Builder", "Finished"} {
		child, err := store.Acquire(context.Background(), name, sessions.AcquireOptions{Parent: "root"})
		if err != nil {
			t.Fatal(err)
		}
		id := child.(sessions.ViewIdentity).ViewID()
		if err := child.Close(); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
		status, taskStatus := "running", "running"
		if n == 2 {
			status, taskStatus = "completed", "done"
		}
		s.Members[id] = &swarm.Member{ID: id, Name: name, Label: name, Execution: id, Task: id}
		s.Executions[id] = &swarm.Execution{ID: id, Member: id, Status: status}
		s.Tasks[id] = &swarm.Task{ID: id, Owner: id, Status: taskStatus, Execution: id}
	}
	r.visibleTab().swarmSnapshot = s
	r.model.approval = &approvalState{requester: ids[0]}
	return r, ids
}

func TestAgentsInspectorListNavigationAndRefresh(t *testing.T) {
	r, ids := agentsInspectorFixture(t)
	r.model.ed.SetText("preserve draft")
	r.openAttention()
	if r.model.modal != nil || r.workspace().inspector.target.kind != agentsViewKind {
		t.Fatal("badge did not open Agents inspector")
	}
	v := waitInspector(t, r, 160)
	if got := v.agentsActions; !slices.Equal(got, []string{"agents-open:" + ids[0], "agents-open:" + ids[1], "agents-open:" + ids[2]}) {
		t.Fatalf("list order: %v", got)
	}
	text := inspectorText(v)
	if !strings.Contains(text, "approval") || !strings.Contains(text, "Finished") || strings.Contains(text, "History") {
		t.Fatalf("list: %s", text)
	}
	// Check semantic glyphs and dimming of settled rows.
	for n, row := range v.model.paintTranscriptRows(r.inspectorGeometry(160).width) {
		plain := plainCells(row)
		// Columns 0..1 are selection prefix, column 2 is glyph, column 4 is label start.
		if len(row) < 5 {
			t.Fatalf("short row %q", plain)
		}
		if dimmed, want := row[4].Style.Fg == chromeColor("muted"), v.agentsActions[n] == "agents-open:"+ids[2]; dimmed != want {
			t.Fatalf("row %q dimmed=%v, want %v", plain, dimmed, want)
		}
	}
	// List header carries title + summary count and muted rule.
	header := r.inspectorHeader(60, 10, 0, 0)
	if header.rows != 2 {
		t.Fatalf("list header rows=%d, want 2: %q", header.rows, plainStyledText(header.text))
	}
	if title := headerTitle(header.text); !strings.HasPrefix(title, "Agents") || !strings.Contains(title, "1 approval") || !strings.Contains(title, "1 running") || !strings.Contains(title, "1 done") {
		t.Fatalf("list header: %q", title)
	}

	listTarget := r.workspace().inspector.target
	state := r.workspace().viewState(listTarget)
	state.top = 1
	r.inspectorAction("agents-open:" + ids[0])
	child := waitInspector(t, r, 160)
	if child.info.ID != ids[0] || len(r.tabs) != 1 || r.model.ed.Text() != "preserve draft" {
		t.Fatal("agent inspection changed workspace or identity")
	}
	r.inspectorAction("parent")
	if r.workspace().inspector.target.kind != agentsViewKind || r.workspace().viewState(listTarget).top != 1 {
		t.Fatal("back lost list position")
	}
	v = waitInspector(t, r, 160)
	if state.agents.selected != ids[0] {
		t.Fatal("back lost selected agent")
	}
	// A newly settled agent moves below active agents while keeping selection.
	r.model.approval = nil
	s := r.visibleTab().swarmSnapshot
	s.Executions[ids[0]].Status = "completed"
	s.Tasks[ids[0]].Status = "done"
	r.refreshInspector(160)
	if got := r.workspace().inspector.current.agentsActions; !slices.Equal(got, []string{"agents-open:" + ids[1], "agents-open:" + ids[0], "agents-open:" + ids[2]}) {
		t.Fatalf("newly settled agent list: %v", got)
	}
	if state.agents.selected != ids[0] {
		t.Fatal("settled agent lost selection")
	}
	// Opening an agent directly (e.g. from a transcript link) still steps back
	// to the Agents list, selecting that agent.
	r.inspectorAction("agents-open:" + ids[1])
	waitInspector(t, r, 160)
	independent := r.workspace().inspector.target
	r.closeInspector()
	r.inspect(independent)
	waitInspector(t, r, 160)
	r.inspectorAction("parent")
	if !r.workspace().inspector.open || r.workspace().inspector.target.kind != agentsViewKind {
		t.Fatal("back from independently opened agent did not return to Agents list")
	}
	if r.workspace().viewState(listTarget).agents.selected != ids[1] {
		t.Fatal("back from independently opened agent did not select it in list")
	}
	// Stepping back again from the Agents list closes the panel.
	r.inspectorAction("parent")
	if r.workspace().inspector.open {
		t.Fatal("back from Agents list did not close panel")
	}
	// No runtime or lease was acquired by listing or inspecting a child.
	if sessionInUse(t, r.state.sessionStore, "Reviewer") || r.state.swarm != nil {
		t.Fatal("inspection activated an agent")
	}
}

func TestAgentsInspectorKeyboardNavigation(t *testing.T) {
	r, ids := agentsInspectorFixture(t)
	r.visibleTab().swarmSnapshot.Executions[ids[2]].Status = "paused"
	r.openAgentsInspector()
	r.refreshAgentsInspector(viewGeometry{width: 36})
	state := r.workspace().viewState(r.workspace().inspector.target)
	r.surface.inner = image.Rect(0, 0, 36, 3)
	r.surface.headerRows = 2
	for _, step := range []struct {
		key string
		id  int
		top int
	}{
		{"<Home>", 0, 0}, {"<Down>", 1, 1}, {"<Up>", 0, 0},
		{"<PageDown>", 1, 1}, {"<End>", 2, 2}, {"<PageUp>", 1, 1},
	} {
		r.navigateAgentsInspector(step.key)
		if state.agents.selected != ids[step.id] || state.top != step.top {
			t.Fatalf("%s selected %q at top %d, want %q at %d", step.key, state.agents.selected, state.top, ids[step.id], step.top)
		}
	}
	if r.agentsInspectorAction("") || state.agents.selected != ids[1] {
		t.Fatal("empty action activated an agent")
	}
	r.navigateAgentsInspector("<Enter>")
	if r.workspace().inspector.target.session.ID != ids[1] {
		t.Fatal("Enter did not open the selected agent")
	}
}

func TestAgentsInspectorEnterDoesNotAnswerPendingApproval(t *testing.T) {
	for _, state := range []string{"ready", "loading", "empty"} {
		t.Run(state, func(t *testing.T) {
			r, ids := agentsInspectorFixture(t)
			r.model.approval = nil
			r.config.Confirm = true
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			result := startMemberApproval(r, ctx, ids[0])
			waitApprovalQueue(t, r.model, ids[0], 0)
			r.openAgentsInspector()
			waitInspector(t, r, 160)
			r.workspace().inspector.focused = true
			r.model.approvalPrompt(120)
			approval := r.model.approval
			if state == "loading" {
				r.workspace().inspector.current = nil
			} else if state == "empty" {
				r.workspace().inspector.current.agentsActions = nil
			} else {
				r.handleEvent(ui.Event{Type: ui.KeyboardEvent, ID: "<Home>"})
			}
			r.handleEvent(ui.Event{Type: ui.KeyboardEvent, ID: "<Enter>"})
			if r.model.approval != approval {
				t.Fatal("inspector Enter answered the approval")
			}
			select {
			case got := <-result:
				t.Fatalf("inspector Enter delivered approval result: %v", got)
			default:
			}
			if state == "ready" && r.workspace().inspector.target.session.ID != ids[0] {
				t.Fatal("Enter did not open the requesting agent")
			}
			cancel()
			assertApprovalResult(t, result, false)
		})
	}
}

func TestAgentsInspectorFromChildUsesRootSnapshot(t *testing.T) {
	r := newTabTestREPL(t, testOpenMemoryStore(t, nil), "root", "child")
	root, child := r.tabs[0], r.tabs[1]
	child.parent = root
	child.workspaceRoot = false
	root.swarmSnapshot = &swarm.State{
		Members: map[string]*swarm.Member{"member": {ID: "member", Name: "Worker", Label: "Worker"}},
	}
	r.openAgentsInspector()
	if r.workspace().inspector.target.session.ID != root.viewID() {
		t.Fatal("child inspector did not target its root")
	}
	if _, ok := r.agentsInspectorEntries()["member"]; !ok {
		t.Fatal("child inspector omitted root agents")
	}
}

func TestAgentsInspectorStableOrderAndWidth(t *testing.T) {
	r, ids := agentsInspectorFixture(t)
	r.openAgentsInspector()
	r.refreshAgentsInspector(viewGeometry{width: 36})
	list := r.workspace().viewState(r.workspace().inspector.target).agents
	before := slices.Clone(list.order)
	r.model.approval = &approvalState{requester: ids[1]}
	r.visibleTab().swarmSnapshot.Members[ids[1]].Label = strings.Repeat("界", 50)
	r.refreshAgentsInspector(viewGeometry{width: 36})
	if !slices.Equal(before, list.order) {
		t.Fatal("status refresh reordered rows")
	}
	v := r.workspace().inspector.current
	rows := v.model.paintTranscriptRows(36)
	if len(rows) != len(v.agentsActions) {
		t.Fatalf("row hit targets lost alignment: %d/%d", len(rows), len(v.agentsActions))
	}
	for _, row := range rows {
		if style.CellsWidth(row) > 36 {
			t.Fatal("row overflow")
		}
	}
	r.workspace().inspector.focused = true
	r.model.approval = nil
	r.surface.inner = image.Rect(0, 0, 36, 10)
	r.surface.headerRows = 2
	r.navigateAgentsInspector("<End>")
	r.navigateAgentsInspector("<Enter>")
	if r.workspace().inspector.target.session.ID != ids[2] {
		t.Fatal("keyboard opened wrong agent")
	}
}

func TestAgentsInspectorMouseAndEmptyState(t *testing.T) {
	r, screen := affordanceTestREPL(t)
	t.Cleanup(func() { _ = r.work.close() })
	screen.SetSize(140, 40)
	root := r.visibleTab()
	root.viewTarget.ID = "root"
	root.swarmSnapshot = decisionSnapshot()
	root.swarmSnapshot.Members["done"] = &swarm.Member{ID: "done", Name: "done", Label: "Completed", Execution: "done", Task: "done"}
	root.swarmSnapshot.Executions["done"] = &swarm.Execution{ID: "done", Member: "done", Status: "completed"}
	root.swarmSnapshot.Tasks["done"] = &swarm.Task{ID: "done", Owner: "done", Status: "done"}
	root.swarmSnapshot.Members["paused"] = &swarm.Member{ID: "paused", Name: "paused", Execution: "paused"}
	root.swarmSnapshot.Executions["paused"] = &swarm.Execution{ID: "paused", Member: "paused", Status: "paused"}
	r.openAttention()
	r.render()
	click := func(action string) {
		t.Helper()
		rect := headerButton(r.surface.buttons, action)
		if rect.Empty() {
			t.Fatalf("missing clickable row %s: %+v", action, r.surface.buttons)
		}
		r.handleEvent(ui.Event{Type: ui.MouseEvent, ID: "<MouseLeft>", Payload: ui.Mouse{X: rect.Min.X, Y: rect.Min.Y}})
	}
	if headerButton(r.surface.buttons, "agents-open:done").Empty() {
		t.Fatal("finished agent is not clickable")
	}
	if headerButton(r.surface.buttons, "agents-open:paused").Empty() {
		t.Fatal("paused agent row not clickable")
	}
	click("agents-open:m")
	if r.workspace().inspector.target.session.ID != "m" {
		t.Fatal("mouse opened wrong agent")
	}
	r.inspectorAction("parent")
	if r.workspace().inspector.target.kind != agentsViewKind {
		t.Fatal("mouse drill-down lost parent list")
	}
	root.swarmSnapshot = &swarm.State{}
	r.refreshInspector(140)
	if text := inspectorText(r.workspace().inspector.current); !strings.Contains(text, "No agents yet") {
		t.Fatalf("empty list: %s", text)
	}
}
