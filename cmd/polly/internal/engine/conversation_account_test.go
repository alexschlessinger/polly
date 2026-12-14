package engine

import (
	"errors"
	"github.com/alexschlessinger/pollytool/llm"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/appconfig"
	"github.com/alexschlessinger/pollytool/sessions"
)

type offlineCatalog struct{}

func (offlineCatalog) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, errors.New("offline catalog")
}

func TestChatGPTConversationResolvesDefaultOnce(t *testing.T) {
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
