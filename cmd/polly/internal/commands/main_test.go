package commands

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/engine"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/sandboxprofile"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/testutil"
	"github.com/alexschlessinger/pollytool/internal/envstorage"
	"github.com/alexschlessinger/pollytool/sessions"
	"github.com/alexschlessinger/pollytool/tools"
	"github.com/alexschlessinger/pollytool/tools/sandbox"
)

var testMainHome string

func TestMain(m *testing.M) {
	os.Exit(testutil.RunTestMain(m, &testMainHome))
}

type passthroughSandbox = testutil.PassthroughSandbox

func testOpenMemoryStore(t *testing.T, m *sessions.Metadata) sessions.SessionStore {
	t.Helper()
	return testutil.OpenMemoryStore(t, m)
}

func testAcquireSession(t *testing.T, s sessions.SessionStore, n string) sessions.Session {
	t.Helper()
	return testutil.AcquireSession(t, s, n)
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	testutil.WriteFile(t, path, content)
}

func mkdirs(t *testing.T, dirs ...string) {
	t.Helper()
	testutil.Mkdirs(t, dirs...)
}

func callSandboxTool(t *testing.T, ctx context.Context, state *engine.ConversationState, name string, args map[string]any) (string, string) {
	t.Helper()
	tool, ok := state.ToolRegistry.Get(name)
	if !ok {
		t.Fatalf("%s is not registered", name)
	}
	out, err := tool.Execute(ctx, args)
	if err != nil {
		var toolErr *tools.ToolError
		if !errors.As(err, &toolErr) {
			t.Fatalf("%s failed without a tool error: %v", name, err)
		}
		return toolErr.Message, toolErr.Code
	}
	return out, ""
}

func prepareRequest() map[string]any {
	return map[string]any{
		"allocations": []envstorage.Allocation{
			{Name: "build", Kind: "cache", Purpose: "compiled objects", Recipe: "test@1", Shared: true},
			{Name: "tool", Kind: "state", Purpose: "dependencies", Recipe: "test@1"},
			{Name: "tool", Kind: "config", Purpose: "settings", Recipe: "test@1"},
		},
		"env":   map[string]string{"BUILD_CACHE": "@cache/build", "TOOL_HOME": "@state/tool", "TOOL_CONFIG": "@config/tool"},
		"links": []envstorage.Link{{Path: "@state/tool/settings", Target: "@config/tool/settings"}},
	}
}

func preparedState(t *testing.T) *engine.ConversationState {
	t.Helper()
	testutil.SkipIfWindows(t)
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("XDG_CACHE_HOME", "")
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("ZDOTDIR", "")
	t.Setenv("GIT_CONFIG_GLOBAL", "")
	t.Setenv("PATH", filepath.Join(home, ".cargo", "bin")+string(os.PathListSeparator)+"/usr/bin")
	ws := filepath.Join(home, "src", "api")
	mkdirs(t, filepath.Join(ws, ".git"), filepath.Join(home, ".cargo", "bin"))
	t.Chdir(ws)

	factory := func(cfg sandbox.Config) (sandbox.Sandbox, error) { return passthroughSandbox{}, nil }
	registry := tools.NewToolRegistry(nil, tools.WithNativeTools(), tools.WithSandboxFactory(factory, sandbox.Config{}))
	t.Cleanup(func() { _ = registry.Close() })
	state := &engine.ConversationState{
		Session:        testAcquireSession(t, testOpenMemoryStore(t, nil), "ctx"),
		ToolRegistry:   registry,
		SandboxProfile: sandboxprofile.Open(false),
	}
	t.Cleanup(func() { state.SandboxProfile.Close() })
	if _, err := state.ToolRegistry.LoadToolAuto("bash"); err != nil {
		t.Fatal(err)
	}
	engine.StartSandboxInit(state)
	if out, code := callSandboxTool(t, context.Background(), state, engine.SandboxPrepareTool, prepareRequest()); code != "" {
		t.Fatalf("prepare: %s %s", code, out)
	}
	return state
}
