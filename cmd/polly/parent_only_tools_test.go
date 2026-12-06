package main

import (
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/engine"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/turnui"
	"testing"

	"github.com/alexschlessinger/pollytool/sessions"
	"github.com/alexschlessinger/pollytool/subagent"
	"github.com/alexschlessinger/pollytool/tools"
)

func TestParentOnlyHostToolsExcludedFromChildRegistry(t *testing.T) {
	store := testOpenMemoryStore(t, nil)
	session, err := store.Acquire(t.Context(), "parent", sessions.AcquireOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Close() })

	registry := tools.NewToolRegistry([]tools.Tool{&tools.Func{Name: "shared_tool"}}, tools.WithNativeTools(), tools.WithUnsafeNoSandbox())
	t.Cleanup(func() { _ = registry.Close() })

	state := &engine.ConversationState{
		Session:            session,
		SessionStore:       store,
		ToolRegistry:       registry,
		OutputCapabilities: turnui.OutputCapabilities{Surface: turnui.OutputSurfaceManagedTUI},
	}
	engine.RegisterSessionTitleTool(state)
	engine.RegisterThemeTool(state)
	engine.RegisterAskUserTool(state)
	engine.StartSandboxInit(state)

	parentOnly := []string{
		engine.SessionTitleToolName,
		engine.ThemeToolName,
		engine.SandboxTrialTool,
		engine.SandboxProposeTool,
		engine.SandboxPrepareTool,
	}
	for _, name := range parentOnly {
		tool, ok := registry.Get(name)
		if !ok {
			t.Fatalf("parent tool %s was not registered", name)
		}
		if !tools.ParentOnly(tool) {
			t.Fatalf("parent tool %s does not declare ParentOnly", name)
		}
	}
	askTool, ok := registry.Get(engine.AskUserToolName)
	if !ok {
		t.Fatalf("%s was not registered", engine.AskUserToolName)
	}
	if tools.ParentOnly(askTool) {
		t.Fatalf("%s must not declare ParentOnly", engine.AskUserToolName)
	}

	for _, allow := range [][]string{nil, {"*"}, parentOnly} {
		child := subagent.ChildRegistry(registry, allow)
		for _, name := range parentOnly {
			if _, ok := child.Get(name); ok {
				t.Errorf("ChildRegistry(allow=%v) inherited parent-only tool %s", allow, name)
			}
		}
		if _, ok := child.Get(engine.AskUserToolName); !ok {
			t.Errorf("ChildRegistry(allow=%v) dropped %s", allow, engine.AskUserToolName)
		}
		_ = child.Close()
	}
}
