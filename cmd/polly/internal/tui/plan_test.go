package tui

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/commands"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/engine"
	"github.com/alexschlessinger/pollytool/messages"
	"github.com/alexschlessinger/pollytool/sessions"
)

func planCommandFixture(t *testing.T) (*commands.ReplCommandContext, func(string) string, *[]string) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	state := &engine.ConversationState{Session: testAcquireSession(t, testOpenMemoryStore(t, nil), "plan-commands")}
	var turns []string
	c := &commands.ReplCommandContext{State: state, StartTurn: func(_ string, msg messages.ChatMessage) error { turns = append(turns, msg.GetContent()); return nil }}
	return c, func(line string) string {
		t.Helper()
		return strings.Join(dispatchDefaultCommandForTest(t, line, c), "\n")
	}, &turns
}
func mustReadCommandPlan(t *testing.T, c *commands.ReplCommandContext) *sessions.Plan {
	t.Helper()
	p, e := engine.CurrentPlan(context.Background(), c.State)
	if e != nil || p == nil {
		t.Fatalf("plan: %+v %v", p, e)
	}
	return p
}

func editPlanInTest(t *testing.T, path, text string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(text), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestPlanCommandsToggleRepeatAndDirectAccept(t *testing.T) {
	c, run, turns := planCommandFixture(t)

	// Multi-word goal starting with a subcommand keyword works as a goal.
	got := run("/plan review the auth flow")
	p := mustReadCommandPlan(t, c)
	if !p.Active || p.Accepted || len(*turns) != 1 || (*turns)[0] != "review the auth flow" || !strings.Contains(got, p.Path) {
		t.Fatalf("start goal: %q %+v %v", got, p, *turns)
	}
	firstPath := p.Path

	// Bare /plan toggles plan mode off, preserving the unaccepted draft path.
	run("/plan")
	p = mustReadCommandPlan(t, c)
	if p.Active || p.Accepted || p.Path != firstPath {
		t.Fatalf("toggle off: %+v", p)
	}

	// Bare /plan toggles back on reusing the same unaccepted draft.
	run("/plan")
	p = mustReadCommandPlan(t, c)
	if !p.Active || p.Accepted || p.Path != firstPath {
		t.Fatalf("toggle back on: %+v", p)
	}

	// /plan edit opens the current file.
	opened := 0
	c.OpenPlanEditor = func(path string) error {
		opened++
		if path != p.Path {
			t.Fatalf("editor path: %q", path)
		}
		return nil
	}
	run("/plan edit")
	if opened != 1 {
		t.Fatalf("opened = %d, want 1", opened)
	}

	// Empty plan cannot be accepted.
	if out := run("/plan accept"); !strings.Contains(out, "empty") || len(*turns) != 1 {
		t.Fatalf("accepted empty plan: %q %v", out, *turns)
	}

	first := "# Auth flow\n\nSimplify session cookies and verify refresh.\n"
	editPlanInTest(t, p.Path, first)

	// /plan grill starts a grill turn while staying in plan mode.
	run("/plan grill")
	if len(*turns) != 2 || !strings.Contains((*turns)[1], "interviewing me one question at a time") || !strings.Contains((*turns)[1], "Auth flow") {
		t.Fatalf("grill turn: %v", *turns)
	}
	if !mustReadCommandPlan(t, c).Active {
		t.Fatal("grill exited plan mode")
	}

	// /plan accept works directly without mandatory prior /plan review.
	run("/plan accept")
	p = mustReadCommandPlan(t, c)
	if p.Active || !p.Accepted || len(*turns) != 3 || !strings.Contains((*turns)[2], "Auth flow") {
		t.Fatalf("accept: %+v turns=%v", p, *turns)
	}

	// /plan view reads the last plan even after acceptance.
	if out := run("/plan view"); !strings.Contains(out, "Auth flow") {
		t.Fatalf("view: %q", out)
	}
	// Starting a second plan in the same session allocates a fresh file!
	run("/plan next feature")
	p2 := mustReadCommandPlan(t, c)
	if !p2.Active || p2.Accepted || p2.Path == firstPath || len(*turns) != 4 || (*turns)[3] != "next feature" {
		t.Fatalf("second plan: %+v (first=%s) turns=%v", p2, firstPath, *turns)
	}
}

func TestPlanCommandsBusyAndWritableGuards(t *testing.T) {
	c, run, _ := planCommandFixture(t)
	c.State.PlanWork.Add(1)
	if out := run("/plan goal"); !strings.Contains(out, "still running") {
		t.Fatal(out)
	}
	c.State.PlanWork.Add(-1)
	if p, _ := engine.CurrentPlan(context.Background(), c.State); p != nil {
		t.Fatal(p)
	}
	run("/plan")
	for _, line := range []string{"/spawn inspect repository", "/workflow write.js input.json", "/sandbox try touch new", "/sandbox-init", "/add-dir /tmp", "/tools restart server", "/screenshot project.png"} {
		if out := run(line); !strings.Contains(out, "disabled while in plan mode") {
			t.Fatalf("%s: %s", line, out)
		}
	}
	c.Managed = &testManagedCommandUI{onPlanBusy: func() bool { return true }}
	run("/plan exit")
	if !mustReadCommandPlan(t, c).Active {
		t.Fatal("busy exit took effect")
	}
	c.Managed = nil
	run("/plan exit")
	if mustReadCommandPlan(t, c).Active {
		t.Fatal("exit did not leave plan mode")
	}
}

func TestTodoViewsStandaloneAndPlanLinks(t *testing.T) {
	c, run, _ := planCommandFixture(t)
	ctx := context.Background()
	store := c.State.Session.(sessions.TodoSession)
	if got := run("/todo"); !strings.Contains(got, "No todos yet") {
		t.Fatal(got)
	}
	if err := store.AddTodo(ctx, "Send notes"); err != nil {
		t.Fatal(err)
	}
	if err := store.RenameTodo(ctx, 1, "Publish notes"); err != nil {
		t.Fatal(err)
	}
	if got := run("/todo done 1"); !strings.Contains(got, "read-only") {
		t.Fatal(got)
	}
	check := func(want ...string) {
		t.Helper()
		out := run("/todo")
		for _, s := range want {
			if !strings.Contains(out, s) {
				t.Fatalf("missing %q from %q", s, out)
			}
		}
	}
	check("#1  Pending · Publish notes")
	run("/plan")
	p := mustReadCommandPlan(t, c)
	check("Publish notes", p.Path, "/plan review")
	run("/plan exit")
	check("Publish notes", "/plan view")
}

func TestPlanTUIBusySubmissionNeverQueues(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	r := newTabTestREPL(t, testOpenMemoryStore(t, nil), "plan-busy")
	m := r.model
	m.busy = true
	m.ed.SetText("/plan investigate")
	if r.submitComposerLocked() || len(m.queue) > 0 {
		t.Fatalf("queued unsafe command: %+v", m.queue)
	}
	if p, _ := engine.CurrentPlan(context.Background(), r.state); p != nil {
		t.Fatal(p)
	}
	m.busy = false
	m.ed.SetText("/plan")
	r.submitComposerLocked()
	if p, _ := engine.CurrentPlan(context.Background(), r.state); p == nil || !p.Active {
		t.Fatal(p)
	}
}

func TestPlanFileRoundTripAndLimits(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	path, err := engine.NewPlanPath(engine.GenerateContextName)
	if err != nil {
		t.Fatal(err)
	}
	if err := engine.WritePlanFile(path, "# Hello\n\nBody.\n"); err != nil {
		t.Fatal(err)
	}
	got, err := engine.ReadPlanFile(path)
	if err != nil || got != "# Hello\n\nBody.\n" {
		t.Fatalf("ReadPlanFile = %q, %v", got, err)
	}
	if err := engine.WritePlanFile(path, "bad\x00byte"); err == nil {
		t.Fatal("accepted NUL byte")
	}
	if err := engine.WritePlanFile(path, strings.Repeat("a", (1<<20)+1)); err == nil {
		t.Fatal("accepted oversized plan")
	}
}
