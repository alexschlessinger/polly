package codex

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alexschlessinger/pollytool/llm/internal/contract"
	"golang.org/x/oauth2"
)

type fakeIssuer struct {
	*httptest.Server
	key                                   *rsa.PrivateKey
	mu                                    sync.Mutex
	pending                               url.Values
	scope, subject, invalid, refreshError string
	exchanges, rotations, revocations     atomic.Int32
	revokeFail                            atomic.Bool
}

func newFakeIssuer(t *testing.T) *fakeIssuer {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeIssuer{key: key, scope: scopes, subject: "user"}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/.well-known/openid-configuration":
			fmt.Fprintf(w, `{"issuer":%q,"jwks_uri":%q,"revocation_endpoint":%q}`, f.URL, f.URL+"/keys", f.URL+"/revoke")
		case "/keys":
			fmt.Fprintf(w, `{"keys":[{"kid":"test","use":"sig","alg":"RS256","kty":"RSA","n":%q,"e":"AQAB"}]}`, base64.RawURLEncoding.EncodeToString(key.N.Bytes()))
		case "/revoke":
			f.revocations.Add(1)
			if r.Method != "POST" || r.PostFormValue("token_type_hint") != "refresh_token" || r.PostFormValue("token") != "refresh-"+r.PostFormValue("client_id") {
				t.Error("invalid revocation")
			}
			if f.revokeFail.Load() {
				w.WriteHeader(503)
			}
		case "/api/accounts/oauth/token":
			f.mu.Lock()
			defer f.mu.Unlock()
			client := r.PostFormValue("client_id")
			if r.Method != "POST" || client == "" || client == dynamicClient || r.PostFormValue("resource") != DefaultBaseURL || r.PostFormValue("scope") != "" || r.PostFormValue("client_secret") != "" {
				t.Error("invalid grant")
			}
			if r.PostFormValue("grant_type") == "refresh_token" {
				f.rotations.Add(1)
				if r.PostFormValue("refresh_token") != "refresh-"+client {
					t.Error("wrong refresh token")
				}
				if f.refreshError != "" {
					w.WriteHeader(400)
					fmt.Fprintf(w, `{"error":%q,"error_description":"secret must not leak"}`, f.refreshError)
					return
				}
				json.NewEncoder(w).Encode(tokens{ExpiresIn: 3600, AccessToken: "renewed-" + client, RefreshToken: "replacement-" + client})
				return
			}
			f.exchanges.Add(1)
			if r.PostFormValue("grant_type") != "authorization_code" || r.PostFormValue("code") != "test-code" || r.PostFormValue("redirect_uri") != f.pending.Get("redirect_uri") || oauth2.S256ChallengeFromVerifier(r.PostFormValue("code_verifier")) != f.pending.Get("code_challenge") {
				t.Error("bad code exchange")
			}
			id := f.signedID(client, f.pending.Get("nonce"))
			json.NewEncoder(w).Encode(tokens{ExpiresIn: 3600, Scope: f.scope, AccessToken: "opaque-" + client, IDToken: id, RefreshToken: "refresh-" + client})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(f.Close)
	return f
}

func (f *fakeIssuer) signedID(client, nonce string) string {
	claims := map[string]any{"iss": f.URL, "aud": client, "sub": f.subject, "nonce": nonce, "exp": time.Now().Add(time.Hour).Unix(), "email": "same@example.org"}
	switch f.invalid {
	case "exp":
		claims["exp"] = 0
	case "sub":
		delete(claims, "sub")
	case "iss", "aud", "nonce":
		claims[f.invalid] = "wrong"
	}
	raw, _ := json.Marshal(claims)
	enc := base64.RawURLEncoding.EncodeToString
	input := enc([]byte(`{"alg":"RS256","kid":"test"}`)) + "." + enc(raw)
	hash := sha256.Sum256([]byte(input))
	sig, _ := rsa.SignPKCS1v15(rand.Reader, f.key, crypto.SHA256, hash[:])
	if f.invalid == "signature" {
		sig[0] ^= 1
	}
	return input + "." + enc(sig)
}

func (f *fakeIssuer) accounts(t *testing.T, dir, app string) *Accounts {
	t.Helper()
	a, err := OpenAccounts(AccountConfig{AppName: app, DataDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	a.issuer = f.URL
	return a
}

func (f *fakeIssuer) start(t *testing.T, a *Accounts, id string, enable bool) (contract.BrowserLogin, url.Values) {
	t.Helper()
	l, err := a.StartLogin(t.Context(), id, enable)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(l.Close)
	if !strings.HasPrefix(l.URL(), "http://127.0.0.1:") || strings.Contains(l.URL(), "?") {
		t.Fatal("unsafe start link")
	}
	resp, err := a.client.Get(l.URL())
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	u, err := resp.Location()
	if err != nil || u.Path != "/api/accounts/authorize" {
		t.Fatal("missing authorization redirect")
	}
	q := u.Query()
	f.mu.Lock()
	f.pending = q
	f.mu.Unlock()
	if q.Get("redirect_uri") != l.Callback() || !strings.HasSuffix(l.Callback(), callbackPath) || q.Get("state") == "" || q.Get("nonce") == "" || q.Get("code_challenge_method") != "S256" || q.Get("scope") != scopes || q.Get("resource") != DefaultBaseURL || !strings.HasPrefix(q.Get("ext_agent_host_id"), "urn:uuid:") {
		t.Fatal("invalid authorization request")
	}
	return l, q
}

func sendCallback(t *testing.T, l contract.BrowserLogin, query string, want int) {
	t.Helper()
	resp, err := http.Get(l.Callback() + "?" + query)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, resp.Body)
	if resp.StatusCode != want {
		t.Fatalf("callback HTTP %d want %d", resp.StatusCode, want)
	}
}

func finishLogin(t *testing.T, l contract.BrowserLogin, q url.Values, client string) (contract.Account, error) {
	t.Helper()
	cb := url.Values{"state": {q.Get("state")}, "code": {"test-code"}}
	if client != "" {
		cb.Set("client_id", client)
	}
	sendCallback(t, l, cb.Encode(), 200)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	return l.Wait(ctx)
}

func (f *fakeIssuer) register(t *testing.T, a *Accounts, client string) contract.Account {
	t.Helper()
	l, q := f.start(t, a, "", false)
	acct, err := finishLogin(t, l, q, client)
	if err != nil {
		t.Fatal(err)
	}
	return acct
}
