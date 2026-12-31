package codex

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/alexschlessinger/pollytool/llm/internal/contract"
	"github.com/alexschlessinger/pollytool/llm/internal/retry"
)

// blockedToken holds the exchange until cancellation or test cleanup.
func blockedToken(t *testing.T, s *Store, grant Tokens) (<-chan struct{}, <-chan struct{}) {
	t.Helper()
	started, cancelled, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
	t.Cleanup(func() { close(release) })
	raw, err := json.Marshal(grant)
	if err != nil {
		t.Fatal(err)
	}
	s.oauth.client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		close(started)
		select {
		case <-r.Context().Done():
			close(cancelled)
			return nil, r.Context().Err()
		case <-release:
			return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(raw))}, nil
		}
	})
	return started, cancelled
}

func TestSingleLoginCloseCancelsExchange(t *testing.T) {
	ephemeralPorts(t, 0)
	f := newLegacyIssuer(t)
	s := newTestStore(t, f)
	started, cancelled := blockedToken(t, s, f.tokens())
	l, err := s.StartLogin()
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	if err := l.Submit("code"); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { _, err := l.Wait(t.Context()); done <- err }()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("exchange never started")
	}
	l.Close()
	l.Close()
	if err := s.Clear(); err != nil {
		t.Fatal(err)
	}
	f.account = "new"
	if _, err := s.Save(f.tokens()); err != nil {
		t.Fatal(err)
	}
	select {
	case <-cancelled:
	case <-time.After(time.Second):
		t.Fatal("Close did not cancel the token request")
	}
	select {
	case err := <-done:
		if !errors.Is(err, ErrLoginClosed) {
			t.Fatalf("Wait: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Close did not stop Wait")
	}
	if account, ok := s.Account(); !ok || account.ID != "new" {
		t.Fatalf("stale grant overwrote sign-in: %v", account)
	}
}

func TestSingleStoreRefreshChecksIdentityBeforeWrite(t *testing.T) {
	f := newLegacyIssuer(t)
	f.lifetime = time.Minute
	s := newTestStore(t, f)
	grant := f.tokens()
	if _, err := s.Save(grant); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(s.Path())
	if err != nil {
		t.Fatal(err)
	}
	f.account = "acct_2"
	_, err = s.Refresh(t.Context(), grant.AccessToken)
	if !errors.Is(err, errAccountChanged) {
		t.Fatalf("mismatched refresh: %v", err)
	}
	if _, err := s.Credential(t.Context()); !errors.Is(err, errAccountChanged) {
		t.Fatalf("early refresh hid an account change: %v", err)
	}
	after, err := os.ReadFile(s.Path())
	if err != nil || !bytes.Equal(before, after) {
		t.Fatal("changed the stored credential")
	}
}

type cancelOnCloseBody struct {
	io.Reader
	cancel context.CancelFunc
}

func (b cancelOnCloseBody) Close() error {
	b.cancel()
	return nil
}

func TestSingleStorePersistsRotationAfterCancellation(t *testing.T) {
	issuer := newLegacyIssuer(t)
	s := newTestStore(t, issuer)
	issuer.lifetime = time.Minute
	initial := issuer.tokens()
	if _, err := s.Save(initial); err != nil {
		t.Fatal(err)
	}
	issuer.lifetime = time.Hour
	replacement := issuer.tokens()
	raw, err := json.Marshal(replacement)
	if err != nil {
		t.Fatal(err)
	}

	// Cancel as the complete HTTP 200 response closes. The issuer has
	// already rotated the single-use grant and will reject a second use.
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	attempts := 0
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		attempts++
		if err := r.ParseForm(); err != nil {
			return nil, err
		}
		if r.PostForm.Get("refresh_token") != initial.RefreshToken {
			return nil, errors.New("unexpected refresh of the replacement")
		}
		if attempts == 1 {
			return &http.Response{StatusCode: 200, Body: cancelOnCloseBody{bytes.NewReader(raw), cancel}}, nil
		}
		return &http.Response{StatusCode: 400, Body: io.NopCloser(strings.NewReader(`{"error":"refresh_token_reused"}`))}, nil
	})}
	s.oauth.client = client
	if _, err := s.Credential(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled credential lookup: %v", err)
	}
	reopened := NewStore(s.Path(), withIssuer(issuer.URL), withStoreHTTPClient(client))
	saved := storeFileOnDisk(t, reopened.Path())
	if saved.Codex == nil || saved.Codex.RefreshToken != replacement.RefreshToken {
		t.Error("lost the rotated refresh token")
	}
	cred, err := reopened.Credential(t.Context())
	if err != nil || cred.AccessToken != replacement.AccessToken || attempts != 1 {
		t.Fatalf("next credential lookup: %v, exchanges=%d", err, attempts)
	}
}

func TestSingleStoreRefreshDoesNotBlockStatus(t *testing.T) {
	f := newLegacyIssuer(t)
	s := newTestStore(t, f)
	grant := f.tokens()
	if _, err := s.Save(grant); err != nil {
		t.Fatal(err)
	}
	started, _ := blockedToken(t, s, f.tokens())
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { _, err := s.Refresh(ctx, grant.AccessToken); done <- err }()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("refresh never started")
	}
	status := make(chan bool, 1)
	go func() { acct, ok := s.Account(); status <- ok && acct.ID == "acct_1" }()
	stopped := make(chan error, 1)
	go func() {
		c, stop := context.WithCancel(t.Context())
		stop()
		_, err := s.Credential(c)
		stopped <- err
	}()
	select {
	case ok := <-status:
		if !ok {
			t.Fatal("lost current account")
		}
	case <-time.After(time.Second):
		t.Fatal("status blocked by refresh")
	}
	select {
	case err := <-stopped:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Credential: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("canceled credential blocked by refresh")
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("refresh: %v", err)
	}
}

func TestSingleStoreBoundedRequestsAndRecords(t *testing.T) {
	if newOAuthClient(Issuer, nil).client.Timeout <= 0 {
		t.Error("OAuth client has no timeout")
	}
	f := newLegacyIssuer(t)
	s := newTestStore(t, f)
	if _, err := s.Save(f.tokens()); err != nil {
		t.Fatal(err)
	}
	huge := f.tokens()
	huge.RefreshToken = strings.Repeat("x", maxStoreBody)
	if _, err := s.Save(huge); err == nil {
		t.Error("wrote an unreadable record")
	}
	if _, ok := s.Account(); !ok {
		t.Error("lost previous record")
	}
}

func TestSingleStoreAuthErrorsAreRedacted(t *testing.T) {
	const secret = "test-sensitive-marker"
	for _, body := range []string{secret, `{"error_description":"test-sensitive-marker","error":"server_error"}`, `{"error":{"type":"invalid_grant","message":"test-sensitive-marker"}}`, `{"error":"test-sensitive-marker"}`} {
		e := newAuthError(400, []byte(body))
		if strings.Contains(e.Error(), secret) {
			t.Errorf("issuer response included in error")
		}
	}
	var logs bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	defer slog.SetDefault(old)
	f := newLegacyIssuer(t)
	f.lifetime = time.Minute
	s := newTestStore(t, f)
	if _, err := s.Save(f.tokens()); err != nil {
		t.Fatal(err)
	}
	s.oauth.client.Transport = roundTripFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 502, Body: io.NopCloser(strings.NewReader(secret))}, nil
	})
	if _, err := s.Credential(t.Context()); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(logs.String(), "codex_refresh_deferred") || strings.Contains(logs.String(), secret) {
		t.Fatal("unsafe deferred refresh log")
	}
}

func TestSingleStoreAccountErrorsDoNotRetry(t *testing.T) {
	for _, signOut := range []bool{false, true} {
		f := newLegacyIssuer(t)
		s := newTestStore(t, f)
		if _, err := s.Save(f.tokens()); err != nil {
			t.Fatal(err)
		}
		calls, retries := 0, 0
		client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			calls++
			var err error
			if signOut {
				err = s.Clear()
			} else {
				f.account = "new"
				_, err = s.Save(f.tokens())
			}
			if err != nil {
				return nil, err
			}
			return &http.Response{StatusCode: 401, Header: http.Header{}, Body: http.NoBody}, nil
		})}
		ctx := retry.WithBudget(t.Context(), retry.New(retry.Policy{MaxRetries: 2, InitialDelay: time.Nanosecond, MaxDelay: time.Nanosecond}))
		ctx = retry.WithObserver(ctx, func(retry.RetryEvent) { retries++ })
		_, err := contract.Complete(ctx, NewProvider(s, "", WithHTTPClient(client)), userRequest("m", "hello"))
		want := errAccountChanged
		if signOut {
			want = contract.ErrNotSignedIn
		}
		if !errors.Is(err, want) || calls != 1 || retries != 0 {
			t.Errorf("sign-out %v: calls=%d retries=%d err=%v", signOut, calls, retries, err)
		}
	}
}
