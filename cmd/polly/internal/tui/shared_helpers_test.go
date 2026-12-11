package tui

import (
	"cmp"
	"context"
	"errors"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/appconfig"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/engine"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/style"
	"github.com/alexschlessinger/pollytool/internal/envstorage"
	"github.com/alexschlessinger/pollytool/llm"
	"github.com/alexschlessinger/pollytool/messages"
	ui "github.com/metaspartan/gotui/v5"
	"github.com/urfave/cli/v3"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
)

// from login_text_test.go
type fakeBrowserLogin struct {
	mu             sync.Mutex
	url            string
	callback       string
	submitted      []string
	submitErr      error
	finishOnSubmit bool
	done           chan llm.Account
	closed         bool
}

// from login_text_test.go
func (l *fakeBrowserLogin) URL() string { return l.url }

// from login_text_test.go
func (l *fakeBrowserLogin) Callback() string { return l.callback }

// from login_text_test.go
func (l *fakeBrowserLogin) Submit(pasted string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.submitErr != nil {
		return l.submitErr
	}
	l.submitted = append(l.submitted, pasted)
	if l.finishOnSubmit {
		l.done <- testAccount
	}
	return nil
}

// from login_text_test.go
func (l *fakeBrowserLogin) Wait(ctx context.Context) (llm.Account, error) {
	select {
	case <-ctx.Done():
		return llm.Account{}, ctx.Err()
	case acct, ok := <-l.done:
		if !ok {
			return llm.Account{}, errors.New("the sign-in was refused")
		}
		return acct, nil
	}
}

// from login_text_test.go
func (l *fakeBrowserLogin) Close() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.closed = true
}

// from login_text_test.go
func (l *fakeBrowserLogin) isClosed() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.closed
}

// from login_text_test.go
func (l *fakeBrowserLogin) submissions() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.submitted...)
}

// from login_text_test.go
func (l *fakeBrowserLogin) finish(acct llm.Account) { l.done <- acct }

// from login_text_test.go
type fakeDeviceLogin struct {
	code string
	done chan llm.Account
}

// from login_text_test.go
func (d *fakeDeviceLogin) UserCode() string { return d.code }

// from login_text_test.go
func (d *fakeDeviceLogin) VerifyURL() string { return "https://auth.example/codex/device" }

// from login_text_test.go
func (d *fakeDeviceLogin) Wait(ctx context.Context) (llm.Account, error) {
	select {
	case <-ctx.Done():
		return llm.Account{}, ctx.Err()
	case acct := <-d.done:
		return acct, nil
	}
}

// from login_text_test.go
func fakeLoginFlow(browser *fakeBrowserLogin, device *fakeDeviceLogin) (appconfig.LoginFlow, *bool) {
	signedIn := true
	flow := appconfig.LoginFlow{
		Browser: func() (appconfig.BrowserLogin, error) {
			if browser == nil {
				return nil, errors.New("no browser sign-in")
			}
			return browser, nil
		},
		Device: func(context.Context) (appconfig.DeviceLogin, error) {
			if device == nil {
				return nil, errors.New("no device sign-in")
			}
			return device, nil
		},
		Account: func() (llm.Account, bool) {
			if !signedIn {
				return llm.Account{}, false
			}
			return testAccount, true
		},
		SignOut: func() error { signedIn = false; return nil },
	}
	return flow, &signedIn
}

// from sandbox_profile_test.go
func mkdirs(t *testing.T, dirs ...string) {
	t.Helper()
	for _, dir := range dirs {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
}

// from login_text_test.go
func newFakeBrowserLogin(callback string) *fakeBrowserLogin {
	return &fakeBrowserLogin{url: "https://auth.example/authorize?state=s", callback: callback, done: make(chan llm.Account, 1)}
}

// from flag_sources_test.go
func parseEnvTestConfig(t *testing.T, args ...string) (*appconfig.Config, *cli.Command) {
	t.Helper()
	var config *appconfig.Config
	var parsed *cli.Command
	cmd := appconfig.NewRootCommand(nil)
	cmd.Action = func(_ context.Context, cmd *cli.Command) error {
		config, parsed = appconfig.ParseConfig(cmd), cmd
		return nil
	}
	if err := cmd.Run(context.Background(), append([]string{"polly"}, args...)); err != nil {
		t.Fatal(err)
	}
	return config, parsed
}

// from sandbox_prepare_test.go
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

// from sandbox_prepare_test.go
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

// from polly_sandbox_test.go
type probeFailSandbox struct{}

// from polly_sandbox_test.go
func (probeFailSandbox) Wrap(cmd *exec.Cmd) error {
	p, err := exec.LookPath("false")
	if err != nil {
		return err
	}
	cmd.Path = p
	cmd.Args = []string{"false"}
	return nil
}

// from sandbox_profile_test.go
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

// from repository_instructions_test.go
func skipInsideRepository(t *testing.T, dir string) {
	t.Helper()
	for {
		if _, err := os.Lstat(filepath.Join(dir, ".git")); err == nil {
			t.Skipf("%s is inside a Git checkout", dir)
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return
		}
		dir = parent
	}
}

// from login_text_test.go
var testAccount = llm.Account{ID: "acct_1", Email: "user@example.com", Plan: "plus"}

// from theme_test.go
func themeTestHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	return home
}

// from theme_test.go
func themeTestResolvedColor(role string) ui.Color { return ui.StyleParserColorMap[role] }

// from theme_test.go
func themeTestRestoreDefault(t *testing.T) {
	t.Helper()
	t.Cleanup(func() { style.Apply(style.DefaultTheme()) })
}

// from theme_test.go
func themeTestWantColor(t *testing.T, value string) ui.Color {
	t.Helper()
	color, err := style.ParseColorValue(value)
	if err != nil {
		t.Fatalf("ParseColorValue(%q) = %v", value, err)
	}
	return color
}

// from theme_test.go
func themeTestWriteFixture(t *testing.T, home, name, body string) string {
	t.Helper()
	dir := filepath.Join(home, appconfig.UserConfigDirName, "themes")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// from transcript_rows_test.go
func transcriptRowsText(rows [][]ui.Cell) []string {
	out := make([]string, len(rows))
	for i, row := range rows {
		out[i] = ui.CellsToString(row)
	}
	return out
}

// from turn_cost_test.go
func turnUsageTestMessage(in, out int, cost ...float64) messages.ChatMessage {
	msg := messages.ChatMessage{Role: messages.MessageRoleAssistant}
	msg.SetTokenUsage(in, out)
	if len(cost) > 0 {
		msg.SetReportedCost(cost[0])
	}
	return msg
}

// from login_text_test.go
func useFakeLoginFlow(t *testing.T, flow appconfig.LoginFlow) {
	t.Helper()
	old := appconfig.NewLoginFlow
	appconfig.NewLoginFlow = func(provider string) (appconfig.LoginFlow, error) {
		f := flow
		f.Label = cmp.Or(f.Label, llm.LoginProviderLabel(provider))
		return f, nil
	}
	t.Cleanup(func() { appconfig.NewLoginFlow = old })
}

// from sandbox_profile_test.go
func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// from repository_instructions_test.go
func writeRepositoryTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}
