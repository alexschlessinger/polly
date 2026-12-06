package main

import (
	"context"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/appconfig"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/engine"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/sandboxprofile"
	"github.com/alexschlessinger/pollytool/tools"
	"github.com/alexschlessinger/pollytool/tools/sandbox"
)

// profileTestHome makes a home directory with a Git workspace inside it,
// moves into the workspace, and returns both, canonical. The workspace's
// origin is git@example.com:acme/api.git.
func profileTestHome(t *testing.T) (home, ws string) {
	t.Helper()
	skipIfWindows(t)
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
	ws = filepath.Join(home, "src", "api")
	mkdirs(t, filepath.Join(ws, ".git"), filepath.Join(home, ".cargo", "bin"))
	writeFile(t, filepath.Join(ws, ".git", "config"), "[core]\n\tbare = false\n[remote \"origin\"]\n\turl = git@example.com:acme/api.git\n\tfetch = +refs/heads/*:refs/remotes/origin/*\n")
	t.Chdir(ws)
	return home, ws
}

func mkdirs(t *testing.T, dirs ...string) {
	t.Helper()
	for _, dir := range dirs {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestSandboxProfileAppliesAtStart(t *testing.T) {
	home, ws := profileTestHome(t)
	originalNewSandbox := engine.NewSandbox
	engine.NewSandbox = func(sandbox.Config) (sandbox.Sandbox, error) { return passthroughSandbox{}, nil }
	t.Cleanup(func() { engine.NewSandbox = originalNewSandbox })
	protos := filepath.Join(home, "src", "protos")
	mkdirs(t, protos)
	workspace, err := sandboxprofile.ResolveWorkspace(ws)
	if err != nil {
		t.Fatal(err)
	}
	if err := sandboxprofile.Write(workspace.Profile, sandboxprofile.Profile{Items: []sandboxprofile.Item{
		{Kind: sandboxprofile.KindRead, Path: "~/src/protos"},
		{Kind: sandboxprofile.KindEnv, Name: "PATH", Value: "@cache"},
		// Redundant in this checkout, maybe not in another worktree: listed,
		// not applied, and no notice.
		{Kind: sandboxprofile.KindRead, Path: filepath.Join(ws, "pkg")},
	}}); err != nil {
		t.Fatal(err)
	}
	open := func(config *appconfig.Config) (*tools.ToolRegistry, *sandboxprofile.State, []string) {
		t.Helper()
		warnings := engine.NewBroadWritablePathWarner()
		opts, probe, profile, err := engine.SandboxRegistryOptionsWithWarnings(config, warnings, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := probe.Wait(context.Background()); err != nil {
			t.Fatal(err)
		}
		registry := tools.NewToolRegistry(nil, opts...)
		t.Cleanup(func() { _ = registry.Close() })
		return registry, profile, warnings.Drain()
	}
	reads := func(registry *tools.ToolRegistry) []string {
		cfg, _, err := registry.SandboxReadPolicy()
		if err != nil {
			t.Fatal(err)
		}
		return cfg.ReadPaths
	}

	config := &appconfig.Config{SandboxPreset: "base"}
	registry, profile, notices := open(config)
	if !slices.Contains(reads(registry), protos) {
		t.Fatalf("reads = %v, want the profile's %s", reads(registry), protos)
	}
	if len(notices) != 1 || !strings.Contains(notices[0], "sandbox profile item 2 (env PATH=@cache) not applied") {
		t.Fatalf("notices = %q, want the refused item named", notices)
	}
	posture := engine.CurrentSandboxPosture(config, &engine.ConversationState{ToolRegistry: registry, SandboxProfile: profile})
	if posture.Profile != "profile: 1 item (2 not applied)" || !strings.Contains(posture.SummaryLine(false), posture.Profile) {
		t.Fatalf("posture profile = %q, line %q", posture.Profile, posture.SummaryLine(false))
	}

	registry, profile, notices = open(&appconfig.Config{SandboxPreset: "base", NoSandboxProfile: true})
	if slices.Contains(reads(registry), protos) || len(notices) != 0 || profile.Summary() != "profile off" {
		t.Fatalf("--nosandboxprofile: reads %v, notices %q, summary %q; want the profile left out quietly", reads(registry), notices, profile.Summary())
	}
	if _, _, profile, err := engine.SandboxRegistryOptionsWithWarnings(&appconfig.Config{NoSandbox: true}, nil, nil, nil); err != nil || profile != nil {
		t.Fatalf("--nosandbox: profile %+v, %v; want none", profile, err)
	}
}

// Under the real sandbox, a profile applied at start lets bash write the
// workspace's cache directory, which an env item points into, and read a
// directory it grants, both inside the private home; without the profile it
// can do neither.
func TestSandboxProfileUnderTheRealSandbox(t *testing.T) {
	if os.Getenv("POLLYTOOL_REQUIRE_SANDBOX_TESTS") != "1" {
		t.Skip("opt-in process sandbox")
	}
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("process sandbox")
	}
	home, ws := profileTestHome(t)
	t.Setenv("PATH", "/usr/bin:/bin")
	writeFile(t, filepath.Join(home, "src", "protos", "fixture.txt"), "proto-value\n")
	workspace, err := sandboxprofile.ResolveWorkspace(ws)
	if err != nil {
		t.Fatal(err)
	}
	if err := sandboxprofile.Write(workspace.Profile, sandboxprofile.Profile{Items: []sandboxprofile.Item{
		{Kind: sandboxprofile.KindRead, Path: "~/src/protos"},
		{Kind: sandboxprofile.KindEnv, Name: "TOOL_CACHE", Value: "@cache/tool"},
	}}); err != nil {
		t.Fatal(err)
	}
	cacheFile := filepath.Join(workspace.Cache, "tool", "f")
	command := "mkdir -p '" + filepath.Dir(cacheFile) + "' && echo cached > '" + cacheFile + "' && cat '" + cacheFile + "' ~/src/protos/fixture.txt && echo \"$TOOL_CACHE\""
	run := func(config *appconfig.Config) (string, error) {
		t.Helper()
		opts, probe, _, err := engine.SandboxRegistryOptionsWithWarnings(config, nil, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := probe.Wait(context.Background()); err != nil {
			t.Fatal(err)
		}
		registry := tools.NewToolRegistry(nil, opts...)
		t.Cleanup(func() { _ = registry.Close() })
		bash, err := registry.LoadToolAuto("bash")
		if err != nil {
			t.Fatal(err)
		}
		tool, _ := registry.Get(bash.Servers[0].ToolNames[0])
		return tool.Execute(context.Background(), map[string]any{"command": command})
	}

	out, err := run(&appconfig.Config{SandboxPreset: "base"})
	if err != nil || !strings.Contains(out, "cached") || !strings.Contains(out, "proto-value") || !strings.Contains(out, filepath.Join(workspace.Cache, "tool")) {
		t.Fatalf("bash under the profile: %q %v", out, err)
	}
	if err := os.RemoveAll(workspace.Cache); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(workspace.Cache, 0o700); err != nil {
		t.Fatal(err)
	}
	if out, err := run(&appconfig.Config{SandboxPreset: "base", NoSandboxProfile: true}); err == nil && strings.Contains(out, "cached") {
		t.Fatalf("bash wrote the workspace cache without the profile: %q", out)
	}
}
