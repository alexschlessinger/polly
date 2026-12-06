package main

import (
	"context"
	"encoding/json"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/engine"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/sandboxprofile"
	"github.com/alexschlessinger/pollytool/internal/envstorage"
	"github.com/alexschlessinger/pollytool/tools"
	"github.com/alexschlessinger/pollytool/tools/sandbox"
)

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
	_, state := sandboxTryState(t)
	t.Cleanup(func() { state.SandboxProfile.Close() })
	engine.StartSandboxInit(state)
	if out, code := callSandboxTool(t, context.Background(), state, engine.SandboxPrepareTool, prepareRequest()); code != "" {
		t.Fatalf("prepare: %s %s", code, out)
	}
	return state
}

func TestSandboxPreparePersistsAndReopens(t *testing.T) {
	state := preparedState(t)
	p := state.SandboxProfile
	before, _ := os.ReadFile(p.WS.Profile)
	if out, code := callSandboxTool(t, context.Background(), state, engine.SandboxPrepareTool, prepareRequest()); code != "" {
		t.Fatalf("repeat: %s %s", code, out)
	}
	after, _ := os.ReadFile(p.WS.Profile)
	if string(before) != string(after) {
		t.Fatal("repeated preparation changed saved declarations")
	}
	for _, registry := range []*tools.ToolRegistry{state.ToolRegistry, state.ToolRegistry.Derive().Derive()} {
		cfg, _, err := registry.SandboxReadPolicy()
		if err != nil || cfg.Env["TOOL_HOME"] != p.WS.StorageRoots().Path(p.Profile.Storage.Allocations[1]) {
			t.Fatalf("policy: %v %v", cfg.Env, err)
		}
	}
	reopened := sandboxprofile.Open(false)
	defer reopened.Close()
	layer, ok := reopened.Apply(sandbox.Config{}, func(sandbox.Config) (sandbox.Sandbox, error) { return passthroughSandbox{}, nil })
	if !ok || layer.Config.Env["TOOL_HOME"] == "" {
		t.Fatalf("reopen: %v", reopened.ApplyErr)
	}
	if err := p.WithExclusiveLease(func() error { t.Error("cleaned while another session open"); return nil }); err == nil {
		t.Fatal("missing session lease")
	}
}

func TestSandboxPrepareExplicitAndSessionPrecedence(t *testing.T) {
	_, state := sandboxTryState(t)
	t.Cleanup(func() { state.SandboxProfile.Close() })
	manual := sandboxprofile.Item{Kind: sandboxprofile.KindEnv, Name: "BUILD_CACHE", Value: "@workspace/manual"}
	if _, err := state.SandboxProfile.Change(state.ToolRegistry, func(items []sandboxprofile.Item) []sandboxprofile.Item { return append(items, manual) }, manual); err != nil {
		t.Fatal(err)
	}
	state.SandboxProfile.Session = []sandboxprofile.Item{{Kind: sandboxprofile.KindEnv, Name: "TOOL_HOME", Value: "@workspace/session"}}
	engine.StartSandboxInit(state)
	out, code := callSandboxTool(t, context.Background(), state, engine.SandboxPrepareTool, prepareRequest())
	if code != "" || !strings.Contains(out, "explicit setting") || !strings.Contains(out, "overridden for this session") {
		t.Fatalf("%s %s", code, out)
	}
	cfg, _, _ := state.ToolRegistry.SandboxReadPolicy()
	if cfg.Env["BUILD_CACHE"] != filepath.Join(state.SandboxProfile.WS.Dir, "manual") || cfg.Env["TOOL_HOME"] != filepath.Join(state.SandboxProfile.WS.Dir, "session") {
		t.Fatalf("overrode explicit settings: %v", cfg.Env)
	}
}

func TestSandboxPrepareRejectsAuthorityChanges(t *testing.T) {
	_, state := sandboxTryState(t)
	t.Cleanup(func() { state.SandboxProfile.Close() })
	engine.StartSandboxInit(state)
	for _, name := range []string{"HOME", "PATH", "LD_PRELOAD", "BASH_ENV", "NODE_OPTIONS", "NPM_TOKEN", "POLLYTOOL_MODEL", "SSH_AUTH_SOCK", "DOCKER_HOST"} {
		request := prepareRequest()
		request["env"] = map[string]string{name: "@state/tool"}
		if _, code := callSandboxTool(t, context.Background(), state, engine.SandboxPrepareTool, request); code != engine.SandboxInitBadItem {
			t.Fatalf("allowed %s: %s", name, code)
		}
	}
	for _, value := range []string{"/tmp/host", "@state/tool/../escape", "@workspace/.env", "@state/missing"} {
		request := prepareRequest()
		request["env"] = map[string]string{"TOOL_HOME": value}
		if _, code := callSandboxTool(t, context.Background(), state, engine.SandboxPrepareTool, request); code == "" {
			t.Fatalf("allowed %s", value)
		}
	}
	request := prepareRequest()
	request["read_paths"] = []string{"/host"}
	if _, code := callSandboxTool(t, context.Background(), state, engine.SandboxPrepareTool, request); code == "" {
		t.Fatal("accepted host grant")
	}
	if _, err := os.Stat(state.SandboxProfile.WS.Profile); !os.IsNotExist(err) {
		t.Fatalf("invalid preparation persisted: %v", err)
	}
	state.SandboxInit.Live = false
	if _, code := callSandboxTool(t, context.Background(), state, engine.SandboxPrepareTool, prepareRequest()); code != engine.SandboxInitInactive {
		t.Fatalf("inactive: %s", code)
	}
}

func TestSandboxPrepareRejectsRedirectedCacheAncestor(t *testing.T) {
	_, state := sandboxTryState(t)
	p := state.SandboxProfile
	outside := t.TempDir()
	if err := os.MkdirAll(filepath.Dir(p.WS.ManagedCache), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, p.WS.ManagedCache); err != nil {
		t.Fatal(err)
	}
	ws, err := sandboxprofile.ResolveWorkspace(p.WS.Dir)
	if err != nil {
		t.Fatal(err)
	}
	p.WS = ws
	defer p.Close()
	engine.StartSandboxInit(state)
	if _, code := callSandboxTool(t, context.Background(), state, engine.SandboxPrepareTool, prepareRequest()); code == "" {
		t.Fatal("prepared through a redirected managed cache ancestor")
	}
	if files, _ := os.ReadDir(outside); len(files) != 0 {
		t.Fatal("created storage outside the managed boundary")
	}
}

func TestSandboxProfileConcurrentUpdatesPreserveStorage(t *testing.T) {
	state := preparedState(t)
	const n = 8
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			copy := &sandboxprofile.State{WS: state.SandboxProfile.WS}
			defer copy.Close()
			if err := copy.UpdateProfile(nil, func(file *sandboxprofile.Profile) error {
				file.Items = append(file.Items, sandboxprofile.Item{Kind: sandboxprofile.KindEnv, Name: string(rune('A'+i)) + "_CACHE", Value: "@workspace/cache"})
				return nil
			}, nil, true); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	file, err := sandboxprofile.Read(state.SandboxProfile.WS.Profile)
	if err != nil || len(file.Items) != n+3 || len(file.Storage.Allocations) != 3 {
		t.Fatalf("lost update: %+v %v", file, err)
	}
}

func TestSandboxProfileVersionOneUpgradeOnlyOnWrite(t *testing.T) {
	_, state := sandboxTryState(t)
	p := state.SandboxProfile
	data := `{"version":1,"workspace":"old","items":[{"kind":"env","name":"OLD_CACHE","value":"@cache/old"}]}`
	writeFile(t, p.WS.Profile, data)
	file, err := sandboxprofile.Read(p.WS.Profile)
	if err != nil || file.Version != 1 {
		t.Fatalf("read v1: %+v %v", file, err)
	}
	got, _ := os.ReadFile(p.WS.Profile)
	if string(got) != data {
		t.Fatal("read rewrote v1")
	}
	if err := sandboxprofile.Write(p.WS.Profile, file); err != nil {
		t.Fatal(err)
	}
	got, _ = os.ReadFile(p.WS.Profile)
	var upgraded sandboxprofile.Profile
	if err := json.Unmarshal(got, &upgraded); err != nil || upgraded.Version != 2 || upgraded.Items[0].Automatic {
		t.Fatalf("upgrade: %s %v", got, err)
	}
}
