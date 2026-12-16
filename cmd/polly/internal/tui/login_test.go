package tui

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/appconfig"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/commands"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/host"
	"github.com/alexschlessinger/pollytool/llm"
	ui "github.com/metaspartan/gotui/v5"
)

func TestParseLoginArgs(t *testing.T) {
	for _, tc := range []struct {
		args     []string
		provider string
		device   bool
		err      string
	}{
		{nil, "codex", false, ""},
		{[]string{"codex"}, "codex", false, ""},
		{[]string{"--device"}, "codex", true, ""},
		{[]string{"codex", "--device"}, "codex", true, ""},
		{[]string{"device", "codex"}, "codex", true, ""},
		{[]string{"codex", "extra"}, "", false, "usage"},
		{[]string{"openai"}, "", false, "takes an API key"},
	} {
		provider, device, err := commands.ParseLoginArgs(tc.args)
		if tc.err != "" {
			if err == nil || !strings.Contains(err.Error(), tc.err) {
				t.Errorf("parseLoginArgs(%v) err = %v, want %q", tc.args, err, tc.err)
			}
			continue
		}
		if err != nil || provider != tc.provider || device != tc.device {
			t.Errorf("parseLoginArgs(%v) = %q, %v, %v", tc.args, provider, device, err)
		}
	}
}

func TestLoginCommandsAreListedAndSignOutAsText(t *testing.T) {
	help := strings.Join(commands.DefaultReplCommands.HelpLines(), "\n")
	if !strings.Contains(help, "/login") || !strings.Contains(help, "/logout") {
		t.Fatalf("help = %q", help)
	}
	flow, signedIn := fakeLoginFlow(nil)
	useFakeLoginFlow(t, flow)
	var out strings.Builder
	ctx := commands.NewWriterReplCommandContext(&appconfig.Config{}, nil, &out)
	if handled, _, err := commands.DefaultReplCommands.Dispatch("/logout", ctx); err != nil || !handled {
		t.Fatalf("handled = %v, err = %v", handled, err)
	}
	if *signedIn || !strings.Contains(out.String(), "signed out of codex") {
		t.Fatalf("signed in = %v, out = %q", *signedIn, out.String())
	}
	out.Reset()
	commands.DefaultReplCommands.Dispatch("/logout", ctx)
	if !strings.Contains(out.String(), "not signed in to codex") {
		t.Fatalf("out = %q", out.String())
	}
	out.Reset()
	commands.DefaultReplCommands.Dispatch("/login openai", ctx)
	if !strings.Contains(out.String(), "takes an API key") {
		t.Fatalf("out = %q", out.String())
	}
}

func TestLoginCommandSignsInAsTextInTheFallbackREPL(t *testing.T) {
	browser := newFakeBrowserLogin("localhost:1455")
	flow, _ := fakeLoginFlow(browser)
	useFakeLoginFlow(t, flow)
	// The fallback command uses the text frontend's opener, not r.openURL.
	var opened []string
	old := host.BrowserOpener
	host.BrowserOpener = func(u string) error { opened = append(opened, u); return nil }
	t.Cleanup(func() { host.BrowserOpener = old })
	var out strings.Builder
	ctx := commands.NewWriterReplCommandContext(&appconfig.Config{}, nil, &out)
	browser.finish(testAccount)
	if _, _, err := commands.DefaultReplCommands.Dispatch("/login", ctx); err != nil {
		t.Fatal(err)
	}
	if text := out.String(); !strings.Contains(text, browser.url) || !strings.Contains(text, "signed in to codex as user@example.com (plus plan)") {
		t.Fatalf("out = %q", text)
	}
	if len(opened) != 1 || opened[0] != browser.url {
		t.Fatalf("opened %v, want only %q", opened, browser.url)
	}
}

// loginREPL is a managed REPL with the sign-in flow on fakes and a
// recording browser opener.
func loginREPL(t *testing.T, browser *fakeBrowserLogin) (*managedREPL, *[]string) {
	t.Helper()
	flow, _ := fakeLoginFlow(browser)
	useFakeLoginFlow(t, flow)
	r := newManagedREPL(&appconfig.Config{}, "ctx", 0, 0)
	t.Cleanup(func() { _ = r.work.close() })
	var opened []string
	r.openURL = func(u string) error { opened = append(opened, u); return nil }
	return r, &opened
}

func loginPaint(r *managedREPL) string {
	return plainStyledText(r.model.modal.text(40, 90))
}

func TestLoginDialogSignsInThroughTheCallback(t *testing.T) {
	browser := newFakeBrowserLogin("localhost:1455")
	r, opened := loginREPL(t, browser)
	r.model.mu.Lock()
	r.OpenLogin("codex", false)
	r.model.mu.Unlock()
	runUITask(t, r)
	d := r.model.modal.login
	if d == nil || !d.running || len(*opened) != 1 || (*opened)[0] != browser.url {
		t.Fatalf("dialog = %+v, opened %v", d, *opened)
	}
	if got := loginPaint(r); !strings.Contains(got, browser.url) || !strings.Contains(got, "come back to localhost:1455") || strings.Contains(got, "Paste") || !strings.Contains(got, "[ Open browser again ]") {
		t.Fatalf("dialog = %q", got)
	}
	browser.finish(testAccount)
	runUITask(t, r)
	if r.model.modal != nil {
		t.Fatal("dialog still open after the sign-in")
	}
	if text := strings.Join(transcriptTexts(r.model), "\n"); !strings.Contains(text, "signed in to codex as user@example.com (plus plan)") {
		t.Fatalf("transcript = %q", text)
	}
}

func TestLoginDialogRetiresDeviceAndCancelsBrowser(t *testing.T) {
	b := newFakeBrowserLogin("localhost:1455")
	r, opened := loginREPL(t, b)
	r.model.mu.Lock()
	r.OpenLogin("codex", true)
	if len(*opened) != 0 || !strings.Contains(strings.Join(transcriptTexts(r.model), "\\n"), "--ssh") {
		t.Fatal("device transition guidance missing")
	}
	r.OpenLogin("codex", false)
	r.model.mu.Unlock()
	runUITask(t, r)
	r.model.mu.Lock()
	defer r.model.mu.Unlock()
	r.handleModalEvent(ui.Event{Type: ui.KeyboardEvent, ID: "<Escape>"})
	if !b.isClosed() {
		t.Fatal("listener left open")
	}
}

func TestAccountPickerDistinguishesWorkspaces(t *testing.T) {
	r, _ := loginREPL(t, nil)
	flow, _ := fakeLoginFlow(nil)
	a, b := testAccount, testAccount
	b.ID = "acct_2"
	b.Default = false
	flow.List = func() ([]llm.Account, error) { return []llm.Account{a, b}, nil }
	picked := ""
	flow.SetDefault = func(_ context.Context, id string) error { picked = id; return nil }
	useFakeLoginFlow(t, flow)
	r.model.mu.Lock()
	r.OpenLogin("codex", false)
	picker := r.model.modal
	if text := loginPaint(r); !strings.Contains(text, a.ID) || !strings.Contains(text, b.ID) {
		t.Fatalf("picker %q", text)
	}
	picker.onSubmit("default " + b.ID)
	r.model.mu.Unlock()
	runUITask(t, r)
	if picked != b.ID {
		t.Fatal("wrong default")
	}
}

// drainUITasksUntil runs the loop's UI tasks until cond holds.
func drainUITasksUntil(t *testing.T, r *managedREPL, cond func() bool) {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for !cond() {
		select {
		case task := <-r.uiTasks:
			task()
		case <-deadline:
			t.Fatal("the loop never reached the expected state")
		}
	}
}

func TestLoginDialogReportsAFailedSignIn(t *testing.T) {
	browser := newFakeBrowserLogin("localhost:1455")
	r, _ := loginREPL(t, browser)
	r.model.mu.Lock()
	r.OpenLogin("codex", false)
	r.model.mu.Unlock()
	d := r.model.modal.login
	// The sign-in ends with an error instead of an account.
	close(browser.done)
	drainUITasksUntil(t, r, func() bool { return !d.running })
	if r.model.modal == nil || !strings.Contains(loginPaint(r), "sign-in failed") || !strings.Contains(loginPaint(r), "refused") {
		t.Fatalf("dialog = %v", r.model.modal)
	}
}

func TestLoginDialogIgnoresErrLoginClosed(t *testing.T) {
	browser := newFakeBrowserLogin("localhost:1455")
	r, _ := loginREPL(t, browser)
	r.model.mu.Lock()
	r.OpenLogin("codex", false)
	d := r.model.modal.login
	r.finishLogin(r.model, d, llm.Account{}, fmt.Errorf("provider: %w", llm.ErrLoginClosed))
	r.model.mu.Unlock()
	if d.status != "" {
		t.Fatalf("ErrLoginClosed set error status: %q", d.status)
	}
}

func TestManagedAccountCommandsKeepSSHPromptInteractive(t *testing.T) {
	t.Setenv("SSH_CONNECTION", "client 21 server 22")
	for _, action := range []string{"reconnect", "enable"} {
		t.Run(action, func(t *testing.T) {
			browser := newFakeBrowserLogin("http://127.0.0.1:15555/auth/callback")
			r, opened := loginREPL(t, browser)
			flow, _ := fakeLoginFlow(nil)
			ready := make(chan struct{})
			flow.Browser = func(ctx context.Context, id string, enable bool, port int) (appconfig.BrowserLogin, error) {
				if id != testAccount.ID || enable != (action == "enable") || port != 0 {
					t.Errorf("opening id=%q enable=%v port=%d", id, enable, port)
				}
				select {
				case <-ready:
					return browser, nil
				case <-ctx.Done():
					return nil, ctx.Err()
				case <-time.After(3 * time.Second):
					return nil, fmt.Errorf("account setup blocked the command")
				}
			}
			useFakeLoginFlow(t, flow)
			r.model.mu.Lock()
			r.runCommand("/account " + action + " " + testAccount.ID)
			r.model.mu.Unlock()
			close(ready)
			if r.model.modal == nil || !strings.Contains(loginPaint(r), "Preparing sign-in") {
				t.Fatal("expected a cancellable dialog before account setup completed")
			}
			runUITask(t, r)
			if text := loginPaint(r); !strings.Contains(text, browser.url) || !strings.Contains(text, "ssh -N") || len(*opened) != 0 {
				t.Fatalf("dialog=%q opened=%v", text, *opened)
			}
			r.model.mu.Lock()
			r.handleModalEvent(ui.Event{Type: ui.KeyboardEvent, ID: "<Escape>"})
			r.model.mu.Unlock()
			if r.model.modal != nil || !browser.isClosed() {
				t.Fatal("escape did not cancel pending account sign-in")
			}
		})
	}
}

func TestManagedLogoutDoesNotWaitForRevocation(t *testing.T) {
	r, _ := loginREPL(t, nil)
	flow, _ := fakeLoginFlow(nil)
	release := make(chan struct{})
	flow.SignOut = func(ctx context.Context, id string) error {
		if id != testAccount.ID {
			t.Errorf("revoking account %q", id)
		}
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(3 * time.Second):
			return fmt.Errorf("revocation blocked the command")
		}
	}
	useFakeLoginFlow(t, flow)
	r.model.mu.Lock()
	r.runCommand("/logout codex " + testAccount.ID)
	r.model.mu.Unlock()
	close(release)
	if text := strings.Join(transcriptTexts(r.model), "\n"); !strings.Contains(text, "sign-out started") {
		t.Fatalf("missing async start notice: %s", text)
	}
	runUITask(t, r)
	if text := strings.Join(transcriptTexts(r.model), "\n"); !strings.Contains(text, "signed out of codex") || !strings.Contains(text, testAccount.ID) {
		t.Fatalf("missing completion notice: %s", text)
	}
}

func TestLoginCancelledDuringPreparationNeverOpensBrowser(t *testing.T) {
	browser := newFakeBrowserLogin("localhost:1455")
	r, opened := loginREPL(t, browser)
	flow, _ := fakeLoginFlow(nil)
	started := make(chan struct{})
	flow.Browser = func(ctx context.Context, _ string, _ bool, _ int) (appconfig.BrowserLogin, error) {
		close(started)
		<-ctx.Done()
		// Simulate a listener that finished opening just as the user cancelled.
		return browser, nil
	}
	r.model.mu.Lock()
	r.StartLogin(flow, "codex", "", false)
	r.model.mu.Unlock()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("sign-in was never started")
	}
	r.model.mu.Lock()
	r.handleModalEvent(ui.Event{Type: ui.KeyboardEvent, ID: "<Escape>"})
	r.model.mu.Unlock()
	r.work.wg.Wait()
	for len(r.uiTasks) > 0 {
		runUITask(t, r)
	}
	if r.model.modal != nil || len(*opened) != 0 || !browser.isClosed() {
		t.Fatalf("cancelled login: modal=%v opened=%v closed=%v", r.model.modal, *opened, browser.isClosed())
	}
}
