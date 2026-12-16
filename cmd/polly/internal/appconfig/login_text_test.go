package appconfig

import (
	"cmp"
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/alexschlessinger/pollytool/llm"
)

// fakeBrowserLogin completes through a simulated browser callback.
type fakeBrowserLogin struct {
	mu       sync.Mutex
	url      string
	callback string
	done     chan llm.Account
	closed   bool
}

func newFakeBrowserLogin(callback string) *fakeBrowserLogin {
	return &fakeBrowserLogin{url: "https://auth.example/authorize?state=s", callback: callback, done: make(chan llm.Account, 1)}
}

func (l *fakeBrowserLogin) URL() string      { return l.url }
func (l *fakeBrowserLogin) Callback() string { return l.callback }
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
func (l *fakeBrowserLogin) Close() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.closed = true
}
func (l *fakeBrowserLogin) isClosed() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.closed
}
func (l *fakeBrowserLogin) finish(acct llm.Account) { l.done <- acct }

var testAccount = llm.Account{Default: true, SignedIn: true, PlanAccess: true, ID: "acct_1", Email: "user@example.com", Plan: "plus"}

func fakeLoginFlow(browser *fakeBrowserLogin) (LoginFlow, *bool) {
	signedIn := true
	flow := LoginFlow{
		Browser: func(context.Context, string, bool, int) (BrowserLogin, error) {
			if browser == nil {
				return nil, errors.New("no browser sign-in")
			}
			return browser, nil
		},
		List: func() ([]llm.Account, error) {
			if signedIn && browser == nil {
				return []llm.Account{testAccount}, nil
			}
			return nil, nil
		},
		SignOut: func(context.Context, string) error { signedIn = false; return nil },
	}
	return flow, &signedIn
}

func useFakeLoginFlow(t *testing.T, flow LoginFlow) {
	t.Helper()
	old := NewLoginFlow
	NewLoginFlow = func(provider string) (LoginFlow, error) {
		f := flow
		f.Label = cmp.Or(f.Label, llm.LoginProviderLabel(provider))
		return f, nil
	}
	t.Cleanup(func() { NewLoginFlow = old })
}

func TestRunTextLoginWaitsForCallbackAndCloses(t *testing.T) {
	t.Setenv("SSH_CONNECTION", "")
	t.Setenv("SSH_CLIENT", "")
	t.Setenv("SSH_TTY", "")
	browser := newFakeBrowserLogin("http://127.0.0.1:1455/auth/callback")
	flow, _ := fakeLoginFlow(browser)
	browser.finish(testAccount)
	var opened string
	acct, err := RunTextLogin(t.Context(), flow, "", false, func(string) {}, func(u string) error { opened = u; return nil })
	if err != nil || acct != testAccount || opened != browser.url || !browser.isClosed() {
		t.Fatalf("login %v %v %q", acct, err, opened)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := RunTextLogin(ctx, flow, "", false, func(string) {}, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel: %v", err)
	}
}

func TestLoginOverSSHDoesNotOpenBrowserOnServer(t *testing.T) {
	t.Setenv("SSH_CONNECTION", "client 21 server 22")
	browser := newFakeBrowserLogin("http://127.0.0.1:15555/auth/callback")
	flow, _ := fakeLoginFlow(browser)
	browser.finish(testAccount)
	var out strings.Builder
	_, err := RunTextLogin(t.Context(), flow, "", false, func(s string) { out.WriteString(s) }, func(string) error { t.Fatal("opened remote browser"); return nil })
	if err != nil || !strings.Contains(out.String(), "ssh -N -o ExitOnForwardFailure=yes -L 127.0.0.1:15555:127.0.0.1:15555 HOST") || !strings.Contains(out.String(), browser.url) {
		t.Fatalf("instructions %q %v", out.String(), err)
	}
}

func TestLoginProviderAndNotice(t *testing.T) {
	for _, tc := range []struct{ in, want, err string }{
		{"", "codex", ""},
		{" Codex ", "codex", ""},
		{"openai", "", "takes an API key"},
		{"nope", "", "unknown provider"},
	} {
		got, err := LoginProvider(tc.in)
		if tc.err == "" && (err != nil || got != tc.want) {
			t.Errorf("appconfig.LoginProvider(%q) = %q, %v", tc.in, got, err)
		}
		if tc.err != "" && (err == nil || !strings.Contains(err.Error(), tc.err)) {
			t.Errorf("appconfig.LoginProvider(%q) = %q, %v; want %q", tc.in, got, err, tc.err)
		}
	}
	if got := SignedInNotice("codex", testAccount); got != "signed in to codex as user@example.com (plus plan) [acct_1]" {
		t.Fatalf("notice = %q", got)
	}
	if got := SignedInNotice("codex", llm.Account{ID: "acct_2"}); got != "signed in to codex as acct_2" {
		t.Fatalf("notice = %q", got)
	}
	if got := MissingLoginNotice("codex/gpt-5.5"); !strings.Contains(got, "polly --login codex") || !strings.Contains(got, "/login") {
		t.Fatalf("notice = %q", got)
	}
}

func TestLogoutGuidesSelectionWithoutAnActiveDefault(t *testing.T) {
	flow, signedIn := fakeLoginFlow(nil)
	flow.List = func() ([]llm.Account, error) {
		return []llm.Account{{ID: "old", Default: true}, {ID: "identity", SignedIn: *signedIn}}, nil
	}
	line, err := flow.Logout(t.Context(), "codex", "")
	if err != nil || !*signedIn || !strings.Contains(line, "identity") || !strings.Contains(line, "/logout codex ID") || !strings.Contains(line, "--account ID") {
		t.Fatalf("selection guidance=%q, signed in=%t, err=%v", line, *signedIn, err)
	}
	if _, err := flow.Logout(t.Context(), "codex", "identity"); err != nil || *signedIn {
		t.Fatalf("explicit logout: signed in=%t err=%v", *signedIn, err)
	}
}
