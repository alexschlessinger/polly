package engine

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/appconfig"
	"github.com/alexschlessinger/pollytool/llm"
	"github.com/alexschlessinger/pollytool/sessions"
)

type offlineCatalog struct{}

func (offlineCatalog) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, errors.New("offline catalog")
}

func testChatGPTAccounts(t *testing.T) *llm.Accounts {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	for _, v := range []string{"SSH_CLIENT", "SSH_CONNECTION", "SSH_TTY"} {
		t.Setenv(v, "")
	}
	a, err := appconfig.OpenAccounts()
	if err != nil {
		t.Fatal(err)
	}
	l, err := a.StartLogin(t.Context(), "", false)
	if err != nil {
		t.Fatal(err)
	}
	l.Close()
	files, _ := filepath.Glob(filepath.Join(home, appconfig.UserConfigDirName, "accounts", "chatgpt-*.json"))
	data := `{"Version":1,"App":"Polly","Host":"urn:uuid:test","Default":"personal","Registrations":[
 {"ID":"personal","ClientID":"p","Subject":"one","access_token":"secret-one","ExpiresAt":"2100-01-01T00:00:00Z","scope":"chatgpt.tokens.use.direct"},
 {"ID":"work","ClientID":"w","Subject":"two","access_token":"secret-two","ExpiresAt":"2100-01-01T00:00:00Z","scope":"chatgpt.tokens.use.direct"}
 ]}`
	if err := os.WriteFile(files[0], []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	return a
}

func TestChatGPTConversationResolvesDefaultOnce(t *testing.T) {
	a := testChatGPTAccounts(t)
	ctx := t.Context()
	store := testOpenMemoryStore(t, nil)
	session := testAcquireSession(t, store, "legacy")
	if err := UpdateMetadata(ctx, session, func(m *sessions.Metadata) { m.Model = "codex/legacy" }); err != nil {
		t.Fatal(err)
	}
	if err := session.Close(); err != nil {
		t.Fatal(err)
	}
	config, cmd := parseEnvTestConfig(t, "--nosandbox")
	opener := &ConversationOpener{Config: config, SessionStore: store, Cmd: cmd, LlmClient: llm.NewMultiPass(nil, llm.WithAccounts(a, "personal"), llm.WithHTTPClient(&http.Client{Transport: offlineCatalog{}}))}
	open := func(name, want string) *ConversationState {
		t.Helper()
		// Avoid outbound metadata requests during the test.
		state, err := opener.Open(ctx, name, appconfig.Settings{Model: "codex/legacy"}, false)
		if err != nil {
			t.Fatal(err)
		}
		md, err := state.Session.GetMetadata(ctx)
		if err != nil || md.ChatGPTAccount != want || state.Settings.ChatGPTAccount != want {
			t.Fatalf("saved choice=%q want %q err=%v", md.ChatGPTAccount, want, err)
		}
		return state
	}
	first := open("legacy", "personal")
	if err := a.SetDefault(ctx, "work"); err != nil {
		t.Fatal(err)
	}
	second := open("new", "work")
	defer second.Close()
	if acct, _ := first.Agent.ProviderAccount("codex"); acct.ID != "personal" {
		t.Fatal("default leaked into open tab")
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	resumed := open("legacy", "personal")
	if err := a.SignOut(ctx, "personal"); err != nil {
		t.Fatal(err)
	}
	if !resumed.LoginRequired("codex/legacy") || second.LoginRequired("codex/legacy") {
		t.Fatal("wrong account after sign-out")
	}
	if err := resumed.SelectAccount(ctx, "work"); err != nil {
		t.Fatal(err)
	}
	if err := resumed.Close(); err != nil {
		t.Fatal(err)
	}
	switched := open("legacy", "work")
	defer switched.Close()
}

type waitingCatalog chan context.Context

func (started waitingCatalog) RoundTrip(req *http.Request) (*http.Response, error) {
	started <- req.Context()
	<-req.Context().Done()
	return nil, req.Context().Err()
}

func TestAccountRefreshBelongsToSession(t *testing.T) {
	accounts := testChatGPTAccounts(t)
	started := make(waitingCatalog, 1)
	router := llm.NewMultiPass(nil, llm.WithAccounts(accounts, "personal"), llm.WithHTTPClient(&http.Client{Transport: started}))
	agent := llm.NewAgent(router, nil, llm.AgentConfig{})
	defer agent.Close()
	session := testAcquireSession(t, testOpenMemoryStore(t, nil), "catalog")
	state := ConversationState{Agent: agent, Session: session}
	command, cancel := context.WithCancel(t.Context())
	defer cancel()
	if err := state.SelectAccount(command, "work"); err != nil {
		t.Fatal(err)
	}
	var fetch context.Context
	select {
	case fetch = <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("catalog fetch did not start")
	}
	cancel()
	if _, bounded := fetch.Deadline(); !bounded || fetch.Err() != nil {
		t.Fatalf("catalog after command returned: bounded=%v err=%v", bounded, fetch.Err())
	}
	if err := session.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-fetch.Done():
	case <-time.After(3 * time.Second):
		t.Fatal("catalog fetch outlived its session")
	}
}
