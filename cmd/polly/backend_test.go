package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/appconfig"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/backend"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/commands"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/engine"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/tui"
	"github.com/alexschlessinger/pollytool/control"
	"github.com/alexschlessinger/pollytool/control/controltest"
	"github.com/alexschlessinger/pollytool/llm"
	"github.com/urfave/cli/v3"
)

// backendRig is a launch on a control daemon in the test's process.
type backendRig struct {
	srv     *controltest.Server
	config  *appconfig.Config
	backend *backend.RemoteBackend
	opener  *engine.ConversationOpener
}

func newBackendRig(t *testing.T, script controltest.Script) *backendRig {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", filepath.Join(dir, "home"))
	t.Setenv(control.RuntimeDirVar, filepath.Join(dir, "runtime"))
	t.Setenv("POLLYTOOL_OPENAIKEY", "test-key")
	work := filepath.Join(dir, "work")
	if err := os.MkdirAll(filepath.Join(work, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Chdir(work)
	srv := controltest.New(t, script)
	config := &appconfig.Config{Backend: appconfig.BackendConfig{URL: srv.URL()}, Launch: appconfig.Settings{Model: "openai/test-model", MaxIterations: 8, ToolTimeout: time.Minute}}
	b, err := backend.NewRemoteBackend(config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { b.Close() })
	return &backendRig{srv: srv, config: config, backend: b, opener: &engine.ConversationOpener{Config: config, SessionStore: b.Store(), Backend: b}}
}

func (rig *backendRig) open(t *testing.T, name string) *engine.ConversationState {
	t.Helper()
	state, err := rig.opener.Open(context.Background(), name, rig.config.Launch.Clone(), false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { state.Close() })
	return state
}

func TestBackendConfigFailsClosed(t *testing.T) {
	// Nothing of the user's own: no saved setup, no exported policy.
	t.Setenv("HOME", t.TempDir())
	for _, name := range []string{appconfig.EnvVarSandbox, appconfig.EnvVarBackend, appconfig.EnvVarWorkspace} {
		t.Setenv(name, "")
		os.Unsetenv(name)
	}
	parse := func(args ...string) error {
		cmd := getCommand()
		var got error
		cmd.Action = func(ctx context.Context, c *cli.Command) error {
			got = appconfig.ValidateBackendConfig(c, appconfig.ParseConfig(c))
			return nil
		}
		if err := cmd.Run(context.Background(), normalizeCommandArgs(append([]string{"polly"}, args...))); err != nil {
			return err
		}
		return got
	}
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"--backend", "unix:///tmp/x.sock", "--sandbox", "workspace"}, "polly's sandbox does not reach"},
		{[]string{"--backend", "unix:///tmp/x.sock", "--writepath", "/tmp"}, "polly's sandbox does not reach"},
		{[]string{"--backend", "unix:///tmp/x.sock", "--confirm"}, "--confirm"},
		{[]string{"--backend", "unix:///tmp/x.sock", "--topp", "0.9", "--topk", "40"}, "--topp, --topk"},
		{[]string{"--backend", "unix:///tmp/x.sock", "--minp", "0.05", "--presencepenalty", "1"}, "--minp, --presencepenalty"},
		{[]string{"--backend", "unix:///tmp/x.sock", "--delete", "x"}, "--delete"},
		{[]string{"--backend", "unix:///tmp/x.sock", "-m", "gemini/flash"}, "not served by the control backend"},
		{[]string{"--backend", "ssh://box/sock"}, "not supported"},
		{[]string{"--workspace", "ssh:box"}, "pass --backend"},
		{[]string{"--attach"}, "pass --backend"},
		{[]string{"--backend", "unix:///tmp/x.sock", "--attach", "--stop", "x"}, "one or the other"},
	} {
		err := parse(tc.args...)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%v: %v, want %q", tc.args, err, tc.want)
		}
	}
	for _, ok := range [][]string{
		{"--backend", "unix:///tmp/x.sock", "-m", "anthropic/claude-opus-5"},
		{"--backend", "unix:///tmp/x.sock", "--list"},
		{"--backend", "exec://sh", "--attach"},
		{"--backend", "unix:///tmp/x.sock", "--stop", "kept-one"},
	} {
		if err := parse(ok...); err != nil {
			t.Errorf("%v: %v", ok, err)
		}
	}
}

func TestBackendSessionRefusesInProcessCommands(t *testing.T) {
	rig := newBackendRig(t, nil)
	state := rig.open(t, "commands")
	var out bytes.Buffer
	ctx := commands.NewWriterReplCommandContext(nil, state, &out)
	for _, line := range []string{"/compact", "/sandbox", "/rename x", "/clear", "/spawn look"} {
		out.Reset()
		handled, _, err := commands.DefaultReplCommands.Dispatch(line, ctx)
		if !handled || err != nil || !strings.Contains(out.String(), "not available on a --backend session") {
			t.Fatalf("%s: handled %v, err %v, out %q", line, handled, err, out.String())
		}
	}
}

// The headless TUI paints on process-wide screen state, so it runs in a
// process of its own: this test runs itself again as that process.
const backendTUIChildVar = "POLLY_TEST_BACKEND_TUI_CHILD"

func TestBackendHeadlessTUIRunsATurnAndListsSessions(t *testing.T) {
	if os.Getenv(backendTUIChildVar) != "1" {
		cmd := exec.Command(os.Args[0], "-test.run=^TestBackendHeadlessTUIRunsATurnAndListsSessions$", "-test.count=1")
		cmd.Env = append(os.Environ(), backendTUIChildVar+"=1")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("the headless TUI run failed: %v\n%s", err, out)
		}
		return
	}
	rig := newBackendRig(t, controltest.Say("all is well here"))
	rig.srv.Add(&controltest.Session{Name: "older-one", Model: "openai/test-model", LastUsed: time.Now().Add(-time.Hour), Lines: []json.RawMessage{json.RawMessage(`{"role":"user","content":"long ago"}`)}})
	rig.opener.FollowRunning = true
	scriptPath := filepath.Join(t.TempDir(), "script.txt")
	if err := os.WriteFile(scriptPath, []byte(":ready 20\nhow is it\n:wait \"all is well here\" 20\n/compact\n:wait \"not available\" 10\n/sessions\n:wait \"older-one\" 10\n:key esc\n:quit\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	script, err := tui.LoadHeadlessRun(scriptPath, 100, 30, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	state := rig.open(t, "tui-one")
	opener := &engine.SessionOpener{Prepare: rig.opener.Prepare, Open: rig.opener.Open, NewName: func(ctx context.Context) (string, error) {
		return engine.GenerateSessionName(ctx, rig.backend.Store())
	}}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if err := tui.RunManagedREPL(ctx, rig.config, tui.OpenResult{Name: "tui-one", Store: rig.backend.Store(), State: state}, opener, script); err != nil {
		t.Fatal(err)
	}
	if len(rig.srv.Prompts()) != 1 {
		t.Fatalf("prompts = %d", len(rig.srv.Prompts()))
	}
}

// A sampling control is a flag the backend refuses, and a default it does
// not apply: neither the environment nor /set leaves a value in a backend
// session's settings that its turns would not carry.
func TestBackendSessionsCarryNoSampling(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	for _, name := range []string{appconfig.EnvVarSandbox, appconfig.EnvVarBackend, appconfig.EnvVarWorkspace} {
		t.Setenv(name, "")
		os.Unsetenv(name)
	}
	t.Setenv("POLLYTOOL_TOPP", "0.9")
	t.Setenv("POLLYTOOL_TOPK", "40")
	launch := func(args ...string) llm.Sampling {
		cmd := getCommand()
		var got llm.Sampling
		cmd.Action = func(ctx context.Context, c *cli.Command) error {
			config := appconfig.ParseConfig(c)
			if err := appconfig.ValidateBackendConfig(c, config); err != nil {
				return err
			}
			got = config.Launch.Sampling
			return nil
		}
		if err := cmd.Run(context.Background(), normalizeCommandArgs(append([]string{"polly"}, args...))); err != nil {
			t.Fatalf("%v: %v", args, err)
		}
		return got
	}
	if got, want := launch(), (llm.Sampling{TopP: 0.9, TopK: 40}); got != want {
		t.Fatalf("in-process launch: sampling %+v, want the defaults %+v", got, want)
	}
	if got := launch("--backend", "unix:///tmp/x.sock"); !got.IsZero() {
		t.Fatalf("backend launch: sampling %+v, want none", got)
	}

	remote := commands.NewWriterReplCommandContext(nil, &engine.ConversationState{Remote: &backend.RemoteSession{}}, io.Discard)
	for _, key := range []string{"topp", "topk", "minp", "presencepenalty"} {
		draft := appconfig.Settings{}
		if err := commands.ParseReplSetting(remote, &draft, key, "1"); err == nil || !strings.Contains(err.Error(), key+" is not supported with --backend") {
			t.Fatalf("/set %s 1 on a backend session = %v", key, err)
		}
		for _, clear := range []string{"default", "0"} {
			if err := commands.ParseReplSetting(remote, &draft, key, clear); err != nil {
				t.Fatalf("/set %s %s on a backend session: %v", key, clear, err)
			}
		}
		if err := commands.ParseReplSetting(commands.NewWriterReplCommandContext(nil, &engine.ConversationState{}, io.Discard), &draft, key, "1"); err != nil {
			t.Fatalf("/set %s 1 in process: %v", key, err)
		}
	}
}
