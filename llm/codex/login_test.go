package codex

import (
	"context"
	"errors"
	"net"
	"strings"
	"testing"

	"github.com/alexschlessinger/pollytool/llm/internal/contract"
)

func TestRegistrationCallbackAndReauthorization(t *testing.T) {
	f := newFakeIssuer(t)
	a := f.accounts(t, t.TempDir(), "Actual App")
	l, q := f.start(t, a, "", false)
	if q.Get("client_id") != dynamicClient || q.Get("agent_name_hint") != "Actual App" {
		t.Fatal("missing app name")
	}
	for _, bad := range []string{"code=x&client_id=issued", "state=wrong&code=x", "state=" + q.Get("state") + "&code=x", "state=" + q.Get("state") + "&code=x&client_id=" + dynamicClient, "state=" + q.Get("state") + "&state=x&client_id=issued&code=x"} {
		sendCallback(t, l, bad, 400)
	}
	if f.exchanges.Load() != 0 {
		t.Fatal("exchanged invalid callback")
	}
	acct, err := finishLogin(t, l, q, "issued")
	if err != nil || !acct.Default || !acct.PlanAccess || !acct.SignedIn || acct.Email != "same@example.org" {
		t.Fatalf("account %v %v", acct, err)
	}
	next, q2 := f.start(t, a, acct.ID, false)
	if q2.Get("client_id") != "issued" || q2.Has("agent_name_hint") || q2.Get("id_token_hint") == "" || q2.Get("login_hint") != acct.Email || q2.Get("ext_agent_host_id") != q.Get("ext_agent_host_id") {
		t.Fatal("invalid returning request")
	}
	for _, k := range []string{"state", "nonce", "code_challenge"} {
		if q.Get(k) == q2.Get(k) {
			t.Fatal("reused " + k)
		}
	}
	sendCallback(t, next, "state="+q2.Get("state")+"&code=x&client_id=other", 400)
	reconnect, err := finishLogin(t, next, q2, "")
	if err != nil || reconnect.ID != acct.ID {
		t.Fatal("failed to retain registration", err)
	}
	f.mu.Lock()
	f.subject = "someone-else"
	f.mu.Unlock()
	next, q2 = f.start(t, a, acct.ID, false)
	if _, err := finishLogin(t, next, q2, "issued"); err == nil {
		t.Fatal("accepted a different identity")
	}
}

func TestCallbackDenialCloseAndBusyPort(t *testing.T) {
	f := newFakeIssuer(t)
	a := f.accounts(t, t.TempDir(), "Test")
	l, q := f.start(t, a, "", false)
	sendCallback(t, l, "state="+q.Get("state")+"&error=access_denied&error_description=secret", 200)
	if _, err := l.Wait(t.Context()); err == nil || strings.Contains(err.Error(), "secret") || f.exchanges.Load() != 0 {
		t.Fatal("bad refusal", err)
	}
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	if _, err := a.StartLoginOnPort(t.Context(), "", false, listener.Addr().(*net.TCPAddr).Port); err == nil {
		t.Fatal("busy port accepted")
	}
	l, _ = f.start(t, a, "", false)
	l.Close()
	if _, err := l.Wait(t.Context()); !errors.Is(err, contract.ErrLoginClosed) {
		t.Fatal(err)
	}
	l, _ = f.start(t, a, "", false)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := l.Wait(ctx); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}
