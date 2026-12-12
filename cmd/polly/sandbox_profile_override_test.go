package main

import (
	"bytes"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/appconfig"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/commands"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/sandboxprofile"
	"github.com/alexschlessinger/pollytool/tools"
)

func TestSandboxProfileSessionOverride(t *testing.T) {
	_, state := sandboxTryState(t)
	var output bytes.Buffer
	ctx := commands.NewWriterReplCommandContext(&appconfig.Config{}, state, &output)
	command := func(line string) string {
		t.Helper()
		output.Reset()
		if _, _, err := commands.DefaultReplCommands.Dispatch(line, ctx); err != nil {
			t.Fatal(err)
		}
		return output.String()
	}
	allow := func(item string, save bool) {
		t.Helper()
		try, _ := scriptedTry(t, state)
		p, err := try.Suggested(item, "use this setting")
		if err != nil || p.Refused != "" {
			t.Fatalf("row = %+v, %v", p, err)
		}
		p.Ticked = true
		try.Rows = append(try.Rows, p)
		if _, err := try.Allow(save); err != nil {
			t.Fatal(err)
		}
	}
	cache := func(want string) {
		t.Helper()
		cfg, _, err := state.ToolRegistry.SandboxReadPolicy()
		if err != nil || cfg.Env["GOCACHE"] != want {
			t.Fatalf("GOCACHE = %q, %v; want %q", cfg.Env["GOCACHE"], err, want)
		}
		bash, _ := state.ToolRegistry.Get("bash")
		if got := tools.SandboxDetails(bash).Config.Env["GOCACHE"]; got != want {
			t.Fatalf("loaded bash GOCACHE = %q, want %q", got, want)
		}
	}
	profile := state.SandboxProfile
	allow("env GOCACHE=@cache/old", true)
	allow("env GOCACHE=@workspace/new", false)
	cache(filepath.Join(profile.WS.Dir, "new"))
	if len(profile.Session) != 1 || profile.Judged[0].Problem != "overridden for this session" || profile.StateOf(profile.Session[0]).Problem != "" {
		t.Fatalf("override state = %+v, %+v", profile.Session, profile.Judged)
	}
	if saved, err := sandboxprofile.Read(profile.WS.Profile); err != nil || len(saved.Items) != 1 || saved.Items[0].Value != "@cache/old" {
		t.Fatalf("session override changed the file: %+v, %v", saved, err)
	}
	if shown := command("/sandbox show"); !strings.Contains(shown, "2. env GOCACHE=@workspace/new · this session only") {
		t.Fatalf("show omitted the override: %s", shown)
	}
	if reply := command("/sandbox forget 2"); !strings.Contains(reply, "forgot env GOCACHE=@workspace/new") {
		t.Fatalf("forget = %s", reply)
	}
	cache(filepath.Join(profile.WS.Cache, "old"))
	if len(profile.Profile.Items) != 1 || len(profile.Session) != 0 {
		t.Fatalf("forget removed the saved setting: %+v, %+v", profile.Profile.Items, profile.Session)
	}
	// Saving another value replaces the temporary override too.
	allow("env GOCACHE=@workspace/new", false)
	allow("env GOCACHE=@cache/saved", true)
	cache(filepath.Join(profile.WS.Cache, "saved"))
	if len(profile.Session) != 0 {
		t.Fatalf("save left a competing session override: %+v", profile.Session)
	}
	allow("env GOCACHE=@workspace/new", false)
	command("/sandbox allow env GOCACHE=@workspace/typed")
	cache(filepath.Join(profile.WS.Dir, "typed"))
	if len(profile.Session) != 0 {
		t.Fatalf("typed allow left a competing session override: %+v", profile.Session)
	}
	// Identical values do not create a redundant session entry.
	allow("env GOCACHE=@workspace/typed", false)
	if len(profile.Session) != 0 {
		t.Fatalf("identical setting created an override: %+v", profile.Session)
	}
}

func TestSandboxProfileSessionOverrideCanNarrowMemberCredentials(t *testing.T) {
	_, state := sandboxTryState(t)
	profile := state.SandboxProfile
	item := sandboxprofile.Item{Kind: sandboxprofile.KindPassEnv, Name: "NPM_TOKEN", Members: true, Credential: true, Origin: profile.WS.Origin}
	if _, err := profile.Change(state.ToolRegistry, func(items []sandboxprofile.Item) []sandboxprofile.Item { return append(items, item) }, item); err != nil {
		t.Fatal(err)
	}
	try, _ := scriptedTry(t, state)
	p, err := try.Suggested("passenv NPM_TOKEN", "keep the credential out of members")
	if err != nil || p.Refused != "" {
		t.Fatalf("row = %+v, %v", p, err)
	}
	p.Ticked = true
	try.Rows = append(try.Rows, p)
	if _, err := try.Allow(false); err != nil {
		t.Fatal(err)
	}
	member, err := state.ToolRegistry.ExecutionPolicy(t.TempDir(), tools.ExecutionGrant{})
	if err != nil || slices.Contains(member.Sandbox.PassEnv, "NPM_TOKEN") {
		t.Fatalf("session override kept the member credential: %+v, %v", member.Sandbox.PassEnv, err)
	}
	if cfg, _, err := state.ToolRegistry.SandboxReadPolicy(); err != nil || !slices.Contains(cfg.PassEnv, "NPM_TOKEN") {
		t.Fatalf("session override lost the parent's credential: %v, %v", cfg.PassEnv, err)
	}
}
